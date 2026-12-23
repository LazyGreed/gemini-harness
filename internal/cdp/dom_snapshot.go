package cdp

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

const (
	defaultDOMSnapshotMaxChars = 8000
	minDOMSnapshotMaxChars     = 500
	maxDOMSnapshotMaxChars     = 32000
)

// DOMSnapshotControl represents an interactive form or button control in a dom_snapshot.
type DOMSnapshotControl struct {
	Tag  string `json:"tag"`
	Type string `json:"type"`
	Name string `json:"name"`
	ID   string `json:"id"`
	Text string `json:"text"`
}

// DOMSnapshotHeading represents a heading element in a dom_snapshot.
type DOMSnapshotHeading struct {
	Tag  string `json:"tag"`
	Text string `json:"text"`
}

// DOMSnapshotLink represents an anchor link in a dom_snapshot.
type DOMSnapshotLink struct {
	Text string `json:"text"`
	Href string `json:"href"`
}

// PageDOMSnapshot is the unified dom_snapshot payload returned across CDP, BiDi, and Bridge.
type PageDOMSnapshot struct {
	Title    string               `json:"title"`
	URL      string               `json:"url"`
	Text     string               `json:"text"`
	Controls []DOMSnapshotControl `json:"controls"`
	Headings []DOMSnapshotHeading `json:"headings"`
	Links    []DOMSnapshotLink    `json:"links"`
}

const (
	domSnapshotScriptPrefix = `(() => {
  const clip = (s, n) => String(s == null ? '' : s).replace(/\s+/g, ' ').trim().slice(0, n);
  const sel = `
	domSnapshotScriptMiddle = `;
  const title = String(document.title || '');
  const url = String((typeof location !== 'undefined' && location && location.href) ? location.href : '');
  const root = sel ? document.querySelector(sel) : document;
  if (!root) {
    return { title, url, text: '', controls: [], headings: [], links: [] };
  }
  const headings = [...root.querySelectorAll('h1,h2,h3')].slice(0, 20).map(e => ({
    tag: String(e.tagName || ''),
    text: clip(e.innerText || e.textContent, 120)
  }));
  const links = [...root.querySelectorAll('a[href]')].slice(0, 30).map(e => ({
    text: clip(e.innerText || e.textContent, 80),
    href: String(e.getAttribute('href') || '')
  }));
  const controls = [...root.querySelectorAll('button,input,select,textarea')].slice(0, 30).map(e => ({
    tag: String(e.tagName || ''),
    type: String(e.type || ''),
    name: String(e.name || ''),
    id: String(e.id || ''),
    text: clip(e.innerText || e.textContent || e.placeholder || e.value, 80)
  }));
  const textRoot = sel ? root : (document.body || document.documentElement);
  const text = clip(textRoot ? (textRoot.innerText || textRoot.textContent) : '', `
	domSnapshotScriptSuffix = `);
  return { title, url, text, controls, headings, links };
})()`
)

func domSnapshotMaxChars(args map[string]any) int {
	return argutil.Int(args, "max_chars", defaultDOMSnapshotMaxChars, minDOMSnapshotMaxChars, maxDOMSnapshotMaxChars)
}

// BuildDOMSnapshotScript builds the JS evaluation script for dom_snapshot with clamped maxChars.
func BuildDOMSnapshotScript(selector string, maxChars int) string {
	return buildDOMSnapshotScript(selector, maxChars)
}

func buildDOMSnapshotScript(selector string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = defaultDOMSnapshotMaxChars
	}
	if maxChars < minDOMSnapshotMaxChars {
		maxChars = minDOMSnapshotMaxChars
	}
	if maxChars > maxDOMSnapshotMaxChars {
		maxChars = maxDOMSnapshotMaxChars
	}
	selJSON, _ := json.Marshal(strings.TrimSpace(selector))
	var b strings.Builder
	b.Grow(len(domSnapshotScriptPrefix) + len(selJSON) + len(domSnapshotScriptMiddle) + 8 + len(domSnapshotScriptSuffix))
	b.WriteString(domSnapshotScriptPrefix)
	b.Write(selJSON)
	b.WriteString(domSnapshotScriptMiddle)
	var numBuf [20]byte
	b.Write(strconv.AppendInt(numBuf[:0], int64(maxChars), 10))
	b.WriteString(domSnapshotScriptSuffix)
	return b.String()
}

func snapshotString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func snapshotMapSlice(v any) []map[string]any {
	switch items := v.(type) {
	case []map[string]any:
		return items
	case []any:
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func decodeSnapshotControls(v any) []DOMSnapshotControl {
	switch items := v.(type) {
	case []DOMSnapshotControl:
		if items == nil {
			return make([]DOMSnapshotControl, 0)
		}
		out := make([]DOMSnapshotControl, len(items))
		copy(out, items)
		return out
	case []map[string]any:
		out := make([]DOMSnapshotControl, len(items))
		for i, m := range items {
			out[i] = DOMSnapshotControl{
				Tag:  snapshotString(m["tag"]),
				Type: snapshotString(m["type"]),
				Name: snapshotString(m["name"]),
				ID:   snapshotString(m["id"]),
				Text: snapshotString(m["text"]),
			}
		}
		return out
	case []any:
		out := make([]DOMSnapshotControl, 0, len(items))
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				out = append(out, DOMSnapshotControl{
					Tag:  snapshotString(m["tag"]),
					Type: snapshotString(m["type"]),
					Name: snapshotString(m["name"]),
					ID:   snapshotString(m["id"]),
					Text: snapshotString(m["text"]),
				})
			}
		}
		return out
	default:
		return make([]DOMSnapshotControl, 0)
	}
}

func decodeSnapshotHeadings(v any) []DOMSnapshotHeading {
	switch items := v.(type) {
	case []DOMSnapshotHeading:
		if items == nil {
			return make([]DOMSnapshotHeading, 0)
		}
		out := make([]DOMSnapshotHeading, len(items))
		copy(out, items)
		return out
	case []map[string]any:
		out := make([]DOMSnapshotHeading, len(items))
		for i, m := range items {
			out[i] = DOMSnapshotHeading{
				Tag:  snapshotString(m["tag"]),
				Text: snapshotString(m["text"]),
			}
		}
		return out
	case []any:
		out := make([]DOMSnapshotHeading, 0, len(items))
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				out = append(out, DOMSnapshotHeading{
					Tag:  snapshotString(m["tag"]),
					Text: snapshotString(m["text"]),
				})
			}
		}
		return out
	default:
		return make([]DOMSnapshotHeading, 0)
	}
}

func decodeSnapshotLinks(v any) []DOMSnapshotLink {
	switch items := v.(type) {
	case []DOMSnapshotLink:
		if items == nil {
			return make([]DOMSnapshotLink, 0)
		}
		out := make([]DOMSnapshotLink, len(items))
		copy(out, items)
		return out
	case []map[string]any:
		out := make([]DOMSnapshotLink, len(items))
		for i, m := range items {
			out[i] = DOMSnapshotLink{
				Text: snapshotString(m["text"]),
				Href: snapshotString(m["href"]),
			}
		}
		return out
	case []any:
		out := make([]DOMSnapshotLink, 0, len(items))
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				out = append(out, DOMSnapshotLink{
					Text: snapshotString(m["text"]),
					Href: snapshotString(m["href"]),
				})
			}
		}
		return out
	default:
		return make([]DOMSnapshotLink, 0)
	}
}

// NormalizeDOMSnapshot normalizes a raw backend snapshot payload into a canonical PageDOMSnapshot.
func NormalizeDOMSnapshot(raw any) PageDOMSnapshot {
	return normalizeDOMSnapshot(raw)
}

func normalizeDOMSnapshot(raw any) PageDOMSnapshot {
	switch v := raw.(type) {
	case nil:
		return PageDOMSnapshot{
			Controls: make([]DOMSnapshotControl, 0),
			Headings: make([]DOMSnapshotHeading, 0),
			Links:    make([]DOMSnapshotLink, 0),
		}
	case PageDOMSnapshot:
		if v.Controls == nil {
			v.Controls = make([]DOMSnapshotControl, 0)
		}
		if v.Headings == nil {
			v.Headings = make([]DOMSnapshotHeading, 0)
		}
		if v.Links == nil {
			v.Links = make([]DOMSnapshotLink, 0)
		}
		return v
	case *PageDOMSnapshot:
		if v == nil {
			return normalizeDOMSnapshot(nil)
		}
		return normalizeDOMSnapshot(*v)
	case map[string]any:
		return PageDOMSnapshot{
			Title:    snapshotString(v["title"]),
			URL:      snapshotString(v["url"]),
			Text:     snapshotString(v["text"]),
			Controls: decodeSnapshotControls(v["controls"]),
			Headings: decodeSnapshotHeadings(v["headings"]),
			Links:    decodeSnapshotLinks(v["links"]),
		}
	default:
		return normalizeDOMSnapshot(nil)
	}
}

// BuildDOMSnapshotResponse normalizes raw snapshot data and wraps it with untrusted-content framing.
func BuildDOMSnapshotResponse(protocol, targetID, projectID string, raw any) map[string]any {
	return buildDOMSnapshotResponse(protocol, targetID, projectID, raw)
}

func buildDOMSnapshotResponse(protocol, targetID, projectID string, raw any) map[string]any {
	snap := normalizeDOMSnapshot(raw)
	var scanner untrustedTextScanner
	scanner.scan(snap.Title)
	scanner.scan(snap.URL)
	scanner.scan(snap.Text)
	for i := range snap.Headings {
		scanner.scan(snap.Headings[i].Text)
	}
	for i := range snap.Controls {
		scanner.scan(snap.Controls[i].Text)
		scanner.scan(snap.Controls[i].Name)
		scanner.scan(snap.Controls[i].ID)
	}
	for i := range snap.Links {
		scanner.scan(snap.Links[i].Text)
		scanner.scan(snap.Links[i].Href)
	}
	notice := scanner.finish("dom_snapshot")
	return withProjectID(map[string]any{
		"ok":            true,
		"protocol":      protocol,
		"target_id":     targetID,
		"snapshot":      snap,
		"content_trust": notice,
	}, projectID)
}
