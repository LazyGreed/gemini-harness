package jobs_test

import (
	"context"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/jobs"
)

func TestManagerSetPolicyLiveReload(t *testing.T) {
	root := t.TempDir()
	m := manager(t, root, mockBuilder(root), jobs.Options{
		MaxRunning:    2,
		MaxGPU:        1,
		AllowGPU:      false,
		AllowNetwork:  false,
		ManageNetwork: true,
	})

	ctx := context.Background()

	// Initially GPU jobs are rejected.
	if _, err := m.Call(ctx, "job_start", map[string]any{
		"command":   "echo hi",
		"allow_gpu": true,
	}); err == nil || !strings.Contains(err.Error(), "GPU jobs are disabled") {
		t.Fatalf("expected GPU job rejection when AllowGPU=false, got: %v", err)
	}

	// Enable GPU and network live via SetPolicy.
	m.SetPolicy(true, true)

	res, err := m.Call(ctx, "job_start", map[string]any{
		"command":   "echo gpu-ok",
		"allow_gpu": true,
	})
	if err != nil {
		t.Fatalf("expected GPU job admission after SetPolicy(true, true), got: %v", err)
	}
	resMap, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type: %T", res)
	}
	if resMap["allow_network"] != true {
		t.Fatalf("expected ManageNetwork to apply live AllowNetwork=true, got: %+v", resMap)
	}

	// Disable GPU and network live via SetPolicy.
	m.SetPolicy(false, false)

	if _, err := m.Call(ctx, "job_start", map[string]any{
		"command":   "echo gpu-blocked",
		"allow_gpu": true,
	}); err == nil || !strings.Contains(err.Error(), "GPU jobs are disabled") {
		t.Fatalf("expected GPU job rejection after SetPolicy(false, false), got: %v", err)
	}
}
