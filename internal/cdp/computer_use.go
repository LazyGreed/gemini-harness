package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

const (
	maxWaitMillis        = 30_000
	defaultWaitMillis    = 500
	maxRunSteps          = 32
	defaultScrollAmount  = 400
	maxScrollAmount      = 10_000
	defaultViewportWidth = 1280
	defaultViewportHeight = 720
)

// ObservedActionResult wraps a mutating browser_cdp result together with an
// inline PNG screenshot so MCP clients receive both structured JSON and an
// image content block in a single round-trip.
type ObservedActionResult struct {
	Payload  map[string]any `json:"payload"`
	MIMEType string         `json:"mime_type"`
	Data     string         `json:"-"`
}

// MCPToolResponse converts ObservedActionResult into an MCP gateway.ToolResponse.
func (r ObservedActionResult) MCPToolResponse() gateway.ToolResponse {
	mimeType := r.MIMEType
	if mimeType == "" {
		mimeType = "image/png"
	}
	payload := r.Payload
	if payload == nil {
		payload = map[string]any{"ok": true}
	}
	encoded, _ := json.Marshal(payload)
	content := []map[string]any{
		{"type": "text", "text": string(encoded)},
	}
	if r.Data != "" {
		content = append(content, map[string]any{
			"type":     "image",
			"data":     r.Data,
			"mimeType": mimeType,
		})
	}
	okVal, hasOK := payload["ok"].(bool)
	isErr := hasOK && !okVal
	return gateway.ToolResponse{
		Content:           content,
		StructuredContent: payload,
		IsError:           isErr,
	}
}

func isMutatingAction(action string) bool {
	switch action {
	case "navigate", "click", "type", "scroll", "press_key", "hotkey",
		"go_back", "go_forward", "wait", "hover", "double_click",
		"right_click", "drag_and_drop":
		return true
	default:
		return false
	}
}

func hasCoordArgs(args map[string]any) (float64, float64, bool) {
	if args == nil {
		return 0, 0, false
	}
	_, hasX := args["x"]
	_, hasY := args["y"]
	if !hasX || !hasY {
		return 0, 0, false
	}
	x := argutil.Float64(args, "x", math.NaN())
	y := argutil.Float64(args, "y", math.NaN())
	if math.IsNaN(x) || math.IsNaN(y) || math.IsInf(x, 0) || math.IsInf(y, 0) {
		return 0, 0, false
	}
	return x, y, true
}

func hasEndCoordArgs(args map[string]any) (float64, float64, bool) {
	if args == nil {
		return 0, 0, false
	}
	_, hasX := args["end_x"]
	_, hasY := args["end_y"]
	if !hasX || !hasY {
		return 0, 0, false
	}
	x := argutil.Float64(args, "end_x", math.NaN())
	y := argutil.Float64(args, "end_y", math.NaN())
	if math.IsNaN(x) || math.IsNaN(y) || math.IsInf(x, 0) || math.IsInf(y, 0) {
		return 0, 0, false
	}
	return x, y, true
}

// ResolveCoordinate converts (x, y) from coordSpace ("normalized" 0-1000 or "pixel")
// into CSS viewport pixels. When coordSpace is empty, it defaults to "pixel".
func ResolveCoordinate(x, y float64, coordSpace string, viewportW, viewportH float64) (float64, float64, string, error) {
	space := strings.ToLower(strings.TrimSpace(coordSpace))
	if space == "" {
		space = "pixel"
	}
	switch space {
	case "pixel":
		return x, y, "pixel", nil
	case "normalized":
		if viewportW <= 0 {
			viewportW = defaultViewportWidth
		}
		if viewportH <= 0 {
			viewportH = defaultViewportHeight
		}
		if x < 0 {
			x = 0
		} else if x > 1000 {
			x = 1000
		}
		if y < 0 {
			y = 0
		} else if y > 1000 {
			y = 1000
		}
		return (x / 1000.0) * viewportW, (y / 1000.0) * viewportH, "normalized", nil
	default:
		return 0, 0, "", fmt.Errorf("invalid coord_space %q (expected \"pixel\" or \"normalized\")", coordSpace)
	}
}

func resolveScrollDeltas(args map[string]any) (float64, float64, error) {
	_, hasDX := args["delta_x"]
	_, hasDY := args["delta_y"]
	if hasDX || hasDY {
		dx := argutil.Float64(args, "delta_x", 0)
		dy := argutil.Float64(args, "delta_y", 0)
		if math.IsNaN(dx) || math.IsInf(dx, 0) || math.IsNaN(dy) || math.IsInf(dy, 0) {
			return 0, 0, errors.New("scroll delta_x/delta_y must be finite numbers")
		}
		if dx == 0 && dy == 0 {
			return 0, 0, errors.New("scroll requires non-zero delta_x/delta_y or direction")
		}
		return dx, dy, nil
	}
	dir := strings.ToLower(strings.TrimSpace(argutil.Str(args, "direction", "")))
	amount := float64(argutil.Int(args, "amount", defaultScrollAmount, 1, maxScrollAmount))
	switch dir {
	case "down":
		return 0, amount, nil
	case "up":
		return 0, -amount, nil
	case "right":
		return amount, 0, nil
	case "left":
		return -amount, 0, nil
	default:
		return 0, 0, errors.New("scroll requires delta_x/delta_y or direction (up|down|left|right)")
	}
}

func parseHotkeyList(args map[string]any) ([]string, error) {
	if raw, ok := args["keys"]; ok && raw != nil {
		switch v := raw.(type) {
		case []string:
			out := make([]string, 0, len(v))
			for _, k := range v {
				if trimmed := strings.TrimSpace(k); trimmed != "" {
					out = append(out, trimmed)
				}
			}
			if len(out) > 0 {
				return out, nil
			}
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				if s, ok := item.(string); ok {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						out = append(out, trimmed)
					}
				}
			}
			if len(out) > 0 {
				return out, nil
			}
		case string:
			parts := strings.Split(v, "+")
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				if trimmed := strings.TrimSpace(p); trimmed != "" {
					out = append(out, trimmed)
				}
			}
			if len(out) > 0 {
				return out, nil
			}
		}
	}
	return nil, errors.New("keys is required for hotkey")
}

type cdpKeySpec struct {
	Key                   string
	Code                  string
	Text                  string
	WindowsVirtualKeyCode int
	ModifierBit           int
}

func mapCDPKey(raw string) cdpKeySpec {
	k := strings.TrimSpace(raw)
	switch strings.ToLower(k) {
	case "enter", "return":
		return cdpKeySpec{Key: "Enter", Code: "Enter", Text: "\r", WindowsVirtualKeyCode: 13}
	case "tab":
		return cdpKeySpec{Key: "Tab", Code: "Tab", WindowsVirtualKeyCode: 9}
	case "escape", "esc":
		return cdpKeySpec{Key: "Escape", Code: "Escape", WindowsVirtualKeyCode: 27}
	case "backspace":
		return cdpKeySpec{Key: "Backspace", Code: "Backspace", WindowsVirtualKeyCode: 8}
	case "delete", "del":
		return cdpKeySpec{Key: "Delete", Code: "Delete", WindowsVirtualKeyCode: 46}
	case "space", " ":
		return cdpKeySpec{Key: " ", Code: "Space", Text: " ", WindowsVirtualKeyCode: 32}
	case "arrowup", "up":
		return cdpKeySpec{Key: "ArrowUp", Code: "ArrowUp", WindowsVirtualKeyCode: 38}
	case "arrowdown", "down":
		return cdpKeySpec{Key: "ArrowDown", Code: "ArrowDown", WindowsVirtualKeyCode: 40}
	case "arrowleft", "left":
		return cdpKeySpec{Key: "ArrowLeft", Code: "ArrowLeft", WindowsVirtualKeyCode: 37}
	case "arrowright", "right":
		return cdpKeySpec{Key: "ArrowRight", Code: "ArrowRight", WindowsVirtualKeyCode: 39}
	case "home":
		return cdpKeySpec{Key: "Home", Code: "Home", WindowsVirtualKeyCode: 36}
	case "end":
		return cdpKeySpec{Key: "End", Code: "End", WindowsVirtualKeyCode: 35}
	case "pageup":
		return cdpKeySpec{Key: "PageUp", Code: "PageUp", WindowsVirtualKeyCode: 33}
	case "pagedown":
		return cdpKeySpec{Key: "PageDown", Code: "PageDown", WindowsVirtualKeyCode: 34}
	case "alt", "option":
		return cdpKeySpec{Key: "Alt", Code: "AltLeft", WindowsVirtualKeyCode: 18, ModifierBit: 1}
	case "control", "ctrl":
		return cdpKeySpec{Key: "Control", Code: "ControlLeft", WindowsVirtualKeyCode: 17, ModifierBit: 2}
	case "meta", "command", "cmd", "super":
		return cdpKeySpec{Key: "Meta", Code: "MetaLeft", WindowsVirtualKeyCode: 91, ModifierBit: 4}
	case "shift":
		return cdpKeySpec{Key: "Shift", Code: "ShiftLeft", WindowsVirtualKeyCode: 16, ModifierBit: 8}
	default:
		spec := cdpKeySpec{Key: k}
		if utf8.RuneCountInString(k) == 1 {
			r, _ := utf8.DecodeRuneInString(k)
			spec.Text = k
			if r >= 'a' && r <= 'z' {
				spec.Code = "Key" + strings.ToUpper(k)
				spec.WindowsVirtualKeyCode = int(r - 'a' + 'A')
			} else if r >= 'A' && r <= 'Z' {
				spec.Code = "Key" + k
				spec.WindowsVirtualKeyCode = int(r)
			} else if r >= '0' && r <= '9' {
				spec.Code = "Digit" + k
				spec.WindowsVirtualKeyCode = int(r)
			}
		}
		return spec
	}
}

func mapBiDiKey(raw string) string {
	k := strings.TrimSpace(raw)
	switch strings.ToLower(k) {
	case "enter", "return":
		return "\uE007"
	case "tab":
		return "\uE004"
	case "escape", "esc":
		return "\uE00C"
	case "backspace":
		return "\uE003"
	case "delete", "del":
		return "\uE017"
	case "space", " ":
		return " "
	case "arrowup", "up":
		return "\uE013"
	case "arrowdown", "down":
		return "\uE015"
	case "arrowleft", "left":
		return "\uE012"
	case "arrowright", "right":
		return "\uE014"
	case "home":
		return "\uE011"
	case "end":
		return "\uE010"
	case "pageup":
		return "\uE00E"
	case "pagedown":
		return "\uE00F"
	case "shift":
		return "\uE008"
	case "control", "ctrl":
		return "\uE009"
	case "alt", "option":
		return "\uE00A"
	case "meta", "command", "cmd", "super":
		return "\uE03D"
	default:
		return k
	}
}

func (c *Client) callWait(ctx context.Context, args map[string]any) (any, error) {
	ms := argutil.Int(args, "ms", defaultWaitMillis, 0, maxWaitMillis)
	if ms > 0 {
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return map[string]any{
		"ok":        true,
		"waited_ms": ms,
	}, nil
}

func (c *Client) callRunSteps(ctx context.Context, targetID, projectID, backend string, args map[string]any) (any, error) {
	rawSteps, ok := args["steps"].([]any)
	if !ok || len(rawSteps) == 0 {
		return nil, errors.New("steps is required for run_steps and must be a non-empty array")
	}
	if len(rawSteps) > maxRunSteps {
		return nil, fmt.Errorf("run_steps supports at most %d steps (got %d)", maxRunSteps, len(rawSteps))
	}
	defaultCoordSpace := argutil.Str(args, "coord_space", "")
	results := make([]map[string]any, 0, len(rawSteps))
	allOK := true

	for i, item := range rawSteps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stepMap, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("run_steps step %d must be an object", i)
		}
		stepAction := strings.TrimSpace(argutil.Str(stepMap, "action", ""))
		if stepAction == "" {
			return nil, fmt.Errorf("run_steps step %d is missing action", i)
		}
		if stepAction == "run_steps" {
			return nil, fmt.Errorf("run_steps step %d cannot invoke nested run_steps", i)
		}

		stepArgs := make(map[string]any, len(stepMap)+4)
		for k, v := range stepMap {
			stepArgs[k] = v
		}
		if _, has := stepArgs["target_id"]; !has && targetID != "" {
			stepArgs["target_id"] = targetID
		}
		if _, has := stepArgs["project_id"]; !has && projectID != "" {
			stepArgs["project_id"] = projectID
		}
		if _, has := stepArgs["backend"]; !has && backend != "" {
			stepArgs["backend"] = backend
		}
		if _, has := stepArgs["coord_space"]; !has && defaultCoordSpace != "" {
			stepArgs["coord_space"] = defaultCoordSpace
		}
		// Prevent intermediate steps from wrapping in ObservedActionResult unless requested.
		delete(stepArgs, "include_screenshot")

		stepRes, err := c.Call(ctx, "browser_cdp", stepArgs)
		if err != nil {
			allOK = false
			results = append(results, map[string]any{
				"index":  i,
				"action": stepAction,
				"ok":     false,
				"error":  err.Error(),
			})
			break
		}
		results = append(results, map[string]any{
			"index":  i,
			"action": stepAction,
			"ok":     true,
			"result": stepRes,
		})
	}

	out := withProjectID(map[string]any{
		"ok":          allOK,
		"steps_total": len(rawSteps),
		"steps_run":   len(results),
		"results":     results,
	}, projectID)

	wantObserve := argutil.Bool(args, "observe", true)
	wantShot := argutil.Bool(args, "include_screenshot", false)
	if wantObserve || wantShot {
		return c.attachObservation(ctx, backend, targetID, projectID, out, wantShot)
	}
	return out, nil
}

// --- CDP coordinate & input helpers ---

func (c *Client) cdpViewport(ctx context.Context, tid string) (float64, float64) {
	res, _, err := c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{
		"expression":    `({w: window.innerWidth || document.documentElement.clientWidth || 1280, h: window.innerHeight || document.documentElement.clientHeight || 720})`,
		"returnByValue": true,
	})
	if err != nil {
		return defaultViewportWidth, defaultViewportHeight
	}
	if m, ok := extractValue(res).(map[string]any); ok {
		w := argutil.Float64(m, "w", defaultViewportWidth)
		h := argutil.Float64(m, "h", defaultViewportHeight)
		if w > 0 && h > 0 {
			return w, h
		}
	}
	return defaultViewportWidth, defaultViewportHeight
}

func (c *Client) cdpResolvePoint(ctx context.Context, tid string, args map[string]any) (float64, float64, error) {
	sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
	if sel != "" {
		selJSON, _ := json.Marshal(sel)
		script := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return null; el.scrollIntoView({block:'center', inline:'center'}); const r = el.getBoundingClientRect(); return {x: r.left + r.width/2, y: r.top + r.height/2}; })()`, string(selJSON))
		res, _, err := c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return 0, 0, err
		}
		m, ok := extractValue(res).(map[string]any)
		if !ok || m == nil {
			return 0, 0, fmt.Errorf("selector %q not found", sel)
		}
		return argutil.Float64(m, "x", 0), argutil.Float64(m, "y", 0), nil
	}
	rawX, rawY, ok := hasCoordArgs(args)
	if !ok {
		return 0, 0, errors.New("selector or x/y coordinates are required")
	}
	space := argutil.Str(args, "coord_space", "")
	var vw, vh float64
	if strings.EqualFold(strings.TrimSpace(space), "normalized") {
		vw, vh = c.cdpViewport(ctx, tid)
	}
	px, py, _, err := ResolveCoordinate(rawX, rawY, space, vw, vh)
	return px, py, err
}

func (c *Client) cdpDispatchMouseClick(ctx context.Context, tid string, x, y float64, button string, clickCount int) (Target, error) {
	_, target, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved",
		"x":    x,
		"y":    y,
	})
	if err != nil {
		return Target{}, err
	}
	for i := 1; i <= clickCount; i++ {
		if _, _, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
			"type":       "mousePressed",
			"x":          x,
			"y":          y,
			"button":     button,
			"clickCount": i,
		}); err != nil {
			return Target{}, err
		}
		if _, _, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
			"type":       "mouseReleased",
			"x":          x,
			"y":          y,
			"button":     button,
			"clickCount": i,
		}); err != nil {
			return Target{}, err
		}
	}
	return target, nil
}

func (c *Client) callScroll(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	dx, dy, err := resolveScrollDeltas(args)
	if err != nil {
		return nil, err
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
	if sel != "" {
		selJSON, _ := json.Marshal(sel)
		script := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return {scrolled:false, error:'not found'}; el.scrollBy(%v, %v); return {scrolled:true, scroll_x: el.scrollLeft, scroll_y: el.scrollTop}; })()`, string(selJSON), dx, dy)
		res, target, err := c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{"expression": script, "returnByValue": true})
		if err != nil {
			return nil, err
		}
		return withProjectID(map[string]any{
			"ok":        true,
			"target_id": target.ID,
			"selector":  sel,
			"delta_x":   dx,
			"delta_y":   dy,
			"result":    extractValue(res),
		}, projectID), nil
	}
	var px, py float64
	if rawX, rawY, ok := hasCoordArgs(args); ok {
		space := argutil.Str(args, "coord_space", "")
		var vw, vh float64
		if strings.EqualFold(strings.TrimSpace(space), "normalized") {
			vw, vh = c.cdpViewport(ctx, tid)
		}
		px, py, _, err = ResolveCoordinate(rawX, rawY, space, vw, vh)
		if err != nil {
			return nil, err
		}
	} else {
		vw, vh := c.cdpViewport(ctx, tid)
		px, py = vw/2, vh/2
	}
	_, target, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
		"type":   "mouseWheel",
		"x":      px,
		"y":      py,
		"deltaX": dx,
		"deltaY": dy,
	})
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{
		"ok":        true,
		"target_id": target.ID,
		"x":         px,
		"y":         py,
		"delta_x":   dx,
		"delta_y":   dy,
	}, projectID), nil
}

func (c *Client) callPressKey(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	key := strings.TrimSpace(argutil.Str(args, "key", ""))
	if key == "" {
		return nil, errors.New("key is required for press_key")
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	spec := mapCDPKey(key)
	downParams := map[string]any{"type": "rawKeyDown", "key": spec.Key}
	if spec.Code != "" {
		downParams["code"] = spec.Code
	}
	if spec.WindowsVirtualKeyCode != 0 {
		downParams["windowsVirtualKeyCode"] = spec.WindowsVirtualKeyCode
	}
	_, target, err := c.callSession(ctx, tid, "Input.dispatchKeyEvent", downParams)
	if err != nil {
		return nil, err
	}
	if spec.Text != "" {
		_, _, err = c.callSession(ctx, tid, "Input.dispatchKeyEvent", map[string]any{
			"type": "char",
			"text": spec.Text,
			"key":  spec.Key,
		})
		if err != nil {
			return nil, err
		}
	}
	upParams := map[string]any{"type": "keyUp", "key": spec.Key}
	if spec.Code != "" {
		upParams["code"] = spec.Code
	}
	if spec.WindowsVirtualKeyCode != 0 {
		upParams["windowsVirtualKeyCode"] = spec.WindowsVirtualKeyCode
	}
	if _, _, err := c.callSession(ctx, tid, "Input.dispatchKeyEvent", upParams); err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "key": spec.Key}, projectID), nil
}

func (c *Client) callHotkey(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	keys, err := parseHotkeyList(args)
	if err != nil {
		return nil, err
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	specs := make([]cdpKeySpec, 0, len(keys))
	modifiers := 0
	for _, k := range keys {
		s := mapCDPKey(k)
		modifiers |= s.ModifierBit
		specs = append(specs, s)
	}
	var target Target
	for _, s := range specs {
		params := map[string]any{"type": "rawKeyDown", "key": s.Key, "modifiers": modifiers}
		if s.Code != "" {
			params["code"] = s.Code
		}
		if s.WindowsVirtualKeyCode != 0 {
			params["windowsVirtualKeyCode"] = s.WindowsVirtualKeyCode
		}
		_, t, err := c.callSession(ctx, tid, "Input.dispatchKeyEvent", params)
		if err != nil {
			return nil, err
		}
		target = t
	}
	for i := len(specs) - 1; i >= 0; i-- {
		s := specs[i]
		params := map[string]any{"type": "keyUp", "key": s.Key, "modifiers": modifiers}
		if s.Code != "" {
			params["code"] = s.Code
		}
		if s.WindowsVirtualKeyCode != 0 {
			params["windowsVirtualKeyCode"] = s.WindowsVirtualKeyCode
		}
		if _, _, err := c.callSession(ctx, tid, "Input.dispatchKeyEvent", params); err != nil {
			return nil, err
		}
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "keys": keys}, projectID), nil
}

func (c *Client) callHistoryStep(ctx context.Context, targetID, projectID string, delta int) (any, error) {
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	dir := "back"
	if delta > 0 {
		dir = "forward"
	}
	hist, target, err := c.callSession(ctx, tid, "Page.getNavigationHistory", nil)
	if err == nil {
		curIdx := argutil.Int(hist, "currentIndex", -1, -1, 100000)
		if entries, ok := hist["entries"].([]any); ok && curIdx >= 0 {
			nextIdx := curIdx + delta
			if nextIdx >= 0 && nextIdx < len(entries) {
				if entry, ok := entries[nextIdx].(map[string]any); ok {
					entryID := argutil.Int(entry, "id", -1, -1, 1<<30)
					if entryID >= 0 {
						if _, _, navErr := c.callSession(ctx, tid, "Page.navigateToHistoryEntry", map[string]any{"entryId": entryID}); navErr == nil {
							return withProjectID(map[string]any{
								"ok":        true,
								"target_id": target.ID,
								"navigated": dir,
								"url":       argutil.Str(entry, "url", ""),
							}, projectID), nil
						}
					}
				}
			}
		}
	}
	expr := "(() => { window.history.back(); return true; })()"
	if delta > 0 {
		expr = "(() => { window.history.forward(); return true; })()"
	}
	_, target, err = c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "navigated": dir}, projectID), nil
}

func (c *Client) callHover(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	px, py, err := c.cdpResolvePoint(ctx, tid, args)
	if err != nil {
		return nil, err
	}
	_, target, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved",
		"x":    px,
		"y":    py,
	})
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "x": px, "y": py}, projectID), nil
}

func (c *Client) callDoubleClick(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	px, py, err := c.cdpResolvePoint(ctx, tid, args)
	if err != nil {
		return nil, err
	}
	target, err := c.cdpDispatchMouseClick(ctx, tid, px, py, "left", 2)
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "x": px, "y": py}, projectID), nil
}

func (c *Client) callRightClick(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	px, py, err := c.cdpResolvePoint(ctx, tid, args)
	if err != nil {
		return nil, err
	}
	target, err := c.cdpDispatchMouseClick(ctx, tid, px, py, "right", 1)
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{"ok": true, "target_id": target.ID, "x": px, "y": py}, projectID), nil
}

func (c *Client) callDragAndDrop(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	rawX, rawY, okStart := hasCoordArgs(args)
	rawEX, rawEY, okEnd := hasEndCoordArgs(args)
	if !okStart || !okEnd {
		return nil, errors.New("x, y, end_x, and end_y are required for drag_and_drop")
	}
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	tid, err := c.resolveTargetID(ctx, targetID, projectID)
	if err != nil {
		return nil, err
	}
	space := argutil.Str(args, "coord_space", "")
	var vw, vh float64
	if strings.EqualFold(strings.TrimSpace(space), "normalized") {
		vw, vh = c.cdpViewport(ctx, tid)
	}
	sx, sy, _, err := ResolveCoordinate(rawX, rawY, space, vw, vh)
	if err != nil {
		return nil, err
	}
	ex, ey, _, err := ResolveCoordinate(rawEX, rawEY, space, vw, vh)
	if err != nil {
		return nil, err
	}
	_, target, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved",
		"x":    sx,
		"y":    sy,
	})
	if err != nil {
		return nil, err
	}
	if _, _, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
		"type":       "mousePressed",
		"x":          sx,
		"y":          sy,
		"button":     "left",
		"buttons":    1,
		"clickCount": 1,
	}); err != nil {
		return nil, err
	}
	if _, _, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
		"type":    "mouseMoved",
		"x":       ex,
		"y":       ey,
		"button":  "left",
		"buttons": 1,
	}); err != nil {
		return nil, err
	}
	if _, _, err := c.callSession(ctx, tid, "Input.dispatchMouseEvent", map[string]any{
		"type":       "mouseReleased",
		"x":          ex,
		"y":          ey,
		"button":     "left",
		"buttons":    0,
		"clickCount": 1,
	}); err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{
		"ok":        true,
		"target_id": target.ID,
		"x":         sx,
		"y":         sy,
		"end_x":     ex,
		"end_y":     ey,
	}, projectID), nil
}

// --- Observation & optional inline screenshot helper ---

func (c *Client) attachObservation(ctx context.Context, backend, targetID, projectID string, res any, includeScreenshot bool) (any, error) {
	payload, ok := res.(map[string]any)
	if !ok {
		return res, nil
	}
	obs := c.fetchPageObservation(ctx, backend, targetID, projectID)
	if len(obs) > 0 {
		payload["observation"] = obs
		if u, ok := obs["url"].(string); ok && u != "" {
			if _, exists := payload["url"]; !exists {
				payload["url"] = u
			}
		}
		if t, ok := obs["title"].(string); ok && t != "" {
			if _, exists := payload["title"]; !exists {
				payload["title"] = t
			}
		}
	}
	if !includeScreenshot {
		return payload, nil
	}
	shotArgs := map[string]any{
		"action":       "screenshot",
		"inline_image": true,
	}
	if targetID != "" {
		shotArgs["target_id"] = targetID
	}
	if projectID != "" {
		shotArgs["project_id"] = projectID
	}
	if backend != "" {
		shotArgs["backend"] = backend
	}
	shotRes, err := c.Call(ctx, "browser_cdp", shotArgs)
	if err != nil {
		payload["screenshot_error"] = err.Error()
		return payload, nil
	}
	if sr, ok := shotRes.(ScreenshotResult); ok && sr.Data != "" {
		payload["screenshot_bytes"] = sr.Bytes
		return ObservedActionResult{
			Payload:  payload,
			MIMEType: sr.MIMEType,
			Data:     sr.Data,
		}, nil
	}
	return payload, nil
}

func (c *Client) fetchPageObservation(ctx context.Context, backend, targetID, projectID string) map[string]any {
	evalArgs := map[string]any{
		"action":     "eval",
		"expression": `({url: String((typeof location !== 'undefined' && location && location.href) ? location.href : ''), title: String(document.title || '')})`,
	}
	if targetID != "" {
		evalArgs["target_id"] = targetID
	}
	if projectID != "" {
		evalArgs["project_id"] = projectID
	}
	if backend != "" {
		evalArgs["backend"] = backend
	}
	evalCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, err := c.Call(evalCtx, "browser_cdp", evalArgs)
	if err != nil {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	// CDP returns {"result": {"result": {"value": {...}}}}; BiDi/Bridge return {"value": {...}}.
	var val any
	if v, has := m["value"]; has {
		val = v
	} else if r, has := m["result"]; has {
		if rm, ok := r.(map[string]any); ok {
			val = extractValue(rm)
		}
	}
	if vm, ok := val.(map[string]any); ok {
		obs := map[string]any{}
		if u := snapshotString(vm["url"]); u != "" {
			obs["url"] = u
		}
		if t := snapshotString(vm["title"]); t != "" {
			obs["title"] = t
		}
		if len(obs) > 0 {
			return obs
		}
	}
	return nil
}

// --- BiDi helpers for Computer Use parity ---

func (s *bidiSession) viewport(ctx context.Context, ctxID string) (float64, float64) {
	val, err := s.eval(ctx, ctxID, `({w: window.innerWidth || document.documentElement.clientWidth || 1280, h: window.innerHeight || document.documentElement.clientHeight || 720})`)
	if err != nil {
		return defaultViewportWidth, defaultViewportHeight
	}
	if m, ok := val.(map[string]any); ok {
		w := argutil.Float64(m, "w", defaultViewportWidth)
		h := argutil.Float64(m, "h", defaultViewportHeight)
		if w > 0 && h > 0 {
			return w, h
		}
	}
	return defaultViewportWidth, defaultViewportHeight
}

func (s *bidiSession) resolvePoint(ctx context.Context, ctxID string, args map[string]any) (int, int, error) {
	sel := strings.TrimSpace(argutil.Str(args, "selector", ""))
	if sel != "" {
		selJSON, _ := json.Marshal(sel)
		expr := fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) throw new Error('selector not found'); el.scrollIntoView({block:'center', inline:'center'}); const r = el.getBoundingClientRect(); return {x: r.left + r.width/2, y: r.top + r.height/2}; })()`, string(selJSON))
		val, err := s.eval(ctx, ctxID, expr)
		if err != nil {
			return 0, 0, err
		}
		m, ok := val.(map[string]any)
		if !ok {
			return 0, 0, fmt.Errorf("selector %q did not return coordinates", sel)
		}
		return int(math.Round(argutil.Float64(m, "x", 0))), int(math.Round(argutil.Float64(m, "y", 0))), nil
	}
	rawX, rawY, ok := hasCoordArgs(args)
	if !ok {
		return 0, 0, errors.New("selector or x/y coordinates are required")
	}
	space := argutil.Str(args, "coord_space", "")
	var vw, vh float64
	if strings.EqualFold(strings.TrimSpace(space), "normalized") {
		vw, vh = s.viewport(ctx, ctxID)
	}
	px, py, _, err := ResolveCoordinate(rawX, rawY, space, vw, vh)
	if err != nil {
		return 0, 0, err
	}
	return int(math.Round(px)), int(math.Round(py)), nil
}

func (s *bidiSession) performPointerActions(ctx context.Context, ctxID string, actions []map[string]any) error {
	return s.call(ctx, "input.performActions", map[string]any{
		"context": ctxID,
		"actions": []map[string]any{
			{
				"type":       "pointer",
				"id":         "mouse",
				"parameters": map[string]any{"pointerType": "mouse"},
				"actions":    actions,
			},
		},
	}, nil)
}

func (s *bidiSession) performKeyActions(ctx context.Context, ctxID string, actions []map[string]any) error {
	return s.call(ctx, "input.performActions", map[string]any{
		"context": ctxID,
		"actions": []map[string]any{
			{
				"type":    "key",
				"id":      "keyboard",
				"actions": actions,
			},
		},
	}, nil)
}
