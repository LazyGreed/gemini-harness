//go:build linux

package telemetry_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/telemetry"
)

func TestParseMeminfoAndHostStatus(t *testing.T) {
	info, ok := telemetry.ParseMeminfo([]byte("MemTotal:       16384000 kB\nMemFree:         2048000 kB\nMemAvailable:    8192000 kB\n"))
	if !ok {
		t.Fatal("expected ParseMeminfo to succeed")
	}
	if info.TotalMB() != 16000 || info.UsedMB() != 8000 {
		t.Fatalf("unexpected TotalMB=%d UsedMB=%d", info.TotalMB(), info.UsedMB())
	}

	if _, ok := telemetry.ParseMeminfo([]byte("MemFree: 1024 kB\n")); ok {
		t.Fatal("expected ParseMeminfo without MemTotal to return ok=false")
	}

	host := telemetry.CollectHostStatus(t.TempDir())
	if host.CPUCount < 1 || host.DiskTotalGB == nil || *host.DiskTotalGB <= 0 {
		t.Fatalf("unexpected HostStatus: %+v", host)
	}
	if host.MemTotalMB == nil || *host.MemTotalMB <= 0 {
		t.Fatalf("expected MemTotalMB from /proc/meminfo, got %+v", host)
	}
}

func TestCollectorDisabledAndUntrustedPath(t *testing.T) {
	c := telemetry.NewCollector(telemetry.Options{DisableGPU: true})
	snap, err := c.Snapshot(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("Snapshot returned unexpected error: %v", err)
	}
	if snap.GPUAvailable || snap.GPUError == "" || len(snap.GPUs) != 0 {
		t.Fatalf("expected disabled GPU snapshot, got %+v", snap)
	}

	c2 := telemetry.NewCollector(telemetry.Options{NvidiaSMI: filepath.Join(t.TempDir(), "nvidia-smi")})
	snap2, err := c2.Snapshot(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("Snapshot returned unexpected error: %v", err)
	}
	if snap2.GPUAvailable || snap2.GPUError == "" {
		t.Fatalf("expected untrusted nvidia-smi path error, got %+v", snap2)
	}
}
