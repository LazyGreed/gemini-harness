package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	currentProtocol = "2025-11-25"
	maxMCPBody      = 1 << 20
)

// Tool describes the arguments and side effects of a callable MCP tool.
// Properties maps argument names to flat JSON Schema types.
type Tool struct {
	Name, Description string
	ReadOnly          bool
	Properties        map[string]string
	Required          []string
}

// ToolResponse is the MCP result supplied by values with an MCPToolResponse method.
type ToolResponse struct {
	Content           any  `json:"content"`
	StructuredContent any  `json:"structuredContent,omitempty"`
	IsError           bool `json:"isError"`
}

// Resource is a text resource advertised at a stable URI.
type Resource struct {
	URI      string `json:"uri"`
	Name     string `json:"name"`
	MIMEType string `json:"mimeType"`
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
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema inputSchema     `json:"inputSchema"`
	Annotations map[string]bool `json:"annotations"`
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
		registered := Tool{Name: spec.Name, ReadOnly: spec.ReadOnly, Properties: make(map[string]string, len(spec.Properties))}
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
		s.tools[spec.Name] = registered
		s.toolList = append(s.toolList, toolInfo{Name: spec.Name, Description: spec.Description, InputSchema: schema,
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
	return nil
}

func validSchemaType(value string) bool {
	switch value {
	case "string", "integer", "number", "boolean", "array", "object", "null":
		return true
	default:
		return false
	}
}

func argumentMatches(typ string, value any) bool {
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
	if validBearer(token) && loopbackRequest(r) && sameSecret(s.bearerHash, sha256Hex(token)) {
		return "operator", nil
	}
	if !validRandomToken(token, 32) {
		return "", nil
	}
	data, err := s.store.load()
	if err != nil {
		return "", err
	}
	g := data.Access[sha256Hex(token)]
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
	noStore(w)
	if _, ok := s.mcpPrincipal(w, r); !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !acceptsMCP(r.Header.Values("Accept")) {
		rpcError(w, http.StatusNotAcceptable, nil, -32000, "Accept must allow application/json and text/event-stream")
		return
	}
	if !contentType(r, "application/json") {
		rpcError(w, http.StatusUnsupportedMediaType, nil, -32000, "Content-Type must be application/json")
		return
	}
	versions := r.Header.Values("MCP-Protocol-Version")
	if len(versions) > 1 || (len(versions) == 1 && !supportedProtocol(versions[0])) {
		rpcError(w, http.StatusBadRequest, nil, -32600, "Unsupported MCP-Protocol-Version")
		return
	}
	body, status := readBody(w, r, maxMCPBody)
	if status != 0 {
		rpcError(w, status, nil, -32700, "Could not read request body")
		return
	}
	if !utf8.Valid(body) || !json.Valid(body) {
		rpcError(w, http.StatusBadRequest, nil, -32700, "Parse error")
		return
	}
	var message rpcMessage
	if err := json.Unmarshal(body, &message); err != nil || !message.valid() {
		rpcError(w, http.StatusBadRequest, nil, -32600, "Invalid JSON-RPC request")
		return
	}
	if message.Method == "" || len(message.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	s.dispatch(w, r, message)
}

func supportedProtocol(version string) bool {
	return version == currentProtocol || version == "2025-06-18" || version == "2025-03-26"
}

func acceptsMCP(values []string) bool {
	if len(values) == 0 {
		return true
	}
	return acceptsMedia(values, "application/json") && acceptsMedia(values, "text/event-stream")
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

type rpcMessage struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func (m rpcMessage) valid() bool {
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

type rpcFailure struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func rpcError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	writeJSON(w, status, struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcFailure      `json:"error"`
	}{"2.0", id, rpcFailure{code, message}})
}

func rpcResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{"2.0", id, result})
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request, call rpcMessage) {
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
		capabilities := map[string]any{"tools": struct{}{}, "resources": struct{}{}}
		rpcResult(w, call.ID, map[string]any{
			"protocolVersion": version, "capabilities": capabilities,
			"serverInfo":   map[string]string{"name": "gemini-harness", "version": "1.0"},
			"instructions": "The gateway provides access to an isolated Linux workspace and its registered tools and resources.",
		})
	case "ping":
		rpcResult(w, call.ID, struct{}{})
	case "tools/list":
		rpcResult(w, call.ID, struct {
			Tools []toolInfo `json:"tools"`
		}{s.toolList})
	case "tools/call":
		s.callTool(w, r, call)
	case "resources/list":
		rpcResult(w, call.ID, struct {
			Resources []Resource `json:"resources"`
		}{s.resList})
	case "resources/templates/list":
		rpcResult(w, call.ID, map[string][]any{"resourceTemplates": {}})
	case "resources/read":
		s.readResource(w, r, call)
	default:
		rpcError(w, http.StatusOK, call.ID, -32601, "Method not found")
	}
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func (s *Server) callTool(w http.ResponseWriter, r *http.Request, call rpcMessage) {
	var params struct {
		Name string         `json:"name"`
		Args map[string]any `json:"arguments"`
	}
	decoder := json.NewDecoder(bytes.NewReader(call.Params))
	decoder.UseNumber()
	if decoder.Decode(&params) != nil || params.Name == "" {
		rpcError(w, http.StatusOK, call.ID, -32602, "A tool name and object arguments are expected")
		return
	}
	spec, ok := s.tools[params.Name]
	if !ok {
		rpcError(w, http.StatusOK, call.ID, -32602, "Unknown tool")
		return
	}
	if params.Args == nil {
		params.Args = map[string]any{}
	}
	if err := validateArguments(spec, params.Args); err != nil {
		rpcError(w, http.StatusOK, call.ID, -32602, err.Error())
		return
	}
	if s.cfg.Call == nil {
		rpcError(w, http.StatusOK, call.ID, -32603, "Tool handler is unavailable")
		return
	}
	principal, ok := s.mcpPrincipal(w, r)
	if !ok {
		return
	}
	ctx := context.WithValue(r.Context(), principalKey{}, principal)
	result, callErr := s.cfg.Call(ctx, params.Name, params.Args)
	isError := false
	if callErr != nil {
		result = map[string]any{"ok": false, "error": callErr.Error()}
		isError = true
	} else if response, ok := result.(interface{ MCPToolResponse() ToolResponse }); ok {
		rpcResult(w, call.ID, response.MCPToolResponse())
		return
	} else if status, ok := result.(interface{ ToolFailed() bool }); ok {
		isError = status.ToolFailed()
	}
	text, ok := result.(string)
	if !ok {
		encoded, err := json.Marshal(result)
		if err != nil {
			rpcError(w, http.StatusOK, call.ID, -32603, "Tool response could not be encoded")
			return
		}
		text = string(encoded)
	}
	rpcResult(w, call.ID, ToolResponse{Content: []textContent{{"text", text}}, IsError: isError})
}

func validateArguments(spec Tool, args map[string]any) error {
	for _, required := range spec.Required {
		if _, ok := args[required]; !ok {
			return fmt.Errorf("argument %q is required", required)
		}
	}
	for name, value := range args {
		typ, ok := spec.Properties[name]
		if !ok {
			return fmt.Errorf("unknown argument %q", name)
		}
		if !argumentMatches(typ, value) {
			return fmt.Errorf("argument %q must be of type %s", name, typ)
		}
	}
	return nil
}

func (s *Server) readResource(w http.ResponseWriter, r *http.Request, call rpcMessage) {
	var params struct {
		URI string `json:"uri"`
	}
	if json.Unmarshal(call.Params, &params) != nil || params.URI == "" {
		rpcError(w, http.StatusOK, call.ID, -32602, "A resource URI is required")
		return
	}
	resource, ok := s.resources[params.URI]
	if !ok {
		rpcError(w, http.StatusOK, call.ID, -32002, "Resource not found")
		return
	}
	if s.cfg.ReadResource == nil {
		rpcError(w, http.StatusOK, call.ID, -32603, "Resource handler is unavailable")
		return
	}
	principal, ok := s.mcpPrincipal(w, r)
	if !ok {
		return
	}
	ctx := context.WithValue(r.Context(), principalKey{}, principal)
	text, err := s.cfg.ReadResource(ctx, params.URI)
	if err != nil {
		rpcError(w, http.StatusOK, call.ID, -32603, "Resource could not be read")
		return
	}
	rpcResult(w, call.ID, map[string]any{"contents": []map[string]string{
		{"uri": resource.URI, "mimeType": resource.MIMEType, "text": text},
	}})
}
