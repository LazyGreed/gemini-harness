package masking

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

var (
	ansiEscapeRE = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
)

// RuleSet holds an ordered sequence of deterministic masking rules.
type RuleSet struct {
	mu    sync.RWMutex
	rules []compiledRule
}

// NewRuleSet constructs a RuleSet from the given rules, validating and compiling all patterns.
func NewRuleSet(rules ...Rule) (*RuleSet, error) {
	rs := &RuleSet{
		rules: make([]compiledRule, 0, len(rules)),
	}
	for _, r := range rules {
		if err := rs.Add(r); err != nil {
			return nil, err
		}
	}
	return rs, nil
}

// DefaultRuleSet returns a pragmatic set of deterministic rules for stripping ANSI escapes,
// collapsing carriage-return progress output, dropping spinner/download boilerplate, and
// collapsing consecutive duplicate lines.
func DefaultRuleSet() *RuleSet {
	rs, err := NewRuleSet(
		Rule{
			Name: "strip_ansi",
			Kind: RuleKindStripANSI,
		},
		Rule{
			Name: "collapse_cr",
			Kind: RuleKindCollapseCR,
		},
		Rule{
			Name:    "drop_progress_spinners",
			Kind:    RuleKindDropLineRegex,
			Pattern: `^\s*(?:[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏|/\\-]\s*$|(?:\d{1,3}%\s*)?[\[\|][#=\-\s>█▓▒░━╸]+[\]\|]\s*\d{0,3}%?\s*$)`,
		},
		Rule{
			Name:      "drop_go_downloading",
			Kind:      RuleKindDropLinePrefix,
			Prefix:    "go: downloading ",
			TrimSpace: true,
		},
		Rule{
			Name:      "drop_npm_notice",
			Kind:      RuleKindDropLinePrefix,
			Prefix:    "npm notice",
			TrimSpace: true,
		},
		Rule{
			Name:      "drop_npm_warn_deprecated",
			Kind:      RuleKindDropLinePrefix,
			Prefix:    "npm warn deprecated ",
			TrimSpace: true,
		},
		Rule{
			Name:    "drop_docker_layer_progress",
			Kind:    RuleKindDropLineRegex,
			Pattern: `^[0-9a-f]{6,12}:\s+(?:Pulling fs layer|Waiting|Downloading|Extracting|Verifying Checksum|Download complete|Already exists)\b.*$`,
		},
		Rule{
			Name: "collapse_consecutive_duplicates",
			Kind: RuleKindCollapseDuplicates,
		},
	)
	if err != nil {
		// Built-in default rules are statically defined and must always compile.
		panic(fmt.Sprintf("masking: invalid built-in default rules: %v", err))
	}
	return rs
}

// Add validates, compiles, and appends rule to the RuleSet.
func (rs *RuleSet) Add(rule Rule) error {
	re, err := rule.Validate()
	if err != nil {
		return err
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.rules = append(rs.rules, compiledRule{rule: rule, re: re})
	return nil
}

// Rules returns a copy of the configured rules in execution order.
func (rs *RuleSet) Rules() []Rule {
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	out := make([]Rule, len(rs.rules))
	for i, cr := range rs.rules {
		out[i] = cr.rule
	}
	return out
}

// Mask applies all enabled rules in order to input without byte truncation.
func (rs *RuleSet) Mask(input string) MaskResult {
	return rs.MaskWithOptions(input, MaskOptions{})
}

// MaskWithOptions applies all enabled rules in order and optionally truncates to opts.MaxBytes.
func (rs *RuleSet) MaskWithOptions(input string, opts MaskOptions) MaskResult {
	rs.mu.RLock()
	snapshot := make([]compiledRule, len(rs.rules))
	copy(snapshot, rs.rules)
	rs.mu.RUnlock()

	res := MaskResult{
		OriginalBytes: len(input),
		AppliedRules:  []string{},
	}

	cur := input
	for _, cr := range snapshot {
		if cr.rule.Disabled {
			continue
		}
		var changed bool
		var removed int
		switch cr.rule.Kind {
		case RuleKindStripANSI:
			cur, changed = applyStripANSI(cur)
		case RuleKindCollapseCR:
			cur, changed = applyCollapseCR(cur)
		case RuleKindDropLineRegex:
			cur, removed, changed = applyDropLines(cur, func(line string) bool {
				return cr.re.MatchString(line)
			})
		case RuleKindDropLinePrefix:
			prefix := cr.rule.Prefix
			trim := cr.rule.TrimSpace
			cur, removed, changed = applyDropLines(cur, func(line string) bool {
				target := line
				if trim {
					target = strings.TrimSpace(line)
				}
				return strings.HasPrefix(target, prefix)
			})
		case RuleKindReplaceRegex:
			next := cr.re.ReplaceAllString(cur, cr.rule.Replacement)
			if next != cur {
				cur = next
				changed = true
			}
		case RuleKindCollapseDuplicates:
			cur, removed, changed = applyCollapseDuplicates(cur)
		}

		res.RemovedLines += removed
		if changed {
			res.AppliedRules = append(res.AppliedRules, cr.rule.Name)
		}
	}

	if opts.MaxBytes > 0 && len(cur) > opts.MaxBytes {
		cur = safefs.TruncateUTF8(cur, opts.MaxBytes)
		res.Truncated = true
	}

	res.Masked = cur
	res.MaskedBytes = len(cur)
	return res
}

func applyStripANSI(input string) (string, bool) {
	if !strings.ContainsRune(input, '\x1b') {
		return input, false
	}
	cleaned := ansiEscapeRE.ReplaceAllString(input, "")
	return cleaned, cleaned != input
}

func applyCollapseCR(input string) (string, bool) {
	if !strings.ContainsRune(input, '\r') {
		return input, false
	}
	// Normalize CRLF first; only standalone carriage returns represent overwrite frames.
	normalized := strings.ReplaceAll(input, "\r\n", "\n")
	if !strings.ContainsRune(normalized, '\r') {
		return normalized, false
	}

	hasTrailingNL := strings.HasSuffix(normalized, "\n")
	lines := splitLinesPreserveEmpty(normalized)
	changed := false
	for i, line := range lines {
		if !strings.ContainsRune(line, '\r') {
			continue
		}
		changed = true
		parts := strings.Split(line, "\r")
		resolved := ""
		for j := len(parts) - 1; j >= 0; j-- {
			if parts[j] != "" {
				resolved = parts[j]
				break
			}
		}
		lines[i] = resolved
	}
	return joinLines(lines, hasTrailingNL), changed
}

func applyDropLines(input string, shouldDrop func(line string) bool) (string, int, bool) {
	if input == "" {
		return "", 0, false
	}
	hasTrailingNL := strings.HasSuffix(input, "\n")
	lines := splitLinesPreserveEmpty(input)
	kept := make([]string, 0, len(lines))
	removed := 0
	for _, line := range lines {
		if shouldDrop(line) {
			removed++
			continue
		}
		kept = append(kept, line)
	}
	if removed == 0 {
		return input, 0, false
	}
	if len(kept) == 0 {
		return "", removed, true
	}
	return joinLines(kept, hasTrailingNL), removed, true
}

func applyCollapseDuplicates(input string) (string, int, bool) {
	if input == "" {
		return "", 0, false
	}
	hasTrailingNL := strings.HasSuffix(input, "\n")
	lines := splitLinesPreserveEmpty(input)
	if len(lines) < 2 {
		return input, 0, false
	}

	out := make([]string, 0, len(lines))
	removed := 0
	changed := false

	i := 0
	for i < len(lines) {
		line := lines[i]
		j := i + 1
		for j < len(lines) && lines[j] == line {
			j++
		}
		count := j - i
		if count >= 2 && strings.TrimSpace(line) != "" {
			out = append(out, line, fmt.Sprintf("[repeated %d times]", count))
			removed += count - 1
			changed = true
		} else {
			for k := i; k < j; k++ {
				out = append(out, lines[k])
			}
		}
		i = j
	}
	if !changed {
		return input, 0, false
	}
	return joinLines(out, hasTrailingNL), removed, true
}

func splitLinesPreserveEmpty(s string) []string {
	trimmed := strings.TrimSuffix(s, "\n")
	return strings.Split(trimmed, "\n")
}

func joinLines(lines []string, trailingNL bool) string {
	joined := strings.Join(lines, "\n")
	if trailingNL && joined != "" {
		return joined + "\n"
	}
	return joined
}
