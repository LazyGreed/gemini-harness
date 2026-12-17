package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

const (
	defaultAXMaxDepth = 12
	maxAXMaxDepth     = 64
	defaultAXMaxNodes = 250
	maxAXMaxNodes     = 2000
)

// AXSnapshotOptions configures AccessibilitySnapshot extraction and pruning.
type AXSnapshotOptions struct {
	TargetID        string
	ProjectID       string
	MaxDepth        int
	MaxNodes        int
	InteractiveOnly bool
}

// AXNode represents a pruned, actionable node in the Chrome Accessibility tree.
type AXNode struct {
	NodeID           string   `json:"node_id"`
	Role             string   `json:"role"`
	Name             string   `json:"name,omitempty"`
	Value            string   `json:"value,omitempty"`
	Description      string   `json:"description,omitempty"`
	Focusable        bool     `json:"focusable,omitempty"`
	Disabled         bool     `json:"disabled,omitempty"`
	Checked          string   `json:"checked,omitempty"`
	Expanded         *bool    `json:"expanded,omitempty"`
	BackendDOMNodeID int64    `json:"backend_dom_node_id,omitempty"`
	Children         []AXNode `json:"children,omitempty"`
}

// AXSnapshot holds the pruned semantic accessibility tree for a target page.
type AXSnapshot struct {
	TargetID      string   `json:"target_id"`
	Nodes         []AXNode `json:"nodes"`
	TotalRawNodes int      `json:"total_raw_nodes"`
	KeptNodes     int      `json:"kept_nodes"`
	Truncated     bool     `json:"truncated,omitempty"`
}

type rawAXValue struct {
	Type  string `json:"type"`
	Value any    `json:"value"`
}

type rawAXProperty struct {
	Name  string     `json:"name"`
	Value rawAXValue `json:"value"`
}

type rawAXNode struct {
	NodeID           string          `json:"nodeId"`
	Ignored          bool            `json:"ignored"`
	Role             *rawAXValue     `json:"role,omitempty"`
	Name             *rawAXValue     `json:"name,omitempty"`
	Description      *rawAXValue     `json:"description,omitempty"`
	Value            *rawAXValue     `json:"value,omitempty"`
	Properties       []rawAXProperty `json:"properties,omitempty"`
	ParentID         string          `json:"parentId,omitempty"`
	ChildIDs         []string        `json:"childIds,omitempty"`
	BackendDOMNodeID int64           `json:"backendDOMNodeId,omitempty"`
}

var interactiveAXRoles = map[string]bool{
	"button":           true,
	"checkbox":         true,
	"combobox":         true,
	"link":             true,
	"listbox":          true,
	"menu":             true,
	"menuitem":         true,
	"menuitemcheckbox": true,
	"menuitemradio":    true,
	"option":           true,
	"radio":            true,
	"searchbox":        true,
	"slider":           true,
	"spinbutton":       true,
	"switch":           true,
	"tab":              true,
	"textbox":          true,
	"treeitem":         true,
}

var noiseAXRoles = map[string]bool{
	"":              true,
	"none":          true,
	"generic":       true,
	"InlineTextBox": true,
	"LineBreak":     true,
	"presentation":  true,
}

// AccessibilitySnapshot calls CDP Accessibility.getFullAXTree and returns a
// pruned, depth- and node-bounded semantic accessibility tree.
func (c *Client) AccessibilitySnapshot(ctx context.Context, opts AXSnapshotOptions) (AXSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return AXSnapshot{}, err
	}
	maxDepth := clampInt(opts.MaxDepth, defaultAXMaxDepth, 1, maxAXMaxDepth)
	maxNodes := clampInt(opts.MaxNodes, defaultAXMaxNodes, 1, maxAXMaxNodes)

	tid, err := c.resolveTargetID(ctx, strings.TrimSpace(opts.TargetID), strings.TrimSpace(opts.ProjectID))
	if err != nil {
		return AXSnapshot{}, fmt.Errorf("accessibility snapshot resolve target: %w", err)
	}

	// Best-effort domain enable.
	enCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	_, _, _ = c.callSession(enCtx, tid, "Accessibility.enable", nil)
	cancel()

	res, target, err := c.callSession(ctx, tid, "Accessibility.getFullAXTree", map[string]any{
		"depth": maxDepth,
	})
	if err != nil {
		return AXSnapshot{}, fmt.Errorf("accessibility getFullAXTree: %w", err)
	}

	rawNodes, err := decodeRawAXNodes(res)
	if err != nil {
		return AXSnapshot{}, fmt.Errorf("accessibility decode nodes: %w", err)
	}

	nodes, kept, truncated := buildPrunedAXTree(rawNodes, maxDepth, maxNodes, opts.InteractiveOnly)
	return AXSnapshot{
		TargetID:      target.ID,
		Nodes:         nodes,
		TotalRawNodes: len(rawNodes),
		KeptNodes:     kept,
		Truncated:     truncated,
	}, nil
}

func (c *Client) callAccessibilitySnapshot(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	opts := AXSnapshotOptions{
		TargetID:        targetID,
		ProjectID:       projectID,
		MaxDepth:        argutil.Int(args, "max_depth", defaultAXMaxDepth, 1, maxAXMaxDepth),
		MaxNodes:        argutil.Int(args, "max_nodes", defaultAXMaxNodes, 1, maxAXMaxNodes),
		InteractiveOnly: argutil.Bool(args, "interactive_only", false),
	}
	snap, err := c.AccessibilitySnapshot(ctx, opts)
	if err != nil {
		return nil, err
	}
	var texts []string
	collectAXTexts(snap.Nodes, &texts)
	notice := InspectUntrustedText("accessibility_snapshot", texts...)
	return withProjectID(map[string]any{
		"ok":            true,
		"snapshot":      snap,
		"content_trust": notice,
	}, projectID), nil
}

func decodeRawAXNodes(res map[string]any) ([]rawAXNode, error) {
	rawList, ok := res["nodes"]
	if !ok || rawList == nil {
		return nil, nil
	}
	b, err := json.Marshal(rawList)
	if err != nil {
		return nil, err
	}
	var nodes []rawAXNode
	if err := json.Unmarshal(b, &nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

func buildPrunedAXTree(rawNodes []rawAXNode, maxDepth, maxNodes int, interactiveOnly bool) ([]AXNode, int, bool) {
	if len(rawNodes) == 0 {
		return []AXNode{}, 0, false
	}

	byID := make(map[string]rawAXNode, len(rawNodes))
	hasParent := make(map[string]bool, len(rawNodes))
	order := make([]string, 0, len(rawNodes))
	for _, n := range rawNodes {
		byID[n.NodeID] = n
		order = append(order, n.NodeID)
		for _, cid := range n.ChildIDs {
			hasParent[cid] = true
		}
		if n.ParentID != "" {
			hasParent[n.NodeID] = true
		}
	}

	roots := make([]string, 0, 1)
	for _, id := range order {
		if !hasParent[id] {
			roots = append(roots, id)
		}
	}
	if len(roots) == 0 {
		roots = append(roots, rawNodes[0].NodeID)
	}

	kept := 0
	truncated := false
	visited := make(map[string]bool, len(rawNodes))

	var walk func(id string, depth int) []AXNode
	walk = func(id string, depth int) []AXNode {
		if visited[id] {
			return nil
		}
		visited[id] = true

		rn, ok := byID[id]
		if !ok {
			return nil
		}
		if depth > maxDepth {
			truncated = true
			return nil
		}

		node, keep := convertAXNode(rn, interactiveOnly)
		if keep {
			if kept >= maxNodes {
				truncated = true
				return nil
			}
			kept++
			if len(rn.ChildIDs) > 0 {
				if depth == maxDepth {
					truncated = true
				} else {
					for _, cid := range rn.ChildIDs {
						if kept >= maxNodes {
							truncated = true
							break
						}
						node.Children = append(node.Children, walk(cid, depth+1)...)
					}
				}
			}
			return []AXNode{node}
		}

		// Hoist children of pruned/ignored wrapper nodes without increasing semantic depth.
		var hoisted []AXNode
		for _, cid := range rn.ChildIDs {
			if kept >= maxNodes {
				truncated = true
				break
			}
			hoisted = append(hoisted, walk(cid, depth)...)
		}
		return hoisted
	}

	out := make([]AXNode, 0)
	for _, rid := range roots {
		if kept >= maxNodes {
			truncated = true
			break
		}
		out = append(out, walk(rid, 0)...)
	}
	return out, kept, truncated
}

func convertAXNode(rn rawAXNode, interactiveOnly bool) (AXNode, bool) {
	if rn.Ignored {
		return AXNode{}, false
	}

	role := axValString(rn.Role)
	name := strings.TrimSpace(axValString(rn.Name))
	value := strings.TrimSpace(axValString(rn.Value))
	desc := strings.TrimSpace(axValString(rn.Description))

	var focusable, disabled bool
	var checked string
	var expanded *bool
	for _, prop := range rn.Properties {
		switch prop.Name {
		case "focusable":
			focusable = axValBool(prop.Value)
		case "disabled":
			disabled = axValBool(prop.Value)
		case "checked":
			checked = axValString(&prop.Value)
		case "expanded":
			b := axValBool(prop.Value)
			expanded = &b
		}
	}

	isInteractive := focusable || interactiveAXRoles[role]
	if interactiveOnly && !isInteractive {
		return AXNode{}, false
	}
	if noiseAXRoles[role] && !isInteractive && name == "" && value == "" {
		return AXNode{}, false
	}
	if role == "StaticText" && name == "" && value == "" {
		return AXNode{}, false
	}

	return AXNode{
		NodeID:           rn.NodeID,
		Role:             role,
		Name:             name,
		Value:            value,
		Description:      desc,
		Focusable:        focusable,
		Disabled:         disabled,
		Checked:          checked,
		Expanded:         expanded,
		BackendDOMNodeID: rn.BackendDOMNodeID,
	}, true
}

func axValString(v *rawAXValue) string {
	if v == nil || v.Value == nil {
		return ""
	}
	switch s := v.Value.(type) {
	case string:
		return s
	default:
		return fmt.Sprint(s)
	}
}

func axValBool(v rawAXValue) bool {
	if b, ok := v.Value.(bool); ok {
		return b
	}
	return false
}

func clampInt(val, def, lo, hi int) int {
	if val <= 0 {
		val = def
	}
	if val < lo {
		return lo
	}
	if val > hi {
		return hi
	}
	return val
}
