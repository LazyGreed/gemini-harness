package desktop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

type taskIDKey struct{}

// WithTaskID associates Cua evidence with the active task supplied by the gateway.
func WithTaskID(ctx context.Context, taskID string) context.Context {
	return context.WithValue(ctx, taskIDKey{}, taskID)
}

// Evidence records a desktop verification or capture artifact.
type Evidence struct {
	ID             string         `json:"id"`
	TaskID         string         `json:"task_id,omitempty"`
	StepName       string         `json:"step_name"`
	Intent         string         `json:"intent,omitempty"`
	WindowTitle    string         `json:"window_title,omitempty"`
	ScreenshotPath string         `json:"screenshot_path,omitempty"`
	SHA256         string         `json:"sha256,omitempty"`
	CaptureID      string         `json:"capture_id,omitempty"`
	Action         map[string]any `json:"action"`
	Observations   string         `json:"observations,omitempty"`
	Passed         *bool          `json:"passed,omitempty"`
	Metadata       map[string]any `json:"metadata"`
	CreatedAt      time.Time      `json:"created_at"`
}

type evidence = Evidence

const (
	screenshotsRelative = ".harness/evidence/screenshots"
	evidenceDirName     = "desktop-evidence"
	maxEvidenceBytes    = maxRequest + 8192
	evidenceBatchSize   = 128

	// ScreenshotsRelative is the workspace-relative directory storing desktop screenshots.
	ScreenshotsRelative = screenshotsRelative
	// EvidenceDirName is the directory under .harness/private storing evidence records.
	EvidenceDirName = evidenceDirName
	// MaxEvidenceBytes is the maximum serialized size of one desktop evidence record.
	MaxEvidenceBytes = maxEvidenceBytes
	// EvidenceBatchSize is the directory batch read size used when scanning evidence records.
	EvidenceBatchSize = evidenceBatchSize
)

// CaptureEvidence normalizes and persists evidence produced by a desktop tool result.
func (m *Manager) CaptureEvidence(ctx context.Context, name string, args map[string]any, result Result) (Result, error) {
	return m.capture(ctx, name, args, result)
}

// StoreEvidence persists a desktop evidence record and optional JPEG screenshot.
func (m *Manager) StoreEvidence(row *Evidence, jpegBytes []byte) error {
	return m.storeEvidence(row, jpegBytes)
}

// ListEvidence returns up to limit verified desktop evidence records (optionally filtered by taskID).
func (m *Manager) ListEvidence(taskID string, limit int) ([]Evidence, error) {
	return m.listEvidence(taskID, limit)
}

// EvidenceFilename returns the canonical filename for a stored Evidence record.
func EvidenceFilename(row Evidence) string {
	return evidenceFilename(row)
}

// FindEvidenceRecords scans batched directory names to locate evidence record files by ID.
func FindEvidenceRecords(ctx context.Context, readNames func(int) ([]string, error), ids []string) (map[string]string, error) {
	return findEvidenceRecords(ctx, readNames, ids)
}

func (m *Manager) capture(ctx context.Context, name string, args map[string]any, result Result) (Result, error) {
	payload := structuredPayload(result)
	taskID, _ := ctx.Value(taskIDKey{}).(string)
	intent := safefs.TrimAndTruncateUTF8(argutil.Str(args, "intent", ""), 512)
	base := evidence{
		TaskID: taskID, StepName: name, Intent: intent, WindowTitle: windowTitle(payload),
		Action:       map[string]any{"tool": name, "arguments": args},
		Observations: observations(payload, result.Content),
		Passed:       verdict(name, payload, result.IsError),
		CreatedAt:    time.Now().UTC(),
	}
	content := make([]Content, 0, len(result.Content)+1)
	summaries := make([]map[string]any, 0)
	for _, block := range result.Content {
		switch block.Type {
		case "text":
			content = append(content, block)
		case "image":
			jpegBytes, width, height, err := screenshot(block.Data, m.cfg.MaxImageWidth, m.cfg.JPEGQuality)
			if err != nil {
				return Result{}, fmt.Errorf("decode desktop screenshot: %w", err)
			}
			row := base
			row.CaptureID = "cap-" + randomID()
			row.ScreenshotPath = filepath.Join(screenshotsRelative, row.CaptureID+".jpg")
			row.SHA256 = fmt.Sprintf("%x", sha256.Sum256(jpegBytes))
			row.Metadata = map[string]any{"width": width, "height": height, "bytes": len(jpegBytes), "source_mime": block.MIMEType}
			if err := m.storeEvidence(&row, jpegBytes); err != nil {
				return Result{}, err
			}
			summary := map[string]any{
				"screenshot_evidence_id": row.ID, "capture_id": row.CaptureID, "path": row.ScreenshotPath,
				"sha256": row.SHA256, "width": width, "height": height, "bytes": len(jpegBytes),
			}
			summaries = append(summaries, summary)
			if m.cfg.ImageMode == "multimodal" {
				content = append(content, Content{Type: "image", MIMEType: "image/jpeg", Data: base64.StdEncoding.EncodeToString(jpegBytes)})
			}
			encoded, _ := json.Marshal(summary)
			content = append(content, Content{Type: "text", Text: string(encoded)})
		default:
			return Result{}, fmt.Errorf("unsupported cua-driver content type %q", block.Type)
		}
	}
	if len(summaries) == 0 && (name == "cua_verify_state" || name == "cua_get_browser_state" || name == "cua_get_window_state") {
		row := base
		row.Metadata = map[string]any{"is_error": result.IsError}
		if err := m.storeEvidence(&row, nil); err != nil {
			return Result{}, err
		}
		summaries = append(summaries, map[string]any{"evidence_id": row.ID})
	}
	if result.StructuredContent != nil && !hasPayload(content, payload) {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return Result{}, err
		}
		content = append(content, Content{Type: "text", Text: string(encoded)})
	}
	result.Content = content
	if len(summaries) > 0 {
		structured := make(map[string]any, len(payload)+1)
		for key, value := range payload {
			structured[key] = value
		}
		structured["evidence"] = summaries
		result.StructuredContent = structured
	}
	return result, nil
}

func (m *Manager) storeEvidence(row *evidence, jpegBytes []byte) error {
	record := *row
	record.ID = "gui-" + randomID()
	encoded, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(encoded) > maxEvidenceBytes {
		return fmt.Errorf("evidence record exceeds %d bytes", maxEvidenceBytes)
	}
	records, err := privateDir(filepath.Join(m.private, evidenceDirName), true)
	if err != nil {
		return err
	}
	defer records.Close()
	var captures *os.File
	if jpegBytes != nil {
		captures, err = openDir(filepath.Join(m.cfg.Root, screenshotsRelative), true)
		if err != nil {
			return err
		}
		defer captures.Close()
		if err := writeNew(captures, filepath.Base(record.ScreenshotPath), jpegBytes); err != nil {
			return err
		}
	}
	if err := commitEvidence(records, evidenceFilename(record), encoded); err != nil {
		if captures != nil {
			_ = syscall.Unlinkat(int(captures.Fd()), filepath.Base(record.ScreenshotPath))
		}
		return err
	}
	row.ID = record.ID
	return nil
}

func evidenceFilename(row evidence) string {
	return row.CreatedAt.Format("20060102T150405.000000000") + "-" + row.ID + ".json"
}

func commitEvidence(dir *os.File, name string, data []byte) error {
	temporary := ".record-" + randomID()
	if err := writeNew(dir, temporary, data); err != nil {
		return err
	}
	fd := int(dir.Fd())
	if err := syscall.Renameat(fd, temporary, fd, name); err != nil {
		_ = syscall.Unlinkat(fd, temporary)
		return err
	}
	return nil
}

// ValidateTaskEvidence checks that each ID identifies a saved record for taskID
// and verifies the integrity of any attached screenshot.
func (m *Manager) ValidateTaskEvidence(ctx context.Context, taskID string, ids []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	if taskID == "" {
		return fmt.Errorf("desktop evidence requires a task ID")
	}
	dir, err := privateDir(filepath.Join(m.private, evidenceDirName), false)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("desktop evidence %q not found", ids[0])
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	records, err := findEvidenceRecords(ctx, dir.Readdirnames, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		name, pending := records[id]
		if !pending {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "" {
			return fmt.Errorf("desktop evidence %q not found", id)
		}
		row, err := readTaskEvidence(dir, name)
		if err != nil {
			return fmt.Errorf("read desktop evidence %q: %w", id, err)
		}
		if row.ID != id || evidenceFilename(row) != name {
			return fmt.Errorf("desktop evidence %q does not match its record filename", id)
		}
		if row.TaskID != taskID {
			return fmt.Errorf("desktop evidence %q belongs to a different task", id)
		}
		if err := m.verifyScreenshot(row); err != nil {
			return fmt.Errorf("verify screenshot for desktop evidence %q: %w", id, err)
		}
		delete(records, id)
	}
	return ctx.Err()
}

func findEvidenceRecords(ctx context.Context, readNames func(int) ([]string, error), ids []string) (map[string]string, error) {
	records := make(map[string]string, len(ids))
	for _, id := range ids {
		records[id] = ""
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		names, err := readNames(evidenceBatchSize)
		if err != nil && err != io.EOF {
			return nil, err
		}
		for _, name := range names {
			stem, jsonFile := strings.CutSuffix(name, ".json")
			_, id, ok := strings.Cut(stem, "-")
			if !jsonFile || !ok {
				continue
			}
			previous, requested := records[id]
			if !requested {
				continue
			}
			if previous != "" {
				return nil, fmt.Errorf("duplicate desktop evidence %q", id)
			}
			records[id] = name
		}
		if err == io.EOF {
			return records, ctx.Err()
		}
	}
}

func readTaskEvidence(dir *os.File, name string) (evidence, error) {
	var row evidence
	f, err := openAt(dir, name, os.O_RDONLY)
	if err != nil {
		return row, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxEvidenceBytes+1))
	if err != nil {
		return row, err
	}
	if len(data) > maxEvidenceBytes {
		return row, fmt.Errorf("evidence record exceeds %d bytes", maxEvidenceBytes)
	}
	if err := json.Unmarshal(data, &row); err != nil {
		return row, err
	}
	if strings.TrimSpace(row.StepName) == "" {
		return row, fmt.Errorf("evidence record is missing step_name")
	}
	if row.Action == nil {
		return row, fmt.Errorf("evidence record is missing action")
	}
	if row.Metadata == nil {
		return row, fmt.Errorf("evidence record is missing metadata")
	}
	return row, nil
}

func (m *Manager) listEvidence(taskID string, limit int) ([]evidence, error) {
	if limit <= 0 {
		return []evidence{}, nil
	}
	rows := make([]evidence, 0, limit)
	dir, err := privateDir(filepath.Join(m.private, evidenceDirName), false)
	if os.IsNotExist(err) {
		return rows, nil
	}
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	files, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	for _, name := range files {
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		f, err := openAt(dir, name, os.O_RDONLY)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxEvidenceBytes+1))
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("read desktop evidence %s: %w", name, err)
		}
		if len(raw) > maxEvidenceBytes {
			return nil, fmt.Errorf("read desktop evidence %s: exceeds size limit", name)
		}
		var row evidence
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, fmt.Errorf("read desktop evidence %s: %w", name, err)
		}
		if taskID == "" || row.TaskID == taskID {
			if err := m.verifyScreenshot(row); err != nil {
				return nil, fmt.Errorf("verify screenshot for desktop evidence %s: %w", row.ID, err)
			}
			rows = append(rows, row)
			if len(rows) == limit {
				break
			}
		}
	}
	return rows, nil
}

func (m *Manager) verifyScreenshot(row evidence) error {
	if row.ScreenshotPath == "" && row.SHA256 == "" && row.CaptureID == "" {
		return nil
	}
	name := row.CaptureID + ".jpg"
	if row.CaptureID == "" || filepath.Base(name) != name || row.ScreenshotPath != filepath.Join(screenshotsRelative, name) {
		return fmt.Errorf("invalid screenshot path in evidence record")
	}
	dir, err := openDir(filepath.Join(m.cfg.Root, screenshotsRelative), false)
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := openAt(dir, name, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	const maxScreenshotBytes = 128 << 20
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, maxScreenshotBytes+1))
	if err != nil {
		return err
	}
	if n > maxScreenshotBytes || fmt.Sprintf("%x", hash.Sum(nil)) != row.SHA256 {
		return fmt.Errorf("screenshot SHA-256 mismatch")
	}
	return nil
}

func screenshot(data string, maxWidth, quality int) ([]byte, int, int, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, 0, 0, err
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, 0, err
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > 25_000_000/config.Height {
		return nil, 0, 0, fmt.Errorf("screenshot exceeds the decoded pixel limit")
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, 0, err
	}
	width, height := config.Width, config.Height
	if maxWidth > 0 && width > maxWidth {
		height = max(1, (height*maxWidth+width/2)/width)
		width = maxWidth
		scaled := image.NewRGBA(image.Rect(0, 0, width, height))
		bounds := img.Bounds()
		for y := range height {
			for x := range width {
				scaled.Set(x, y, img.At(bounds.Min.X+x*config.Width/width, bounds.Min.Y+y*config.Height/height))
			}
		}
		img = scaled
	}
	var out bytes.Buffer
	err = jpeg.Encode(&out, img, &jpeg.Options{Quality: quality})
	return out.Bytes(), width, height, err
}

func structuredPayload(result Result) map[string]any {
	if result.StructuredContent != nil {
		return result.StructuredContent
	}
	for _, block := range result.Content {
		if block.Type == "text" {
			var payload map[string]any
			if json.Unmarshal([]byte(block.Text), &payload) == nil && payload != nil {
				return payload
			}
		}
	}
	return nil
}

func hasPayload(content []Content, payload map[string]any) bool {
	for _, block := range content {
		if block.Type == "text" {
			var decoded map[string]any
			if json.Unmarshal([]byte(block.Text), &decoded) == nil && reflect.DeepEqual(decoded, payload) {
				return true
			}
		}
	}
	return false
}

func windowTitle(payload map[string]any) string {
	for _, name := range []string{"window_title", "native_title", "title", "app_name"} {
		if value, _ := payload[name].(string); strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if tabs, ok := payload["tabs"].([]any); ok {
		for _, item := range tabs {
			tab, _ := item.(map[string]any)
			if tab["active"] == true {
				value, _ := tab["title"].(string)
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

func verdict(name string, payload map[string]any, isError bool) *bool {
	if name != "cua_verify_state" {
		return nil
	}
	if isError {
		return new(bool)
	}
	for _, key := range []string{"passed", "satisfied", "all_satisfied"} {
		if value, ok := payload[key].(bool); ok {
			return &value
		}
	}
	status, _ := payload["status"].(string)
	switch strings.ToLower(status) {
	case "ok", "passed", "satisfied", "true":
		value := true
		return &value
	case "failed", "unsatisfied", "unknown", "refused", "error":
		return new(bool)
	}
	if results, _ := payload["results"].([]any); len(results) > 0 {
		passed := true
		for _, item := range results {
			check, _ := item.(map[string]any)
			state, _ := check["status"].(string)
			switch strings.ToLower(state) {
			case "ok", "passed", "satisfied":
			default:
				passed = false
			}
		}
		return &passed
	}
	return nil
}

func observations(payload map[string]any, blocks []Content) string {
	compact := make(map[string]any)
	for _, key := range []string{"status", "mode", "app_name", "window_title", "native_title", "snapshot_id", "element_count", "total_element_count", "url", "title", "passed", "satisfied", "all_satisfied", "results", "refusal", "summary"} {
		if value, ok := payload[key]; ok {
			compact[key] = value
		}
	}
	if len(compact) != 0 {
		encoded, _ := json.Marshal(compact)
		return string(encoded[:min(len(encoded), 2000)])
	}
	var text strings.Builder
	for _, block := range blocks {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" && text.Len() < 2000 {
			if text.Len() > 0 {
				text.WriteByte('\n')
			}
			text.WriteString(block.Text[:min(len(block.Text), 2000-text.Len())])
		}
	}
	return text.String()
}
