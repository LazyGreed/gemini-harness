package desktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	maxRequest  = 1 << 20
	maxResponse = 32 << 20
	// MaxRequestBytes is the maximum serialized JSON line request size for desktop IPC.
	MaxRequestBytes = maxRequest
	// MaxResponseBytes is the maximum serialized JSON line response size for desktop IPC.
	MaxResponseBytes = maxResponse
)

// ExchangeSocket sends one JSON request over a non-symlinked Unix socket and decodes the response.
func ExchangeSocket(ctx context.Context, path string, req any, resp any) error {
	return exchange(ctx, path, req, resp)
}

var tools = map[string]bool{
	"list_apps": true, "list_windows": true, "get_window_state": true,
	"verify_state": true, "get_desktop_state": true, "get_screen_size": true,
	"zoom": true, "parse_visual_regions": true, "get_browser_state": true,
	"page": true, "get_session": true, "list_sessions": true,
	"check_permissions": true, "health_report": true, "clipboard_read": true,
	"launch_app": false, "kill_app": false, "bring_to_front": false,
	"set_window_frame": false, "invoke_menu": false, "click": false,
	"double_click": false, "right_click": false, "drag": false, "scroll": false,
	"type_text": false, "press_key": false, "hotkey": false, "set_value": false,
	"clipboard_write": false, "start_session": false, "end_session": false,
	"browser_prepare": false, "browser_navigate": false, "browser_click": false,
	"browser_type": false, "browser_pointer": false, "browser_select": false,
	"browser_dialog": false, "browser_set_input_files": false, "browser_download": false,
	"run_steps": false,
}

// Names returns the public tool names and their read-only annotations.
func Names() map[string]bool {
	names := make(map[string]bool, len(tools)+1)
	names["desktop_manage"] = false
	for name, readOnly := range tools {
		names["cua_"+name] = readOnly
	}
	return names
}

// ToolSchema describes a curated Cua tool advertised by the installed driver.
// InputSchema retains nested schema definitions from the driver.
type ToolSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	ReadOnly    bool            `json:"readOnly"`
}

// ToolSchemas reads discovery metadata from the running isolated driver.
// desktop_manage is local to the harness and is available through Names.
func (m *Manager) ToolSchemas(ctx context.Context) ([]ToolSchema, error) {
	lock, err := m.lifecycleLock(ctx, syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if _, err := m.control(ctx, controlRequest{Op: "ping"}); err != nil {
		return nil, err
	}
	var list struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"input_schema"`
		} `json:"tools"`
	}
	if err := driverRPC(ctx, m.cfg.SocketPath, driverRequest{Method: "list"}, &list); err != nil {
		return nil, err
	}
	catalog := make([]ToolSchema, 0, len(tools))
	for _, tool := range list.Tools {
		if readOnly, ok := tools[tool.Name]; ok {
			input, err := toolInputSchema(tool.Name, tool.InputSchema)
			if err != nil {
				return nil, err
			}
			description := tool.Description
			switch tool.Name {
			case "browser_set_input_files", "browser_download":
				description = browserFileError + "."
			}
			catalog = append(catalog, ToolSchema{Name: "cua_" + tool.Name, Description: description, InputSchema: input, ReadOnly: readOnly})
		}
	}
	slices.SortFunc(catalog, func(a, b ToolSchema) int { return strings.Compare(a.Name, b.Name) })
	return catalog, nil
}

func toolInputSchema(name string, input json.RawMessage) (json.RawMessage, error) {
	if name != "get_window_state" && name != "get_desktop_state" {
		return input, nil
	}
	var schema map[string]any
	if err := json.Unmarshal(input, &schema); err != nil {
		return nil, err
	}
	properties, _ := schema["properties"].(map[string]any)
	delete(properties, "screenshot_out_file")
	return json.Marshal(schema)
}

// Result carries the MCP tool result. Forward Content directly if the transport
// supports image blocks. StructuredContent contains the payload and evidence metadata.
type Result struct {
	Content           []Content      `json:"content"`
	StructuredContent map[string]any `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError,omitempty"`
	Meta              map[string]any `json:"_meta,omitempty"`
}

type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

type driverRequest struct {
	Method            string          `json:"method"`
	Name              string          `json:"name,omitempty"`
	Args              *map[string]any `json:"args,omitempty"`
	SessionID         string          `json:"session_id,omitempty"`
	ObservationOrigin string          `json:"observation_origin,omitempty"`
	ClientKind        string          `json:"client_kind,omitempty"`
}

func driverCall(ctx context.Context, socket, session, name string, args map[string]any) (Result, error) {
	var result Result
	err := driverRPC(ctx, socket, driverRequest{
		Method: "call", Name: name, Args: &args, SessionID: session,
		ObservationOrigin: "direct", ClientKind: "cli",
	}, &result)
	if err == nil && result.Content == nil {
		err = errors.New("cua-driver returned an invalid tool result")
	}
	return result, err
}

func driverRPC(ctx context.Context, socket string, req driverRequest, dst any) error {
	var envelope struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := exchange(ctx, socket, req, &envelope); err != nil {
		return fmt.Errorf("cua-driver socket: %w", err)
	}
	if !envelope.OK {
		return fmt.Errorf("cua-driver rejected request: %.1024s", envelope.Error)
	}
	return json.Unmarshal(envelope.Result, dst)
}

func exchange(ctx context.Context, socket string, req, dst any) error {
	encoded, err := marshalLine(req, maxRequest)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	conn, err := dialSocket(ctx, socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if _, err = conn.Write(encoded); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	line, err := readLine(conn, maxResponse)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(line, dst)
}

func dialSocket(ctx context.Context, socket string) (net.Conn, error) {
	endpoint, err := openSocket(socket)
	if err != nil {
		return nil, err
	}
	defer endpoint.Close()
	return (&net.Dialer{}).DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", endpoint.Fd()))
}

func marshalLine(value any, maxBytes int) ([]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(encoded) > maxBytes {
		return nil, fmt.Errorf("JSON frame exceeds %d bytes", maxBytes)
	}
	return append(encoded, '\n'), nil
}

func readLine(conn io.Reader, maxBytes int) ([]byte, error) {
	reader := bufio.NewReaderSize(conn, 16<<10)
	var line []byte
	for {
		part, err := reader.ReadSlice('\n')
		size := len(part)
		if err == nil {
			size--
		}
		if size > maxBytes-len(line) {
			return nil, fmt.Errorf("JSON frame exceeds %d bytes", maxBytes)
		}
		line = append(line, part...)
		switch err {
		case nil:
			return line[:len(line)-1], nil
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

func validateArgs(name string, args map[string]any) error {
	if _, ok := args["screenshot_out_file"]; ok {
		return errors.New("screenshots are saved automatically as desktop evidence")
	}
	switch name {
	case "run_steps":
		if observe, ok := args["observe"].(map[string]any); ok {
			if _, present := observe["screenshot_out_file"]; present {
				return errors.New("screenshots are saved automatically as desktop evidence")
			}
		}
		return validateSteps(args["steps"])
	case "browser_set_input_files", "browser_download":
		return errors.New(browserFileError)
	}
	return nil
}

const browserFileError = "Desktop browser file transfers are disabled until file opens can be confined to a dedicated directory"

func validateSteps(value any) error {
	steps, ok := value.([]any)
	if !ok || len(steps) < 1 || len(steps) > 64 {
		return errors.New("run_steps requires between one and 64 steps")
	}
	for _, item := range steps {
		step, ok := item.(map[string]any)
		if !ok {
			return errors.New("each run_steps step must be an object")
		}
		if tool, present := step["tool"]; present {
			action, ok := tool.(string)
			if !ok || !stepAction(action) {
				return errors.New("run_steps contains a tool outside the allowlist")
			}
			continue
		}
		for key := range step {
			switch key {
			case "wait_for", "expect", "timeout_ms":
			default:
				if !stepAction(key) {
					return errors.New("run_steps contains a tool outside the allowlist")
				}
			}
		}
	}
	return nil
}

var runStepActions = [...]string{"click", "double_click", "right_click", "set_value", "type_text", "press_key", "hotkey", "scroll", "drag"}

// RunStepActions returns the harness's allowed subset of native batch actions.
func RunStepActions() []string {
	return slices.Clone(runStepActions[:])
}

func stepAction(name string) bool {
	return slices.Contains(runStepActions[:], name)
}
