package dispatch_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/dispatch"
)

func TestDescribeCompactWithFivePiPackagesUnder10KBAndTruncated(t *testing.T) {
	t.Parallel()

	longDoc := strings.Repeat("Detailed Pi tool usage documentation covering parameters, examples, and edge cases. ", 25)
	if len(longDoc) <= dispatch.MaxPiSummaryChars {
		t.Fatalf("test fixture must exceed %d chars", dispatch.MaxPiSummaryChars)
	}

	fullTools := map[string]string{}
	extraTools := make([]map[string]string, 0, 25)
	for pkg := 1; pkg <= 5; pkg++ {
		for tool := 1; tool <= 5; tool++ {
			shortName := fmt.Sprintf("pkg%d_tool%d", pkg, tool)
			fullTools[shortName] = fmt.Sprintf("Package %d Tool %d: %s", pkg, tool, longDoc)
			extraTools = append(extraTools, map[string]string{
				"name":        "pi:" + shortName,
				"description": fullTools[shortName],
			})
		}
	}

	ops := dispatch.HarnessCatalog(60)
	catalog := make(map[string]dispatch.Operation, len(ops))
	for _, op := range ops {
		catalog[op.Name] = op
	}
	published := dispatch.ToolSignatures("compact", catalog)
	d := dispatch.New(ops, published, nil, nil, nil)
	d.SetDescribeExtra(func() map[string]any {
		return map[string]any{
			"pi_tools": extraTools,
		}
	})
	d.SetPiExtLookup(func(toolName string) (dispatch.Operation, bool) {
		desc, ok := fullTools[toolName]
		if !ok {
			return dispatch.Operation{}, false
		}
		return dispatch.NewPiToolOperation(toolName, desc, map[string]any{"type": "object"}), true
	})

	ctx := context.Background()

	// 1. describe(compact=true) must stay < 10 KB and cap every Pi summary at <= 160 chars.
	compactResp, err := d.Call(ctx, "describe", map[string]any{"compact": true})
	if err != nil {
		t.Fatalf("describe(compact=true) failed: %v", err)
	}
	rawCompact, err := json.Marshal(compactResp)
	if err != nil {
		t.Fatalf("marshal compact failed: %v", err)
	}
	if len(rawCompact) >= 10*1024 {
		t.Fatalf("describe(compact=true) with 5 Pi packages = %d bytes, want < 10240 bytes", len(rawCompact))
	}
	respMap := compactResp.(map[string]any)
	piList, ok := respMap["pi_tools"].([]map[string]string)
	if !ok || len(piList) != 25 {
		t.Fatalf("expected 25 pi_tools entries, got %T (len=%d)", respMap["pi_tools"], len(piList))
	}
	for _, entry := range piList {
		if len([]rune(entry["description"])) > dispatch.MaxPiSummaryChars {
			t.Fatalf("pi tool %s description len=%d exceeds %d", entry["name"], len([]rune(entry["description"])), dispatch.MaxPiSummaryChars)
		}
	}

	// 2. describe() default must also cap Pi summaries at <= 160 chars.
	defaultResp, err := d.Call(ctx, "describe", map[string]any{})
	if err != nil {
		t.Fatalf("describe() failed: %v", err)
	}
	for _, entry := range defaultResp.(map[string]any)["pi_tools"].([]map[string]string) {
		if len([]rune(entry["description"])) > dispatch.MaxPiSummaryChars {
			t.Fatalf("default describe() pi tool %s description len=%d exceeds %d", entry["name"], len([]rune(entry["description"])), dispatch.MaxPiSummaryChars)
		}
	}

	// 3. describe(name="pi:<tool>") must return the full untruncated description.
	singleResp, err := d.Call(ctx, "describe", map[string]any{"name": "pi:pkg1_tool1"})
	if err != nil {
		t.Fatalf("describe(name=pi:pkg1_tool1) failed: %v", err)
	}
	singleOp, ok := singleResp.(dispatch.Operation)
	if !ok {
		t.Fatalf("expected Operation, got %T", singleResp)
	}
	if singleOp.Description != fullTools["pkg1_tool1"] {
		t.Fatalf("describe(name=pi:pkg1_tool1) truncated description: got %d chars, want %d chars", len(singleOp.Description), len(fullTools["pkg1_tool1"]))
	}
}
