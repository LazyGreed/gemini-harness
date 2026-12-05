package desktop

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPinnedDriverDigestRequired(t *testing.T) {
	for _, arch := range []string{"arm64", "riscv64"} {
		if digest, err := pinnedDigest(arch); err == nil || digest != "" {
			t.Fatalf("%s startup must fail closed without a verified digest", arch)
		}
	}
	digest, err := pinnedDigest("amd64")
	decoded, decodeErr := hex.DecodeString(digest)
	if err != nil || decodeErr != nil || len(decoded) != 32 {
		t.Fatalf("invalid amd64 digest %q: %v, %v", digest, err, decodeErr)
	}
	root := testRoot(t)
	m := newTestManager(t, Config{Root: root})
	private, err := privateDir(m.private, true)
	if err != nil {
		t.Fatal(err)
	}
	private.Close()
	path := filepath.Join(root, "driver-fixture")
	if err := os.WriteFile(path, []byte("unverified"), 0700); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if staged, err := m.stageDriver(file, int64(len("unverified")), digest); err == nil || staged != nil {
		t.Fatalf("staged bytes with a mismatched digest: %v, %v", staged, err)
	}
	if files, err := os.ReadDir(m.private); err != nil || len(files) != 0 {
		t.Fatalf("driver stage leaked after failed verification: %v, %v", files, err)
	}
}

func testEvidenceRecord(taskID string) evidence {
	const step = "cua_verify_state"
	return evidence{
		TaskID:    taskID,
		StepName:  step,
		Action:    map[string]any{"tool": step, "arguments": map[string]any{}},
		Metadata:  map[string]any{},
		CreatedAt: time.Now().UTC(),
	}
}

func TestValidateTaskEvidenceRecords(t *testing.T) {
	m := newTestManager(t, Config{Root: testRoot(t)})
	ctx := context.Background()
	if err := m.ValidateTaskEvidence(ctx, "task", []string{"missing"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("validation without an evidence directory: %v", err)
	}
	first := testEvidenceRecord("task")
	second := testEvidenceRecord("task")
	for _, row := range []*evidence{&first, &second} {
		if err := m.storeEvidence(row, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.ValidateTaskEvidence(ctx, "task", []string{first.ID, second.ID}); err != nil {
		t.Fatalf("validate saved evidence: %v", err)
	}
	if err := m.ValidateTaskEvidence(ctx, "other-task", []string{first.ID}); err == nil || !strings.Contains(err.Error(), "different task") {
		t.Fatalf("accepted evidence from another task: %v", err)
	}
	if err := m.ValidateTaskEvidence(ctx, "task", []string{first.ID, strings.TrimPrefix(second.ID, "gui-")}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("accepted part of an evidence ID: %v", err)
	}

	path := filepath.Join(m.private, evidenceDirName, evidenceFilename(second))
	if err := os.WriteFile(path, []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.ValidateTaskEvidence(ctx, "task", []string{first.ID}); err != nil {
		t.Fatalf("unrelated corrupt evidence blocked validation: %v", err)
	}
	if err := m.ValidateTaskEvidence(ctx, "task", []string{second.ID}); err == nil || !strings.Contains(err.Error(), "read desktop evidence") {
		t.Fatalf("accepted corrupt evidence: %v", err)
	}
	data, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.ValidateTaskEvidence(ctx, "task", []string{second.ID}); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("accepted evidence with a mismatched record ID: %v", err)
	}
}

func TestFindEvidenceRecordsBatches(t *testing.T) {
	t.Run("duplicate across batches", func(t *testing.T) {
		batches := [][]string{
			{"20250401T120000.000000000-gui-prefix-example.json"},
			{"20250401T120001.000000000-gui-example.json"},
			{"20250401T120002.000000000-gui-example.json"},
		}
		reads := 0
		readNames := func(limit int) ([]string, error) {
			if limit != evidenceBatchSize || limit <= 0 {
				t.Fatalf("unexpected directory read limit: %d", limit)
			}
			if reads == len(batches) {
				return nil, io.EOF
			}
			batch := batches[reads]
			reads++
			return batch, nil
		}
		_, err := findEvidenceRecords(context.Background(), readNames, []string{"gui-example"})
		if err == nil || !strings.Contains(err.Error(), "duplicate desktop evidence") || reads != len(batches) {
			t.Fatalf("duplicate across batches: reads=%d, err=%v", reads, err)
		}
	})

	t.Run("cancellation between batches", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reads := 0
		readNames := func(int) ([]string, error) {
			reads++
			if reads > 1 {
				t.Fatal("read evidence names after cancellation")
			}
			cancel()
			return []string{"20250401T120001.000000000-gui-example.json"}, nil
		}
		if _, err := findEvidenceRecords(ctx, readNames, []string{"gui-example"}); !errors.Is(err, context.Canceled) || reads != 1 {
			t.Fatalf("canceled during directory scan: reads=%d, err=%v", reads, err)
		}
		if _, err := findEvidenceRecords(ctx, readNames, []string{"gui-example"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled before opening the first batch: %v", err)
		}
	})
}

func TestValidateTaskEvidenceRequiresCaptureFields(t *testing.T) {
	m := newTestManager(t, Config{Root: testRoot(t)})
	for _, tc := range []struct {
		field string
		clear func(*evidence)
	}{
		{"step_name", func(row *evidence) { row.StepName = " " }},
		{"action", func(row *evidence) { row.Action = nil }},
		{"metadata", func(row *evidence) { row.Metadata = nil }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			row := testEvidenceRecord("task")
			tc.clear(&row)
			if err := m.storeEvidence(&row, nil); err != nil {
				t.Fatal(err)
			}
			if err := m.ValidateTaskEvidence(context.Background(), row.TaskID, []string{row.ID}); err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("accepted evidence without %s: %v", tc.field, err)
			}
		})
	}
}

func TestStoreEvidenceSizeLimit(t *testing.T) {
	root := testRoot(t)
	m := newTestManager(t, Config{Root: root})
	row := testEvidenceRecord("task")
	row.CaptureID = "cap-test"
	row.ScreenshotPath = filepath.Join(screenshotsRelative, "cap-test.jpg")
	row.SHA256 = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	row.Observations = "x"
	sample := row
	sample.ID = "gui-" + randomID()
	encoded, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	atLimit := strings.Repeat("x", maxEvidenceBytes-len(encoded)+len(sample.Observations))
	row.Observations = atLimit + "x"
	if err := m.storeEvidence(&row, []byte("hello")); err == nil || !strings.Contains(err.Error(), "evidence record exceeds") {
		t.Errorf("stored an oversized evidence record: %v", err)
	}
	if row.ID != "" {
		t.Errorf("assigned an ID to oversized evidence: %q", row.ID)
	}
	for _, dir := range []string{filepath.Join(m.private, evidenceDirName), filepath.Join(root, screenshotsRelative)} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("oversized evidence touched %s: %v", dir, err)
		}
	}
	if t.Failed() {
		return
	}

	row.Observations = atLimit
	if err := m.storeEvidence(&row, []byte("hello")); err != nil {
		t.Fatalf("store evidence at the size limit: %v", err)
	}
	if err := m.ValidateTaskEvidence(context.Background(), row.TaskID, []string{row.ID}); err != nil {
		t.Fatalf("validate evidence at the size limit: %v", err)
	}
}

func TestEvidenceRejectsChangedMissingOrLinkedScreenshot(t *testing.T) {
	for _, variant := range []string{"changed", "missing", "symlink"} {
		t.Run(variant, func(t *testing.T) {
			root := testRoot(t)
			m := newTestManager(t, Config{Root: root})
			row := testEvidenceRecord("capture")
			row.CaptureID = "cap-test"
			row.ScreenshotPath = filepath.Join(screenshotsRelative, "cap-test.jpg")
			row.SHA256 = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
			if err := m.storeEvidence(&row, []byte("hello")); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			args := map[string]any{"action": "list_evidence", "task_id": "capture"}
			if output, err := m.Call(ctx, "desktop_manage", args); err != nil || output.(map[string]any)["count"] != 1 {
				t.Fatalf("clean evidence listing: %v, %v", output, err)
			}
			if err := m.ValidateTaskEvidence(ctx, "capture", []string{row.ID}); err != nil {
				t.Fatalf("clean screenshot validation: %v", err)
			}
			shot := filepath.Join(root, row.ScreenshotPath)
			if variant == "changed" {
				if err := os.WriteFile(shot, []byte("altered"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(shot); err != nil {
					t.Fatal(err)
				}
				if variant == "symlink" {
					out := filepath.Join(testRoot(t), "unchanged.jpg")
					if err := os.WriteFile(out, []byte("hello"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(out, shot); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := m.Call(ctx, "desktop_manage", args); err == nil || !strings.Contains(err.Error(), "verify screenshot") {
				t.Fatalf("listed %s screenshot: %v", variant, err)
			}
			if err := m.ValidateTaskEvidence(ctx, "capture", []string{row.ID}); err == nil || !strings.Contains(err.Error(), "verify screenshot") {
				t.Fatalf("validated %s screenshot: %v", variant, err)
			}
		})
	}
}

func TestRestartWaitsForAnotherManagersCuaCall(t *testing.T) {
	cfg := Config{Root: testRoot(t)}
	m := newTestManager(t, cfg)
	other := newTestManager(t, cfg)
	if _, err := m.token(true); err != nil {
		t.Fatal(err)
	}
	ipc, err := privateDir(filepath.Dir(m.cfg.SocketPath), true)
	if err != nil {
		t.Fatal(err)
	}
	ipc.Close()
	mutations := make(chan string, 1)
	resultServer(t, m.controlPath(), func(line []byte) []byte {
		var req controlRequest
		_ = json.Unmarshal(line, &req)
		if req.Op != "ping" {
			mutations <- req.Op
		}
		return []byte("{\"ok\":true}\n")
	})
	driverStarted := make(chan struct{})
	releaseDriver := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(releaseDriver) }) }
	t.Cleanup(release)
	resultServer(t, m.cfg.SocketPath, func(line []byte) []byte {
		var req driverRequest
		_ = json.Unmarshal(line, &req)
		if req.Method == "call" {
			close(driverStarted)
			<-releaseDriver
		}
		return []byte("{\"ok\":true,\"result\":{\"content\":[]}}\n")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cua := make(chan error, 1)
	go func() {
		_, err := m.Call(ctx, "cua_click", nil)
		cua <- err
	}()
	select {
	case <-driverStarted:
	case err := <-cua:
		t.Fatalf("Cua call finished before reaching the driver: %v", err)
	case <-ctx.Done():
		t.Fatal("Cua call did not reach the driver")
	}
	restart, stopRestart := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stopRestart()
	if _, err := other.Call(restart, "desktop_manage", map[string]any{"action": "restart"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("restart bypassed the live Cua call lock: %v", err)
	}
	select {
	case op := <-mutations:
		t.Fatalf("lifecycle operation %q reached the supervisor during a Cua call", op)
	default:
	}
	release()
	if err := <-cua; err != nil {
		t.Fatal(err)
	}
}

func TestFixturesServeOnlyOrdinaryFiles(t *testing.T) {
	root := testRoot(t)
	outside := testRoot(t)
	fixture := filepath.Join(root, "index.html")
	if err := os.WriteFile(fixture, []byte("<title>fixture</title>"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, item := range [][2]string{{outside, "linked-dir"}, {fixture, "linked.html"}} {
		if err := os.Symlink(item[0], filepath.Join(root, item[1])); err != nil {
			t.Fatal(err)
		}
	}
	handler := fixtureHandler(root)
	for _, scenario := range []struct {
		method string
		path   string
		code   int
	}{
		{http.MethodGet, "/", http.StatusOK},
		{http.MethodGet, "/linked.html", http.StatusNotFound},
		{http.MethodGet, "/linked-dir/", http.StatusNotFound},
		{http.MethodGet, "/%2e%2e/index.html", http.StatusNotFound},
		{http.MethodPost, "/", http.StatusMethodNotAllowed},
	} {
		response := httptest.NewRecorder()
		handler(response, httptest.NewRequest(scenario.method, scenario.path, nil))
		if response.Code != scenario.code {
			t.Errorf("%s %s returned %d, want %d", scenario.method, scenario.path, response.Code, scenario.code)
		}
	}
}
