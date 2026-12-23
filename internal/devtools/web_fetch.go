package devtools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
	"github.com/LazyGreed/gemini-harness/internal/release"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	maxFetchBytes   = 512 << 10
	defaultMaxChars = 65536
)

// WebFetchOptions configures bounded HTTP GET fetching.
type WebFetchOptions struct {
	URL          string
	MaxChars     int
	TimeoutSec   int
	LoopbackOnly bool
}

// WebFetchResult contains the fetched content in readable text or pretty JSON.
type WebFetchResult struct {
	OK          bool   `json:"ok"`
	URL         string `json:"url"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Truncated   bool   `json:"truncated"`
	Body        string `json:"body"`
}

// FetchURL performs a bounded, SSRF-hardened HTTP GET (allowing loopback dev servers + public web).
func FetchURL(ctx context.Context, opts WebFetchOptions) (WebFetchResult, error) {
	rawURL := strings.TrimSpace(opts.URL)
	if rawURL == "" {
		return WebFetchResult{}, errors.New("web_fetch: url is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return WebFetchResult{}, errors.New("web_fetch: url must be valid http(s)")
	}
	if err := validateFetchTarget(ctx, u, opts.LoopbackOnly); err != nil {
		return WebFetchResult{}, err
	}

	timeoutSec := opts.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	if timeoutSec > 60 {
		timeoutSec = 60
	}
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}

	transport := newFetchTransport(time.Duration(timeoutSec)*time.Second, opts.LoopbackOnly)
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   time.Duration(timeoutSec) * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("web_fetch: disallowed redirect scheme %q", req.URL.Scheme)
			}
			return validateFetchTarget(req.Context(), req.URL, opts.LoopbackOnly)
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return WebFetchResult{}, err
	}
	req.Header.Set("User-Agent", "gemini-harness/"+release.Version)

	resp, err := client.Do(req)
	if err != nil {
		return WebFetchResult{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBytes+1))
	if err != nil {
		return WebFetchResult{}, err
	}
	truncated := len(raw) > maxFetchBytes
	if truncated {
		raw = raw[:maxFetchBytes]
	}
	ct := resp.Header.Get("Content-Type")
	text := formatFetchedBody(ct, raw)
	if len(text) > maxChars {
		text = safefs.TruncateUTF8(text, maxChars)
		truncated = true
	}
	return WebFetchResult{
		OK:          resp.StatusCode >= 200 && resp.StatusCode < 400,
		URL:         resp.Request.URL.String(),
		Status:      resp.StatusCode,
		ContentType: ct,
		Truncated:   truncated,
		Body:        text,
	}, nil
}

func validateFetchTarget(ctx context.Context, u *url.URL, loopbackOnly bool) error {
	if err := netguard.ValidateFetchURL(ctx, u); err != nil {
		return err
	}
	if !loopbackOnly {
		return nil
	}
	if u == nil || u.Host == "" || !netguard.IsLoopbackHost(u.Host) {
		host := ""
		if u != nil {
			host = u.Hostname()
		}
		return fmt.Errorf("web_fetch: target %q is not loopback: %w", host, netguard.ErrNonLoopback)
	}
	host := strings.TrimSuffix(strings.TrimSpace(u.Hostname()), ".")
	if _, err := netip.ParseAddr(host); err != nil {
		ips, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return fmt.Errorf("web_fetch: resolve loopback host %q: %w", host, lookupErr)
		}
		for _, addr := range ips {
			if !netguard.IsLoopbackIP(addr) {
				return fmt.Errorf("web_fetch: host %q resolved to non-loopback address %q: %w", host, addr.String(), netguard.ErrNonLoopback)
			}
		}
	}
	return nil
}

func newFetchTransport(timeout time.Duration, loopbackOnly bool) *http.Transport {
	if !loopbackOnly {
		return netguard.NewSafeHTTPTransport(timeout)
	}
	dialer := &net.Dialer{
		Timeout: timeout,
		Control: func(network, address string, c syscall.RawConn) error {
			if err := netguard.SafeDialControl(network, address, c); err != nil {
				return err
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			addr, err := netip.ParseAddr(host)
			if err != nil || !netguard.IsLoopbackIP(addr) {
				return fmt.Errorf("web_fetch: dialed address %q is not loopback: %w", host, netguard.ErrNonLoopback)
			}
			return nil
		},
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if !netguard.IsLoopbackIP(addr) {
				return nil, fmt.Errorf("web_fetch: dialed address %q is not loopback: %w", addr.String(), netguard.ErrNonLoopback)
			}
		} else {
			if !netguard.IsLoopbackHost(host) {
				return nil, fmt.Errorf("web_fetch: dialed host %q is not loopback: %w", host, netguard.ErrNonLoopback)
			}
			ips, lookupErr := net.DefaultResolver.LookupNetIP(ctx, "ip", strings.TrimSuffix(strings.TrimSpace(host), "."))
			if lookupErr != nil {
				return nil, lookupErr
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("web_fetch: host %q resolved to no addresses: %w", host, netguard.ErrNonLoopback)
			}
			for _, addr := range ips {
				if !netguard.IsLoopbackIP(addr) {
					return nil, fmt.Errorf("web_fetch: host %q resolved to non-loopback address %q: %w", host, addr.String(), netguard.ErrNonLoopback)
				}
			}
		}
		return dialer.DialContext(ctx, network, address)
	}
	return base
}

func formatFetchedBody(contentType string, raw []byte) string {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "application/json") || strings.Contains(ct, "+json") {
		var buf bytes.Buffer
		if json.Indent(&buf, raw, "", "  ") == nil {
			return buf.String()
		}
	}
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml") {
		return htmlToMarkdown(string(raw))
	}
	return string(raw)
}

var (
	rawSkipTags = map[string]bool{
		"script":   true,
		"style":    true,
		"noscript": true,
	}
	dropSubtreeTags = map[string]bool{
		"nav":    true,
		"header": true,
		"footer": true,
		"aside":  true,
		"svg":    true,
	}
	voidHTMLTags = map[string]bool{
		"area": true, "base": true, "br": true, "col": true, "embed": true,
		"hr": true, "img": true, "input": true, "link": true, "meta": true,
		"param": true, "source": true, "track": true, "wbr": true,
	}
)

type htmlMarkdownWriter struct {
	out               strings.Builder
	dropStack         []string
	inPre             bool
	preBuf            strings.Builder
	preLang           string
	inInlineCode      bool
	inLink            bool
	linkHref          string
	linkBuf           strings.Builder
	inCell            bool
	cellBuf           strings.Builder
	rowCells          []string
	rowIsHeader       bool
	tableHasHeaderSep bool
}

func htmlToMarkdown(src string) string {
	w := &htmlMarkdownWriter{}
	n := len(src)
	i := 0
	for i < n {
		if src[i] != '<' {
			next := strings.IndexByte(src[i:], '<')
			if next < 0 {
				w.writeText(src[i:])
				break
			}
			w.writeText(src[i : i+next])
			i += next
			continue
		}

		// HTML comment: <!-- ... -->
		if strings.HasPrefix(src[i:], "<!--") {
			end := strings.Index(src[i+4:], "-->")
			if end < 0 {
				break
			}
			i += 4 + end + 3
			continue
		}

		// Declaration or processing instruction: <!...> or <?...>
		if i+1 < n && (src[i+1] == '!' || src[i+1] == '?') {
			end := findTagEnd(src, i+2)
			if end < 0 {
				break
			}
			i = end + 1
			continue
		}

		end := findTagEnd(src, i+1)
		if end < 0 {
			w.writeText(src[i:])
			break
		}
		rawTag := src[i+1 : end]
		i = end + 1

		tag, closing, selfClosing, attrs := parseHTMLTag(rawTag)
		if tag == "" {
			continue
		}

		if rawSkipTags[tag] && !closing && !selfClosing {
			i = skipUntilClosingTag(src, i, tag)
			continue
		}

		if dropSubtreeTags[tag] {
			if closing {
				for idx := len(w.dropStack) - 1; idx >= 0; idx-- {
					if w.dropStack[idx] == tag {
						w.dropStack = w.dropStack[:idx]
						break
					}
				}
			} else if !selfClosing {
				w.dropStack = append(w.dropStack, tag)
			}
			continue
		}
		if len(w.dropStack) > 0 {
			continue
		}

		w.handleTag(tag, closing, selfClosing, attrs)
	}
	if w.inPre {
		w.flushPre()
	}
	if w.inLink {
		w.flushLink()
	}
	return normalizeMarkdown(w.out.String())
}

func findTagEnd(s string, start int) int {
	var quote byte
	for i := start; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

func skipUntilClosingTag(s string, start int, tag string) int {
	needle := "</" + tag
	lower := strings.ToLower(s[start:])
	offset := 0
	for {
		idx := strings.Index(lower[offset:], needle)
		if idx < 0 {
			return len(s)
		}
		pos := start + offset + idx
		after := pos + len(needle)
		if after < len(s) {
			c := s[after]
			if c == '>' || c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '/' {
				end := strings.IndexByte(s[after:], '>')
				if end < 0 {
					return len(s)
				}
				return after + end + 1
			}
		}
		offset += idx + len(needle)
	}
}

func parseHTMLTag(raw string) (tag string, closing bool, selfClosing bool, attrs map[string]string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, false, nil
	}
	if s[0] == '/' {
		closing = true
		s = strings.TrimSpace(s[1:])
	}
	if !closing && strings.HasSuffix(s, "/") {
		selfClosing = true
		s = strings.TrimSpace(s[:len(s)-1])
	}
	end := 0
	for end < len(s) && !isASCIIWhitespace(s[end]) && s[end] != '/' {
		end++
	}
	tag = strings.ToLower(s[:end])
	if tag == "" || !isValidTagName(tag) {
		return "", false, false, nil
	}
	if voidHTMLTags[tag] {
		selfClosing = true
	}
	rest := strings.TrimSpace(s[end:])
	if closing || rest == "" {
		return tag, closing, selfClosing, nil
	}
	attrs = parseHTMLAttrs(rest)
	return tag, closing, selfClosing, attrs
}

func isValidTagName(tag string) bool {
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == ':') {
			return false
		}
	}
	return true
}

func parseHTMLAttrs(s string) map[string]string {
	attrs := make(map[string]string)
	i := 0
	n := len(s)
	for i < n {
		for i < n && (isASCIIWhitespace(s[i]) || s[i] == '/') {
			i++
		}
		if i >= n {
			break
		}
		nameStart := i
		for i < n && !isASCIIWhitespace(s[i]) && s[i] != '=' && s[i] != '/' {
			i++
		}
		name := strings.ToLower(s[nameStart:i])
		for i < n && isASCIIWhitespace(s[i]) {
			i++
		}
		val := ""
		if i < n && s[i] == '=' {
			i++
			for i < n && isASCIIWhitespace(s[i]) {
				i++
			}
			if i < n && (s[i] == '"' || s[i] == '\'') {
				q := s[i]
				i++
				valStart := i
				for i < n && s[i] != q {
					i++
				}
				val = html.UnescapeString(s[valStart:i])
				if i < n && s[i] == q {
					i++
				}
			} else {
				valStart := i
				for i < n && !isASCIIWhitespace(s[i]) {
					i++
				}
				val = html.UnescapeString(s[valStart:i])
			}
		}
		if name != "" {
			attrs[name] = val
		}
	}
	return attrs
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == '\v'
}

func (w *htmlMarkdownWriter) handleTag(tag string, closing, selfClosing bool, attrs map[string]string) {
	if w.inPre {
		if closing && tag == "pre" {
			w.flushPre()
			return
		}
		if !closing && tag == "code" && w.preLang == "" {
			w.preLang = extractCodeLang(attrs["class"])
		}
		return
	}

	switch tag {
	case "pre":
		if !closing && !selfClosing {
			w.inPre = true
			w.preBuf.Reset()
			w.preLang = extractCodeLang(attrs["class"])
		}
	case "code":
		if !closing && !selfClosing {
			w.inInlineCode = true
			w.emit("`")
		} else if closing && w.inInlineCode {
			w.emit("`")
			w.inInlineCode = false
		}
	case "h1", "h2", "h3", "h4", "h5", "h6":
		level := int(tag[1] - '0')
		if !closing {
			w.ensureBlankLine()
			w.out.WriteString(strings.Repeat("#", level))
			w.out.WriteByte(' ')
		} else {
			w.trimTrailingSpaces()
			w.ensureBlankLine()
		}
	case "a":
		if !closing && !selfClosing {
			href := strings.TrimSpace(attrs["href"])
			if strings.HasPrefix(strings.ToLower(href), "javascript:") {
				href = ""
			}
			w.inLink = true
			w.linkHref = href
			w.linkBuf.Reset()
		} else if closing && w.inLink {
			w.flushLink()
		}
	case "li":
		if !closing {
			w.ensureNewline()
			w.out.WriteString("- ")
		} else {
			w.ensureNewline()
		}
	case "ul", "ol":
		w.ensureBlankLine()
	case "p", "div", "section", "article", "main", "blockquote":
		if !closing {
			w.ensureBlankLine()
		} else {
			w.ensureBlankLine()
		}
	case "br":
		w.emit("\n")
	case "hr":
		w.ensureBlankLine()
		w.out.WriteString("---\n\n")
	case "table":
		if !closing {
			w.tableHasHeaderSep = false
			w.ensureBlankLine()
		} else {
			w.ensureBlankLine()
		}
	case "tr":
		if !closing {
			w.rowCells = nil
			w.rowIsHeader = false
		} else if len(w.rowCells) > 0 {
			w.ensureNewline()
			w.out.WriteString("| ")
			w.out.WriteString(strings.Join(w.rowCells, " | "))
			w.out.WriteString(" |\n")
			if w.rowIsHeader && !w.tableHasHeaderSep {
				seps := make([]string, len(w.rowCells))
				for idx := range seps {
					seps[idx] = "---"
				}
				w.out.WriteString("| ")
				w.out.WriteString(strings.Join(seps, " | "))
				w.out.WriteString(" |\n")
				w.tableHasHeaderSep = true
			}
			w.rowCells = nil
			w.rowIsHeader = false
		}
	case "th", "td":
		if !closing && !selfClosing {
			if tag == "th" {
				w.rowIsHeader = true
			}
			w.inCell = true
			w.cellBuf.Reset()
		} else if closing && w.inCell {
			cell := strings.TrimSpace(collapseInlineSpaces(w.cellBuf.String()))
			cell = strings.ReplaceAll(cell, "|", `\|`)
			w.rowCells = append(w.rowCells, cell)
			w.cellBuf.Reset()
			w.inCell = false
		}
	}
}

func (w *htmlMarkdownWriter) flushPre() {
	code := strings.ReplaceAll(w.preBuf.String(), "\r\n", "\n")
	code = strings.Trim(code, "\n")
	w.inPre = false
	w.preBuf.Reset()
	lang := w.preLang
	w.preLang = ""
	if code == "" {
		return
	}
	w.ensureBlankLine()
	w.out.WriteString("```")
	w.out.WriteString(lang)
	w.out.WriteByte('\n')
	w.out.WriteString(code)
	w.out.WriteString("\n```\n\n")
}

func (w *htmlMarkdownWriter) flushLink() {
	text := strings.TrimSpace(collapseInlineSpaces(w.linkBuf.String()))
	href := w.linkHref
	w.inLink = false
	w.linkHref = ""
	w.linkBuf.Reset()
	if text == "" {
		return
	}
	if href != "" {
		w.emit("[" + text + "](" + href + ")")
		return
	}
	w.emit(text)
}

func (w *htmlMarkdownWriter) writeText(raw string) {
	if len(w.dropStack) > 0 {
		return
	}
	unescaped := html.UnescapeString(raw)
	if w.inPre {
		w.preBuf.WriteString(unescaped)
		return
	}
	collapsed := collapseInlineSpaces(unescaped)
	if collapsed == "" {
		return
	}
	if collapsed == " " {
		w.emitSpace()
		return
	}
	if strings.HasPrefix(collapsed, " ") {
		w.emitSpace()
		collapsed = strings.TrimLeft(collapsed, " ")
	}
	w.emit(collapsed)
}

func (w *htmlMarkdownWriter) emit(s string) {
	switch {
	case w.inLink:
		w.linkBuf.WriteString(s)
	case w.inCell:
		w.cellBuf.WriteString(s)
	default:
		w.out.WriteString(s)
	}
}

func (w *htmlMarkdownWriter) emitSpace() {
	var cur string
	switch {
	case w.inLink:
		cur = w.linkBuf.String()
	case w.inCell:
		cur = w.cellBuf.String()
	default:
		cur = w.out.String()
	}
	if cur == "" {
		return
	}
	last := cur[len(cur)-1]
	if last == ' ' || last == '\n' || last == '\t' || last == '[' || last == '(' || last == '`' {
		return
	}
	w.emit(" ")
}

func (w *htmlMarkdownWriter) ensureNewline() {
	s := w.out.String()
	if s == "" || strings.HasSuffix(s, "\n") {
		return
	}
	w.out.WriteByte('\n')
}

func (w *htmlMarkdownWriter) ensureBlankLine() {
	s := w.out.String()
	if s == "" || strings.HasSuffix(s, "\n\n") {
		return
	}
	if strings.HasSuffix(s, "\n") {
		w.out.WriteByte('\n')
		return
	}
	w.out.WriteString("\n\n")
}

func (w *htmlMarkdownWriter) trimTrailingSpaces() {
	s := w.out.String()
	trimmed := strings.TrimRight(s, " \t")
	if len(trimmed) != len(s) {
		w.out.Reset()
		w.out.WriteString(trimmed)
	}
}

func collapseInlineSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return b.String()
}

func extractCodeLang(classAttr string) string {
	for _, tok := range strings.Fields(classAttr) {
		lower := strings.ToLower(tok)
		for _, prefix := range []string{"language-", "lang-"} {
			if strings.HasPrefix(lower, prefix) {
				lang := strings.TrimPrefix(lower, prefix)
				if lang != "" {
					return lang
				}
			}
		}
	}
	return ""
}

func normalizeMarkdown(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	inFence := false
	blankRun := 0
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			blankRun = 0
			out = append(out, strings.TrimRight(line, " \t"))
			continue
		}
		if inFence {
			out = append(out, line)
			continue
		}
		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "" {
			blankRun++
			if blankRun <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		blankRun = 0
		out = append(out, trimmed)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
