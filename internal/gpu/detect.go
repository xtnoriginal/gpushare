// Package gpu reads GPU details from nvidia-smi.
package gpu

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"gpushare/internal/api"
)

// Detect lists NVIDIA GPUs on this machine.
func Detect(ctx context.Context) ([]api.GPU, error) {
	out, err := smi(ctx, "--query-gpu=name,memory.total,driver_version,uuid", "--format=csv,noheader,nounits")
	if err != nil {
		return nil, err
	}
	return parseGPUs(out)
}

func parseGPUs(out string) ([]api.GPU, error) {
	var gpus []api.GPU
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 4 {
			return nil, fmt.Errorf("unexpected nvidia-smi line: %q", line)
		}
		mem, err := strconv.Atoi(strings.TrimSpace(f[1]))
		if err != nil {
			return nil, fmt.Errorf("bad memory value in %q", line)
		}
		gpus = append(gpus, api.GPU{
			Name:     strings.TrimSpace(f[0]),
			MemoryMB: mem,
			Driver:   strings.TrimSpace(f[2]),
			UUID:     strings.TrimSpace(f[3]),
		})
	}
	if len(gpus) == 0 {
		return nil, errors.New("nvidia-smi found no GPUs")
	}
	return gpus, nil
}

// Utilization returns the highest GPU utilisation in percent, or -1 if unknown.
func Utilization(ctx context.Context) int {
	out, err := smi(ctx, "--query-gpu=utilization.gpu", "--format=csv,noheader,nounits")
	if err != nil {
		return -1
	}
	best := -1
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if v, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && v > best {
			best = v
		}
	}
	return best
}

func smi(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", args...).Output()
	if err != nil {
		return "", fmt.Errorf("nvidia-smi: %w (is the NVIDIA driver installed?)", err)
	}
	return string(out), nil
}

// Mock returns a fake GPU for testing the platform on a machine without one.
func Mock() []api.GPU {
	return []api.GPU{{Name: "Mock RTX 3090", MemoryMB: 24576, Driver: "mock", UUID: "GPU-mock-0000"}}
}
