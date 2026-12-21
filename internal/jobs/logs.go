//go:build linux

package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/gateway"
)

const (
	maxLogRead          = 256 << 10
	maxLineBytes        = 16 << 10
	maxTail             = 200
	maxMetricHistory    = 128
	maxMetricKeys       = 128
	defaultListLimit    = 10
	maxListLimit        = 100
	maxListCommandChars = 240
)

var ansiPattern = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)

type logFilterOptions struct {
	stripANSI bool
	pattern   *regexp.Regexp
}

type logView struct {
	lines      []string
	metrics    map[string]any
	history    []map[string]any
	cursor     int64
	nextCursor int64
	size       int64
	total      any
	truncated  bool
}

func emptyLog() logView {
	return logView{lines: []string{}, metrics: map[string]any{}, history: []map[string]any{}, total: 0}
}

func (s *Store) inspectLog(r Record, cursor *int64, tail int) (logView, error) {
	return s.inspectLogWithOptions(r, cursor, tail, logFilterOptions{stripANSI: true})
}

func (s *Store) inspectLogWithOptions(r Record, cursor *int64, tail int, filter logFilterOptions) (logView, error) {
	view := emptyLog()
	file, err := s.file(r.ID+".log", syscall.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		if cursor != nil && *cursor != 0 {
			return view, errors.New("cursor exceeds log size")
		}
		return view, nil
	}
	if err != nil {
		return view, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return view, err
	}
	view.size = info.Size()
	start := max(int64(0), view.size-maxLogRead)
	if cursor != nil {
		start = *cursor
	}
	if start > view.size {
		return view, errors.New("cursor exceeds log size")
	}
	view.cursor, view.nextCursor = start, start
	length := min(int64(maxLogRead), view.size-start)
	data := make([]byte, length)
	if n, err := file.ReadAt(data, start); err != nil && !errors.Is(err, io.EOF) {
		return view, err
	} else {
		data = data[:n]
	}
	if start != 0 {
		view.total = nil
	}
	if start != 0 && len(data) > 0 {
		var previous [1]byte
		if _, err := file.ReadAt(previous[:], start-1); err != nil {
			return view, err
		}
		if previous[0] != '\n' {
			newline := bytes.IndexByte(data, '\n')
			if newline < 0 {
				view.nextCursor += int64(len(data))
				view.truncated = true
				return view, nil
			}
			view.nextCursor += int64(newline + 1)
			data = data[newline+1:]
			view.truncated = true
		}
	}
	view.truncated = view.truncated || cursor == nil && start != 0
	var pattern *regexp.Regexp
	if r.MetricRegex != "" {
		pattern, err = regexp.Compile(r.MetricRegex)
		if err != nil {
			return view, fmt.Errorf("compile stored metric regex: %w", err)
		}
	}
	count := 0
	for len(data) > 0 {
		if cursor != nil && tail > 0 && len(view.lines) >= tail {
			break
		}
		line, remaining, complete := bytes.Cut(data, []byte{'\n'})
		if !complete && (r.active() || view.nextCursor+int64(len(line)) < view.size) {
			if len(line) > maxLineBytes {
				// Advance past oversized fragments even when no newline fits in this page.
				view.nextCursor += int64(len(line))
				view.truncated = true
			}
			break
		}
		view.nextCursor += int64(len(line))
		if complete {
			view.nextCursor++
		}
		count++
		data = remaining
		if len(line) > maxLineBytes {
			view.truncated = true
			continue
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		text := strings.ToValidUTF8(string(line), "\uFFFD")
		if filter.stripANSI {
			text = ansiPattern.ReplaceAllString(text, "")
		}
		if tail > 0 && (filter.pattern == nil || filter.pattern.MatchString(text)) {
			view.lines = append(view.lines, text)
		}
		if metric := parseMetric(text, pattern); len(metric) > 0 {
			view.history = boundedAppend(view.history, metric, maxMetricHistory)
			for key, value := range metric {
				if _, old := view.metrics[key]; old || len(view.metrics) < maxMetricKeys {
					view.metrics[key] = value
				} else {
					view.truncated = true
				}
			}
		}
	}
	if len(view.lines) > tail {
		view.lines = view.lines[len(view.lines)-tail:]
	}
	if start == 0 && view.nextCursor == view.size && !view.truncated {
		view.total = count
	} else {
		view.total = nil
	}
	return view, nil
}

func boundedAppend[T any](items []T, element T, limit int) []T {
	if len(items) == limit {
		copy(items, items[1:])
		items[len(items)-1] = element
		return items
	}
	return append(items, element)
}

func parseMetric(line string, pattern *regexp.Regexp) map[string]any {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "{") && strings.HasSuffix(line, "}") {
		var object map[string]any
		decoder := json.NewDecoder(strings.NewReader(line))
		decoder.UseNumber()
		if err := decoder.Decode(&object); err == nil && len(object) <= maxMetricKeys {
			if _, err := decoder.Token(); errors.Is(err, io.EOF) {
				return object
			}
		}
	}
	if pattern == nil {
		return nil
	}
	indices := pattern.FindStringSubmatchIndex(line)
	if indices == nil {
		return nil
	}
	entry := map[string]any{}
	named := false
	for index, name := range pattern.SubexpNames() {
		if name != "" {
			named = true
			if start := indices[index*2]; start >= 0 {
				entry[name] = scalar(line[start:indices[index*2+1]])
			}
		}
	}
	if named {
		return entry
	}
	switch {
	case len(indices) >= 6 && indices[2] >= 0 && indices[4] >= 0:
		entry[line[indices[2]:indices[3]]] = scalar(line[indices[4]:indices[5]])
	case len(indices) == 4 && indices[2] >= 0:
		entry["value"] = scalar(line[indices[2]:indices[3]])
	case len(indices) == 2:
		entry["match"] = line[indices[0]:indices[1]]
	}
	return entry
}

type inspectRequest struct {
	jobID          string
	projectID      string
	limit          int
	includeCommand bool
	tailLines      int
	tailChars      int
	cursor         *int64
	wait           time.Duration
	waitForExit    bool
	stripANSI      bool
	filterPattern  *regexp.Regexp
}

func parseInspectRequest(args map[string]any) (inspectRequest, error) {
	var req inspectRequest
	var err error
	req.jobID, err = stringArg(args, "job_id", "", 64)
	if err != nil {
		return req, err
	}
	req.projectID, err = stringArg(args, "project_id", "", 256)
	if err != nil {
		return req, err
	}
	if req.jobID == "" {
		limitArg, err := numberArg(args, "limit", defaultListLimit, 1<<53-1, true)
		if err != nil {
			return req, err
		}
		req.limit = min(int(limitArg), maxListLimit)
		req.includeCommand, err = boolArg(args, "include_command")
		return req, err
	}
	tail, err := numberArg(args, "tail_lines", 80, maxTail, true)
	if err != nil {
		return req, err
	}
	req.tailLines = int(tail)
	if args["tail_chars"] != nil {
		tc, err := numberArg(args, "tail_chars", 0, 65536, true)
		if err != nil {
			return req, err
		}
		req.tailChars = int(tc)
	}
	if args["cursor"] != nil {
		value, err := numberArg(args, "cursor", 0, 1<<53-1, true)
		if err != nil {
			return req, err
		}
		offset := int64(value)
		req.cursor = &offset
	}
	seconds, err := numberArg(args, "wait_sec", 0, maxWait.Seconds(), false)
	if err != nil {
		return req, err
	}
	req.wait = time.Duration(seconds * float64(time.Second))
	if args["wait_for_exit"] != nil {
		req.waitForExit, err = boolArg(args, "wait_for_exit")
		if err != nil {
			return req, err
		}
	}
	req.includeCommand = req.cursor == nil
	if args["include_command"] != nil {
		req.includeCommand, err = boolArg(args, "include_command")
		if err != nil {
			return req, err
		}
	}
	req.stripANSI = true
	if args["strip_ansi"] != nil {
		req.stripANSI, err = boolArg(args, "strip_ansi")
		if err != nil {
			return req, err
		}
	}
	patternRaw, err := stringArg(args, "pattern", "", 1024)
	if err != nil {
		return req, err
	}
	if patternRaw != "" {
		req.filterPattern, err = regexp.Compile(patternRaw)
		if err != nil {
			return req, fmt.Errorf("invalid pattern: %w", err)
		}
	}
	return req, nil
}

func (m *Manager) inspect(ctx context.Context, owner string, args map[string]any) (any, error) {
	req, err := parseInspectRequest(args)
	if err != nil {
		return nil, err
	}
	if req.jobID == "" {
		return m.list(owner, req.projectID, req.limit, req.includeCommand)
	}
	return m.inspectJob(ctx, owner, req)
}

func (m *Manager) inspectJob(ctx context.Context, owner string, req inspectRequest) (map[string]any, error) {
	deadline := time.Now().Add(req.wait)
	progressEnabled := req.wait > 0 && gateway.HasProgressReporter(ctx)
	progressInterval := gateway.ProgressInterval(ctx)
	waitStart := time.Now()
	lastProgress := waitStart
	totalSec := req.wait.Seconds()
	if progressEnabled {
		gateway.ReportProgress(ctx, gateway.ProgressUpdate{
			Progress: 0,
			Total:    &totalSec,
			Message:  fmt.Sprintf("job_inspect %s: waiting for output", req.jobID),
		})
	}
	firstPoll := true
	var waitCursor int64
	var initialStatus JobStatus
	for {
		m.mu.Lock()
		j, err := m.findProject(owner, req.jobID, req.projectID)
		var stats *proc
		if err == nil {
			stats, err = m.refresh(j, time.Now().UTC())
		}
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		// Open and read under the manager lock so Close cannot reuse its store FD.
		r := j.Record
		log, err := m.store.inspectLogWithOptions(r, req.cursor, req.tailLines, logFilterOptions{
			stripANSI: req.stripANSI,
			pattern:   req.filterPattern,
		})
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		ready := !r.active() || !time.Now().Before(deadline)
		if req.waitForExit {
			if req.wait <= 0 {
				ready = true
			}
		} else if req.cursor != nil {
			ready = ready || log.nextCursor > *req.cursor
		} else if req.wait <= 0 {
			ready = true
		} else if firstPoll {
			waitCursor = log.nextCursor
			initialStatus = r.Status
			firstPoll = false
		} else if log.nextCursor > waitCursor || r.Status != initialStatus {
			ready = true
		}
		if ready {
			view := m.buildInspectView(j, r, log, stats, req, owner)
			m.mu.Unlock()
			if progressEnabled {
				elapsed := min(time.Since(waitStart).Seconds(), totalSec)
				gateway.ReportProgress(ctx, gateway.ProgressUpdate{
					Progress: elapsed,
					Total:    &totalSec,
					Message:  fmt.Sprintf("job_inspect %s: %s", req.jobID, r.Status),
				})
			}
			return view, nil
		}
		m.mu.Unlock()
		if progressEnabled && time.Since(lastProgress) >= progressInterval {
			lastProgress = time.Now()
			elapsed := min(time.Since(waitStart).Seconds(), totalSec)
			gateway.ReportProgress(ctx, gateway.ProgressUpdate{
				Progress: elapsed,
				Total:    &totalSec,
				Message:  fmt.Sprintf("job_inspect %s: %s (%.1fs)", req.jobID, r.Status, elapsed),
			})
		}
		if err := m.waitPoll(ctx, deadline); err != nil {
			return nil, err
		}
	}
}

func (m *Manager) updateJobIndex(j *entry, r Record, log logView) ([]map[string]any, []map[string]any, error) {
	artifactView, artifactIndex := m.pathStatuses(r.ArtifactPaths)
	checkpointView, checkpointIndex := m.pathStatuses(r.CheckpointPaths)
	next := j.Record
	changed := false
	if !sameIndexes(next.ArtifactIndex, artifactIndex) {
		next.ArtifactIndex, changed = artifactIndex, true
	}
	if !sameIndexes(next.CheckpointIndex, checkpointIndex) {
		next.CheckpointIndex, changed = checkpointIndex, true
	}
	if len(log.metrics) > 0 && !sameMetrics(next.LatestMetrics, log.metrics) {
		now := time.Now().UTC()
		next.LatestMetrics, next.MetricsUpdatedAt, changed = cloneMetrics(log.metrics), &now, true
	}
	var indexErr error
	if changed {
		indexErr = m.persist(j, next)
	}
	return artifactView, checkpointView, indexErr
}

func (m *Manager) buildInspectView(j *entry, r Record, log logView, stats *proc, req inspectRequest, owner string) map[string]any {
	artifactView, checkpointView, indexErr := m.updateJobIndex(j, r, log)
	view := j.Record.view()
	if !req.includeCommand {
		delete(view, "command")
	}
	if r.Status == StatusQueued {
		if blocker := m.blockingJobID(owner, &r); blocker != "" {
			view["blocked_by"] = blocker
		}
	}
	if indexErr != nil {
		view["index_error"] = indexErr.Error()
	}
	if stats != nil {
		view["proc_stats"] = stats.view()
	}
	lines := log.lines
	if req.tailChars > 0 {
		lines = trimLinesToTailChars(lines, req.tailChars)
	}
	view["elapsed_sec"] = elapsedSec(j.Record, time.Now().UTC())
	view["tail"] = strings.Join(lines, "\n")
	if log.total != nil {
		view["total_lines"] = log.total
	}
	if req.cursor == nil {
		view["tail_lines"] = lines
	}
	if len(log.metrics) > 0 {
		view["metrics"] = log.metrics
	}
	if len(log.history) > 0 {
		view["metric_history"] = log.history
	}
	if len(j.Record.LatestMetrics) > 0 {
		view["latest_metrics"] = cloneMetrics(j.Record.LatestMetrics)
	}
	if len(artifactView) > 0 {
		view["artifacts"] = artifactView
	}
	if len(checkpointView) > 0 {
		view["checkpoints"] = checkpointView
	}
	view["cursor"], view["next_cursor"], view["log_size"] = log.cursor, log.nextCursor, log.size
	if log.truncated {
		view["log_truncated"] = true
	}
	return view
}

func elapsedSec(r Record, now time.Time) float64 {
	if r.StartedAt == nil {
		return 0
	}
	end := now
	if r.FinishedAt != nil {
		end = *r.FinishedAt
	}
	d := end.Sub(*r.StartedAt).Seconds()
	if d < 0 {
		return 0
	}
	return math.Round(d*10) / 10
}

// progress returns a compact, low-token snapshot of a single job:
// status, elapsed_sec, process-group RSS, optional cached GPU VRAM/util,
// latest metrics, and the last N log lines (without duplicating tail text).
func (m *Manager) progress(ctx context.Context, owner string, args map[string]any) (any, error) {
	id, err := stringArg(args, "job_id", "", 64)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, errors.New("job_id is required")
	}
	project, err := stringArg(args, "project_id", "", 256)
	if err != nil {
		return nil, err
	}
	tail, err := numberArg(args, "tail_lines", 15, 100, true)
	if err != nil {
		return nil, err
	}
	var tailChars int
	if args["tail_chars"] != nil {
		tc, err := numberArg(args, "tail_chars", 0, 65536, true)
		if err != nil {
			return nil, err
		}
		tailChars = int(tc)
	}
	var cursor *int64
	if args["cursor"] != nil {
		value, err := numberArg(args, "cursor", 0, 1<<53-1, true)
		if err != nil {
			return nil, err
		}
		offset := int64(value)
		cursor = &offset
	}
	seconds, err := numberArg(args, "wait_sec", 0, maxWait.Seconds(), false)
	if err != nil {
		return nil, err
	}
	wait := time.Duration(seconds * float64(time.Second))
	var waitForExit bool
	if args["wait_for_exit"] != nil {
		waitForExit, err = boolArg(args, "wait_for_exit")
		if err != nil {
			return nil, err
		}
	}
	var includeGPUExplicit *bool
	if args["include_gpu"] != nil {
		v, err := boolArg(args, "include_gpu")
		if err != nil {
			return nil, err
		}
		includeGPUExplicit = &v
	}
	stripANSI := true
	if args["strip_ansi"] != nil {
		v, err := boolArg(args, "strip_ansi")
		if err != nil {
			return nil, err
		}
		stripANSI = v
	}
	patternRaw, err := stringArg(args, "pattern", "", 1024)
	if err != nil {
		return nil, err
	}
	var filterPattern *regexp.Regexp
	if patternRaw != "" {
		filterPattern, err = regexp.Compile(patternRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid pattern: %w", err)
		}
	}

	deadline := time.Now().Add(wait)
	progressEnabled := wait > 0 && gateway.HasProgressReporter(ctx)
	progressInterval := gateway.ProgressInterval(ctx)
	waitStart := time.Now()
	lastProgress := waitStart
	totalSec := wait.Seconds()
	if progressEnabled {
		gateway.ReportProgress(ctx, gateway.ProgressUpdate{
			Progress: 0,
			Total:    &totalSec,
			Message:  fmt.Sprintf("job_inspect %s: waiting for progress", id),
		})
	}

	var (
		r             Record
		log           logView
		stats         *proc
		now           time.Time
		blocker       string
		latestMetrics map[string]any
		waitCursor    int64
		initialStatus JobStatus
		firstPoll     = true
	)
	for {
		m.mu.Lock()
		j, err := m.findProject(owner, id, project)
		now = time.Now().UTC()
		if err == nil {
			stats, err = m.refresh(j, now)
		}
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		r = j.Record
		log, err = m.store.inspectLogWithOptions(r, cursor, int(tail), logFilterOptions{
			stripANSI: stripANSI,
			pattern:   filterPattern,
		})
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
		ready := !r.active() || !time.Now().Before(deadline)
		if waitForExit {
			if wait <= 0 {
				ready = true
			}
		} else if cursor != nil {
			ready = ready || log.nextCursor > *cursor
		} else if wait <= 0 {
			ready = true
		} else if firstPoll {
			waitCursor = log.nextCursor
			initialStatus = r.Status
			firstPoll = false
		} else if log.nextCursor > waitCursor || r.Status != initialStatus {
			ready = true
		}
		if ready {
			if r.Status == StatusQueued {
				blocker = m.blockingJobID(owner, &r)
			}
			latestMetrics = cloneMetrics(j.Record.LatestMetrics)
			if len(log.metrics) > 0 {
				if latestMetrics == nil {
					latestMetrics = map[string]any{}
				}
				for k, v := range log.metrics {
					latestMetrics[k] = v
				}
			}
			m.mu.Unlock()
			if progressEnabled {
				elapsed := min(time.Since(waitStart).Seconds(), totalSec)
				gateway.ReportProgress(ctx, gateway.ProgressUpdate{
					Progress: elapsed,
					Total:    &totalSec,
					Message:  fmt.Sprintf("job_inspect %s: %s", id, r.Status),
				})
			}
			break
		}
		m.mu.Unlock()
		if progressEnabled && time.Since(lastProgress) >= progressInterval {
			lastProgress = time.Now()
			elapsed := min(time.Since(waitStart).Seconds(), totalSec)
			gateway.ReportProgress(ctx, gateway.ProgressUpdate{
				Progress: elapsed,
				Total:    &totalSec,
				Message:  fmt.Sprintf("job_inspect %s: %s (%.1fs)", id, r.Status, elapsed),
			})
		}
		if err := m.waitPoll(ctx, deadline); err != nil {
			return nil, err
		}
	}

	progLines := log.lines
	if tailChars > 0 {
		progLines = trimLinesToTailChars(progLines, tailChars)
	}
	out := map[string]any{
		"id":          r.ID,
		"job_id":      r.ID,
		"name":        r.Name,
		"status":      string(r.Status),
		"queued":      r.Status == StatusQueued,
		"started":     r.StartedAt != nil,
		"completed":   !r.active(),
		"elapsed_sec": elapsedSec(r, now),
		"tail_lines":  progLines,
		"log_size":    log.size,
		"cursor":      log.cursor,
		"next_cursor": log.nextCursor,
	}
	if !r.active() {
		out["ok"] = r.Status == StatusCompleted && (r.ExitCode == nil || *r.ExitCode == 0)
	}
	if r.StartedAt != nil {
		out["started_at"] = *r.StartedAt
	}
	if r.FinishedAt != nil {
		out["finished_at"] = *r.FinishedAt
		out["completed_at"] = *r.FinishedAt
	}
	if log.truncated {
		out["log_truncated"] = true
	}
	if r.ExitCode != nil {
		out["exit_code"] = *r.ExitCode
	}
	if r.Error != "" {
		out["error"] = r.Error
	}
	if blocker != "" {
		out["blocked_by"] = blocker
	}
	if stats != nil {
		out["pid"] = stats.PID
		out["threads"] = stats.threads
		if rssKB := processGroupRSSKB(stats.Group, stats.rssKB); rssKB != nil {
			out["rss_kb"] = *rssKB
			out["rss_mb"] = math.Round(float64(*rssKB)*10/1024) / 10
		}
	}
	if len(latestMetrics) > 0 {
		out["latest_metrics"] = latestMetrics
	}
	includeGPU := r.AllowGPU
	if includeGPUExplicit != nil {
		includeGPU = *includeGPUExplicit
	}
	if includeGPU {
		if gpus, gpuErr := m.telemetry.QueryGPU(ctx); gpuErr == nil && len(gpus) > 0 {
			out["vram_used_mb"] = gpus[0].MemoryUsedMB.Any()
			out["vram_total_mb"] = gpus[0].MemoryTotalMB.Any()
			out["gpu_util_pct"] = gpus[0].UtilizationGPUPct.Any()
			if len(gpus) > 1 {
				gpuMaps := make([]map[string]any, 0, len(gpus))
				for _, dev := range gpus {
					gpuMaps = append(gpuMaps, dev.Map())
				}
				out["gpus"] = gpuMaps
			}
		}
	}
	return out, nil
}

func trimLinesToTailChars(lines []string, maxChars int) []string {
	if maxChars <= 0 || len(lines) == 0 {
		return lines
	}
	joined := strings.Join(lines, "\n")
	runes := []rune(joined)
	if len(runes) <= maxChars {
		return lines
	}
	trimmed := string(runes[len(runes)-maxChars:])
	return strings.Split(trimmed, "\n")
}

func truncateListCommand(command string, limit int) string {
	runes := []rune(command)
	if len(runes) <= limit {
		return command
	}
	if limit <= 3 {
		return string(runes[:limit])
	}
	return string(runes[:limit-3]) + "..."
}

func (m *Manager) list(owner, project string, limit int, includeCommand bool) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("job manager is closed")
	}
	type listCandidate struct {
		entry *entry
		stats *proc
		err   error
	}
	now := time.Now().UTC()
	var activeCandidates, terminalCandidates []listCandidate
	total := 0
	for index := len(m.order) - 1; index >= 0; index-- {
		j := m.order[index]
		if !j.visibleTo(owner) {
			continue
		}
		if project != "" && j.ProjectID != project {
			continue
		}
		total++
		var stats *proc
		var err error
		if j.monitoring() {
			stats, err = m.refresh(j, now)
			if err != nil && owner != "" {
				return nil, err
			}
		} else if j.refreshErr != nil {
			err = j.refreshErr
		}
		if j.active() {
			activeCandidates = append(activeCandidates, listCandidate{entry: j, stats: stats, err: err})
		} else if len(terminalCandidates) < limit {
			terminalCandidates = append(terminalCandidates, listCandidate{entry: j, stats: stats, err: err})
		}
	}
	selected := make([]listCandidate, 0, min(limit, len(activeCandidates)+len(terminalCandidates)))
	for _, c := range activeCandidates {
		if len(selected) >= limit {
			break
		}
		selected = append(selected, c)
	}
	for _, c := range terminalCandidates {
		if len(selected) >= limit {
			break
		}
		selected = append(selected, c)
	}
	items := make([]map[string]any, 0, len(selected))
	for _, c := range selected {
		j := c.entry
		view := j.listView(now, includeCommand)
		if j.Status == StatusQueued {
			if blocker := m.blockingJobID(owner, &j.Record); blocker != "" {
				view["blocked_by"] = blocker
			}
		}
		if c.err != nil {
			view["refresh_error"] = c.err.Error()
		}
		if c.stats != nil {
			view["proc_stats"] = c.stats.view()
		}
		items = append(items, view)
	}
	view := map[string]any{"jobs": items, "count": len(items)}
	if total > len(items) {
		view["total"] = total
	}
	if project != "" {
		view["project_id"] = project
	}
	view["admission"] = m.admissionView(owner)
	return view, nil
}
