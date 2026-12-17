package cdp

import (
	"encoding/json"
	"fmt"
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

func domSnapshotMaxChars(args map[string]any) int {
	return argutil.Int(args, "max_chars", defaultDOMSnapshotMaxChars, minDOMSnapshotMaxChars, maxDOMSnapshotMaxChars)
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
	return fmt.Sprintf(`(() => {
  const clip = (s, n) => String(s == null ? '' : s).replace(/\s+/g, ' ').trim().slice(0, n);
  const sel = %s;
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
  const text = clip(textRoot ? (textRoot.innerText || textRoot.textContent) : '', %d);
  return { title, url, text, controls, headings, links };
})()`, string(selJSON), maxChars)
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

func normalizeDOMSnapshot(raw any) PageDOMSnapshot {
	out := PageDOMSnapshot{
		Controls: make([]DOMSnapshotControl, 0),
		Headings: make([]DOMSnapshotHeading, 0),
		Links:    make([]DOMSnapshotLink, 0),
	}
	switch v := raw.(type) {
	case nil:
		return out
	case PageDOMSnapshot:
		out.Title = v.Title
		out.URL = v.URL
		out.Text = v.Text
		if v.Controls != nil {
			out.Controls = v.Controls
		}
		if v.Headings != nil {
			out.Headings = v.Headings
		}
		if v.Links != nil {
			out.Links = v.Links
		}
		return out
	case *PageDOMSnapshot:
		if v == nil {
			return out
		}
		return normalizeDOMSnapshot(*v)
	case map[string]any:
		out.Title = snapshotString(v["title"])
		out.URL = snapshotString(v["url"])
		out.Text = snapshotString(v["text"])
		switch controls := v["controls"].(type) {
		case []DOMSnapshotControl:
			out.Controls = append(out.Controls, controls...)
		default:
			for _, m := range snapshotMapSlice(v["controls"]) {
				out.Controls = append(out.Controls, DOMSnapshotControl{
					Tag:  snapshotString(m["tag"]),
					Type: snapshotString(m["type"]),
					Name: snapshotString(m["name"]),
					ID:   snapshotString(m["id"]),
					Text: snapshotString(m["text"]),
				})
			}
		}
		switch headings := v["headings"].(type) {
		case []DOMSnapshotHeading:
			out.Headings = append(out.Headings, headings...)
		default:
			for _, m := range snapshotMapSlice(v["headings"]) {
				out.Headings = append(out.Headings, DOMSnapshotHeading{
					Tag:  snapshotString(m["tag"]),
					Text: snapshotString(m["text"]),
				})
			}
		}
		switch links := v["links"].(type) {
		case []DOMSnapshotLink:
			out.Links = append(out.Links, links...)
		default:
			for _, m := range snapshotMapSlice(v["links"]) {
				out.Links = append(out.Links, DOMSnapshotLink{
					Text: snapshotString(m["text"]),
					Href: snapshotString(m["href"]),
				})
			}
		}
		return out
	default:
		return out
	}
}

func buildDOMSnapshotResponse(protocol, targetID, projectID string, raw any) map[string]any {
	snap := normalizeDOMSnapshot(raw)
	texts := make([]string, 0, 2+len(snap.Headings)+len(snap.Controls)+len(snap.Links))
	texts = append(texts, snap.Title, snap.Text)
	for _, h := range snap.Headings {
		texts = append(texts, h.Text)
	}
	for _, c := range snap.Controls {
		texts = append(texts, c.Text)
	}
	for _, l := range snap.Links {
		texts = append(texts, l.Text)
	}
	notice := InspectUntrustedText("dom_snapshot", texts...)
	return withProjectID(map[string]any{
		"ok":            true,
		"protocol":      protocol,
		"target_id":     targetID,
		"snapshot":      snap,
		"content_trust": notice,
	}, projectID)
}
