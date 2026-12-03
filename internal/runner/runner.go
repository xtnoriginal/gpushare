// Package runner starts renter jobs on the host, in Docker containers.
package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"gpushare/internal/api"
)

// MaxOutput is how much of a job's log tail is sent back to the control plane.
const MaxOutput = 64 * 1024

// Result is how a job ended.
type Result struct {
	ExitCode int
	Output   string
	Err      error // set when the job could not run at all
}

// Runner runs one job to completion. Cancelling ctx must stop the job.
type Runner interface {
	Run(ctx context.Context, job api.Job) Result
}

// Docker runs jobs with `docker run --gpus all` and a locked-down container.
type Docker struct{}

func containerName(jobID string) string { return "gpushare-" + jobID }

// Run implements Runner.
func (Docker) Run(ctx context.Context, job api.Job) Result {
	name := containerName(job.ID)
	args := []string{
		"run", "--rm",
		"--name", name,
		"--label", "gpushare.job=" + job.ID,
		"--gpus", "all",
		// Sandbox basics for the pilot. Before strangers' code runs on home machines, add
		// gVisor or Kata (--runtime), an egress firewall that blocks the host's LAN,
		// and memory and disk limits (see the technical design, Security and trust).
		"--security-opt", "no-new-privileges",
		"--cap-drop", "ALL",
		"--pids-limit", "1024",
		job.Spec.Image,
	}
	args = append(args, job.Spec.Command...)

	out := &tailBuffer{max: MaxOutput}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout = out
	cmd.Stderr = out
	// Killing the docker CLI would leave the container running, so stop the container itself.
	cmd.Cancel = func() error {
		return exec.Command("docker", "kill", name).Run()
	}
	cmd.WaitDelay = 30 * time.Second

	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return Result{ExitCode: 0, Output: out.String()}
	case errors.As(err, &exitErr):
		return Result{ExitCode: exitErr.ExitCode(), Output: out.String()}
	default:
		return Result{ExitCode: -1, Output: out.String(), Err: fmt.Errorf("docker: %w", err)}
	}
}

// Mock pretends to run a job for Duration. Use it to test the platform without a GPU.
type Mock struct{ Duration time.Duration }

// Run implements Runner.
func (m Mock) Run(ctx context.Context, job api.Job) Result {
	out := &tailBuffer{max: MaxOutput}
	fmt.Fprintf(out, "mock: would run %s %v\n", job.Spec.Image, job.Spec.Command)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	deadline := time.Now().Add(m.Duration)
	for i := 1; ; i++ {
		select {
		case <-ctx.Done():
			fmt.Fprintln(out, "mock: stopped")
			return Result{ExitCode: 137, Output: out.String()}
		case now := <-ticker.C:
			fmt.Fprintf(out, "mock: step %d\n", i)
			if now.After(deadline) {
				fmt.Fprintln(out, "mock: done")
				return Result{ExitCode: 0, Output: out.String()}
			}
		}
	}
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append([]byte(nil), t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
