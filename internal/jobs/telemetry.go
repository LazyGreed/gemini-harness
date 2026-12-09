//go:build linux

package jobs

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const gpuQuery = "--query-gpu=index,name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw"

type boundedOutput struct {
	bytes.Buffer
	remaining int
	truncated bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	count := len(p)
	if count > b.remaining {
		p = p[:b.remaining]
		b.truncated = true
	}
	b.remaining -= len(p)
	b.Buffer.Write(p)
	return count, nil
}

func trustedTelemetry(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("nvidia-smi path must be an absolute trusted path")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if resolved != filepath.Clean(path) || filepath.Base(resolved) != "nvidia-smi" {
		return "", errors.New("nvidia-smi must be configured by its canonical executable path")
	}
	for current := resolved; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || info.Mode().Perm()&0o022 != 0 || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("nvidia-smi path is not trusted: %s", current)
		}
		if current == "/" {
			break
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", errors.New("nvidia-smi is not an executable file")
	}
	return resolved, nil
}

func csvNumber(value string) any {
	value = strings.TrimSpace(value)
	if n, err := strconv.ParseInt(value, 10, 64); err == nil {
		return n
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
		return n
	}
	return nil
}

func parseMeminfoMB(data []byte) (totalMB, usedMB int64, ok bool) {
	var totalKB, availKB, freeKB uint64
	var hasTotal, hasAvail, hasFree bool
	for _, line := range strings.Split(string(data), "\n") {
		key, rest, _ := strings.Cut(line, ":")
		parts := strings.Fields(rest)
		if len(parts) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(parts[0], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemTotal":
			totalKB, hasTotal = kb, true
		case "MemAvailable":
			availKB, hasAvail = kb, true
		case "MemFree":
			freeKB, hasFree = kb, true
		}
	}
	if !hasTotal || totalKB == 0 {
		return 0, 0, false
	}
	totalMB = int64((totalKB + 512) / 1024)
	if hasAvail || hasFree {
		avail := availKB
		if !hasAvail {
			avail = freeKB
		}
		var usedKB uint64
		if totalKB > avail {
			usedKB = totalKB - avail
		}
		usedMB = int64((usedKB + 512) / 1024)
	}
	return totalMB, usedMB, true
}

func applyUnifiedMemoryFallback(gpus []map[string]any, meminfo []byte) {
	needsFallback := false
	for _, gpu := range gpus {
		if gpu["memory_total_mb"] == nil {
			needsFallback = true
			break
		}
	}
	if !needsFallback {
		return
	}
	totalMB, usedMB, ok := parseMeminfoMB(meminfo)
	if !ok {
		return
	}
	for _, gpu := range gpus {
		if gpu["memory_total_mb"] == nil {
			gpu["memory_total_mb"] = totalMB
			if gpu["memory_used_mb"] == nil {
				gpu["memory_used_mb"] = usedMB
			}
			gpu["unified_memory"] = true
		}
	}
}

func parseGPU(data []byte) ([]map[string]any, error) {
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = 7
	reader.TrimLeadingSpace = true
	gpus := []map[string]any{}
	needsUnified := false
	for {
		cols, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid nvidia-smi output: %w", err)
		}
		if csvNumber(cols[0]) == nil || strings.TrimSpace(cols[1]) == "" || len(gpus) >= 128 {
			return nil, errors.New("invalid or excessively large nvidia-smi data")
		}
		memTotal := csvNumber(cols[4])
		if memTotal == nil {
			needsUnified = true
		}
		gpus = append(gpus, map[string]any{
			"index": csvNumber(cols[0]), "name": strings.TrimSpace(cols[1]), "utilization_gpu_pct": csvNumber(cols[2]),
			"memory_used_mb": csvNumber(cols[3]), "memory_total_mb": memTotal, "temperature_c": csvNumber(cols[5]), "power_draw_w": csvNumber(cols[6]),
		})
	}
	if len(gpus) == 0 {
		return nil, errors.New("nvidia-smi reported no devices")
	}
	if needsUnified {
		if meminfo, err := os.ReadFile("/proc/meminfo"); err == nil {
			applyUnifiedMemoryFallback(gpus, meminfo)
		}
	}
	return gpus, nil
}

type gpuCall struct {
	done chan struct{}
	gpus []map[string]any
	err  error
}

func (m *Manager) queryGPU(ctx context.Context) ([]map[string]any, error) {
	if m.options.DisableGPUTelemetry {
		return nil, errors.New("GPU telemetry is disabled by configuration")
	}
	m.gpuMu.Lock()
	if !m.gpuCacheAt.IsZero() && time.Since(m.gpuCacheAt) < 5*time.Second && m.gpuCacheErr == nil {
		cached := m.gpuCacheData
		m.gpuMu.Unlock()
		return cached, nil
	}
	if inflight := m.gpuInflight; inflight != nil {
		m.gpuMu.Unlock()
		select {
		case <-inflight.done:
			return inflight.gpus, inflight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &gpuCall{done: make(chan struct{})}
	m.gpuInflight = call
	m.gpuMu.Unlock()

	gpus, err := m.runNvidiaSMI(ctx)

	m.gpuMu.Lock()
	call.gpus, call.err = gpus, err
	m.gpuInflight = nil
	if err == nil {
		m.gpuCacheData = gpus
		m.gpuCacheErr = nil
		m.gpuCacheAt = time.Now()
	}
	close(call.done)
	m.gpuMu.Unlock()
	return gpus, err
}

func (m *Manager) runNvidiaSMI(ctx context.Context) ([]map[string]any, error) {
	path, err := trustedTelemetry(m.options.NvidiaSMI)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, gpuQuery, "--format=csv,noheader,nounits")
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	cmd.Dir = "/"
	cmd.WaitDelay = time.Second
	out := &boundedOutput{remaining: 64 << 10}
	errOut := &boundedOutput{remaining: 4096}
	cmd.Stdout, cmd.Stderr = out, errOut
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("nvidia-smi: %w: %s", err, strings.TrimSpace(errOut.String()))
	}
	if out.truncated {
		return nil, errors.New("nvidia-smi output exceeds size limit")
	}
	return parseGPU(out.Bytes())
}

func (m *Manager) gpuStatus(ctx context.Context) (any, error) {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return nil, errors.New("job manager is closed")
	}
	gpus, err := m.queryGPU(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var gpuError any
	if err != nil {
		gpuError = err.Error()
		gpus = []map[string]any{}
	}
	return map[string]any{"gpu_available": err == nil, "gpu_error": gpuError, "gpus": gpus, "host": hostStatus(m.root)}, nil
}

func hostStatus(root string) map[string]any {
	host := map[string]any{"cpu_count": runtime.NumCPU(), "disk_path": root}
	mem, err := os.ReadFile("/proc/meminfo")
	if err == nil {
		for _, line := range strings.Split(string(mem), "\n") {
			key, rest, _ := strings.Cut(line, ":")
			var field string
			switch key {
			case "MemTotal":
				field = "mem_total_mb"
			case "MemAvailable":
				field = "mem_available_mb"
			case "MemFree":
				field = "mem_free_mb"
			default:
				continue
			}
			if parts := strings.Fields(rest); len(parts) > 0 {
				if kb, err := strconv.ParseUint(parts[0], 10, 64); err == nil {
					host[field] = math.Round(float64(kb)*10/1024) / 10
				}
			}
		}
	} else {
		host["mem_error"] = err.Error()
	}
	var disk syscall.Statfs_t
	if err = syscall.Statfs(root, &disk); err == nil {
		gb := func(blocks uint64) float64 {
			return math.Round(float64(blocks)*float64(disk.Bsize)*100/(1<<30)) / 100
		}
		host["disk_total_gb"] = gb(disk.Blocks)
		host["disk_used_gb"] = gb(disk.Blocks - disk.Bfree)
		host["disk_free_gb"] = gb(disk.Bavail)
	} else {
		host["disk_error"] = err.Error()
	}
	return host
}
