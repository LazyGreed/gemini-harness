//go:build linux

// Package telemetry collects host CPU, memory, disk, and NVIDIA GPU metrics.
package telemetry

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
	"sync"
	"syscall"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/safefs"
)

const (
	gpuQuery         = "--query-gpu=index,name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw"
	defaultNvidiaSMI = "/usr/bin/nvidia-smi"
	defaultCacheTTL  = 5 * time.Second
	maxGPUDevices    = 128
	maxStdoutBytes   = 64 << 10
	maxStderrBytes   = 4096
)

// MetricValue holds a parsed numeric GPU telemetry reading (int64 or finite float64),
// or represents an unavailable measurement when Valid is false.
type MetricValue struct {
	Int   int64
	Float float64
	IsInt bool
	Valid bool
}

// IntValue returns a valid integer MetricValue.
func IntValue(v int64) MetricValue {
	return MetricValue{Int: v, IsInt: true, Valid: true}
}

// FloatValue returns a valid floating-point MetricValue.
func FloatValue(v float64) MetricValue {
	return MetricValue{Float: v, Valid: true}
}

// Any returns the underlying int64, float64, or nil when unavailable.
func (v MetricValue) Any() any {
	if !v.Valid {
		return nil
	}
	if v.IsInt {
		return v.Int
	}
	return v.Float
}

// MemInfo holds parsed KiB counters from /proc/meminfo.
type MemInfo struct {
	TotalKB     uint64
	AvailableKB uint64
	FreeKB      uint64
	HasTotal    bool
	HasAvail    bool
	HasFree     bool
}

// ParseMeminfo extracts MemTotal, MemAvailable, and MemFree from /proc/meminfo contents.
func ParseMeminfo(data []byte) (MemInfo, bool) {
	var info MemInfo
	for line := range strings.SplitSeq(string(data), "\n") {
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
			info.TotalKB, info.HasTotal = kb, true
		case "MemAvailable":
			info.AvailableKB, info.HasAvail = kb, true
		case "MemFree":
			info.FreeKB, info.HasFree = kb, true
		}
	}
	if !info.HasTotal || info.TotalKB == 0 {
		return MemInfo{}, false
	}
	return info, true
}

// TotalMB returns total host memory rounded to the nearest MiB.
func (m MemInfo) TotalMB() int64 {
	return int64((m.TotalKB + 512) / 1024)
}

// UsedMB returns used host memory rounded to the nearest MiB using MemAvailable (or MemFree fallback).
func (m MemInfo) UsedMB() int64 {
	if !m.HasAvail && !m.HasFree {
		return 0
	}
	avail := m.AvailableKB
	if !m.HasAvail {
		avail = m.FreeKB
	}
	var usedKB uint64
	if m.TotalKB > avail {
		usedKB = m.TotalKB - avail
	}
	return int64((usedKB + 512) / 1024)
}

func kbToMBRounded(kb uint64) float64 {
	return math.Round(float64(kb)*10/1024) / 10
}

// GPUDevice represents parsed telemetry for one GPU device.
type GPUDevice struct {
	Index             MetricValue
	Name              string
	UtilizationGPUPct MetricValue
	MemoryUsedMB      MetricValue
	MemoryTotalMB     MetricValue
	TemperatureC      MetricValue
	PowerDrawW        MetricValue
	UnifiedMemory     bool
}

// Map converts the typed GPUDevice to the tool-response wire map.
func (d GPUDevice) Map() map[string]any {
	out := map[string]any{
		"index":               d.Index.Any(),
		"name":                d.Name,
		"utilization_gpu_pct": d.UtilizationGPUPct.Any(),
		"memory_used_mb":      d.MemoryUsedMB.Any(),
		"memory_total_mb":     d.MemoryTotalMB.Any(),
		"temperature_c":       d.TemperatureC.Any(),
		"power_draw_w":        d.PowerDrawW.Any(),
	}
	if d.UnifiedMemory {
		out["unified_memory"] = true
	}
	return out
}

// HostStatus holds host CPU, memory, and disk telemetry for a workspace path.
type HostStatus struct {
	CPUCount       int
	DiskPath       string
	MemTotalMB     *float64
	MemAvailableMB *float64
	MemFreeMB      *float64
	MemError       string
	DiskTotalGB    *float64
	DiskUsedGB     *float64
	DiskFreeGB     *float64
	DiskError      string
}

// Map converts HostStatus to the tool-response wire map.
func (h HostStatus) Map() map[string]any {
	out := map[string]any{
		"cpu_count": h.CPUCount,
		"disk_path": h.DiskPath,
	}
	if h.MemTotalMB != nil {
		out["mem_total_mb"] = *h.MemTotalMB
	}
	if h.MemAvailableMB != nil {
		out["mem_available_mb"] = *h.MemAvailableMB
	}
	if h.MemFreeMB != nil {
		out["mem_free_mb"] = *h.MemFreeMB
	}
	if h.MemError != "" {
		out["mem_error"] = h.MemError
	}
	if h.DiskTotalGB != nil {
		out["disk_total_gb"] = *h.DiskTotalGB
	}
	if h.DiskUsedGB != nil {
		out["disk_used_gb"] = *h.DiskUsedGB
	}
	if h.DiskFreeGB != nil {
		out["disk_free_gb"] = *h.DiskFreeGB
	}
	if h.DiskError != "" {
		out["disk_error"] = h.DiskError
	}
	return out
}

// Snapshot combines GPU device readings with host CPU, memory, and disk status.
type Snapshot struct {
	GPUAvailable bool
	GPUError     string
	GPUs         []GPUDevice
	Host         HostStatus
}

// Map converts Snapshot to the gpu_status tool-response wire map.
func (s Snapshot) Map() map[string]any {
	var gpuError any
	if s.GPUError != "" {
		gpuError = s.GPUError
	}
	gpus := make([]map[string]any, 0, len(s.GPUs))
	for _, dev := range s.GPUs {
		gpus = append(gpus, dev.Map())
	}
	return map[string]any{
		"gpu_available": s.GPUAvailable,
		"gpu_error":     gpuError,
		"gpus":          gpus,
		"host":          s.Host.Map(),
	}
}

// Options configures a Collector.
type Options struct {
	NvidiaSMI  string
	DisableGPU bool
	CacheTTL   time.Duration
}

type gpuCall struct {
	done chan struct{}
	gpus []GPUDevice
	err  error
}

// Collector queries and caches host and GPU telemetry with singleflight deduplication.
type Collector struct {
	options   Options
	mu        sync.Mutex
	inflight  *gpuCall
	cacheAt   time.Time
	cacheData []GPUDevice
	cacheErr  error
}

// NewCollector constructs a Collector with normalized defaults.
func NewCollector(opts Options) *Collector {
	if opts.NvidiaSMI == "" {
		opts.NvidiaSMI = defaultNvidiaSMI
	}
	if opts.CacheTTL <= 0 {
		opts.CacheTTL = defaultCacheTTL
	}
	return &Collector{options: opts}
}

// QueryGPU returns cached or freshly queried NVIDIA GPU telemetry.
func (c *Collector) QueryGPU(ctx context.Context) ([]GPUDevice, error) {
	if c.options.DisableGPU {
		return nil, errors.New("GPU telemetry is disabled by configuration")
	}
	c.mu.Lock()
	if !c.cacheAt.IsZero() && time.Since(c.cacheAt) < c.options.CacheTTL && c.cacheErr == nil {
		cached := append([]GPUDevice(nil), c.cacheData...)
		c.mu.Unlock()
		return cached, nil
	}
	if inflight := c.inflight; inflight != nil {
		c.mu.Unlock()
		select {
		case <-inflight.done:
			return append([]GPUDevice(nil), inflight.gpus...), inflight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &gpuCall{done: make(chan struct{})}
	c.inflight = call
	c.mu.Unlock()

	gpus, err := c.runNvidiaSMI(ctx)

	c.mu.Lock()
	call.gpus, call.err = gpus, err
	c.inflight = nil
	if err == nil {
		c.cacheData = gpus
		c.cacheErr = nil
		c.cacheAt = time.Now()
	}
	close(call.done)
	c.mu.Unlock()
	return append([]GPUDevice(nil), gpus...), err
}

// Snapshot collects GPU telemetry (when available) and host resource status for diskPath.
func (c *Collector) Snapshot(ctx context.Context, diskPath string) (Snapshot, error) {
	gpus, err := c.QueryGPU(ctx)
	if ctx.Err() != nil {
		return Snapshot{}, ctx.Err()
	}
	snap := Snapshot{
		GPUAvailable: err == nil,
		GPUs:         gpus,
		Host:         CollectHostStatus(diskPath),
	}
	if err != nil {
		snap.GPUError = err.Error()
		snap.GPUs = nil
	}
	return snap, nil
}

func (c *Collector) runNvidiaSMI(ctx context.Context) ([]GPUDevice, error) {
	path, err := trustedNvidiaSMIPath(c.options.NvidiaSMI)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, gpuQuery, "--format=csv,noheader,nounits")
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	cmd.Dir = "/"
	cmd.WaitDelay = time.Second
	out := safefs.NewLimitedBuffer(maxStdoutBytes)
	errOut := safefs.NewLimitedBuffer(maxStderrBytes)
	cmd.Stdout, cmd.Stderr = out, errOut
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("nvidia-smi: %w: %s", err, strings.TrimSpace(errOut.String()))
	}
	if out.Truncated() {
		return nil, errors.New("nvidia-smi output exceeds size limit")
	}
	return ParseGPU(out.Bytes())
}

// ParseGPU parses CSV output from nvidia-smi and applies /proc/meminfo fallback
// for unified-memory GPUs whose VRAM total is reported as [N/A].
func ParseGPU(data []byte) ([]GPUDevice, error) {
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = 7
	reader.TrimLeadingSpace = true
	var gpus []GPUDevice
	needsUnified := false
	for {
		cols, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid nvidia-smi output: %w", err)
		}
		idx := parseMetricNumber(cols[0])
		name := strings.TrimSpace(cols[1])
		if !idx.Valid || name == "" || len(gpus) >= maxGPUDevices {
			return nil, errors.New("invalid or excessively large nvidia-smi data")
		}
		memTotal := parseMetricNumber(cols[4])
		if !memTotal.Valid {
			needsUnified = true
		}
		gpus = append(gpus, GPUDevice{
			Index:             idx,
			Name:              name,
			UtilizationGPUPct: parseMetricNumber(cols[2]),
			MemoryUsedMB:      parseMetricNumber(cols[3]),
			MemoryTotalMB:     memTotal,
			TemperatureC:      parseMetricNumber(cols[5]),
			PowerDrawW:        sanitizePowerDraw(name, parseMetricNumber(cols[6])),
		})
	}
	if len(gpus) == 0 {
		return nil, errors.New("nvidia-smi reported no devices")
	}
	if needsUnified {
		if meminfo, err := os.ReadFile("/proc/meminfo"); err == nil {
			ApplyUnifiedMemoryFallback(gpus, meminfo)
		}
	}
	return gpus, nil
}

// ApplyUnifiedMemoryFallback populates missing GPU memory totals/usage from /proc/meminfo
// and marks those devices as unified-memory.
func ApplyUnifiedMemoryFallback(gpus []GPUDevice, meminfo []byte) {
	needsFallback := false
	for i := range gpus {
		if !gpus[i].MemoryTotalMB.Valid {
			needsFallback = true
			break
		}
	}
	if !needsFallback {
		return
	}
	info, ok := ParseMeminfo(meminfo)
	if !ok {
		return
	}
	totalMB := IntValue(info.TotalMB())
	usedMB := IntValue(info.UsedMB())
	for i := range gpus {
		if !gpus[i].MemoryTotalMB.Valid {
			gpus[i].MemoryTotalMB = totalMB
			if !gpus[i].MemoryUsedMB.Valid {
				gpus[i].MemoryUsedMB = usedMB
			}
			gpus[i].UnifiedMemory = true
		}
	}
}

// CollectHostStatus gathers CPU count, /proc/meminfo stats, and filesystem disk capacity for diskPath.
func CollectHostStatus(diskPath string) HostStatus {
	host := HostStatus{
		CPUCount: runtime.NumCPU(),
		DiskPath: diskPath,
	}
	if memData, err := os.ReadFile("/proc/meminfo"); err == nil {
		if info, ok := ParseMeminfo(memData); ok {
			if info.HasTotal {
				v := kbToMBRounded(info.TotalKB)
				host.MemTotalMB = &v
			}
			if info.HasAvail {
				v := kbToMBRounded(info.AvailableKB)
				host.MemAvailableMB = &v
			}
			if info.HasFree {
				v := kbToMBRounded(info.FreeKB)
				host.MemFreeMB = &v
			}
		}
	} else {
		host.MemError = err.Error()
	}

	var disk syscall.Statfs_t
	if err := syscall.Statfs(diskPath, &disk); err == nil {
		gb := func(blocks uint64) *float64 {
			v := math.Round(float64(blocks)*float64(disk.Bsize)*100/(1<<30)) / 100
			return &v
		}
		host.DiskTotalGB = gb(disk.Blocks)
		host.DiskUsedGB = gb(disk.Blocks - disk.Bfree)
		host.DiskFreeGB = gb(disk.Bavail)
	} else {
		host.DiskError = err.Error()
	}
	return host
}

func parseMetricNumber(value string) MetricValue {
	value = strings.TrimSpace(value)
	if n, err := strconv.ParseInt(value, 10, 64); err == nil {
		return IntValue(n)
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
		return FloatValue(n)
	}
	return MetricValue{}
}

func trustedNvidiaSMIPath(path string) (string, error) {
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

// sanitizePowerDraw guards against known Linux NVIDIA/NVML laptop PCIe D3 wake-up
// spikes that report impossible power draws (e.g. >600W on a Laptop GPU).
func sanitizePowerDraw(gpuName string, v MetricValue) MetricValue {
	if !v.Valid {
		return v
	}
	w := v.Float
	if v.IsInt {
		w = float64(v.Int)
	}
	maxW := 1200.0
	if strings.Contains(strings.ToLower(gpuName), "laptop") {
		maxW = 300.0
	}
	if w < 0 || w > maxW {
		return MetricValue{}
	}
	return v
}
