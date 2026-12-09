package artifacts_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/artifacts"
	"github.com/LazyGreed/gemini-harness/test/testutil"
)

func TestStorePutGetReadListDelete(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "artifacts-state")
	store, err := artifacts.NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	ctx := context.Background()
	reportBody := []byte("# Benchmark Report\nAll checks passed.\n")
	wantSum := sha256.Sum256(reportBody)

	art, err := store.Put(ctx, artifacts.PutRequest{
		Name:      "bench-report.md",
		Kind:      artifacts.KindReport,
		Data:      reportBody,
		Labels:    map[string]string{"env": "ci", "suite": "core"},
		SessionID: "sess-alpha",
	})
	if err != nil {
		t.Fatalf("Put report: %v", err)
	}
	if err := art.ID.Validate(); err != nil {
		t.Fatalf("generated ArtifactID invalid: %v", err)
	}
	if art.Size != int64(len(reportBody)) {
		t.Fatalf("Size = %d, want %d", art.Size, len(reportBody))
	}
	if art.SHA256 != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("SHA256 mismatch: got %s", art.SHA256)
	}
	if art.MIMEType == "" {
		t.Fatalf("expected auto-detected MIMEType")
	}

	// Verify blob on disk matches exactly.
	onDisk := testutil.ReadFile(t, filepath.Join(dir, string(art.ID)+".blob"))
	if onDisk != string(reportBody) {
		t.Fatalf("persisted blob mismatch")
	}

	got, err := store.Get(ctx, art.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Name != "bench-report.md" || got.Kind != artifacts.KindReport || got.Labels["suite"] != "core" {
		t.Fatalf("Get returned unexpected artifact: %+v", got)
	}

	// Full read (maxBytes == 0).
	full, truncated, err := store.Read(ctx, art.ID, 0)
	if err != nil {
		t.Fatalf("Read full: %v", err)
	}
	if truncated || !bytes.Equal(full, reportBody) {
		t.Fatalf("Read full mismatch: truncated=%v data=%q", truncated, string(full))
	}

	// Bounded read (maxBytes < size).
	partial, truncated, err := store.Read(ctx, art.ID, 10)
	if err != nil {
		t.Fatalf("Read partial: %v", err)
	}
	if !truncated || !bytes.Equal(partial, reportBody[:10]) {
		t.Fatalf("Read partial mismatch: truncated=%v data=%q", truncated, string(partial))
	}

	// Store a second artifact with explicit PNG signature for MIME detection.
	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D}
	shot, err := store.Put(ctx, artifacts.PutRequest{
		ID:        "shot-login",
		Name:      "login-screen",
		Kind:      artifacts.KindScreenshot,
		Data:      pngHeader,
		Labels:    map[string]string{"env": "ci"},
		SessionID: "sess-beta",
	})
	if err != nil {
		t.Fatalf("Put screenshot: %v", err)
	}
	if !strings.HasPrefix(shot.MIMEType, "image/png") {
		t.Fatalf("MIMEType = %q, want image/png", shot.MIMEType)
	}

	// Filter by Kind.
	reports, err := store.List(ctx, artifacts.ListFilter{Kind: artifacts.KindReport})
	if err != nil {
		t.Fatalf("List kind=report: %v", err)
	}
	if len(reports) != 1 || reports[0].ID != art.ID {
		t.Fatalf("List kind=report = %+v", reports)
	}

	// Filter by SessionID + Labels + Limit.
	byLabel, err := store.List(ctx, artifacts.ListFilter{
		Labels: map[string]string{"env": "ci"},
		Limit:  1,
	})
	if err != nil {
		t.Fatalf("List by label: %v", err)
	}
	if len(byLabel) != 1 {
		t.Fatalf("List limit=1 returned %d items", len(byLabel))
	}

	// Delete and verify ErrNotFound.
	if err := store.Delete(ctx, shot.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Get(ctx, shot.ID); !errors.Is(err, artifacts.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after Delete, got %v", err)
	}
	if _, _, err := store.Read(ctx, shot.ID, 0); !errors.Is(err, artifacts.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on Read after Delete, got %v", err)
	}
}

func TestStoreValidationCancellationAndConcurrency(t *testing.T) {
	t.Parallel()
	store, err := artifacts.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	// Kind enum validation.
	for _, k := range []string{"report", "screenshot", "binary", "log", "diff", "other"} {
		parsed, err := artifacts.ParseKind(k)
		if err != nil || !parsed.Valid() {
			t.Fatalf("ParseKind(%q) failed: %v", k, err)
		}
	}
	if _, err := artifacts.ParseKind("unknown"); !errors.Is(err, artifacts.ErrInvalidKind) {
		t.Fatalf("expected ErrInvalidKind, got %v", err)
	}

	// Reject traversal IDs and invalid PutRequests.
	if _, err := store.Put(context.Background(), artifacts.PutRequest{
		ID:   "../escape",
		Name: "evil.txt",
		Kind: artifacts.KindLog,
		Data: []byte("nope"),
	}); !errors.Is(err, artifacts.ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID, got %v", err)
	}
	if _, err := store.Put(context.Background(), artifacts.PutRequest{
		Name: "",
		Kind: artifacts.KindLog,
	}); !errors.Is(err, artifacts.ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for empty name, got %v", err)
	}
	if _, err := store.Put(context.Background(), artifacts.PutRequest{
		Name: "x.log",
		Kind: artifacts.ArtifactKind("bogus"),
	}); !errors.Is(err, artifacts.ErrInvalidKind) {
		t.Fatalf("expected ErrInvalidKind, got %v", err)
	}

	// Canceled context.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Put(canceled, artifacts.PutRequest{Name: "a.diff", Kind: artifacts.KindDiff}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Concurrent Put + List + Read under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			art, err := store.Put(context.Background(), artifacts.PutRequest{
				Name: fmt.Sprintf("patch-%d.diff", n),
				Kind: artifacts.KindDiff,
				Data: []byte(fmt.Sprintf("diff --git a/f%d b/f%d\n", n, n)),
			})
			if err != nil {
				t.Errorf("concurrent Put %d: %v", n, err)
				return
			}
			if _, _, err := store.Read(context.Background(), art.ID, 16); err != nil {
				t.Errorf("concurrent Read %d: %v", n, err)
			}
		}(i)
	}
	wg.Wait()

	list, err := store.List(context.Background(), artifacts.ListFilter{Kind: artifacts.KindDiff})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 8 {
		t.Fatalf("len(list) = %d, want 8", len(list))
	}
}
