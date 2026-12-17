//go:build linux

package telemetry_test

import (
	"context"
	"path/filepath"
	"strings"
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

func TestParseGPUSanitizesIntegerAndFloatPowerDraw(t *testing.T) {
	csvData := strings.Join([]string{
		"0, NVIDIA GeForce RTX 4090 Laptop GPU, 15, 1024, 16384, 52, 650",
		"1, NVIDIA GeForce RTX 4090 Laptop GPU, 20, 2048, 16384, 55, 120",
		"2, NVIDIA GeForce RTX 4090, 40, 4096, 24576, 60, 1500",
		"3, NVIDIA GeForce RTX 4090, 10, 512, 24576, 45, -5",
		"4, NVIDIA GeForce RTX 4090, 50, 8192, 24576, 64, 250.5",
	}, "\n") + "\n"

	gpus, err := telemetry.ParseGPU([]byte(csvData))
	if err != nil {
		t.Fatalf("ParseGPU failed: %v", err)
	}
	if len(gpus) != 5 {
		t.Fatalf("expected 5 GPUs, got %d", len(gpus))
	}
	if gpus[0].PowerDrawW.Valid {
		t.Fatalf("expected laptop integer power spike 650W to be sanitized, got %+v", gpus[0].PowerDrawW)
	}
	if !gpus[1].PowerDrawW.Valid || !gpus[1].PowerDrawW.IsInt || gpus[1].PowerDrawW.Int != 120 {
		t.Fatalf("expected valid laptop integer power 120W to be preserved, got %+v", gpus[1].PowerDrawW)
	}
	if gpus[2].PowerDrawW.Valid {
		t.Fatalf("expected desktop integer power spike 1500W to be sanitized, got %+v", gpus[2].PowerDrawW)
	}
	if gpus[3].PowerDrawW.Valid {
		t.Fatalf("expected negative integer power -5W to be sanitized, got %+v", gpus[3].PowerDrawW)
	}
	if !gpus[4].PowerDrawW.Valid || gpus[4].PowerDrawW.IsInt || gpus[4].PowerDrawW.Float != 250.5 {
		t.Fatalf("expected valid float power 250.5W to be preserved, got %+v", gpus[4].PowerDrawW)
	}
}
