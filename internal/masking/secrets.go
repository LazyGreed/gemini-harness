package masking

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

const defaultMaxVaultEntries = 4096

// SecretMaskStats reports in-memory masking activity without ever exposing secret values.
type SecretMaskStats struct {
	VaultedSecrets int    `json:"vaulted_secrets"`
	MaskedCount    uint64 `json:"masked_count"`
	UnmaskedCount  uint64 `json:"unmasked_count"`
}

// SecretVault performs deterministic, reversible, in-memory rule-based masking of secrets
// and checksum-validated sensitive tokens (inspired by yetone/magpie).
// Values are held strictly in process memory and never persisted to disk.
type SecretVault struct {
	salt          []byte
	maxEntries    int
	mu            sync.RWMutex
	valToToken    map[string]string
	tokenToVal    map[string]string
	order         []string
	orderHead     int
	knownCache    []vaultEntry
	vaultedCount  atomic.Int64
	maskedCount   atomic.Uint64
	unmaskedCount atomic.Uint64
}

// NewSecretVault creates a fresh in-memory vault with an ephemeral random HMAC key.
func NewSecretVault() *SecretVault {
	return NewSecretVaultWithLimit(defaultMaxVaultEntries)
}

// NewSecretVaultWithLimit creates a fresh in-memory vault bounded to maxEntries secrets.
func NewSecretVaultWithLimit(maxEntries int) *SecretVault {
	if maxEntries <= 0 {
		maxEntries = defaultMaxVaultEntries
	}
	salt := make([]byte, 32)
	_, _ = rand.Read(salt)
	return &SecretVault{
		salt:       salt,
		maxEntries: maxEntries,
		valToToken: make(map[string]string),
		tokenToVal: make(map[string]string),
	}
}

type secretRule struct {
	kind           string
	re             *regexp.Regexp
	group          int // 0 = full match, >0 = capture group to replace
	validate       func(string) bool
	validateBounds func(input string, start, end int) bool
}

var (
	placeholderRE = regexp.MustCompile(`\{\{([A-Z_]+)_([0-9a-f]{8})\}\}`)

	secretRules = []secretRule{
		{
			kind: "PRIVATE_KEY",
			re:   regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		},
		{
			kind:     "API_KEY",
			validate: isLikelyRealAPIKey,
			re: regexp.MustCompile(`\b(?:` +
				`sk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_-]{20,}|` +
				`sk_(?:live|test)_[A-Za-z0-9]{20,}|` +
				`rk_(?:live|test)_[A-Za-z0-9]{20,}|` +
				`AIza[0-9A-Za-z_-]{35}|` +
				`(?:AKIA|ASIA)[0-9A-Z]{16}|` +
				`gh[pousr]_[A-Za-z0-9_]{30,}|` +
				`ghubr?_[A-Za-z0-9_-]{20,}|` +
				`gsk_[A-Za-z0-9_-]{20,}|` +
				`github_pat_[A-Za-z0-9_]{22,}|` +
				`glpat-[A-Za-z0-9_-]{20,}|` +
				`xox[baprs]-[0-9A-Za-z-]{10,}|` +
				`xai-[A-Za-z0-9_-]{20,}|` +
				`SG\.[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}|` +
				`hf_[A-Za-z0-9]{20,}|` +
				`npm_[A-Za-z0-9]{30,}|` +
				`pypi-[A-Za-z0-9_-]{30,}|` +
				`gmcp_[A-Za-z0-9_-]{20,}` +
				`)\b`),
		},
		{
			kind: "JWT",
			re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
		},
		{
			kind:  "TOKEN",
			re:    regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._~+/-]{20,}=*)`),
			group: 1,
		},
		{
			kind:     "TOKEN",
			re:       regexp.MustCompile(`(?i)[?&](?:token|access_token|auth_token)=([^&#\s"'<>]{8,})`),
			group:    1,
			validate: isLikelyRealSecret,
		},
		{
			kind:     "API_KEY",
			re:       regexp.MustCompile(`(?i)[?&](?:api_key|apikey)=([^&#\s"'<>]{8,})`),
			group:    1,
			validate: isLikelyRealSecret,
		},
		{
			kind:     "API_KEY",
			re:       regexp.MustCompile(`(?i)[?&]key=([^&#\s"'<>]{12,})`),
			group:    1,
			validate: isLikelyRealSecret,
		},
		{
			kind:     "SECRET",
			re:       regexp.MustCompile(`(?i)[?&]secret=([^&#\s"'<>]{8,})`),
			group:    1,
			validate: isLikelyRealSecret,
		},
		{
			kind:  "DB_PASS",
			re:    regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|redis|rediss|amqp|amqps)://[^:\s/@]+:([^@\s/]{4,})@`),
			group: 1,
		},
		{
			kind:     "SECRET",
			re:       regexp.MustCompile(`(?i)\b(?:GEMINI_HARNESS_TRUSTED_PROXY_TOKEN|X[-_]HARNESS[-_]PROXY[-_]TOKEN|TRUSTED[_-]PROXY[_-]TOKEN|PROXY[_-]TOKEN):\[([^\]\r\n"]{4,})\]`),
			group:    1,
			validate: isLikelyRealProxyToken,
		},
		{
			kind:     "SECRET",
			re:       regexp.MustCompile(`(?i)\b(?:GEMINI_HARNESS_TRUSTED_PROXY_TOKEN|X[-_]HARNESS[-_]PROXY[-_]TOKEN|TRUSTED[_-]PROXY[_-]TOKEN|PROXY[_-]TOKEN)["']?\s*[:=]\s*(?:\[\s*)?"((?:\\.|[^"\\\r\n]){4,})"`),
			group:    1,
			validate: isLikelyRealProxyToken,
		},
		{
			kind:     "SECRET",
			re:       regexp.MustCompile(`(?i)\b(?:GEMINI_HARNESS_TRUSTED_PROXY_TOKEN|X[-_]HARNESS[-_]PROXY[-_]TOKEN|TRUSTED[_-]PROXY[_-]TOKEN|PROXY[_-]TOKEN)["']?\s*[:=]\s*(?:\[\s*)?'((?:\\.|[^'\\\r\n]){4,})'`),
			group:    1,
			validate: isLikelyRealProxyToken,
		},
		{
			kind:     "SECRET",
			re:       regexp.MustCompile("(?i)\\b(?:GEMINI_HARNESS_TRUSTED_PROXY_TOKEN|X[-_]HARNESS[-_]PROXY[-_]TOKEN)\\s*[:=]\\s*([^\\s\"'`,;}{\\[\\]\\)][^\\s\"'`,;}{\\]\\)]{3,})"),
			group:    1,
			validate: isLikelyRealProxyToken,
		},
		{
			kind:           "SECRET",
			re:             regexp.MustCompile("(?i)\\b[A-Z0-9_]*(?:API_KEY|API_SECRET|SECRET_KEY|ACCESS_TOKEN|AUTH_TOKEN|PRIVATE_KEY|CLIENT_SECRET|APP_SECRET|SIGNING_SECRET|PASSWORD|PASSWD|DB_PASS|WEBHOOK_SECRET|PROXY[_-]TOKEN)[A-Z0-9_]*[\"']?\\s*[:=]\\s*[\"']?([^\\s\"'`,;}{\\]\\)]{8,})[\"']?"),
			group:          1,
			validate:       isLikelyRealSecret,
			validateBounds: isLikelySecretAssignmentValue,
		},
		{
			kind:           "CARD",
			re:             regexp.MustCompile(`\b(?:\d{4}(?: \d{4}){3}|\d{4}(?:-\d{4}){3}|3[47]\d{2} \d{6} \d{5}|3[47]\d{2}-\d{6}-\d{5}|\d{13,19})\b`),
			validate:       isValidLuhnCard,
			validateBounds: hasValidCardBoundsAndContext,
		},
	}

	cardContextRE = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:cards?|cc|pan|visa|mastercard|amex|discover|payment|billing)(?:[^a-z]|$)`)

	// skipMaskKeys are structural/protocol keys that must never be altered by secret masking.
	skipMaskKeys = map[string]bool{
		"ok":              true,
		"exit_code":       true,
		"job_id":          true,
		"context_id":      true,
		"project_id":      true,
		"session_id":      true,
		"sha256":          true,
		"expected_sha256": true,
		"before_sha256":   true,
		"after_sha256":    true,
		"action":          true,
		"mode":            true,
		"status":          true,
		"kind":            true,
		"tool":            true,
		"name":            true,
	}
)

func hasRepeatedDummyRun(s string) bool {
	// Strip common prefixes (sk-, sk-proj-, ghp_, hf_, etc.) before checking character variety.
	body := s
	for _, p := range []string{"sk-proj-", "sk-ant-", "sk-live-", "sk-test-", "sk_live_", "sk_test_", "sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "ghubr_", "ghub_", "gsk_", "xai-", "glpat-", "hf_", "npm_", "pypi-", "gmcp_"} {
		if strings.HasPrefix(body, p) {
			body = body[len(p):]
			break
		}
	}
	if len(body) >= 6 {
		uniq := make(map[rune]struct{}, 8)
		runLen := 1
		var prev rune
		for i, r := range body {
			uniq[r] = struct{}{}
			if i > 0 && r == prev {
				runLen++
				if runLen >= 6 {
					return true
				}
			} else {
				runLen = 1
			}
			prev = r
		}
		if len(uniq) <= 2 {
			return true
		}
	}
	return false
}

func isDummyOrPlaceholderSecret(val string) bool {
	lower := strings.ToLower(strings.TrimSpace(val))
	if lower == "" || strings.HasPrefix(lower, "{{") || strings.HasPrefix(lower, "<") || strings.HasPrefix(lower, "$") {
		return true
	}
	for _, dummy := range []string{"changeme", "example", "placeholder", "your_", "your-", "replace_me", "redacted", "dummy", "test_secret", "xxxxxxxx"} {
		if strings.Contains(lower, dummy) {
			return true
		}
	}
	return false
}

func isLikelyRealAPIKey(val string) bool {
	if hasRepeatedDummyRun(val) {
		return false
	}
	return !isDummyOrPlaceholderSecret(val)
}

func isLikelyRealProxyToken(val string) bool {
	if isDummyOrPlaceholderSecret(val) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "none", "disabled", "null", "unset":
		return false
	default:
		return true
	}
}

func isLikelyRealSecret(val string) bool {
	if !isLikelyRealAPIKey(val) {
		return false
	}
	if strings.ContainsAny(val, "().[") || strings.Contains(val, "=>") || strings.Contains(val, "::") {
		return false
	}
	return true
}

func isLikelySecretAssignmentValue(input string, start, end int) bool {
	if start < 0 || end <= start || end > len(input) {
		return false
	}
	// Quoted assignment values (e.g. password="my|pass<word>")
	// already passed isLikelyRealSecret and are treated as explicit string literals.
	if start > 0 && end < len(input) {
		openQ, closeQ := input[start-1], input[end]
		if (openQ == '"' || openQ == '\'') && openQ == closeQ {
			return true
		}
	}
	val := input[start:end]
	if strings.ContainsAny(val, "<>|") || strings.HasPrefix(val, "&") {
		return false
	}
	return hasUnquotedSecretEntropy(val)
}

func hasUnquotedSecretEntropy(val string) bool {
	var hasLower, hasUpper, hasDigit, hasSymbol, hasHyphen, hasOtherSymbol bool
	for _, r := range val {
		switch {
		case r >= 'a' && r <= 'z':
			hasLower = true
		case r >= 'A' && r <= 'Z':
			hasUpper = true
		case r >= '0' && r <= '9':
			hasDigit = true
		case r == '_':
			hasSymbol = true
		case r == '-':
			hasSymbol = true
			hasHyphen = true
		default:
			hasSymbol = true
			hasOtherSymbol = true
		}
	}
	if hasDigit && (hasLower || hasUpper) {
		return true
	}
	classes := 0
	for _, present := range []bool{hasLower, hasUpper, hasDigit, hasSymbol} {
		if present {
			classes++
		}
	}
	if classes >= 3 {
		return true
	}
	if hasOtherSymbol && (hasLower || hasUpper) {
		return true
	}
	if hasHyphen && (hasLower || hasUpper) && len(val) >= 16 && shannonEntropy(val) >= 3.2 {
		return true
	}
	return len(val) >= 24 && hasLower && hasUpper && shannonEntropy(val) >= 3.8
}

func shannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	var entropy float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		entropy -= p * math.Log2(p)
	}
	return entropy
}

func isValidCardIIN(digits []int) bool {
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	d0 := digits[0]
	p2 := d0*10 + digits[1]
	p3 := p2*10 + digits[2]
	p4 := p3*10 + digits[3]
	switch {
	case d0 == 4:
		// Visa
		return true
	case (p2 >= 51 && p2 <= 55) || (p4 >= 2221 && p4 <= 2720):
		// Mastercard
		return true
	case (p2 == 34 || p2 == 37) && len(digits) == 15:
		// American Express
		return true
	case p4 == 6011 || p2 == 65 || (p3 >= 644 && p3 <= 649):
		// Discover
		return true
	default:
		return false
	}
}

func isValidLuhnCard(raw string) bool {
	digits := make([]int, 0, 19)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= '0' && c <= '9' {
			digits = append(digits, int(c-'0'))
		} else if c != ' ' && c != '-' {
			return false
		}
	}
	if !isValidCardIIN(digits) {
		return false
	}
	// Reject trivial all-same digits (e.g. 0000000000000000).
	allSame := true
	for _, d := range digits[1:] {
		if d != digits[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return false
	}
	sum := 0
	alt := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := digits[i]
		if alt {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		alt = !alt
	}
	return sum%10 == 0
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// hasNonDecimalCardBounds rejects card candidates bounded by decimal points
// (e.g. 0.4532015112830366 or 4532015112830366.5) or embedded inside longer
// hyphenated numeric identifiers (e.g. 12-4532-0151-1283-0366).
func hasNonDecimalCardBounds(s string, start, end int) bool {
	if start > 0 && s[start-1] == '.' {
		return false
	}
	if end < len(s) && s[end] == '.' && end+1 < len(s) && isASCIIDigit(s[end+1]) {
		return false
	}
	if start >= 2 && s[start-1] == '-' && isASCIIDigit(s[start-2]) {
		return false
	}
	if end+1 < len(s) && s[end] == '-' && isASCIIDigit(s[end+1]) {
		return false
	}
	return true
}

func hasValidCardBoundsAndContext(s string, start, end int) bool {
	if !hasNonDecimalCardBounds(s, start, end) {
		return false
	}
	if strings.ContainsAny(s[start:end], " -") {
		return true
	}
	const contextRadius = 64
	winStart := start - contextRadius
	if winStart < 0 {
		winStart = 0
	}
	winEnd := end + contextRadius
	if winEnd > len(s) {
		winEnd = len(s)
	}
	return cardContextRE.MatchString(s[winStart:winEnd])
}

func (v *SecretVault) computeToken(kind, secret string, attempt uint32) string {
	mac := hmac.New(sha256.New, v.salt)
	_, _ = mac.Write([]byte(kind))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(secret))
	if attempt > 0 {
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], attempt)
		_, _ = mac.Write([]byte{0})
		_, _ = mac.Write(buf[:])
	}
	sum := hex.EncodeToString(mac.Sum(nil))[:8]
	return "{{" + kind + "_" + sum + "}}"
}

func (v *SecretVault) tokenFor(kind, secret string) string {
	v.mu.RLock()
	if tok, ok := v.valToToken[secret]; ok {
		v.mu.RUnlock()
		return tok
	}
	v.mu.RUnlock()

	tok := v.computeToken(kind, secret, 0)

	v.mu.Lock()
	defer v.mu.Unlock()
	if existing, ok := v.valToToken[secret]; ok {
		return existing
	}
	for attempt := uint32(1); ; attempt++ {
		if prev, collides := v.tokenToVal[tok]; !collides || prev == secret {
			break
		}
		tok = v.computeToken(kind, secret, attempt)
	}
	limit := v.maxEntries
	if limit <= 0 {
		limit = defaultMaxVaultEntries
	}
	if len(v.valToToken) >= limit && len(v.order) > 0 {
		oldest := v.order[v.orderHead]
		if oldTok, ok := v.valToToken[oldest]; ok {
			delete(v.valToToken, oldest)
			delete(v.tokenToVal, oldTok)
		}
		v.order[v.orderHead] = secret
		v.orderHead++
		if v.orderHead >= len(v.order) {
			v.orderHead = 0
		}
	} else {
		v.order = append(v.order, secret)
	}
	v.valToToken[secret] = tok
	v.tokenToVal[tok] = secret
	v.knownCache = nil
	v.vaultedCount.Store(int64(len(v.valToToken)))
	return tok
}

type vaultEntry struct {
	val string
	tok string
}

func (v *SecretVault) knownEntries() []vaultEntry {
	if v.vaultedCount.Load() == 0 {
		return nil
	}
	v.mu.RLock()
	if v.knownCache != nil {
		entries := v.knownCache
		v.mu.RUnlock()
		return entries
	}
	v.mu.RUnlock()

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.knownCache != nil {
		return v.knownCache
	}
	if len(v.valToToken) == 0 {
		return nil
	}
	entries := make([]vaultEntry, 0, len(v.valToToken))
	for val, tok := range v.valToToken {
		if val != "" {
			entries = append(entries, vaultEntry{val: val, tok: tok})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if len(entries[i].val) != len(entries[j].val) {
			return len(entries[i].val) > len(entries[j].val)
		}
		return entries[i].val < entries[j].val
	})
	v.knownCache = entries
	return entries
}

func (v *SecretVault) maskKnownVaulted(input string) (string, int) {
	if v == nil || input == "" {
		return input, 0
	}
	entries := v.knownEntries()
	if len(entries) == 0 {
		return input, 0
	}
	out := input
	total := 0
	for _, e := range entries {
		if strings.Contains(out, e.val) {
			n := strings.Count(out, e.val)
			out = strings.ReplaceAll(out, e.val, e.tok)
			total += n
		}
	}
	return out, total
}

func (v *SecretVault) maskKnownReflectValue(rv reflect.Value) (reflect.Value, int) {
	if !rv.IsValid() {
		return rv, 0
	}
	switch rv.Kind() {
	case reflect.String:
		masked, n := v.maskKnownVaulted(rv.String())
		if n == 0 {
			return rv, 0
		}
		v.maskedCount.Add(uint64(n))
		return reflect.ValueOf(masked).Convert(rv.Type()), n
	case reflect.Interface:
		if rv.IsNil() {
			return rv, 0
		}
		return v.maskKnownReflectValue(rv.Elem())
	case reflect.Slice:
		if rv.IsNil() || rv.Len() == 0 || rv.Type().Elem().Kind() != reflect.Uint8 {
			return rv, 0
		}
		raw := rv.Bytes()
		if !utf8.Valid(raw) {
			return rv, 0
		}
		masked, n := v.maskKnownVaulted(string(raw))
		if n == 0 {
			return rv, 0
		}
		v.maskedCount.Add(uint64(n))
		out := reflect.MakeSlice(rv.Type(), len(masked), len(masked))
		reflect.Copy(out, reflect.ValueOf([]byte(masked)))
		return out, n
	default:
		return rv, 0
	}
}

const (
	hintPrivateKey uint16 = 1 << iota
	hintAPIKey
	hintJWT
	hintBearer
	hintQueryParam
	hintDBPass
	hintKeyAssign
	hintCard
)

// scanSecretHints performs a single-pass zero-alloc byte scan to determine which
// secret rule families could possibly match s, allowing MaskString to bail out
// in nanoseconds on clean inputs without invoking any regexp engine.
func scanSecretHints(s string) uint16 {
	n := len(s)
	if n < 13 {
		return 0
	}
	var hints uint16
	var hasEq, hasQuerySep, hasAt, hasSchemeSep bool
	digits := 0
	for i := 0; i < n; i++ {
		b := s[i]
		switch {
		case b >= '0' && b <= '9':
			digits++
		case b == '=':
			hasEq = true
			hints |= hintKeyAssign
		case b == ':':
			hints |= hintKeyAssign
			if !hasSchemeSep && i+2 < n && s[i+1] == '/' && s[i+2] == '/' {
				hasSchemeSep = true
			}
		case b == '?' || b == '&':
			hasQuerySep = true
		case b == '@':
			hasAt = true
		case b == '-':
			if hints&hintPrivateKey == 0 && i+11 <= n && s[i:i+11] == "-----BEGIN " {
				hints |= hintPrivateKey
			}
		case b == 'e':
			if hints&hintJWT == 0 && i+2 < n && s[i+1] == 'y' && s[i+2] == 'J' {
				hints |= hintJWT
			}
		case b == 'b' || b == 'B':
			if hints&hintBearer == 0 && i+6 < n &&
				(s[i+1] == 'e' || s[i+1] == 'E') &&
				(s[i+2] == 'a' || s[i+2] == 'A') &&
				(s[i+3] == 'r' || s[i+3] == 'R') &&
				(s[i+4] == 'e' || s[i+4] == 'E') &&
				(s[i+5] == 'r' || s[i+5] == 'R') {
				next := s[i+6]
				if next == ' ' || next == '\t' || next == '\n' || next == '\r' || next == '\f' || next == '\v' {
					hints |= hintBearer
				}
			}
		case b == 's':
			if hints&hintAPIKey == 0 && i+2 < n && s[i+1] == 'k' && (s[i+2] == '-' || (s[i+2] == '_' && i+8 <= n && (s[i:i+8] == "sk_live_" || s[i:i+8] == "sk_test_"))) {
				hints |= hintAPIKey
			}
		case b == 'r':
			if hints&hintAPIKey == 0 && i+2 < n && s[i+1] == 'k' && s[i+2] == '_' {
				hints |= hintAPIKey
			}
		case b == 'A':
			if hints&hintAPIKey == 0 && i+3 < n {
				c1, c2, c3 := s[i+1], s[i+2], s[i+3]
				if (c1 == 'I' && c2 == 'z' && c3 == 'a') ||
					((c1 == 'K' || c1 == 'S') && c2 == 'I' && c3 == 'A') {
					hints |= hintAPIKey
				}
			}
		case b == 'g':
			if hints&hintAPIKey == 0 && i+3 < n {
				c1 := s[i+1]
				if (c1 == 'h' && (s[i+3] == '_' || (i+5 <= n && s[i:i+5] == "ghub_") || (i+6 <= n && s[i:i+6] == "ghubr_"))) ||
					(c1 == 's' && i+4 <= n && s[i:i+4] == "gsk_") ||
					(c1 == 'i' && i+11 <= n && s[i:i+11] == "github_pat_") ||
					(c1 == 'l' && i+6 <= n && s[i:i+6] == "glpat-") ||
					(c1 == 'm' && i+5 <= n && s[i:i+5] == "gmcp_") {
					hints |= hintAPIKey
				}
			}
		case b == 'x':
			if hints&hintAPIKey == 0 && ((i+4 < n && s[i+1] == 'o' && s[i+2] == 'x' && s[i+4] == '-') || (i+4 <= n && s[i:i+4] == "xai-")) {
				hints |= hintAPIKey
			}
		case b == 'S':
			if hints&hintAPIKey == 0 && i+2 < n && s[i+1] == 'G' && s[i+2] == '.' {
				hints |= hintAPIKey
			}
		case b == 'h':
			if hints&hintAPIKey == 0 && i+2 < n && s[i+1] == 'f' && s[i+2] == '_' {
				hints |= hintAPIKey
			}
		case b == 'n':
			if hints&hintAPIKey == 0 && i+3 < n && s[i+1] == 'p' && s[i+2] == 'm' && s[i+3] == '_' {
				hints |= hintAPIKey
			}
		case b == 'p':
			if hints&hintAPIKey == 0 && i+4 < n && s[i+1] == 'y' && s[i+2] == 'p' && s[i+3] == 'i' && s[i+4] == '-' {
				hints |= hintAPIKey
			}
		}
	}
	if hasEq && hasQuerySep {
		hints |= hintQueryParam
	}
	if hasSchemeSep && hasAt {
		hints |= hintDBPass
	}
	if digits >= 13 {
		hints |= hintCard
	}
	return hints
}

func ruleHintMask(idx int) uint16 {
	switch idx {
	case 0:
		return hintPrivateKey
	case 1:
		return hintAPIKey
	case 2:
		return hintJWT
	case 3:
		return hintBearer
	case 4, 5, 6, 7:
		return hintQueryParam
	case 8:
		return hintDBPass
	case 9, 10, 11, 12, 13:
		return hintKeyAssign
	case 14:
		return hintCard
	default:
		return ^uint16(0)
	}
}

func isInvisibleFormatRune(r rune) bool {
	return (r >= 0xE0000 && r <= 0xE007F) ||
		(r >= 0x200B && r <= 0x200F) ||
		(r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2060 && r <= 0x206F) ||
		r == 0xFEFF
}

func stripInvisibleRunesWithMap(s string) (string, []int, bool) {
	for i, r := range s {
		if isInvisibleFormatRune(r) {
			var b strings.Builder
			b.Grow(len(s))
			origOffsets := make([]int, 0, len(s)+1)
			b.WriteString(s[:i])
			for j := 0; j < i; j++ {
				origOffsets = append(origOffsets, j)
			}
			for pos := i; pos < len(s); {
				rr, size := utf8.DecodeRuneInString(s[pos:])
				if !isInvisibleFormatRune(rr) {
					b.WriteString(s[pos : pos+size])
					for k := 0; k < size; k++ {
						origOffsets = append(origOffsets, pos+k)
					}
				}
				pos += size
			}
			origOffsets = append(origOffsets, len(s))
			return b.String(), origOffsets, true
		}
	}
	return s, nil, false
}

// MaskString replaces all rule-matched secrets in input with stable in-memory placeholders.
func (v *SecretVault) MaskString(input string) (string, int) {
	if v == nil || input == "" {
		return input, 0
	}
	if clean, origOffsets, stripped := stripInvisibleRunesWithMap(input); stripped {
		return v.maskStringWithInvisibleMap(input, clean, origOffsets)
	}
	hints := scanSecretHints(input)
	if hints == 0 {
		if v.vaultedCount.Load() == 0 {
			return input, 0
		}
		if knownMasked, kn := v.maskKnownVaulted(input); kn > 0 {
			v.maskedCount.Add(uint64(kn))
			return knownMasked, kn
		}
		return input, 0
	}
	out := input
	total := 0
	for idx, rule := range secretRules {
		if hints&ruleHintMask(idx) == 0 {
			continue
		}
		if rule.group == 0 {
			if rule.validateBounds == nil {
				out = rule.re.ReplaceAllStringFunc(out, func(match string) string {
					if strings.HasPrefix(match, "{{") && strings.HasSuffix(match, "}}") {
						return match
					}
					if rule.validate != nil && !rule.validate(match) {
						return match
					}
					total++
					return v.tokenFor(rule.kind, match)
				})
				continue
			}
			locs := rule.re.FindAllStringIndex(out, -1)
			if len(locs) == 0 {
				continue
			}
			var b strings.Builder
			last := 0
			for _, loc := range locs {
				gs, ge := loc[0], loc[1]
				match := out[gs:ge]
				if strings.HasPrefix(match, "{{") && strings.HasSuffix(match, "}}") {
					continue
				}
				if !rule.validateBounds(out, gs, ge) {
					continue
				}
				if rule.validate != nil && !rule.validate(match) {
					continue
				}
				b.WriteString(out[last:gs])
				b.WriteString(v.tokenFor(rule.kind, match))
				last = ge
				total++
			}
			if last > 0 {
				b.WriteString(out[last:])
				out = b.String()
			}
			continue
		}
		locs := rule.re.FindAllStringSubmatchIndex(out, -1)
		if len(locs) == 0 {
			continue
		}
		var b strings.Builder
		last := 0
		for _, loc := range locs {
			gs, ge := loc[rule.group*2], loc[rule.group*2+1]
			if gs < 0 || ge <= gs {
				continue
			}
			secret := out[gs:ge]
			if strings.HasPrefix(secret, "{{") && strings.HasSuffix(secret, "}}") {
				continue
			}
			if rule.validate != nil && !rule.validate(secret) {
				continue
			}
			if rule.validateBounds != nil && !rule.validateBounds(out, gs, ge) {
				continue
			}
			b.WriteString(out[last:gs])
			b.WriteString(v.tokenFor(rule.kind, secret))
			last = ge
			total++
		}
		if last > 0 {
			b.WriteString(out[last:])
			out = b.String()
		}
	}
	if knownMasked, kn := v.maskKnownVaulted(out); kn > 0 {
		out = knownMasked
		total += kn
	}
	if total > 0 {
		v.maskedCount.Add(uint64(total))
	}
	return out, total
}

func (v *SecretVault) maskStringWithInvisibleMap(orig, clean string, origOffsets []int) (string, int) {
	hints := scanSecretHints(clean)
	if hints == 0 && v.vaultedCount.Load() == 0 {
		return orig, 0
	}
	type matchedSpan struct {
		start int
		end   int
		tok   string
	}
	var spans []matchedSpan
	overlaps := func(s, e int) bool {
		for _, sp := range spans {
			if s < sp.end && sp.start < e {
				return true
			}
		}
		return false
	}
	if hints != 0 {
		for idx, rule := range secretRules {
			if hints&ruleHintMask(idx) == 0 {
				continue
			}
			if rule.group == 0 {
				locs := rule.re.FindAllStringIndex(clean, -1)
				for _, loc := range locs {
					gs, ge := loc[0], loc[1]
					match := clean[gs:ge]
					if strings.HasPrefix(match, "{{") && strings.HasSuffix(match, "}}") {
						continue
					}
					if overlaps(gs, ge) {
						continue
					}
					if rule.validate != nil && !rule.validate(match) {
						continue
					}
					if rule.validateBounds != nil && !rule.validateBounds(clean, gs, ge) {
						continue
					}
					spans = append(spans, matchedSpan{start: gs, end: ge, tok: v.tokenFor(rule.kind, match)})
				}
				continue
			}
			locs := rule.re.FindAllStringSubmatchIndex(clean, -1)
			for _, loc := range locs {
				gs, ge := loc[rule.group*2], loc[rule.group*2+1]
				if gs < 0 || ge <= gs {
					continue
				}
				secret := clean[gs:ge]
				if strings.HasPrefix(secret, "{{") && strings.HasSuffix(secret, "}}") {
					continue
				}
				if overlaps(gs, ge) {
					continue
				}
				if rule.validate != nil && !rule.validate(secret) {
					continue
				}
				if rule.validateBounds != nil && !rule.validateBounds(clean, gs, ge) {
					continue
				}
				spans = append(spans, matchedSpan{start: gs, end: ge, tok: v.tokenFor(rule.kind, secret)})
			}
		}
	}
	for _, e := range v.knownEntries() {
		off := 0
		for off < len(clean) {
			idx := strings.Index(clean[off:], e.val)
			if idx < 0 {
				break
			}
			gs := off + idx
			ge := gs + len(e.val)
			if overlaps(gs, ge) {
				off = gs + 1
				continue
			}
			spans = append(spans, matchedSpan{start: gs, end: ge, tok: e.tok})
			off = ge
		}
	}
	if len(spans) == 0 {
		return orig, 0
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end < spans[j].end
	})
	var b strings.Builder
	b.Grow(len(orig))
	last := 0
	applied := 0
	for _, sp := range spans {
		os := origOffsets[sp.start]
		oe := origOffsets[sp.end-1] + 1
		if os < last {
			continue
		}
		b.WriteString(orig[last:os])
		b.WriteString(sp.tok)
		last = oe
		applied++
	}
	b.WriteString(orig[last:])
	if applied > 0 {
		v.maskedCount.Add(uint64(applied))
	}
	return b.String(), applied
}

// UnmaskString restores any vaulted {{KIND_xxxxxxxx}} placeholders back to their original values.
func (v *SecretVault) UnmaskString(input string) string {
	if v == nil || input == "" || !strings.Contains(input, "{{") {
		return input
	}
	restored := 0
	out := placeholderRE.ReplaceAllStringFunc(input, func(tok string) string {
		v.mu.RLock()
		orig, ok := v.tokenToVal[tok]
		v.mu.RUnlock()
		if !ok {
			return tok
		}
		restored++
		return orig
	})
	if restored > 0 {
		v.unmaskedCount.Add(uint64(restored))
	}
	return out
}

// MaskValue recursively masks string values in maps and slices while preserving structural keys.
func (v *SecretVault) MaskValue(val any) (any, int) {
	if v == nil || val == nil {
		return val, 0
	}
	switch x := val.(type) {
	case string:
		return v.MaskString(x)
	case map[string]any:
		var out map[string]any
		total := 0
		for k, item := range x {
			var masked any
			var n int
			if skipMaskKeys[k] {
				if s, ok := item.(string); ok {
					var ks string
					ks, n = v.maskKnownVaulted(s)
					if n > 0 {
						v.maskedCount.Add(uint64(n))
						masked = ks
					}
				}
			} else {
				masked, n = v.MaskValue(item)
			}
			if n > 0 {
				if out == nil {
					out = make(map[string]any, len(x))
					for ck, cv := range x {
						out[ck] = cv
					}
				}
				out[k] = masked
				total += n
			}
		}
		if out != nil {
			return out, total
		}
		return x, 0
	case []any:
		var out []any
		total := 0
		for i, item := range x {
			masked, n := v.MaskValue(item)
			if n > 0 {
				if out == nil {
					out = make([]any, len(x))
					copy(out, x)
				}
				out[i] = masked
				total += n
			}
		}
		if out != nil {
			return out, total
		}
		return x, 0
	case json.RawMessage:
		if len(x) == 0 || !utf8.Valid(x) {
			return x, 0
		}
		masked, n := v.MaskString(string(x))
		if n == 0 {
			return x, 0
		}
		return json.RawMessage(masked), n
	case []byte:
		if len(x) == 0 || !utf8.Valid(x) {
			return x, 0
		}
		masked, n := v.MaskString(string(x))
		if n == 0 {
			return x, 0
		}
		return []byte(masked), n
	case []string:
		var out []string
		total := 0
		for i, item := range x {
			masked, n := v.MaskString(item)
			if n > 0 {
				if out == nil {
					out = make([]string, len(x))
					copy(out, x)
				}
				out[i] = masked
				total += n
			}
		}
		if out != nil {
			return out, total
		}
		return x, 0
	default:
		masked, n := v.maskReflectValue(reflect.ValueOf(val), make(map[uintptr]bool))
		if n > 0 && masked.IsValid() {
			return masked.Interface(), n
		}
		return val, 0
	}
}

func shouldSkipStructField(sf reflect.StructField) bool {
	if tag := sf.Tag.Get("json"); tag != "" {
		name, _, _ := strings.Cut(tag, ",")
		if name != "" && name != "-" {
			return skipMaskKeys[name]
		}
	}
	return skipMaskKeys[strings.ToLower(sf.Name)]
}

func (v *SecretVault) maskReflectValue(rv reflect.Value, visited map[uintptr]bool) (reflect.Value, int) {
	if !rv.IsValid() {
		return rv, 0
	}
	switch rv.Kind() {
	case reflect.String:
		masked, n := v.MaskString(rv.String())
		if n == 0 {
			return rv, 0
		}
		return reflect.ValueOf(masked).Convert(rv.Type()), n
	case reflect.Interface:
		if rv.IsNil() {
			return rv, 0
		}
		elem, n := v.maskReflectValue(rv.Elem(), visited)
		if n == 0 {
			return rv, 0
		}
		return elem, n
	case reflect.Pointer:
		if rv.IsNil() {
			return rv, 0
		}
		ptr := rv.Pointer()
		if visited[ptr] {
			return rv, 0
		}
		visited[ptr] = true
		defer delete(visited, ptr)
		elem, n := v.maskReflectValue(rv.Elem(), visited)
		if n == 0 {
			return rv, 0
		}
		out := reflect.New(rv.Type().Elem())
		out.Elem().Set(elem)
		return out, n
	case reflect.Struct:
		var out reflect.Value
		total := 0
		rt := rv.Type()
		for i := 0; i < rv.NumField(); i++ {
			sf := rt.Field(i)
			if !sf.IsExported() {
				continue
			}
			var masked reflect.Value
			var n int
			if shouldSkipStructField(sf) {
				masked, n = v.maskKnownReflectValue(rv.Field(i))
			} else {
				masked, n = v.maskReflectValue(rv.Field(i), visited)
			}
			if n > 0 {
				if !out.IsValid() {
					out = reflect.New(rt).Elem()
					out.Set(rv)
				}
				out.Field(i).Set(masked)
				total += n
			}
		}
		if total > 0 {
			return out, total
		}
		return rv, 0
	case reflect.Slice:
		if rv.IsNil() || rv.Len() == 0 {
			return rv, 0
		}
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			raw := rv.Bytes()
			if !utf8.Valid(raw) {
				return rv, 0
			}
			masked, n := v.MaskString(string(raw))
			if n == 0 {
				return rv, 0
			}
			out := reflect.MakeSlice(rv.Type(), len(masked), len(masked))
			reflect.Copy(out, reflect.ValueOf([]byte(masked)))
			return out, n
		}
		ptr := rv.Pointer()
		if visited[ptr] {
			return rv, 0
		}
		visited[ptr] = true
		defer delete(visited, ptr)
		var out reflect.Value
		total := 0
		for i := 0; i < rv.Len(); i++ {
			masked, n := v.maskReflectValue(rv.Index(i), visited)
			if n > 0 {
				if !out.IsValid() {
					out = reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
					reflect.Copy(out, rv)
				}
				out.Index(i).Set(masked)
				total += n
			}
		}
		if total > 0 {
			return out, total
		}
		return rv, 0
	case reflect.Array:
		var out reflect.Value
		total := 0
		for i := 0; i < rv.Len(); i++ {
			masked, n := v.maskReflectValue(rv.Index(i), visited)
			if n > 0 {
				if !out.IsValid() {
					out = reflect.New(rv.Type()).Elem()
					out.Set(rv)
				}
				out.Index(i).Set(masked)
				total += n
			}
		}
		if total > 0 {
			return out, total
		}
		return rv, 0
	case reflect.Map:
		if rv.IsNil() || rv.Len() == 0 {
			return rv, 0
		}
		ptr := rv.Pointer()
		if visited[ptr] {
			return rv, 0
		}
		visited[ptr] = true
		defer delete(visited, ptr)
		var out reflect.Value
		total := 0
		iter := rv.MapRange()
		for iter.Next() {
			k := iter.Key()
			var masked reflect.Value
			var n int
			if k.Kind() == reflect.String && skipMaskKeys[k.String()] {
				masked, n = v.maskKnownReflectValue(iter.Value())
			} else {
				masked, n = v.maskReflectValue(iter.Value(), visited)
			}
			if n > 0 {
				if !out.IsValid() {
					out = reflect.MakeMapWithSize(rv.Type(), rv.Len())
					copyIter := rv.MapRange()
					for copyIter.Next() {
						out.SetMapIndex(copyIter.Key(), copyIter.Value())
					}
				}
				out.SetMapIndex(k, masked)
				total += n
			}
		}
		if total > 0 {
			return out, total
		}
		return rv, 0
	default:
		return rv, 0
	}
}

// UnmaskValue recursively restores vaulted placeholders in incoming tool arguments.
func (v *SecretVault) UnmaskValue(val any) any {
	if v == nil || val == nil {
		return val
	}
	switch x := val.(type) {
	case string:
		return v.UnmaskString(x)
	case map[string]any:
		var out map[string]any
		for k, item := range x {
			if skipMaskKeys[k] {
				continue
			}
			unmasked := v.UnmaskValue(item)
			if sOrig, ok := item.(string); ok {
				if sNew, ok2 := unmasked.(string); ok2 && sNew != sOrig {
					if out == nil {
						out = make(map[string]any, len(x))
						for ck, cv := range x {
							out[ck] = cv
						}
					}
					out[k] = unmasked
				}
			} else if unmasked != nil {
				if out == nil {
					out = make(map[string]any, len(x))
					for ck, cv := range x {
						out[ck] = cv
					}
				}
				out[k] = unmasked
			}
		}
		if out != nil {
			return out
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = v.UnmaskValue(item)
		}
		return out
	default:
		return val
	}
}

// Stats returns current masking counts (never secret values).
func (v *SecretVault) Stats() SecretMaskStats {
	if v == nil {
		return SecretMaskStats{}
	}
	v.mu.RLock()
	n := len(v.tokenToVal)
	v.mu.RUnlock()
	return SecretMaskStats{
		VaultedSecrets: n,
		MaskedCount:    v.maskedCount.Load(),
		UnmaskedCount:  v.unmaskedCount.Load(),
	}
}
