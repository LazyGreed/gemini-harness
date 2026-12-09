package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

// Viewport defines a target device viewport for responsive verification.
type Viewport struct {
	Name              string  `json:"name"`
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"device_scale_factor,omitempty"`
	Mobile            bool    `json:"mobile,omitempty"`
}

// DefaultResponsiveViewports returns the standard mobile, tablet, and desktop presets.
func DefaultResponsiveViewports() []Viewport {
	return []Viewport{
		{Name: "mobile", Width: 375, Height: 812, DeviceScaleFactor: 2, Mobile: true},
		{Name: "tablet", Width: 768, Height: 1024, DeviceScaleFactor: 2, Mobile: true},
		{Name: "desktop", Width: 1440, Height: 900, DeviceScaleFactor: 1, Mobile: false},
	}
}

// ClippedElement describes a visible DOM element overflowing or clipped at a viewport.
type ClippedElement struct {
	Tag           string  `json:"tag"`
	ID            string  `json:"id,omitempty"`
	Class         string  `json:"class,omitempty"`
	Text          string  `json:"text,omitempty"`
	OverflowX     float64 `json:"overflow_x"`
	RectRight     float64 `json:"rect_right"`
	ViewportWidth float64 `json:"viewport_width"`
}

// ViewportReport holds the responsive layout and console diagnostics for one viewport.
type ViewportReport struct {
	Viewport           Viewport            `json:"viewport"`
	Passed             bool                `json:"passed"`
	HorizontalOverflow bool                `json:"horizontal_overflow"`
	ScrollWidth        int                 `json:"scroll_width"`
	ClientWidth        int                 `json:"client_width"`
	ClippedElements    []ClippedElement    `json:"clipped_elements,omitempty"`
	ConsoleErrors      []ConsoleErrorEntry `json:"console_errors,omitempty"`
}

// ResponsiveVerifyOptions configures Client.ResponsiveVerify.
type ResponsiveVerifyOptions struct {
	TargetID  string
	ProjectID string
}

// ResponsiveVerifyResult aggregates layout and console verification across viewports.
type ResponsiveVerifyResult struct {
	TargetID  string           `json:"target_id"`
	Passed    bool             `json:"passed"`
	Viewports []ViewportReport `json:"viewports"`
}

const responsiveAuditScript = `(() => {
  const docEl = document.documentElement;
  const vw = window.innerWidth || (docEl ? docEl.clientWidth : 0);
  const scrollWidth = docEl ? Math.ceil(docEl.scrollWidth) : 0;
  const clientWidth = docEl ? Math.ceil(docEl.clientWidth) : vw;
  const horizontalOverflow = scrollWidth > clientWidth + 1;
  const clipped = [];
  const all = document.querySelectorAll('body *');
  for (let i = 0; i < all.length && clipped.length < 25; i++) {
    const el = all[i];
    const style = window.getComputedStyle ? window.getComputedStyle(el) : null;
    if (style && (style.display === 'none' || style.visibility === 'hidden')) continue;
    const rect = el.getBoundingClientRect ? el.getBoundingClientRect() : null;
    if (!rect || rect.width === 0 || rect.height === 0) continue;
    const rightOverflow = rect.right - vw;
    const selfClipped = style && (style.overflowX === 'hidden' || style.overflowX === 'clip') && (el.scrollWidth - el.clientWidth > 1);
    if (rightOverflow > 1 || selfClipped) {
      const ov = rightOverflow > 1 ? rightOverflow : (el.scrollWidth - el.clientWidth);
      clipped.push({
        tag: (el.tagName || '').toLowerCase(),
        id: el.id || '',
        class: typeof el.className === 'string' ? el.className.trim().slice(0, 80) : '',
        text: (el.innerText || '').replace(/\s+/g, ' ').trim().slice(0, 80),
        overflow_x: Math.round(ov * 100) / 100,
        rect_right: Math.round(rect.right * 100) / 100,
        viewport_width: vw
      });
    }
  }
  return {
    horizontal_overflow: horizontalOverflow,
    scroll_width: scrollWidth,
    client_width: clientWidth,
    clipped_elements: clipped
  };
})()`

// ResponsiveVerify resizes the target across each viewport using Emulation.setDeviceMetricsOverride
// and evaluates horizontal overflow, clipped elements, and console errors per viewport.
func (c *Client) ResponsiveVerify(ctx context.Context, viewports []Viewport, opts ...ResponsiveVerifyOptions) (ResponsiveVerifyResult, error) {
	if err := ctx.Err(); err != nil {
		return ResponsiveVerifyResult{}, err
	}
	if len(viewports) == 0 {
		viewports = DefaultResponsiveViewports()
	}
	normalized := make([]Viewport, len(viewports))
	for i, vp := range viewports {
		if vp.Width <= 0 || vp.Height <= 0 {
			return ResponsiveVerifyResult{}, fmt.Errorf("responsive verify: viewport %q must have positive width and height", vp.Name)
		}
		if vp.DeviceScaleFactor <= 0 {
			vp.DeviceScaleFactor = 1
		}
		if strings.TrimSpace(vp.Name) == "" {
			vp.Name = fmt.Sprintf("%dx%d", vp.Width, vp.Height)
		}
		normalized[i] = vp
	}

	var opt ResponsiveVerifyOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	tid, err := c.resolveTargetID(ctx, strings.TrimSpace(opt.TargetID), strings.TrimSpace(opt.ProjectID))
	if err != nil {
		return ResponsiveVerifyResult{}, fmt.Errorf("responsive verify resolve target: %w", err)
	}
	sess, target, err := c.sessionFor(ctx, tid)
	if err != nil {
		return ResponsiveVerifyResult{}, fmt.Errorf("responsive verify session: %w", err)
	}

	// Best-effort clear emulation override when finished.
	defer func() {
		clearCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, _ = sess.call(clearCtx, "Emulation.clearDeviceMetricsOverride", nil)
		cancel()
	}()

	reports := make([]ViewportReport, 0, len(normalized))
	allPassed := true

	for _, vp := range normalized {
		if err := ctx.Err(); err != nil {
			return ResponsiveVerifyResult{}, err
		}
		errCursor := sess.consoleErrorCursor()

		if _, err := sess.call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width":             vp.Width,
			"height":            vp.Height,
			"deviceScaleFactor": vp.DeviceScaleFactor,
			"mobile":            vp.Mobile,
		}); err != nil {
			return ResponsiveVerifyResult{}, fmt.Errorf("responsive verify viewport %q resize: %w", vp.Name, err)
		}

		evalRes, err := sess.call(ctx, "Runtime.evaluate", map[string]any{
			"expression":    responsiveAuditScript,
			"returnByValue": true,
		})
		if err != nil {
			return ResponsiveVerifyResult{}, fmt.Errorf("responsive verify viewport %q evaluate: %w", vp.Name, err)
		}

		var audit struct {
			HorizontalOverflow bool             `json:"horizontal_overflow"`
			ScrollWidth        int              `json:"scroll_width"`
			ClientWidth        int              `json:"client_width"`
			ClippedElements    []ClippedElement `json:"clipped_elements"`
		}
		rawVal, err := json.Marshal(extractValue(evalRes))
		if err != nil {
			return ResponsiveVerifyResult{}, fmt.Errorf("responsive verify viewport %q marshal: %w", vp.Name, err)
		}
		if err := json.Unmarshal(rawVal, &audit); err != nil {
			return ResponsiveVerifyResult{}, fmt.Errorf("responsive verify viewport %q unmarshal: %w", vp.Name, err)
		}

		errs := sess.consoleErrorsSince(errCursor, false)
		passed := !audit.HorizontalOverflow && len(audit.ClippedElements) == 0 && len(errs) == 0
		if !passed {
			allPassed = false
		}
		reports = append(reports, ViewportReport{
			Viewport:           vp,
			Passed:             passed,
			HorizontalOverflow: audit.HorizontalOverflow,
			ScrollWidth:        audit.ScrollWidth,
			ClientWidth:        audit.ClientWidth,
			ClippedElements:    audit.ClippedElements,
			ConsoleErrors:      errs,
		})
	}

	return ResponsiveVerifyResult{
		TargetID:  target.ID,
		Passed:    allPassed,
		Viewports: reports,
	}, nil
}

func (c *Client) callResponsiveVerify(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	viewports, err := parseViewportsArg(args["viewports"])
	if err != nil {
		return nil, err
	}
	res, err := c.ResponsiveVerify(ctx, viewports, ResponsiveVerifyOptions{
		TargetID:  targetID,
		ProjectID: projectID,
	})
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{
		"ok":        true,
		"target_id": res.TargetID,
		"passed":    res.Passed,
		"viewports": res.Viewports,
	}, projectID), nil
}

func parseViewportsArg(raw any) ([]Viewport, error) {
	if raw == nil {
		return nil, nil
	}
	if vps, ok := raw.([]Viewport); ok {
		return vps, nil
	}
	presets := make(map[string]Viewport, 3)
	for _, vp := range DefaultResponsiveViewports() {
		presets[vp.Name] = vp
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errors.New("viewports must be an array of viewport objects or preset names")
	}
	out := make([]Viewport, 0, len(list))
	for _, item := range list {
		switch v := item.(type) {
		case string:
			vp, found := presets[strings.ToLower(strings.TrimSpace(v))]
			if !found {
				return nil, fmt.Errorf("unknown viewport preset %q", v)
			}
			out = append(out, vp)
		case map[string]any:
			vp := Viewport{
				Name:              argutil.Str(v, "name", ""),
				Width:             argutil.Int(v, "width", 0, 0, 16384),
				Height:            argutil.Int(v, "height", 0, 0, 16384),
				DeviceScaleFactor: argutil.Float64(v, "device_scale_factor", 1),
				Mobile:            argutil.Bool(v, "mobile", false),
			}
			out = append(out, vp)
		default:
			return nil, fmt.Errorf("unsupported viewport entry type %T", item)
		}
	}
	return out, nil
}
