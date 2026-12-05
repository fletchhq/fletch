package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	headerProtocol = "Mcp-Protocol-Version"
	headerSession  = "Mcp-Session-Id"
	headerMethod   = "Mcp-Method"
	headerName     = "Mcp-Name"

	wellKnownPRM = "/.well-known/oauth-protected-resource"

	maxBody        = 4 << 20
	maxSessions    = 10000
	sessionIdleTTL = time.Hour
)

// Handler serves the Streamable HTTP transport: POST carries one JSON-RPC
// message or a batch and is answered with JSON, or with a one-event SSE
// stream when the client accepts only text/event-stream; GET answers 405
// (the server sends no unsolicited messages); DELETE ends a session.
// initialize under 2025-xx starts a session named by Mcp-Session-Id; a
// 2026-07-28 request carries its revision in _meta and the
// MCP-Protocol-Version header, plus Mcp-Method and Mcp-Name, and needs no
// session. With WithProtectedResource it also serves the RFC 9728 metadata
// at any path ending in /.well-known/oauth-protected-resource; mount
// ProtectedResourceHandler at the site root when Handler lives under a
// prefix such as /mcp.
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

// ProtectedResourceHandler serves the RFC 9728 metadata document. Mount it
// at "/.well-known/oauth-protected-resource" and at that path plus the MCP
// endpoint's path. It answers 404 without WithProtectedResource.
func (s *Server) ProtectedResourceHandler() http.Handler {
	return http.HandlerFunc(s.serveResourceMetadata)
}

func (s *Server) serveResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if s.resourceMeta == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	md := *s.resourceMeta
	if len(md.BearerMethodsSupported) == 0 {
		md.BearerMethodsSupported = []string{"header"}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "max-age=3600")
	_ = json.NewEncoder(w).Encode(md)
}

// resourceMetadataURL is where RFC 9728 puts the metadata of resource:
// the well-known path inserted between its host and its path.
func resourceMetadataURL(resource string) string {
	u, err := url.Parse(resource)
	if err != nil || u.Host == "" {
		return ""
	}
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	return u.Scheme + "://" + u.Host + wellKnownPRM + path
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, wellKnownPRM) {
		s.serveResourceMetadata(w, r)
		return
	}
	if !s.originAllowed(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	ctx, ok := s.authorize(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.servePost(ctx, w, r)
	case http.MethodDelete:
		id := r.Header.Get(headerSession)
		if id == "" {
			http.Error(w, "no session", http.StatusBadRequest)
			return
		}
		if !s.sessions.remove(id) {
			http.Error(w, "unknown session", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if slices.Contains(s.allowedOrigins, origin) {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// authorize validates the bearer token when an authenticator is set and
// writes the 401 or 403 challenge when it fails.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) (context.Context, bool) {
	ctx := r.Context()
	if s.authenticate == nil {
		return ctx, true
	}
	token, ok := bearerToken(r)
	if !ok {
		s.challenge(w, http.StatusUnauthorized, "", "", "a bearer token is required")
		return nil, false
	}
	ctx, err := s.authenticate(ctx, token)
	if err != nil {
		var scope *InsufficientScopeError
		if errors.As(err, &scope) {
			s.challenge(w, http.StatusForbidden, "insufficient_scope", scope.Scope, err.Error())
		} else {
			s.challenge(w, http.StatusUnauthorized, "invalid_token", "", "the bearer token is not valid")
		}
		return nil, false
	}
	return ctx, true
}

func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	return token, ok && strings.EqualFold(scheme, "Bearer") && token != ""
}

func (s *Server) challenge(w http.ResponseWriter, status int, code, scope, msg string) {
	parts := []string{}
	if s.resourceMeta != nil {
		if u := resourceMetadataURL(s.resourceMeta.Resource); u != "" {
			parts = append(parts, `resource_metadata="`+u+`"`)
		}
	}
	if code != "" {
		parts = append(parts, `error="`+code+`"`)
	}
	if scope != "" {
		parts = append(parts, `scope="`+strings.ReplaceAll(scope, `"`, "")+`"`)
	}
	v := "Bearer"
	if len(parts) > 0 {
		v += " " + strings.Join(parts, ", ")
	}
	w.Header().Set("WWW-Authenticate", v)
	http.Error(w, msg, status)
}

func (s *Server) servePost(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "send application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	headerVersion := r.Header.Get(headerProtocol)
	if headerVersion != "" && !slices.Contains(supportedProtocols, headerVersion) {
		writeRPCError(w, http.StatusBadRequest, nullID, &RPCError{Code: CodeUnsupportedProtocol, Message: "unsupported protocol version " + headerVersion, Data: supportedData(headerVersion)})
		return
	}

	m, bad := decodeRequest(body)
	single := len(body) > 0 && body[0] == '{'
	if single && bad == nil {
		if rerr, status := checkHeaders(r, m, headerVersion); rerr != nil {
			writeRPCError(w, status, m.ID, rerr)
			return
		}
	}

	sessionID := r.Header.Get(headerSession)
	startsSession := single && bad == nil && m.Method == "initialize" && requestMeta(m.Params) == ""
	switch {
	case startsSession:
		sessionID = ""
	case sessionID != "" && !s.sessions.touch(sessionID):
		http.Error(w, "unknown or expired session", http.StatusNotFound)
		return
	}

	out := s.handleRaw(ctx, body)
	if out == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if startsSession {
		if resp, ok := out.(*response); ok && resp.Error == nil {
			id, err := s.sessions.create()
			if err != nil {
				writeRPCError(w, http.StatusInternalServerError, m.ID, &RPCError{Code: CodeInternalError, Message: err.Error()})
				return
			}
			w.Header().Set(headerSession, id)
		}
	}
	b, err := marshalNoEscape(out)
	if err != nil {
		writeRPCError(w, http.StatusInternalServerError, nullID, &RPCError{Code: CodeInternalError, Message: err.Error()})
		return
	}
	if acceptsOnlySSE(r.Header.Get("Accept")) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message\ndata: ")
		_, _ = w.Write(b)
		_, _ = io.WriteString(w, "\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// checkHeaders applies the 2026-07-28 rule that the standard headers match
// the body.
func checkHeaders(r *http.Request, m *message, headerVersion string) (*RPCError, int) {
	if !m.isRequest() {
		return nil, 0
	}
	metaVersion := requestMeta(m.Params)
	if metaVersion != "" && stateless(metaVersion) {
		if headerVersion == "" {
			return &RPCError{Code: CodeHeaderMismatch, Message: headerProtocol + " header is required with " + metaProtocolVersion}, http.StatusBadRequest
		}
		if headerVersion != metaVersion {
			return &RPCError{Code: CodeHeaderMismatch, Message: headerProtocol + " header " + strconv.Quote(headerVersion) + " does not match _meta " + strconv.Quote(metaVersion)}, http.StatusBadRequest
		}
	}
	if v := r.Header.Get(headerMethod); v != "" && v != m.Method {
		return &RPCError{Code: CodeHeaderMismatch, Message: headerMethod + " header " + strconv.Quote(v) + " does not match method " + strconv.Quote(m.Method)}, http.StatusBadRequest
	}
	if v := r.Header.Get(headerName); v != "" {
		if name, ok := targetName(m.Method, m.Params); ok && name != v {
			return &RPCError{Code: CodeHeaderMismatch, Message: headerName + " header " + strconv.Quote(v) + " does not match " + strconv.Quote(name)}, http.StatusBadRequest
		}
	}
	return nil, 0
}

// targetName is what Mcp-Name names for method: the tool or prompt name,
// or the resource URI.
func targetName(method string, params json.RawMessage) (string, bool) {
	var p struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
	}
	if json.Unmarshal(params, &p) != nil {
		return "", false
	}
	switch method {
	case "tools/call", "prompts/get":
		return p.Name, true
	case "resources/read":
		return p.URI, true
	}
	return "", false
}

func acceptsOnlySSE(accept string) bool {
	return strings.Contains(accept, "text/event-stream") && !strings.Contains(accept, "application/json") && !strings.Contains(accept, "*/*")
}

func supportedData(requested string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"supported": supportedProtocols, "requested": requested})
	return b
}

func writeRPCError(w http.ResponseWriter, status int, id json.RawMessage, e *RPCError) {
	if len(id) == 0 {
		id = nullID
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := marshalNoEscape(&response{JSONRPC: "2.0", ID: id, Error: e})
	_, _ = w.Write(b)
}

// sessionStore holds the 2025-xx sessions initialize starts. Sessions carry
// no state beyond their existence; idle ones expire.
type sessionStore struct {
	mu   sync.Mutex
	seen map[string]time.Time
	now  func() time.Time
}

func newSessionStore() *sessionStore {
	return &sessionStore{seen: map[string]time.Time{}, now: time.Now}
}

func (st *sessionStore) create() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	if len(st.seen) >= maxSessions {
		st.expireLocked(now)
	}
	if len(st.seen) >= maxSessions {
		oldest, at := "", now
		for k, t := range st.seen {
			if t.Before(at) {
				oldest, at = k, t
			}
		}
		delete(st.seen, oldest)
	}
	st.seen[id] = now
	return id, nil
}

func (st *sessionStore) expireLocked(now time.Time) {
	for k, t := range st.seen {
		if now.Sub(t) > sessionIdleTTL {
			delete(st.seen, k)
		}
	}
}

func (st *sessionStore) touch(id string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	t, ok := st.seen[id]
	now := st.now()
	if !ok || now.Sub(t) > sessionIdleTTL {
		delete(st.seen, id)
		return false
	}
	st.seen[id] = now
	return true
}

func (st *sessionStore) remove(id string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	_, ok := st.seen[id]
	delete(st.seen, id)
	return ok
}
