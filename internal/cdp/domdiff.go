package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

const (
	defaultDOMMaxDepth = 16
	maxDOMMaxDepth     = 64
	defaultDOMMaxNodes = 500
	maxDOMMaxNodes     = 4000
)

// DOMSnapshotOptions configures CaptureDOMSnapshot.
type DOMSnapshotOptions struct {
	TargetID  string
	ProjectID string
	MaxDepth  int
	MaxNodes  int
}

// DOMNode represents a single normalized element in a structural DOM snapshot.
type DOMNode struct {
	Path       string            `json:"path,omitempty"`
	Tag        string            `json:"tag"`
	ID         string            `json:"id,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Text       string            `json:"text,omitempty"`
	Children   []DOMNode         `json:"children,omitempty"`
}

// DOMSnapshot captures a bounded structural representation of a page's DOM.
type DOMSnapshot struct {
	TargetID   string    `json:"target_id,omitempty"`
	URL        string    `json:"url,omitempty"`
	Title      string    `json:"title,omitempty"`
	CapturedAt time.Time `json:"captured_at"`
	Root       *DOMNode  `json:"root,omitempty"`
	NodeCount  int       `json:"node_count"`
	Truncated  bool      `json:"truncated,omitempty"`
}

// DOMDiffKind classifies a structural DOM difference between two snapshots.
type DOMDiffKind string

const (
	DOMDiffAdded       DOMDiffKind = "added"
	DOMDiffRemoved     DOMDiffKind = "removed"
	DOMDiffAttrChanged DOMDiffKind = "attr_changed"
	DOMDiffTextChanged DOMDiffKind = "text_changed"
)

// DOMChange records a single deterministic difference between two DOM snapshots.
type DOMChange struct {
	Kind      DOMDiffKind `json:"kind"`
	Path      string      `json:"path"`
	Tag       string      `json:"tag,omitempty"`
	Attribute string      `json:"attribute,omitempty"`
	Before    string      `json:"before,omitempty"`
	After     string      `json:"after,omitempty"`
}

// DOMDiffResult summarizes all structural differences between two DOM snapshots.
type DOMDiffResult struct {
	Changed     bool        `json:"changed"`
	Added       int         `json:"added"`
	Removed     int         `json:"removed"`
	AttrChanged int         `json:"attr_changed"`
	TextChanged int         `json:"text_changed"`
	Changes     []DOMChange `json:"changes"`
}

// CaptureDOMSnapshot evaluates a bounded structural DOM snapshot on the active target.
func (c *Client) CaptureDOMSnapshot(ctx context.Context, opts ...DOMSnapshotOptions) (DOMSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return DOMSnapshot{}, err
	}
	var opt DOMSnapshotOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	maxDepth := clampInt(opt.MaxDepth, defaultDOMMaxDepth, 1, maxDOMMaxDepth)
	maxNodes := clampInt(opt.MaxNodes, defaultDOMMaxNodes, 1, maxDOMMaxNodes)

	tid, err := c.resolveTargetID(ctx, strings.TrimSpace(opt.TargetID), strings.TrimSpace(opt.ProjectID))
	if err != nil {
		return DOMSnapshot{}, fmt.Errorf("capture dom snapshot resolve target: %w", err)
	}

	script := fmt.Sprintf(`(() => {
  const maxDepth = %d;
  const maxNodes = %d;
  let count = 0;
  let truncated = false;
  const clip = (s, n) => (s || '').replace(/\s+/g, ' ').trim().slice(0, n);
  const directText = (el) => {
    let out = '';
    for (const n of el.childNodes) {
      if (n.nodeType === 3) out += ' ' + n.nodeValue;
    }
    return clip(out, 200);
  };
  const walk = (el, depth) => {
    if (!el || el.nodeType !== 1) return null;
    if (count >= maxNodes || depth > maxDepth) { truncated = true; return null; }
    count++;
    const attrs = {};
    if (el.attributes) {
      for (const a of el.attributes) {
        if (a.name !== 'id') attrs[a.name] = clip(a.value, 200);
      }
    }
    const children = [];
    if (depth < maxDepth) {
      for (const ch of el.children) {
        if (count >= maxNodes) { truncated = true; break; }
        const childNode = walk(ch, depth + 1);
        if (childNode) children.push(childNode);
      }
    } else if (el.children && el.children.length > 0) {
      truncated = true;
    }
    return {
      tag: (el.tagName || '').toLowerCase(),
      id: el.id || '',
      attributes: attrs,
      text: directText(el),
      children
    };
  };
  const rootEl = document.body || document.documentElement;
  return {
    url: location.href,
    title: document.title,
    root: walk(rootEl, 0),
    node_count: count,
    truncated
  };
})()`, maxDepth, maxNodes)

	res, target, err := c.callSession(ctx, tid, "Runtime.evaluate", map[string]any{
		"expression":    script,
		"returnByValue": true,
	})
	if err != nil {
		return DOMSnapshot{}, fmt.Errorf("capture dom snapshot evaluate: %w", err)
	}

	val := extractValue(res)
	raw, err := json.Marshal(val)
	if err != nil {
		return DOMSnapshot{}, fmt.Errorf("capture dom snapshot marshal: %w", err)
	}
	var snap DOMSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return DOMSnapshot{}, fmt.Errorf("capture dom snapshot unmarshal: %w", err)
	}
	snap.TargetID = target.ID
	snap.CapturedAt = time.Now().UTC()
	if snap.Root != nil {
		assignDOMPaths(snap.Root, "")
		if snap.NodeCount == 0 {
			snap.NodeCount = countDOMNodes(snap.Root)
		}
	}
	return snap, nil
}

// DOMDiff computes a deterministic structural diff between two DOM snapshots.
func (c *Client) DOMDiff(ctx context.Context, before, after DOMSnapshot) (DOMDiffResult, error) {
	if err := ctx.Err(); err != nil {
		return DOMDiffResult{}, err
	}
	return DiffDOMSnapshots(before, after), nil
}

// DiffDOMSnapshots compares two DOMSnapshot trees deterministically.
func DiffDOMSnapshots(before, after DOMSnapshot) DOMDiffResult {
	var changes []DOMChange
	switch {
	case before.Root == nil && after.Root == nil:
		return DOMDiffResult{Changes: []DOMChange{}}
	case before.Root == nil && after.Root != nil:
		collectSubtreeChange(after.Root, "", DOMDiffAdded, &changes)
	case before.Root != nil && after.Root == nil:
		collectSubtreeChange(before.Root, "", DOMDiffRemoved, &changes)
	default:
		bRoot := cloneDOMNode(*before.Root)
		aRoot := cloneDOMNode(*after.Root)
		assignDOMPaths(&bRoot, "")
		assignDOMPaths(&aRoot, "")
		if bRoot.Path != aRoot.Path {
			collectSubtreeChange(&bRoot, "", DOMDiffRemoved, &changes)
			collectSubtreeChange(&aRoot, "", DOMDiffAdded, &changes)
		} else {
			diffDOMNode(&bRoot, &aRoot, &changes)
		}
	}

	slices.SortFunc(changes, func(a, b DOMChange) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if c := strings.Compare(string(a.Kind), string(b.Kind)); c != 0 {
			return c
		}
		return strings.Compare(a.Attribute, b.Attribute)
	})

	res := DOMDiffResult{
		Changed: len(changes) > 0,
		Changes: changes,
	}
	if res.Changes == nil {
		res.Changes = []DOMChange{}
	}
	for _, ch := range changes {
		switch ch.Kind {
		case DOMDiffAdded:
			res.Added++
		case DOMDiffRemoved:
			res.Removed++
		case DOMDiffAttrChanged:
			res.AttrChanged++
		case DOMDiffTextChanged:
			res.TextChanged++
		}
	}
	return res
}

func (c *Client) callCaptureDOMSnapshot(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	opts := DOMSnapshotOptions{
		TargetID:  targetID,
		ProjectID: projectID,
		MaxDepth:  argutil.Int(args, "max_depth", defaultDOMMaxDepth, 1, maxDOMMaxDepth),
		MaxNodes:  argutil.Int(args, "max_nodes", defaultDOMMaxNodes, 1, maxDOMMaxNodes),
	}
	snap, err := c.CaptureDOMSnapshot(ctx, opts)
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{
		"ok":        true,
		"target_id": snap.TargetID,
		"snapshot":  snap,
	}, projectID), nil
}

func (c *Client) callDOMDiff(ctx context.Context, targetID, projectID string, args map[string]any) (any, error) {
	beforeRaw, ok := args["before"]
	if !ok || beforeRaw == nil {
		return nil, errors.New("before snapshot is required for dom_diff")
	}
	before, err := decodeDOMSnapshotArg(beforeRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid before snapshot: %w", err)
	}

	var after DOMSnapshot
	if afterRaw, hasAfter := args["after"]; hasAfter && afterRaw != nil {
		after, err = decodeDOMSnapshotArg(afterRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid after snapshot: %w", err)
		}
	} else {
		after, err = c.CaptureDOMSnapshot(ctx, DOMSnapshotOptions{
			TargetID:  targetID,
			ProjectID: projectID,
			MaxDepth:  argutil.Int(args, "max_depth", defaultDOMMaxDepth, 1, maxDOMMaxDepth),
			MaxNodes:  argutil.Int(args, "max_nodes", defaultDOMMaxNodes, 1, maxDOMMaxNodes),
		})
		if err != nil {
			return nil, err
		}
	}

	diff, err := c.DOMDiff(ctx, before, after)
	if err != nil {
		return nil, err
	}
	return withProjectID(map[string]any{
		"ok":   true,
		"diff": diff,
	}, projectID), nil
}

func decodeDOMSnapshotArg(raw any) (DOMSnapshot, error) {
	if snap, ok := raw.(DOMSnapshot); ok {
		return snap, nil
	}
	if snapPtr, ok := raw.(*DOMSnapshot); ok && snapPtr != nil {
		return *snapPtr, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return DOMSnapshot{}, err
	}
	var snap DOMSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return DOMSnapshot{}, err
	}
	return snap, nil
}

func assignDOMPaths(node *DOMNode, parentPath string) {
	if node == nil {
		return
	}
	tag := strings.ToLower(strings.TrimSpace(node.Tag))
	if tag == "" {
		tag = "node"
	}
	node.Tag = tag
	if parentPath == "" {
		if node.ID != "" {
			node.Path = tag + "#" + node.ID
		} else {
			node.Path = tag
		}
	}
	tagCounts := make(map[string]int)
	for i := range node.Children {
		ch := &node.Children[i]
		chTag := strings.ToLower(strings.TrimSpace(ch.Tag))
		if chTag == "" {
			chTag = "node"
		}
		ch.Tag = chTag
		var seg string
		if ch.ID != "" {
			seg = chTag + "#" + ch.ID
		} else {
			idx := tagCounts[chTag]
			tagCounts[chTag] = idx + 1
			seg = fmt.Sprintf("%s[%d]", chTag, idx)
		}
		ch.Path = node.Path + "/" + seg
		assignDOMPaths(ch, node.Path)
	}
}

func diffDOMNode(before, after *DOMNode, changes *[]DOMChange) {
	if before.Text != after.Text {
		*changes = append(*changes, DOMChange{
			Kind:   DOMDiffTextChanged,
			Path:   after.Path,
			Tag:    after.Tag,
			Before: before.Text,
			After:  after.Text,
		})
	}

	attrKeys := make(map[string]bool, len(before.Attributes)+len(after.Attributes))
	for k := range before.Attributes {
		attrKeys[k] = true
	}
	for k := range after.Attributes {
		attrKeys[k] = true
	}
	sortedAttrs := make([]string, 0, len(attrKeys))
	for k := range attrKeys {
		sortedAttrs = append(sortedAttrs, k)
	}
	slices.Sort(sortedAttrs)
	for _, k := range sortedAttrs {
		bv, bOK := before.Attributes[k]
		av, aOK := after.Attributes[k]
		if !bOK || !aOK || bv != av {
			*changes = append(*changes, DOMChange{
				Kind:      DOMDiffAttrChanged,
				Path:      after.Path,
				Tag:       after.Tag,
				Attribute: k,
				Before:    bv,
				After:     av,
			})
		}
	}

	beforeChildren := make(map[string]*DOMNode, len(before.Children))
	for i := range before.Children {
		ch := &before.Children[i]
		beforeChildren[ch.Path] = ch
	}
	afterChildren := make(map[string]*DOMNode, len(after.Children))
	for i := range after.Children {
		ch := &after.Children[i]
		afterChildren[ch.Path] = ch
	}

	for _, bCh := range before.Children {
		if aCh, ok := afterChildren[bCh.Path]; ok {
			bCopy := bCh
			diffDOMNode(&bCopy, aCh, changes)
		} else {
			*changes = append(*changes, DOMChange{
				Kind:   DOMDiffRemoved,
				Path:   bCh.Path,
				Tag:    bCh.Tag,
				Before: bCh.Text,
			})
		}
	}
	for _, aCh := range after.Children {
		if _, ok := beforeChildren[aCh.Path]; !ok {
			*changes = append(*changes, DOMChange{
				Kind:  DOMDiffAdded,
				Path:  aCh.Path,
				Tag:   aCh.Tag,
				After: aCh.Text,
			})
		}
	}
}

func collectSubtreeChange(node *DOMNode, parentPath string, kind DOMDiffKind, changes *[]DOMChange) {
	if node == nil {
		return
	}
	cp := cloneDOMNode(*node)
	assignDOMPaths(&cp, parentPath)
	ch := DOMChange{
		Kind: kind,
		Path: cp.Path,
		Tag:  cp.Tag,
	}
	if kind == DOMDiffAdded {
		ch.After = cp.Text
	} else {
		ch.Before = cp.Text
	}
	*changes = append(*changes, ch)
}

func cloneDOMNode(n DOMNode) DOMNode {
	cp := n
	if len(n.Attributes) > 0 {
		cp.Attributes = make(map[string]string, len(n.Attributes))
		for k, v := range n.Attributes {
			cp.Attributes[k] = v
		}
	}
	if len(n.Children) > 0 {
		cp.Children = make([]DOMNode, len(n.Children))
		for i, ch := range n.Children {
			cp.Children[i] = cloneDOMNode(ch)
		}
	}
	return cp
}

func countDOMNodes(n *DOMNode) int {
	if n == nil {
		return 0
	}
	total := 1
	for i := range n.Children {
		total += countDOMNodes(&n.Children[i])
	}
	return total
}
