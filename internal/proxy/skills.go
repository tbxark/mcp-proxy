package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/redact"
)

// mcp-go's server has no skills handlers, so the proxy declares the extension
// on its own server and answers skills/list and skills/get in a middleware.

// maxSkillsBody bounds a skills request: an id, a cursor or URI, and _meta.
const maxSkillsBody = 64 << 10

// forwardSkillsExtension declares the skills extension when the downstream
// does. The declaration stays empty: optional features such as directoryRead
// are not forwarded.
func forwardSkillsExtension(mcpServer *server.MCPServer, res *mcp.InitializeResult) {
	if mcpServer == nil || res == nil {
		return
	}
	if _, ok := res.Capabilities.Extensions[mcp.ExtensionSkills]; !ok {
		return
	}
	server.WithExtensions(map[string]any{mcp.ExtensionSkills: map[string]any{}})(mcpServer)
}

// servesSkills reports whether the live downstream declares the extension.
func (c *downstream) servesSkills() bool {
	cl := c.getClient()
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
				!c.servesSkills() {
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
	if !json.Valid(body) {
		writeSkillsError(w, nil, http.StatusBadRequest, mcp.PARSE_ERROR, "request body is not JSON")
		return
	}
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method mcp.MCPMethod   `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		writeSkillsError(w, nil, http.StatusBadRequest, mcp.INVALID_REQUEST, "invalid request")
		return
	}
	if !validRequestID(request.ID) {
		writeSkillsError(w, nil, http.StatusBadRequest, mcp.INVALID_REQUEST, "request id must be a string or a number")
		return
	}

	var params struct {
		URI    string     `json:"uri"`
		Cursor mcp.Cursor `json:"cursor"`
		Meta   *mcp.Meta  `json:"_meta"`
	}
	var paramsErr error
	if len(request.Params) > 0 {
		paramsErr = json.Unmarshal(request.Params, &params)
	}
	version := r.Header.Get(mcp.HeaderProtocolVersion)
	// IsModernProtocol alone accepts any later date, known to mcp-go or not.
	modern := mcp.IsModernProtocol(version) && mcp.IsValidProtocolVersion(version)
	if request.Method != method || params.Meta.ProtocolVersion() != version || !modern {
		writeSkillsError(w, request.ID, http.StatusBadRequest, mcp.HEADER_MISMATCH,
			"request headers do not match a modern request body")
		return
	}
	if paramsErr != nil || (method == mcp.MethodSkillsGet && params.URI == "") {
		writeSkillsError(w, request.ID, http.StatusBadRequest, mcp.INVALID_PARAMS, "invalid params")
		return
	}

	result, err := c.requestSkills(r.Context(), method, params.URI, params.Cursor)
	if err != nil {
		status, code := http.StatusOK, mcp.INTERNAL_ERROR
		switch {
		case errors.Is(err, mcp.ErrInvalidParams):
			status, code = http.StatusBadRequest, mcp.INVALID_PARAMS
		case errors.Is(err, mcp.ErrMethodNotFound):
			status, code = http.StatusNotFound, mcp.METHOD_NOT_FOUND
		}
		slog.Warn("Skills request failed", "client", c.name, "method", method, "err", redact.Error(err))
		writeSkillsError(w, request.ID, status, code, redact.Error(err).Error())
		return
	}
	writeSkillsResponse(w, http.StatusOK, skillsResponse{ID: request.ID, Result: result})
}

// requestSkills relays one skills request to the live downstream and completes
// the result envelope a modern caller requires.
func (c *downstream) requestSkills(ctx context.Context, method mcp.MCPMethod, uri string, cursor mcp.Cursor) (any, error) {
	cl := c.getClient()
	if cl == nil {
		return nil, errors.New("downstream is not connected")
	}
	ctx, cancel := c.withRequestTimeout(ctx)
	defer cancel()

	if method == mcp.MethodSkillsList {
		var request mcp.ListSkillsRequest
		request.Params.Cursor = cursor
		result, err := cl.ListSkillsByPage(ctx, request)
		if err != nil {
			return nil, err
		}
		completeSkillsResult(&result.CacheableResult)
		return result, nil
	}
	var request mcp.GetSkillRequest
	request.Params.URI = uri
	result, err := cl.GetSkill(ctx, request)
	if err != nil {
		return nil, err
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
