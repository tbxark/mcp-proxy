package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

// mcp-go's server has no skills handlers, so the proxy declares the extension
// on its own server and answers skills/list and skills/get in a middleware.

// maxSkillsBody bounds a skills request: an id, a cursor or URI, and _meta.
const maxSkillsBody = 64 << 10

// Advertise only on modern Streamable HTTP discovery. Each response gets
// its own snapshot so reconnects never mutate shared server capabilities.
// Leave out directoryRead, which the proxy cannot serve.
func (c *downstream) advertiseSkills(_ context.Context, _ any, _ *mcp.DiscoverRequest, result *mcp.DiscoverResult) {
	if servesSkills(c.getClient()) {
		extensions := make(map[string]any, len(result.Capabilities.Extensions)+1)
		maps.Copy(extensions, result.Capabilities.Extensions)
		extensions[mcp.ExtensionSkills] = map[string]any{}
		result.Capabilities.Extensions = extensions
	}
}

func servesSkills(cl *client.Client) bool {
	if cl == nil {
		return false
	}
	_, ok := cl.GetServerCapabilities().Extensions[mcp.ExtensionSkills]
	return ok
}

// skillsMiddleware answers skills/list and skills/get from the downstream and
// passes everything else on with its body unread. It does no authentication of
// its own, so it must be the innermost middleware.
func skillsMiddleware(c *downstream) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := mcp.MCPMethod(r.Header.Get(mcp.HeaderMethod))
			if r.Method != http.MethodPost ||
				(method != mcp.MethodSkillsList && method != mcp.MethodSkillsGet) ||
				!servesSkills(c.getClient()) {
				next.ServeHTTP(w, r)
				return
			}
			c.serveSkills(w, r, method)
		})
	}
}

type skillsResponse struct {
	JSONRPC string                   `json:"jsonrpc"`
	ID      json.RawMessage          `json:"id"`
	Result  any                      `json:"result,omitempty"`
	Error   *mcp.JSONRPCErrorDetails `json:"error,omitempty"`
}

func writeSkillsResponse(w http.ResponseWriter, status int, response skillsResponse) {
	response.JSONRPC = mcp.JSONRPC_VERSION
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false) // the caller's id goes back as sent
	if err := encoder.Encode(response); err != nil {
		slog.Warn("Failed to write skills response", "err", err)
	}
}

// writeSkillsError answers with a JSON-RPC error. A nil id encodes as null.
func writeSkillsError(w http.ResponseWriter, id json.RawMessage, status, code int, message string) {
	writeSkillsResponse(w, status, skillsResponse{
		ID:    id,
		Error: &mcp.JSONRPCErrorDetails{Code: code, Message: message},
	})
}

// validRequestID reports whether id is a JSON string or number.
func validRequestID(id json.RawMessage) bool {
	return len(id) > 0 && (id[0] == '"' || id[0] == '-' || (id[0] >= '0' && id[0] <= '9'))
}

func (c *downstream) serveSkills(w http.ResponseWriter, r *http.Request, method mcp.MCPMethod) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSkillsBody))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			writeSkillsError(w, nil, http.StatusRequestEntityTooLarge, mcp.INVALID_REQUEST, "request body too large")
			return
		}
		writeSkillsError(w, nil, http.StatusBadRequest, mcp.PARSE_ERROR, "cannot read request body")
		return
	}
	var request struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  mcp.MCPMethod   `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	err = json.Unmarshal(body, &request)
	if _, malformed := errors.AsType[*json.SyntaxError](err); malformed {
		writeSkillsError(w, nil, http.StatusBadRequest, mcp.PARSE_ERROR, "request body is not JSON")
		return
	}
	if err != nil || request.JSONRPC != mcp.JSONRPC_VERSION {
		writeSkillsError(w, nil, http.StatusBadRequest, mcp.INVALID_REQUEST, "invalid request")
		return
	}
	if !validRequestID(request.ID) {
		writeSkillsError(w, nil, http.StatusBadRequest, mcp.INVALID_REQUEST, "request id must be a string or a number")
		return
	}

	var params skillsParams
	if err := json.Unmarshal(request.Params, &params); err != nil || params.Meta.ProtocolVersion() == "" {
		writeSkillsError(w, request.ID, http.StatusBadRequest, mcp.INVALID_PARAMS, "invalid skills params or missing protocol version")
		return
	}
	version := params.Meta.ProtocolVersion()
	if request.Method != method || r.Header.Get(mcp.HeaderProtocolVersion) != version || r.Header.Get(mcp.HeaderLastEventID) != "" {
		writeSkillsError(w, request.ID, http.StatusBadRequest, mcp.HEADER_MISMATCH, "invalid headers for skills request")
		return
	}
	if !mcp.IsValidProtocolVersion(version) {
		rpcErr := mcp.UnsupportedProtocolVersionError{Version: version, Supported: mcp.ValidProtocolVersions}.JSONRPCError()
		writeSkillsResponse(w, http.StatusBadRequest, skillsResponse{ID: request.ID, Error: &rpcErr.Error})
		return
	}
	if !mcp.IsModernProtocol(version) {
		writeSkillsError(w, request.ID, http.StatusBadRequest, mcp.HEADER_MISMATCH, "skills require a modern request")
		return
	}
	if params.Meta.ClientCapabilities() == nil || (method == mcp.MethodSkillsGet && params.URI == "") {
		writeSkillsError(w, request.ID, http.StatusBadRequest, mcp.INVALID_PARAMS, "invalid params")
		return
	}

	params.Meta = stripHopMeta(params.Meta)
	result, err := forwardWithRecovery(r.Context(), c, func(ctx context.Context, cl *client.Client) (any, error) {
		return c.requestSkills(ctx, cl, method, params)
	})
	if err != nil {
		status, code := http.StatusOK, mcp.INTERNAL_ERROR
		switch {
		case errors.Is(err, mcp.ErrResourceNotFound):
			writeSkillsError(w, request.ID, http.StatusOK, mcp.RESOURCE_NOT_FOUND, "skill not found")
			return
		case errors.Is(err, mcp.ErrInvalidParams):
			status, code = http.StatusBadRequest, mcp.INVALID_PARAMS
		case errors.Is(err, mcp.ErrMethodNotFound):
			status, code = http.StatusNotFound, mcp.METHOD_NOT_FOUND
		}
		slog.Warn("Skills request failed", "client", c.name, "method", method, "err", err)
		message := err.Error()
		if code == mcp.INTERNAL_ERROR {
			message = "downstream skills request failed"
		}
		writeSkillsError(w, request.ID, status, code, message)
		return
	}
	writeSkillsResponse(w, http.StatusOK, skillsResponse{ID: request.ID, Result: result})
}

type skillsParams struct {
	URI    string     `json:"uri"`
	Cursor mcp.Cursor `json:"cursor"`
	Meta   *mcp.Meta  `json:"_meta"`
}

// Recheck support on the actual client, including after session recovery.
func (c *downstream) requestSkills(ctx context.Context, cl *client.Client, method mcp.MCPMethod, params skillsParams) (any, error) {
	if !servesSkills(cl) {
		return nil, mcp.ErrMethodNotFound
	}
	if method == mcp.MethodSkillsList {
		var request mcp.ListSkillsRequest
		request.Params.Cursor = params.Cursor
		request.Params.Meta = params.Meta
		result, err := cl.ListSkillsByPage(ctx, request)
		if err != nil {
			return nil, err
		}
		// Keep the downstream cursor even when the whole page is hidden.
		result.Skills = slices.DeleteFunc(result.Skills, func(skill mcp.Skill) bool {
			return !c.skillVisible(skill)
		})
		completeSkillsResult(&result.CacheableResult)
		return result, nil
	}
	if !c.skillRequestAllowed(params.URI) {
		return nil, mcp.ErrResourceNotFound
	}
	var request mcp.GetSkillRequest
	request.Params.URI = params.URI
	request.Params.Meta = params.Meta
	result, err := cl.GetSkill(ctx, request)
	if err != nil {
		return nil, err
	}
	if !c.skillVisible(result.Skill) {
		return nil, mcp.ErrResourceNotFound
	}
	completeSkillsResult(&result.CacheableResult)
	return result, nil
}

// completeSkillsResult keeps the downstream's caching hints and fills in what
// an older downstream leaves out.
func completeSkillsResult(result *mcp.CacheableResult) {
	result.ResultType = mcp.ResultTypeComplete
	ttl, _ := result.TTL()
	result.SetCacheHints(ttl, result.CacheScope)
}
