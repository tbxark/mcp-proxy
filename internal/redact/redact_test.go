package redact

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestDisplayNameMasksNestedServerKeys(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a/secret", "a/secret/more", "a%2Fsecret", "a%2fsecret/invalid%"} {
		if got := ServerName(name); got != "a/[redacted]" {
			t.Errorf("unsafe label %q", got)
		}
	}
}

// A credential carried in a downstream URL query must not survive into
// an error message that reaches a caller or the log.
func TestRedactURLCredentials(t *testing.T) {
	t.Parallel()

	err := &url.Error{Op: "Post", URL: "https://mcp.example.com/mcp?key=SECRET&token=OTHER", Err: errors.New("dial tcp: refused")}

	redacted := Error(err)
	message := redacted.Error()
	for _, secret := range []string{"SECRET", "OTHER", "key=", "token="} {
		if strings.Contains(message, secret) {
			t.Errorf("redacted message still contains %q: %s", secret, message)
		}
	}
	if !strings.Contains(message, "mcp.example.com") {
		t.Errorf("redaction dropped too much, the host is not diagnostic: %s", message)
	}
	if !errors.Is(redacted, err) {
		t.Error("redaction must preserve the original error in the chain for errors.As/Is")
	}

	// A non-URL error is returned unchanged.
	plain := errors.New("boom")
	if got := Error(plain); got != plain {
		t.Errorf("plain error should pass through, got %v", got)
	}
	if got := Error(nil); got != nil {
		t.Errorf("nil error should stay nil, got %v", got)
	}
}

// A URL that fails to parse must still be redacted. The first cut used
// url.Parse and silently returned the original text when parsing failed, which
// leaked the credential in exactly the malformed-URL case.
func TestRedactURLCredentialsHandlesUnparseableURL(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"http://ho st/mcp?key=PARSE_SECRET",
		"://?key=PARSE_SECRET",
		"http://user:pw@ho st/x?key=PARSE_SECRET#frag",
	} {
		urlErr := &url.Error{Op: "Post", URL: raw, Err: errors.New("boom")}
		got := Error(urlErr).Error()
		if strings.Contains(got, "PARSE_SECRET") {
			t.Errorf("unparseable URL %q leaked its query credential: %s", raw, got)
		}
		if strings.Contains(got, "pw@") {
			t.Errorf("unparseable URL %q leaked its userinfo: %s", raw, got)
		}
	}

	// A URL with no credential is left untouched, and the original error stays
	// in the chain so classification is preserved.
	clean := &url.Error{Op: "Post", URL: "https://mcp.example.com/mcp", Err: errors.New("boom")}
	if got := Error(clean); got != error(clean) {
		t.Errorf("a credential-free URL should pass through unchanged, got %v", got)
	}
}

// Url.Error renders its URL with %q, so a credential containing a quote
// or backslash does not appear verbatim in the message. Replacing the raw URL
// silently did nothing and leaked it; redaction must rebuild the rendered form.
func TestRedactURLCredentialsHandlesQuotedSecret(t *testing.T) {
	t.Parallel()

	for _, secret := range []string{`SEC"RET`, `SEC\RET`, `SEC\"RET`, "SEC`RET"} {
		urlErr := &url.Error{Op: "Post", URL: "https://mcp.example.com/mcp?key=" + secret, Err: errors.New("refused")}
		got := Error(urlErr).Error()
		if strings.Contains(got, secret) {
			t.Errorf("secret %q survived redaction: %s", secret, got)
		}
		// The failure-classification chain must survive too.
		if _, ok := errors.AsType[*url.Error](Error(urlErr)); !ok {
			t.Errorf("errors.As(*url.Error) failed after redaction of %q", secret)
		}
	}
}

// A transport error nested inside a wrapper (as the transports produce)
// must also be redacted, including a quoted credential.
func TestRedactURLCredentialsNestedWrapper(t *testing.T) {
	t.Parallel()

	wrapped := fmt.Errorf("transport error: %w", &url.Error{Op: "Post", URL: `http://127.0.0.1:1/mcp?key=NEST"ED`, Err: errors.New("refused")})
	got := Error(wrapped).Error()
	if strings.Contains(got, `NEST"ED`) || strings.Contains(got, "key=") {
		t.Fatalf("nested transport error leaked the credential: %s", got)
	}
	if !strings.Contains(got, "transport error") || !strings.Contains(got, "127.0.0.1") {
		t.Fatalf("redaction lost the diagnostic context: %s", got)
	}
}

// The redactor itself must survive the truncated-userinfo shape that
// net/url produces for an unparseable URL.
func TestRedactURLStringTruncatedUserinfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw         string
		mustNotHave []string
	}{
		{"https://user:SUPERSECRET", []string{"SUPERSECRET"}},
		{"//user:NOSCHEMESECRET@ho st/mcp?key=Q", []string{"NOSCHEMESECRET", "Q"}},
		{"https://user:SEC#frag@example.com/mcp", []string{"SEC"}},
		{"scheme://user:pass@host:8080/path?k=v#f", []string{"pass", "k=v", "f"}},
	}
	for _, tt := range tests {
		got := URL(tt.raw)
		for _, secret := range tt.mustNotHave {
			if strings.Contains(got, secret) {
				t.Errorf("URL(%q) = %q still contains %q", tt.raw, got, secret)
			}
		}
	}

	// A credential-free URL is returned byte-identical, and the port survives
	// when there is a path, so diagnostics stay useful.
	for _, clean := range []string{"http://127.0.0.1:9/mcp", "https://mcp.example.com/sse"} {
		if got := URL(clean); got != clean {
			t.Errorf("credential-free URL changed: %q -> %q", clean, got)
		}
	}
}

// A hostile matrix over every credential location. The redactor must
// not echo a secret from userinfo, query, or fragment - including for inputs
// that do not parse as URLs at all, which is where two earlier attempts leaked.
func TestRedactURLCredentialsDropsContaminatedReason(t *testing.T) {
	t.Parallel()

	// A malformed URL can contaminate the parser's REASON, not just the URL.
	// net/url truncates at the first '#' and then reports the credential as a
	// bad port. This mirrors the exact shape observed from
	// url.Parse("https://user:<secret>#frag@example.com/mcp"):
	//   parse "https://user:SUPERSECRET": invalid port ":SUPERSECRET" after host
	// Redacting only the URL would leave the secret in the reason, so the whole
	// reason is dropped. Built directly so the test does not depend on the
	// exact wording net/url happens to produce.
	urlErr := &url.Error{
		Op:  "parse",
		URL: "https://user:SUPERSECRET",
		Err: errors.New(`invalid port ":SUPERSECRET" after host`),
	}

	message := Error(urlErr).Error()
	if strings.Contains(message, "SUPERSECRET") {
		t.Fatalf("credential survived in the parse reason: %s", message)
	}
	if !strings.Contains(message, "redacted-url") {
		t.Fatalf("expected the URL to be replaced with the placeholder: %s", message)
	}
	// The parse error must still be reachable for callers that inspect it.
	if _, ok := errors.AsType[*url.Error](Error(urlErr)); !ok {
		t.Error("errors.As(*url.Error) must still succeed")
	}
}

func TestRedactURLStringCredentialLocations(t *testing.T) {
	t.Parallel()

	secrets := []string{"S3CRET", `S3"C`, `S3\C`, "S3\nC", "S3%C", "S3@C", "S3#C", "S3?C", "ключ", "S3 C"}
	// Only userinfo, query and fragment are credential locations; the path is
	// preserved on purpose because it is diagnostic and not a secret slot.
	templates := []string{
		"https://h/p?key=%s",
		"https://u:%s@h/p",
		"https://h/p?key=%s&key=y",
		"https://u:%s",
		"//u:%s@ho st/p?k=1",
		"https://h/p?a=%s#%s",
		"https://%s@h",
		"https://h:%s/p",
		"https://h/p#%s",
		"https://h/p?%s",
	}
	for _, secret := range secrets {
		for _, template := range templates {
			raw := strings.ReplaceAll(template, "%s", secret)
			if got := URL(raw); strings.Contains(got, secret) {
				t.Errorf("template %q leaked secret %q -> %q", template, secret, got)
			}
		}
	}

	// Inputs that do not parse are replaced wholesale, never echoed.
	for _, raw := range []string{"not a url at all", ":://", "user:SUPERSECRET", "ho st", "//u:S@ho st/p"} {
		got := URL(raw)
		if strings.Contains(got, "SUPERSECRET") || strings.Contains(got, "S@") {
			t.Errorf("unparseable %q leaked: %q", raw, got)
		}
		if got != redactedURLPlaceholder {
			t.Errorf("unparseable %q should become the placeholder, got %q", raw, got)
		}
	}

	// Credential-free URLs stay byte-identical so diagnostics remain useful.
	for _, clean := range []string{"http://127.0.0.1:9/mcp", "https://mcp.example.com/sse", "https://h:8443/p"} {
		if got := URL(clean); got != clean {
			t.Errorf("clean URL changed: %q -> %q", clean, got)
		}
	}
}
