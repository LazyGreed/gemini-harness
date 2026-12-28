package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/oauth"
)

const (
	currentProtocol             = "2025-11-25"
	trustedProxyPrincipalHeader = "X-Harness-Principal"
	trustedProxyTokenHeader     = "X-Harness-Proxy-Token"
	// MaxMCPBody is the maximum accepted JSON-RPC request body size in bytes.
	MaxMCPBody = 1 << 20
	// initializeInstructions is the compact operational cheat sheet returned in MCP initialize.
	initializeInstructions = "Native Linux gateway. inspect/act=ops, batch_read=parallel reads (partial-OK), code_run(code, language?, background?)=scripts/bg.\n" +
		"Ops:\n" +
		"file_read(path, start_line?, end_line?, max_lines=400)\n" +
		"file_edit(path, old_text, new_text | edits[])\n" +
		"file_write(path, content, expected_sha256?)\n" +
		"file_search(pattern|query, path?, regex=false)\n" +
		"file_tree(path?, max_depth=3), repo_map(path?, max_depth=3)\n" +
		"git_ops(action=status|diff|log|show|blame|branch|commit|push|pull, repo_path?)\n" +
		"shell_exec(command, cwd?, timeout_sec?)\n" +
		"test_run(repo_path?, command?, target?, filter?)\n" +
		"job_start(command, cwd?, dedupe_key?), job_inspect(job_id?, mode=full|progress), job_control(action=stop|kill|wait, job_id)\n" +
		"context_mode(action=query|read_range|list|get, entry_id?, query?)\n" +
		"lsp_query(action=definition|references|hover|symbols|diagnostics|format|rename, path)\n" +
		"workspace_bootstrap(path?), session_handoff(repo_path?)\n" +
		"Execution: code_run=scripts/bg, shell_exec=short shell, job_start=managed bg.\n" +
		"Code intel: file_search=text/regex, repo_map=tree+sigs, lsp_query=type-checked symbols/diagnostics.\n" +
		"Discovery: describe(compact=true) includes args_hint; describe(names=[...]) fetches multiple schemas in 1 call."
)

// Tool describes the arguments and side effects of a callable MCP tool.
// Properties and Required validate the callable surface, including compatibility arguments.
// InputSchema optionally supplies the public schema instead of the flat fallback.
// OutputSchema opts into object-shaped structured results alongside content.
type Tool struct {
	Name, Description string
	ReadOnly          bool
	Hidden            bool
	InputSchema       json.RawMessage
	OutputSchema      json.RawMessage
	Properties        map[string]string
	Required          []string
	RequiredAliases   map[string]string
}

// ToolResponse is the MCP result supplied by values with an MCPToolResponse method.
type ToolResponse struct {
	Content           any  `json:"content"`
	StructuredContent any  `json:"structuredContent,omitempty"`
	IsError           bool `json:"isError"`
}

func asToolResponse(result any) (ToolResponse, bool) {
	if response, ok := result.(interface{ MCPToolResponse() ToolResponse }); ok {
		return response.MCPToolResponse(), true
	}
	if parts, ok := result.(interface {
		MCPToolResponseParts() (content any, structured any, isError bool)
	}); ok {
		content, structured, isError := parts.MCPToolResponseParts()
		return ToolResponse{
			Content:           content,
			StructuredContent: structured,
			IsError:           isError,
		}, true
	}
	return ToolResponse{}, false
}

// Resource is a text resource advertised at a stable URI.
type Resource struct {
	URI      string `json:"uri"`
	Name     string `json:"name"`
	MIMEType string `json:"mimeType"`
}

// ResourceTemplate describes a parameterized MCP resource URI template.
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// PromptArgument describes one named argument accepted by an MCP prompt.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// Prompt describes a discoverable MCP prompt entry returned by prompts/list.
type Prompt struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

// PromptMessage represents a single role/content message returned by prompts/get.
type PromptMessage struct {
	Role    string      `json:"role"`
	Content TextContent `json:"content"`
}

// PromptResult is the MCP response payload returned by prompts/get.
type PromptResult struct {
	Description string          `json:"description,omitempty"`
	Messages    []PromptMessage `json:"messages"`
}

type schemaType struct {
	Type string `json:"type"`
}

type inputSchema struct {
	Type                 string                `json:"type"`
	Properties           map[string]schemaType `json:"properties"`
	Required             []string              `json:"required,omitempty"`
	AdditionalProperties bool                  `json:"additionalProperties"`
}

type toolInfo struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  map[string]bool `json:"annotations"`
}

func (s *Server) configureCatalog(tools []Tool, resources []Resource) error {
	s.toolList = make([]toolInfo, 0, len(tools))
	s.resList = make([]Resource, 0, len(resources))
	s.tools = make(map[string]Tool, len(tools))
	s.resources = make(map[string]Resource, len(resources))
	for _, spec := range tools {
		if _, exists := s.tools[spec.Name]; spec.Name == "" || exists {
			return fmt.Errorf("empty or duplicate gateway tool name %q", spec.Name)
		}
		registered := Tool{Name: spec.Name, Properties: make(map[string]string, len(spec.Properties)), RequiredAliases: make(map[string]string)}
		schema := inputSchema{Type: "object", Properties: make(map[string]schemaType, len(spec.Properties))}
		for name, typ := range spec.Properties {
			if !validSchemaType(typ) || name == "" {
				return fmt.Errorf("invalid gateway schema for tool %q argument %q", spec.Name, name)
			}
			registered.Properties[name] = typ
			schema.Properties[name] = schemaType{Type: typ}
		}
		for _, name := range spec.Required {
			if _, ok := spec.Properties[name]; !ok {
				return fmt.Errorf("required gateway argument %q is missing from tool %q", name, spec.Name)
			}
		}
		schema.Required = slices.Clone(spec.Required)
		slices.Sort(schema.Required)
		schema.Required = slices.Compact(schema.Required)
		registered.Required = schema.Required
		for name, alias := range spec.RequiredAliases {
			if !slices.Contains(schema.Required, name) || alias == name || spec.Properties[alias] == "" {
				return fmt.Errorf("invalid gateway alias %q for tool %q argument %q", alias, spec.Name, name)
			}
			registered.RequiredAliases[name] = alias
		}
		public := bytes.Clone(spec.InputSchema)
		if len(public) == 0 {
			public, _ = json.Marshal(schema)
		} else {
			var root struct{ Type string }
			if json.Unmarshal(public, &root) != nil || root.Type != "object" {
				return fmt.Errorf("invalid public input schema for tool %q", spec.Name)
			}
		}
		if len(spec.OutputSchema) != 0 {
			var root struct{ Type string }
			if json.Unmarshal(spec.OutputSchema, &root) != nil || root.Type != "object" {
				return fmt.Errorf("invalid public output schema for tool %q", spec.Name)
			}
			registered.OutputSchema = bytes.Clone(spec.OutputSchema)
		}
		s.tools[spec.Name] = registered
		if spec.Hidden {
			continue
		}
		s.toolList = append(s.toolList, toolInfo{Name: spec.Name, Description: spec.Description, InputSchema: public, OutputSchema: registered.OutputSchema,
			Annotations: map[string]bool{
				"readOnlyHint": spec.ReadOnly, "destructiveHint": !spec.ReadOnly,
				"idempotentHint": spec.ReadOnly, "openWorldHint": !spec.ReadOnly,
			}})
	}
	for _, resource := range resources {
		u, err := url.Parse(resource.URI)
		_, exists := s.resources[resource.URI]
		if err != nil || !u.IsAbs() || resource.Name == "" || exists {
			return fmt.Errorf("invalid or duplicate gateway resource %q", resource.URI)
		}
		if resource.MIMEType == "" {
			resource.MIMEType = "text/plain"
		}
		s.resources[resource.URI] = resource
		s.resList = append(s.resList, resource)
	}
	slices.SortFunc(s.toolList, func(a, b toolInfo) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(s.resList, func(a, b Resource) int { return strings.Compare(a.URI, b.URI) })
	s.resTemplates = make([]ResourceTemplate, 0, len(s.cfg.ResourceTemplates))
	seenTemplates := make(map[string]bool, len(s.cfg.ResourceTemplates))
	for _, tmpl := range s.cfg.ResourceTemplates {
		if tmpl.URITemplate == "" || tmpl.Name == "" || seenTemplates[tmpl.URITemplate] {
			return fmt.Errorf("invalid or duplicate gateway resource template %q", tmpl.URITemplate)
		}
		if tmpl.MIMEType == "" {
			tmpl.MIMEType = "text/plain"
		}
		seenTemplates[tmpl.URITemplate] = true
		s.resTemplates = append(s.resTemplates, tmpl)
	}
	slices.SortFunc(s.resTemplates, func(a, b ResourceTemplate) int { return strings.Compare(a.URITemplate, b.URITemplate) })
	return nil
}

// DecodeJSON reads one JSON value without rounding numbers or accepting duplicate keys.
func DecodeJSON(input io.Reader, maxDepth int) (any, error) {
	decoder := json.NewDecoder(input)
	decoder.UseNumber()
	value, err := decodeJSONValue(decoder, 0, maxDepth)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("expected exactly one JSON value")
	}
	return value, nil
}

func decodeJSONValue(decoder *json.Decoder, depth, maxDepth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("JSON nesting exceeds %d levels", maxDepth)
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string)
			if _, duplicate := object[name]; duplicate {
				return nil, fmt.Errorf("duplicate JSON key %q", name)
			}
			object[name], err = decodeJSONValue(decoder, depth+1, maxDepth)
			if err != nil {
				return nil, err
			}
		}
		_, err := decoder.Token()
		return object, err
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			item, err := decodeJSONValue(decoder, depth+1, maxDepth)
			if err != nil {
				return nil, err
			}
			array = append(array, item)
		}
		_, err := decoder.Token()
		return array, err
	default:
		return token, nil
	}
}

func validSchemaType(value string) bool {
	if kinds := strings.Split(value, "|"); len(kinds) > 1 {
		for _, kind := range kinds {
			if !validSchemaType(kind) {
				return false
			}
		}
		return true
	}
	switch value {
	case "string", "integer", "number", "boolean", "array", "object", "null":
		return true
	default:
		return false
	}
}

func argumentMatches(typ string, value any) bool {
	if kinds := strings.Split(typ, "|"); len(kinds) > 1 {
		for _, kind := range kinds {
			if argumentMatches(kind, value) {
				return true
			}
		}
		return false
	}
	switch value := value.(type) {
	case string:
		return typ == "string"
	case bool:
		return typ == "boolean"
	case json.Number:
		if typ == "integer" {
			_, err := value.Int64()
			return err == nil
		}
		_, err := value.Float64()
		return typ == "number" && err == nil
	case []any:
		return typ == "array"
	case map[string]any:
		return typ == "object"
	case nil:
		return typ == "null"
	default:
		return false
	}
}

func (s *Server) authenticated(r *http.Request) (string, error) {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return "", nil
	}
	parts := strings.Fields(headers[0])
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", nil
	}
	token := parts[1]
	if validBearer(token) && oauth.IsLoopbackRequest(r) && oauth.SameSecret(s.bearerHash, oauth.SHA256Hex(token)) {
		return "operator", nil
	}
	if !oauth.ValidRandomToken(token, 32) {
		return "", nil
	}
	data, err := s.store.load()
	if err != nil {
		return "", err
	}
	g := data.Access[oauth.SHA256Hex(token)]
	if !s.validGrant(g, g.ClientID) {
		return "", nil
	}
	if g.Redirect != "" {
		c, ok := s.lookupClient(data, g.ClientID)
		if !ok || !c.allowsRedirect(g.Redirect) {
			return "", nil
		}
	}
	return g.Principal, nil
}

func (s *Server) mcpPrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.cfg.TrustedProxy {
		if s.trustedProxyTokenHash != "" {
			vals := r.Header.Values(trustedProxyTokenHeader)
			if len(vals) != 1 || !oauth.SameSecret(oauth.SHA256Hex(vals[0]), s.trustedProxyTokenHash) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return "", false
			}
		} else if !isUnixSocketConn(r.Context()) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return "", false
		}
		principals := r.Header.Values(trustedProxyPrincipalHeader)
		if len(principals) > 1 {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return "", false
		}
		if len(principals) == 1 {
			if p := strings.TrimSpace(principals[0]); p != "" {
				return p, true
			}
		}
		return "hub", true
	}
	principal, err := s.authenticated(r)
	if err != nil {
		http.Error(w, "Authentication unavailable", http.StatusServiceUnavailable)
		return "", false
	}
	if principal == "" {
		challenge := fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="mcp"`, s.publicURL)
		if len(r.Header.Values("Authorization")) != 0 {
			challenge += `, error="invalid_token"`
		}
		w.Header().Set("WWW-Authenticate", challenge)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return "", false
	}
	return principal, true
}

func (s *Server) mcp(w http.ResponseWriter, r *http.Request) {
	oauth.NoStore(w)
	principal, ok := s.mcpPrincipal(w, r)
	if !ok {
		return
	}
	var beforeStat os.FileInfo
	var beforeErr error
	if !s.cfg.TrustedProxy && principal != "operator" {
		beforeStat, beforeErr = s.store.root.Lstat(stateFile)
	}
	switch r.Method {
	case http.MethodDelete:
		versions := r.Header.Values("MCP-Protocol-Version")
		if len(versions) > 1 || (len(versions) == 1 && !supportedProtocol(versions[0])) {
			rpcError(w, http.StatusBadRequest, nil, -32600, "Unsupported MCP-Protocol-Version")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
		s.serveSSEStream(w, r)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !acceptsMCP(r.Header.Values("Accept")) {
		rpcError(w, http.StatusNotAcceptable, nil, -32000, "Accept must allow application/json or text/event-stream")
		return
	}
	if !oauth.HasContentType(r, "application/json") {
		rpcError(w, http.StatusUnsupportedMediaType, nil, -32000, "Content-Type must be application/json")
		return
	}
	versions := r.Header.Values("MCP-Protocol-Version")
	if len(versions) > 1 || (len(versions) == 1 && !supportedProtocol(versions[0])) {
		rpcError(w, http.StatusBadRequest, nil, -32600, "Unsupported MCP-Protocol-Version")
		return
	}
	body, status := oauth.ReadBody(w, r, MaxMCPBody)
	if status != 0 {
		rpcError(w, status, nil, -32700, "Could not read request body")
		return
	}
	if !s.cfg.TrustedProxy && principal != "operator" && s.grantsChanged(beforeStat, beforeErr) {
		principal, ok = s.mcpPrincipal(w, r)
		if !ok {
			return
		}
	}
	if !utf8.Valid(body) || !json.Valid(body) {
		rpcError(w, http.StatusBadRequest, nil, -32700, "Parse error")
		return
	}
	var message RPCMessage
	if !hasUniqueRPCKeys(body) || json.Unmarshal(body, &message) != nil || !message.valid() {
		rpcError(w, http.StatusBadRequest, nil, -32600, "Invalid JSON-RPC request")
		return
	}
	if message.Method == "notifications/cancelled" {
		s.handleCancellation(principal, message.Params)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if message.Method == "" || len(message.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.dispatch(w, r, message, principal)
}

// inflightRequest identifies one cancellable JSON-RPC request. MCP request IDs
// are only unique per client, so the principal is part of the registry key.
type inflightRequest struct {
	cancel context.CancelFunc
}

func inflightKey(principal string, id json.RawMessage) string {
	return principal + "\x00" + string(id)
}

// InflightCount returns the number of active cancellable RPC keys currently tracked.
func (s *Server) InflightCount() int {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	return len(s.inflight)
}

func (s *Server) registerInflight(principal string, id json.RawMessage, cancel context.CancelFunc) *inflightRequest {
	entry := &inflightRequest{cancel: cancel}
	key := inflightKey(principal, id)
	s.inflightMu.Lock()
	if s.inflight == nil {
		s.inflight = make(map[string]map[*inflightRequest]struct{})
	}
	set := s.inflight[key]
	if set == nil {
		set = make(map[*inflightRequest]struct{})
		s.inflight[key] = set
	}
	set[entry] = struct{}{}
	s.inflightMu.Unlock()
	return entry
}

func (s *Server) unregisterInflight(principal string, id json.RawMessage, entry *inflightRequest) {
	key := inflightKey(principal, id)
	s.inflightMu.Lock()
	if set := s.inflight[key]; set != nil {
		delete(set, entry)
		if len(set) == 0 {
			delete(s.inflight, key)
		}
	}
	s.inflightMu.Unlock()
}

// cancelInflight cancels every active request matching principal and id. It
// removes the entries first so a late duplicate notification is a no-op.
func (s *Server) cancelInflight(principal string, id json.RawMessage) int {
	key := inflightKey(principal, id)
	s.inflightMu.Lock()
	set := s.inflight[key]
	delete(s.inflight, key)
	cancels := make([]context.CancelFunc, 0, len(set))
	for entry := range set {
		cancels = append(cancels, entry.cancel)
	}
	s.inflightMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

func (s *Server) handleCancellation(principal string, params json.RawMessage) {
	var payload struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if len(params) == 0 || json.Unmarshal(params, &payload) != nil || len(payload.RequestID) == 0 || !validID(payload.RequestID) {
		return
	}
	s.cancelInflight(principal, payload.RequestID)
}

func (s *Server) grantsChanged(before os.FileInfo, beforeErr error) bool {
	if beforeErr != nil {
		return true
	}
	after, afterErr := s.store.root.Lstat(stateFile)
	if afterErr != nil {
		return true
	}
	return !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || before.Size() != after.Size()
}

func supportedProtocol(version string) bool {
	return version == currentProtocol || version == "2025-06-18" || version == "2025-03-26" || version == "2024-11-05"
}

func acceptsMCP(values []string) bool {
	if len(values) == 0 {
		return true
	}
	return acceptsMedia(values, "application/json") || acceptsMedia(values, "text/event-stream")
}

func acceptsMedia(values []string, want string) bool {
	kind, _, _ := strings.Cut(want, "/")
	specificity, quality := 0, 0.0
	for _, value := range values {
		for _, raw := range strings.Split(value, ",") {
			media, params, err := mime.ParseMediaType(strings.TrimSpace(raw))
			if err != nil {
				continue
			}
			rank := 0
			switch media {
			case "*/*":
				rank = 1
			case kind + "/*":
				rank = 2
			case want:
				rank = 3
			}
			if rank == 0 || rank < specificity {
				continue
			}
			q := 1.0
			if raw, ok := params["q"]; ok {
				q, err = strconv.ParseFloat(raw, 64)
				if err != nil || math.IsNaN(q) || q < 0 || q > 1 {
					continue
				}
			}
			if rank > specificity || q > quality {
				specificity, quality = rank, q
			}
		}
	}
	return quality > 0
}

func hasUniqueRPCKeys(body []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	var raw json.RawMessage
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return false
		}
		// encoding/json matches these struct keys case-insensitively.
		for _, field := range [...]string{"jsonrpc", "id", "method", "params", "result", "error"} {
			if strings.EqualFold(key, field) {
				key = field
				break
			}
		}
		if seen[key] || decoder.Decode(&raw) != nil {
			return false
		}
		seen[key] = true
	}
	return true
}

// RPCMessage represents a JSON-RPC 2.0 request, notification, or response envelope.
type RPCMessage struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func (m RPCMessage) valid() bool {
	if m.Version != "2.0" || (len(m.ID) != 0 && !validID(m.ID)) {
		return false
	}
	isResponse := len(m.Result) != 0 || len(m.Error) != 0
	if isResponse {
		return m.Method == "" && len(m.ID) != 0 && len(m.Params) == 0 && (len(m.Result) == 0) != (len(m.Error) == 0)
	}
	return m.Method != "" && (len(m.Params) == 0 || m.Params[0] == '{')
}

func validID(id json.RawMessage) bool {
	if id[0] == '"' {
		return true
	}
	for _, b := range id {
		if b != '-' && (b < '0' || b > '9') {
			return false
		}
	}
	return true
}

// RPCFailure represents a JSON-RPC 2.0 error object.
type RPCFailure struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func rpcError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	oauth.WriteJSON(w, status, struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   RPCFailure      `json:"error"`
	}{"2.0", id, RPCFailure{code, message}})
}

func rpcResult(w http.ResponseWriter, id json.RawMessage, result any) {
	oauth.WriteJSON(w, http.StatusOK, struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{"2.0", id, result})
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request, call RPCMessage, principal string) {
	if len(call.ID) != 0 {
		ctx, cancel := context.WithCancel(r.Context())
		entry := s.registerInflight(principal, call.ID, cancel)
		defer func() {
			s.unregisterInflight(principal, call.ID, entry)
			cancel()
		}()
		r = r.WithContext(ctx)
	}
	switch call.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(call.Params, &params) != nil || params.ProtocolVersion == "" {
			rpcError(w, http.StatusOK, call.ID, -32602, "protocolVersion is required")
			return
		}
		version := params.ProtocolVersion
		if !supportedProtocol(version) {
			version = currentProtocol
		}
		capabilities := map[string]any{
			"tools":     map[string]bool{"listChanged": true},
			"resources": struct{}{},
		}
		if s.cfg.ListPrompts != nil {
			capabilities["prompts"] = struct{}{}
		}
		rpcResult(w, call.ID, map[string]any{
			"protocolVersion": version, "capabilities": capabilities,
			"serverInfo":   map[string]string{"name": "gemini-harness", "version": "1.0"},
			"instructions": initializeInstructions,
		})
	case "ping":
		rpcResult(w, call.ID, struct{}{})
	case "logging/setLevel":
		var params struct {
			Level string `json:"level"`
		}
		if len(call.Params) > 0 && json.Unmarshal(call.Params, &params) != nil {
			rpcError(w, http.StatusOK, call.ID, -32602, "Invalid logging/setLevel parameters")
			return
		}
		rpcResult(w, call.ID, struct{}{})
	case "tools/list":
		rpcResult(w, call.ID, struct {
			Tools []toolInfo `json:"tools"`
		}{s.toolList})
	case "tools/call":
		s.callTool(w, r, call, principal)
	case "resources/list":
		rpcResult(w, call.ID, struct {
			Resources []Resource `json:"resources"`
		}{s.resList})
	case "resources/templates/list":
		rpcResult(w, call.ID, struct {
			ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
		}{s.resTemplates})
	case "resources/read":
		s.readResource(w, r, call, principal)
	case "prompts/list":
		s.listPrompts(w, r, call, principal)
	case "prompts/get":
		s.getPrompt(w, r, call, principal)
	default:
		rpcError(w, http.StatusOK, call.ID, -32601, "Method not found")
	}
}

// TextContent represents a single text content block in an MCP ToolResponse.
type TextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (s *Server) callTool(w http.ResponseWriter, r *http.Request, call RPCMessage, principal string) {
	// The two wrapper objects leave up to 32 levels in an inner tool payload.
	value, err := DecodeJSON(bytes.NewReader(call.Params), 34)
	if err != nil {
		rpcError(w, http.StatusOK, call.ID, -32602, "Invalid tool parameters: "+err.Error())
		return
	}
	params, _ := value.(map[string]any)
	name, _ := params["name"].(string)
	args, object := params["arguments"].(map[string]any)
	if name == "" || (params["arguments"] != nil && !object) {
		rpcError(w, http.StatusOK, call.ID, -32602, "A tool name and object arguments are expected")
		return
	}
	spec, ok := s.tools[name]
	if !ok {
		rpcError(w, http.StatusOK, call.ID, -32602, "Unknown tool")
		return
	}
	if args == nil {
		args = map[string]any{}
	}
	if err := validateArguments(spec, args); err != nil {
		rpcError(w, http.StatusOK, call.ID, -32602, err.Error())
		return
	}
	if s.cfg.Call == nil {
		rpcError(w, http.StatusOK, call.ID, -32603, "Tool handler is unavailable")
		return
	}
	ctx := context.WithValue(r.Context(), principalKey{}, principal)
	var sse *sseResponder
	if token, ok := extractProgressToken(params); ok && acceptsEventStream(r.Header.Values("Accept")) {
		if flusher, canFlush := w.(http.Flusher); canFlush {
			sse = newSSEResponder(w, flusher, token)
			if !s.registerSSE(sse) {
				rpcError(w, http.StatusTooManyRequests, call.ID, -32000, "Too many SSE streams")
				return
			}
			defer s.unregisterSSE(sse)
			ctx = WithProgressReporter(ctx, sse.emitProgress)
		}
	}
	sendResult := func(payload any) {
		if sse != nil {
			sse.writeResult(call.ID, payload)
			return
		}
		rpcResult(w, call.ID, payload)
	}
	sendError := func(code int, msg string) {
		if sse != nil {
			sse.writeError(call.ID, code, msg)
			return
		}
		rpcError(w, http.StatusOK, call.ID, code, msg)
	}
	appendPiggyback := func(reply ToolResponse) ToolResponse {
		if s.cfg.Piggyback == nil {
			return reply
		}
		notice := strings.TrimSpace(s.cfg.Piggyback(ctx, name))
		if notice == "" {
			return reply
		}
		switch content := reply.Content.(type) {
		case []TextContent:
			if len(content) == 0 {
				reply.Content = []TextContent{{Type: "text", Text: notice}}
			} else {
				merged := append([]TextContent(nil), content...)
				merged[0].Text = mergePiggybackText(merged[0].Text, notice)
				reply.Content = merged
			}
		case []any:
			merged := append([]any(nil), content...)
			attached := false
			for i, item := range merged {
				switch v := item.(type) {
				case TextContent:
					v.Text = mergePiggybackText(v.Text, notice)
					merged[i] = v
					attached = true
				case *TextContent:
					if v != nil {
						cp := *v
						cp.Text = mergePiggybackText(cp.Text, notice)
						merged[i] = cp
						attached = true
					}
				case map[string]any:
					if typ, _ := v["type"].(string); typ == "text" {
						cp := make(map[string]any, len(v))
						for k, val := range v {
							cp[k] = val
						}
						orig, _ := cp["text"].(string)
						cp["text"] = mergePiggybackText(orig, notice)
						merged[i] = cp
						attached = true
					}
				}
				if attached {
					break
				}
			}
			if !attached {
				merged = append(merged, TextContent{Type: "text", Text: notice})
			}
			reply.Content = merged
		}
		if reply.StructuredContent != nil {
			if raw, err := json.Marshal(reply.StructuredContent); err == nil && len(raw) > 0 && raw[0] == '{' {
				var obj map[string]any
				if err := json.Unmarshal(raw, &obj); err == nil && obj != nil {
					obj["_teamboard_pings"] = notice
					if updated, err := json.Marshal(obj); err == nil {
						reply.StructuredContent = json.RawMessage(updated)
					}
				}
			}
		}
		return reply
	}
	result, callErr := s.cfg.Call(ctx, name, args)
	isError := false
	if callErr != nil {
		result = map[string]any{"ok": false, "error": callErr.Error()}
		var structuredErr interface{ ErrorPayload() map[string]any }
		if errors.As(callErr, &structuredErr) {
			if payload := structuredErr.ErrorPayload(); payload != nil {
				cp := make(map[string]any, len(payload)+2)
				for k, v := range payload {
					cp[k] = v
				}
				cp["ok"] = false
				if _, hasErr := cp["error"]; !hasErr {
					cp["error"] = callErr.Error()
				}
				result = cp
			}
		}
		isError = true
	} else if reply, ok := asToolResponse(result); ok {
		if len(spec.OutputSchema) != 0 {
			encoded, err := json.Marshal(reply.StructuredContent)
			if err != nil {
				sendError(-32603, "Tool response could not be encoded")
				return
			}
			reply.StructuredContent = structuredObject(encoded)
		}
		sendResult(appendPiggyback(reply))
		return
	} else if status, ok := result.(interface{ ToolFailed() bool }); ok {
		isError = status.ToolFailed()
	}
	text, isString := result.(string)
	var structured any
	if !isString || len(spec.OutputSchema) != 0 {
		encoded, err := json.Marshal(result)
		if err != nil {
			sendError(-32603, "Tool response could not be encoded")
			return
		}
		if !isString {
			text = string(encoded)
		}
		if len(spec.OutputSchema) != 0 {
			structured = structuredObject(encoded)
		}
	}
	sendResult(appendPiggyback(ToolResponse{Content: []TextContent{{"text", text}}, StructuredContent: structured, IsError: isError}))
}

func mergePiggybackText(original, notice string) string {
	trimmed := strings.TrimSpace(original)
	if trimmed == "" {
		return notice
	}
	if trimmed[0] == '{' {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
			obj["_teamboard_pings"] = notice
			if updated, err := json.Marshal(obj); err == nil {
				return string(updated)
			}
		}
	}
	return original + "\n\n" + notice
}

func structuredObject(encoded json.RawMessage) any {
	switch encoded[0] {
	case '{':
		return encoded
	case 'n': // A missing payload, including image-only results.
		return struct{}{}
	default:
		return map[string]json.RawMessage{"result": encoded}
	}
}

func validateArguments(spec Tool, args map[string]any) error {
	for _, required := range spec.Required {
		if _, ok := args[required]; !ok {
			if alias := spec.RequiredAliases[required]; alias != "" {
				if _, ok := args[alias]; ok {
					continue
				}
			}
			return fmt.Errorf("argument %q is required", required)
		}
	}
	for name, value := range args {
		typ, ok := spec.Properties[name]
		if !ok {
			if len(spec.Properties) == 0 {
				return fmt.Errorf("unknown argument %q (takes no arguments)", name)
			}
			valid := make([]string, 0, len(spec.Properties))
			for k := range spec.Properties {
				valid = append(valid, k)
			}
			slices.Sort(valid)
			return fmt.Errorf("unknown argument %q (valid: %s)", name, strings.Join(valid, ", "))
		}
		if !argumentMatches(typ, value) {
			return fmt.Errorf("argument %q must be of type %s", name, typ)
		}
	}
	return nil
}

func (s *Server) readResource(w http.ResponseWriter, r *http.Request, call RPCMessage, principal string) {
	var params struct {
		URI string `json:"uri"`
	}
	if json.Unmarshal(call.Params, &params) != nil || params.URI == "" {
		rpcError(w, http.StatusOK, call.ID, -32602, "A resource URI is required")
		return
	}
	resource, ok := s.resources[params.URI]
	if !ok {
		if len(s.resTemplates) == 0 {
			rpcError(w, http.StatusOK, call.ID, -32002, "Resource not found")
			return
		}
		resource = Resource{URI: params.URI, MIMEType: s.templateMIMEType(params.URI)}
	}
	if s.cfg.ReadResource == nil {
		rpcError(w, http.StatusOK, call.ID, -32603, "Resource handler is unavailable")
		return
	}
	ctx := context.WithValue(r.Context(), principalKey{}, principal)
	text, err := s.cfg.ReadResource(ctx, params.URI)
	if err != nil {
		lower := strings.ToLower(err.Error())
		if errors.Is(err, os.ErrNotExist) || strings.Contains(lower, "not found") || strings.Contains(lower, "unknown resource") {
			rpcError(w, http.StatusOK, call.ID, -32002, "Resource not found")
			return
		}
		rpcError(w, http.StatusOK, call.ID, -32603, err.Error())
		return
	}
	rpcResult(w, call.ID, map[string]any{"contents": []map[string]string{
		{"uri": resource.URI, "mimeType": resource.MIMEType, "text": text},
	}})
}

func (s *Server) templateMIMEType(uri string) string {
	for _, tmpl := range s.resTemplates {
		if matchURITemplate(tmpl.URITemplate, uri) {
			if tmpl.MIMEType != "" {
				return tmpl.MIMEType
			}
			return "text/plain"
		}
	}
	return "text/plain"
}

func matchURITemplate(template, uri string) bool {
	rest := uri
	for {
		open := strings.IndexByte(template, '{')
		if open < 0 {
			return rest == template
		}
		prefix := template[:open]
		if !strings.HasPrefix(rest, prefix) {
			return false
		}
		rest = rest[len(prefix):]
		closeIdx := strings.IndexByte(template[open:], '}')
		if closeIdx < 0 {
			return false
		}
		template = template[open+closeIdx+1:]
		nextLiteral := template
		if nextOpen := strings.IndexByte(template, '{'); nextOpen >= 0 {
			nextLiteral = template[:nextOpen]
		}
		if nextLiteral == "" {
			return rest != "" && !strings.ContainsRune(rest, '/')
		}
		pos := strings.Index(rest, nextLiteral)
		if pos <= 0 || strings.ContainsRune(rest[:pos], '/') {
			return false
		}
		rest = rest[pos:]
	}
}

func (s *Server) listPrompts(w http.ResponseWriter, r *http.Request, call RPCMessage, principal string) {
	if s.cfg.ListPrompts == nil {
		rpcResult(w, call.ID, struct {
			Prompts []Prompt `json:"prompts"`
		}{[]Prompt{}})
		return
	}
	ctx := context.WithValue(r.Context(), principalKey{}, principal)
	prompts, err := s.cfg.ListPrompts(ctx)
	if err != nil {
		rpcError(w, http.StatusOK, call.ID, -32603, err.Error())
		return
	}
	if prompts == nil {
		prompts = []Prompt{}
	}
	rpcResult(w, call.ID, struct {
		Prompts []Prompt `json:"prompts"`
	}{prompts})
}

func (s *Server) getPrompt(w http.ResponseWriter, r *http.Request, call RPCMessage, principal string) {
	var params struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if json.Unmarshal(call.Params, &params) != nil || strings.TrimSpace(params.Name) == "" {
		rpcError(w, http.StatusOK, call.ID, -32602, "A prompt name is required")
		return
	}
	if s.cfg.GetPrompt == nil {
		rpcError(w, http.StatusOK, call.ID, -32603, "Prompt handler is unavailable")
		return
	}
	ctx := context.WithValue(r.Context(), principalKey{}, principal)
	res, err := s.cfg.GetPrompt(ctx, params.Name, params.Arguments)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			rpcError(w, http.StatusOK, call.ID, -32602, "Prompt not found: "+params.Name)
			return
		}
		rpcError(w, http.StatusOK, call.ID, -32603, err.Error())
		return
	}
	if res == nil {
		rpcError(w, http.StatusOK, call.ID, -32602, "Prompt not found: "+params.Name)
		return
	}
	if res.Messages == nil {
		res.Messages = []PromptMessage{}
	}
	rpcResult(w, call.ID, res)
}

type mcpNotifyState struct {
	mu      sync.Mutex
	streams map[*sseResponder]struct{}
	seq     uint64
}

const maxConcurrentSSEStreams = 64

func (s *Server) notifyState() *mcpNotifyState {
	s.notifyOnce.Do(func() {
		s.notify = &mcpNotifyState{streams: make(map[*sseResponder]struct{})}
	})
	return s.notify
}

func (s *Server) registerSSE(sse *sseResponder) bool {
	if s == nil || sse == nil {
		return false
	}
	st := s.notifyState()
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.streams) >= maxConcurrentSSEStreams {
		return false
	}
	st.streams[sse] = struct{}{}
	return true
}

func (s *Server) unregisterSSE(sse *sseResponder) {
	if s == nil || sse == nil {
		return
	}
	st := s.notifyState()
	st.mu.Lock()
	delete(st.streams, sse)
	st.mu.Unlock()
}

const sseKeepaliveInterval = 25 * time.Second

func (s *Server) serveSSEStream(w http.ResponseWriter, r *http.Request) {
	if !acceptsEventStream(r.Header.Values("Accept")) {
		w.Header().Set("Allow", "GET, POST, DELETE")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	versions := r.Header.Values("MCP-Protocol-Version")
	if len(versions) > 1 || (len(versions) == 1 && !supportedProtocol(versions[0])) {
		rpcError(w, http.StatusBadRequest, nil, -32600, "Unsupported MCP-Protocol-Version")
		return
	}
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}
	sse := newSSEResponder(w, flusher, nil)
	if !s.registerSSE(sse) {
		http.Error(w, "Too many SSE streams", http.StatusTooManyRequests)
		return
	}
	defer func() {
		sse.close()
		s.unregisterSSE(sse)
	}()
	sse.emitComment("keepalive")
	ticker := time.NewTicker(sseKeepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			sse.emitComment("keepalive")
		}
	}
}

func (r *sseResponder) emitComment(comment string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.startLocked()
	_, _ = r.w.Write([]byte(": " + comment + "\n\n"))
	r.flusher.Flush()
}

func (r *sseResponder) close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

func (r *sseResponder) emitNotification(method string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.startLocked()
	payload, err := json.Marshal(struct {
		Version string `json:"jsonrpc"`
		Method  string `json:"method"`
	}{"2.0", method})
	if err != nil {
		return
	}
	_, _ = r.w.Write([]byte("data: "))
	_, _ = r.w.Write(payload)
	_, _ = r.w.Write([]byte("\n\n"))
	r.flusher.Flush()
}

// NotifyToolsListChanged records a tool catalog change and emits a
// notifications/tools/list_changed JSON-RPC notification on any active SSE streams.
func (s *Server) NotifyToolsListChanged() {
	if s == nil {
		return
	}
	st := s.notifyState()
	st.mu.Lock()
	st.seq++
	targets := make([]*sseResponder, 0, len(st.streams))
	for sse := range st.streams {
		targets = append(targets, sse)
	}
	st.mu.Unlock()
	for _, sse := range targets {
		sse.emitNotification("notifications/tools/list_changed")
	}
}

// ToolsListChangedCount returns the number of times NotifyToolsListChanged has been invoked.
func (s *Server) ToolsListChangedCount() uint64 {
	if s == nil {
		return 0
	}
	st := s.notifyState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.seq
}
