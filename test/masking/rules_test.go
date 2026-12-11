package masking_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LazyGreed/gemini-harness/internal/masking"
)

func TestDefaultRuleSetDeterministicFiltering(t *testing.T) {
	t.Parallel()
	rs := masking.DefaultRuleSet()

	raw := strings.Join([]string{
		"\x1b[32mPASS\x1b[0m internal/core",
		"Downloading 10%\rDownloading 60%\rDownloaded artifact.tar.gz",
		"⠋",
		"[=====>    ] 55%",
		"go: downloading github.com/example/pkg v1.0.0",
		"npm warn deprecated foo@1.0.0: use bar",
		"a1b2c3d4: Pulling fs layer",
		"retrying connection to upstream",
		"retrying connection to upstream",
		"retrying connection to upstream",
		"retrying connection to upstream",
		"final result: ok",
	}, "\n") + "\n"

	res := rs.Mask(raw)

	if res.OriginalBytes != len(raw) {
		t.Fatalf("OriginalBytes = %d, want %d", res.OriginalBytes, len(raw))
	}
	if res.MaskedBytes != len(res.Masked) {
		t.Fatalf("MaskedBytes = %d, want %d", res.MaskedBytes, len(res.Masked))
	}
	if res.Truncated {
		t.Fatalf("expected Truncated=false")
	}

	want := strings.Join([]string{
		"PASS internal/core",
		"Downloaded artifact.tar.gz",
		"retrying connection to upstream",
		"[repeated 4 times]",
		"final result: ok",
	}, "\n") + "\n"

	if res.Masked != want {
		t.Fatalf("Masked mismatch:\ngot:\n%q\nwant:\n%q", res.Masked, want)
	}

	// 5 dropped boilerplate/spinner lines + 3 collapsed duplicates = 8 removed lines.
	if res.RemovedLines != 8 {
		t.Fatalf("RemovedLines = %d, want 8", res.RemovedLines)
	}

	for _, wantRule := range []string{
		"strip_ansi",
		"collapse_cr",
		"drop_progress_spinners",
		"drop_go_downloading",
		"drop_npm_warn_deprecated",
		"drop_docker_layer_progress",
		"collapse_consecutive_duplicates",
	} {
		if !slices.Contains(res.AppliedRules, wantRule) {
			t.Errorf("expected AppliedRules to contain %q, got %v", wantRule, res.AppliedRules)
		}
	}

	// Determinism check: identical input yields identical output.
	res2 := rs.Mask(raw)
	if res2.Masked != res.Masked || res2.RemovedLines != res.RemovedLines || !slices.Equal(res2.AppliedRules, res.AppliedRules) {
		t.Fatalf("non-deterministic Mask output")
	}
}

func TestCustomRulesAndValidation(t *testing.T) {
	t.Parallel()
	rs, err := masking.NewRuleSet(
		masking.Rule{
			Name:      "drop_debug_prefix",
			Kind:      masking.RuleKindDropLinePrefix,
			Prefix:    "DEBUG:",
			TrimSpace: true,
		},
		masking.Rule{
			Name:        "redact_token",
			Kind:        masking.RuleKindReplaceRegex,
			Pattern:     `token=[A-Za-z0-9_-]+`,
			Replacement: "token=[REDACTED]",
		},
		masking.Rule{
			Name:     "disabled_rule",
			Kind:     masking.RuleKindDropLinePrefix,
			Prefix:   "KEEP:",
			Disabled: true,
		},
	)
	if err != nil {
		t.Fatalf("NewRuleSet: %v", err)
	}

	input := "  DEBUG: verbose trace\nKEEP: request token=secret_abc123\n"
	res := rs.Mask(input)
	want := "KEEP: request token=[REDACTED]\n"
	if res.Masked != want {
		t.Fatalf("Masked = %q, want %q", res.Masked, want)
	}
	if res.RemovedLines != 1 {
		t.Fatalf("RemovedLines = %d, want 1", res.RemovedLines)
	}
	if !slices.Equal(res.AppliedRules, []string{"drop_debug_prefix", "redact_token"}) {
		t.Fatalf("AppliedRules = %v", res.AppliedRules)
	}

	// Invalid rule configurations must fail with ErrInvalidRule.
	badRules := []masking.Rule{
		{Name: "", Kind: masking.RuleKindStripANSI},
		{Name: "bad_kind", Kind: masking.RuleKind("unknown")},
		{Name: "missing_regex", Kind: masking.RuleKindDropLineRegex},
		{Name: "bad_regex", Kind: masking.RuleKindDropLineRegex, Pattern: "[unclosed"},
		{Name: "missing_prefix", Kind: masking.RuleKindDropLinePrefix},
	}
	for _, r := range badRules {
		if err := rs.Add(r); !errors.Is(err, masking.ErrInvalidRule) {
			t.Errorf("Add(%+v) err = %v, want ErrInvalidRule", r, err)
		}
	}
}

func TestMaskWithOptionsUTF8Truncation(t *testing.T) {
	t.Parallel()
	rs := masking.DefaultRuleSet()
	input := "status: 🚀🚀🚀🚀 complete"
	res := rs.MaskWithOptions(input, masking.MaskOptions{MaxBytes: 14})
	if !res.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	if res.MaskedBytes > 14 {
		t.Fatalf("MaskedBytes = %d, want <= 14", res.MaskedBytes)
	}
	if !utf8.ValidString(res.Masked) {
		t.Fatalf("truncated output is not valid UTF-8: %q", res.Masked)
	}
}

func TestCollapseDuplicatesThresholdPreservesPairs(t *testing.T) {
	t.Parallel()
	rs := masking.DefaultRuleSet()

	pairInput := strings.Join([]string{
		"func f() {",
		"    if true {",
		"    }",
		"    }",
		"  - name: default",
		"  - name: default",
		"}",
	}, "\n") + "\n"
	pairRes := rs.Mask(pairInput)
	if pairRes.Masked != pairInput {
		t.Fatalf("consecutive pairs should be preserved:\ngot:\n%q\nwant:\n%q", pairRes.Masked, pairInput)
	}
	if pairRes.RemovedLines != 0 {
		t.Fatalf("RemovedLines = %d, want 0", pairRes.RemovedLines)
	}

	tripleInput := "warn: retry\nwarn: retry\nwarn: retry\ndone\n"
	tripleRes := rs.Mask(tripleInput)
	wantTriple := "warn: retry\n[repeated 3 times]\ndone\n"
	if tripleRes.Masked != wantTriple {
		t.Fatalf("3+ duplicates should collapse:\ngot:\n%q\nwant:\n%q", tripleRes.Masked, wantTriple)
	}
	if tripleRes.RemovedLines != 2 {
		t.Fatalf("RemovedLines = %d, want 2", tripleRes.RemovedLines)
	}
}
