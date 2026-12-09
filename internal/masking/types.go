package masking

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	// ErrInvalidRule indicates a malformed or unsupported masking rule configuration.
	ErrInvalidRule = errors.New("masking: invalid rule")
)

// RuleKind identifies the deterministic transformation performed by a Rule.
type RuleKind string

const (
	// RuleKindStripANSI strips ANSI escape sequences (CSI, OSC, ESC).
	RuleKindStripANSI RuleKind = "strip_ansi"
	// RuleKindCollapseCR resolves carriage-return overwrites from progress bars and spinners.
	RuleKindCollapseCR RuleKind = "collapse_cr"
	// RuleKindCollapseDuplicates collapses consecutive identical non-empty lines with [repeated N times].
	RuleKindCollapseDuplicates RuleKind = "collapse_duplicates"
	// RuleKindDropLineRegex drops any line matching Pattern.
	RuleKindDropLineRegex RuleKind = "drop_line_regex"
	// RuleKindDropLinePrefix drops any line starting with Prefix (after optional leading whitespace if TrimSpace is set).
	RuleKindDropLinePrefix RuleKind = "drop_line_prefix"
	// RuleKindReplaceRegex replaces matches of Pattern with Replacement.
	RuleKindReplaceRegex RuleKind = "replace_regex"
)

// Valid reports whether k is a recognized RuleKind.
func (k RuleKind) Valid() bool {
	switch k {
	case RuleKindStripANSI,
		RuleKindCollapseCR,
		RuleKindCollapseDuplicates,
		RuleKindDropLineRegex,
		RuleKindDropLinePrefix,
		RuleKindReplaceRegex:
		return true
	default:
		return false
	}
}

// Rule defines a single deterministic output masking rule.
type Rule struct {
	Name        string   `json:"name"`
	Kind        RuleKind `json:"kind"`
	Pattern     string   `json:"pattern,omitempty"`
	Prefix      string   `json:"prefix,omitempty"`
	Replacement string   `json:"replacement,omitempty"`
	TrimSpace   bool     `json:"trim_space,omitempty"`
	Disabled    bool     `json:"disabled,omitempty"`
}

// Validate checks rule fields and compiles any regex pattern to verify syntax.
func (r Rule) Validate() (*regexp.Regexp, error) {
	if strings.TrimSpace(r.Name) == "" {
		return nil, fmt.Errorf("%w: name is required", ErrInvalidRule)
	}
	if !r.Kind.Valid() {
		return nil, fmt.Errorf("%w: unknown kind %q", ErrInvalidRule, r.Kind)
	}
	switch r.Kind {
	case RuleKindDropLineRegex, RuleKindReplaceRegex:
		if r.Pattern == "" {
			return nil, fmt.Errorf("%w: rule %q requires pattern", ErrInvalidRule, r.Name)
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return nil, fmt.Errorf("%w: rule %q invalid regex: %w", ErrInvalidRule, r.Name, err)
		}
		return re, nil
	case RuleKindDropLinePrefix:
		if r.Prefix == "" {
			return nil, fmt.Errorf("%w: rule %q requires prefix", ErrInvalidRule, r.Name)
		}
	}
	return nil, nil
}

// MaskOptions configures optional post-masking bounds.
type MaskOptions struct {
	MaxBytes int
}

// MaskResult describes the deterministic output of applying a RuleSet.
type MaskResult struct {
	Masked        string   `json:"masked"`
	OriginalBytes int      `json:"original_bytes"`
	MaskedBytes   int      `json:"masked_bytes"`
	RemovedLines  int      `json:"removed_lines"`
	AppliedRules  []string `json:"applied_rules"`
	Truncated     bool     `json:"truncated"`
}

type compiledRule struct {
	rule Rule
	re   *regexp.Regexp
}
