package devtools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMonitorBlocksTOCTOUSymlinkSwap(t *testing.T) {
	root := t.TempDir()
	secretDir := filepath.Join(root, ".harness", "private")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(secretDir, "dummy_secret.txt")
	if err := os.WriteFile(secretPath, []byte("DUMMY_MONITOR_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, kind := range []string{"file", "log"} {
		t.Run(kind, func(t *testing.T) {
			watchRel := "watch_" + kind + ".txt"
			watchAbs := filepath.Join(root, watchRel)

			done := make(chan struct{})
			go func() {
				defer close(done)
				time.Sleep(40 * time.Millisecond)
				_ = os.Symlink(secretPath, watchAbs)
			}()

			res, err := Monitor(context.Background(), root, MonitorOptions{
				Kind:       kind,
				Target:     watchRel,
				Pattern:    "DUMMY_MONITOR_SECRET",
				IntervalMs: 25,
				TimeoutSec: 1,
				FromStart:  true,
				HostMode:   false,
			})
			<-done
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Matched || res.Match != "" {
				t.Fatalf("expected symlink swap into .harness to be blocked, got matched=%v match=%q", res.Matched, res.Match)
			}
		})
	}
}
