// Command agent runs on a host machine. It registers the machine's GPUs, sends
// heartbeats, pulls jobs from the control plane and runs them in Docker.
// It only makes outbound connections, so it works behind home routers and mobile networks.
//
//	go run ./cmd/agent -server http://localhost:8080 -enroll-token ... -country ZW -price-per-hour 0.30
//	go run ./cmd/agent ... -mock      # no GPU or Docker needed: fakes both
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"gpushare/internal/api"
	"gpushare/internal/gpu"
	"gpushare/internal/runner"
)

const version = "0.1.0"

type credentials struct {
	Server    string `json:"server"`
	HostID    string `json:"host_id"`
	HostToken string `json:"host_token"`
}

type agent struct {
	server string
	creds  credentials
	http   *http.Client
	runner runner.Runner
	mock   bool

	mu         sync.Mutex
	currentJob string
	cancelJob  context.CancelFunc
}

func main() {
	server := flag.String("server", envOr("GPUSHARE_SERVER", "http://localhost:8080"), "control plane URL")
	enroll := flag.String("enroll-token", os.Getenv("ENROLL_TOKEN"), "enrolment token (first run only)")
	hostname, _ := os.Hostname()
	name := flag.String("name", hostname, "name shown to renters")
	country := flag.String("country", "", "two-letter country code, e.g. ZW (first run only)")
	price := flag.Float64("price-per-hour", 0.30, "your price in USD per GPU-hour (first run only)")
	credPath := flag.String("credentials", "agent-credentials.json", "where the host id and token are kept")
	mock := flag.Bool("mock", false, "fake the GPU and jobs (for testing without a GPU or Docker)")
	mockDur := flag.Duration("mock-duration", 20*time.Second, "how long a mock job runs")
	poll := flag.Duration("poll", 5*time.Second, "how often an idle agent asks for work")
	beat := flag.Duration("heartbeat", 15*time.Second, "heartbeat interval")
	flag.Parse()

	a := &agent{
		server: strings.TrimRight(*server, "/"),
		http:   &http.Client{Timeout: 30 * time.Second},
		mock:   *mock,
		runner: runner.Docker{},
	}
	if *mock {
		a.runner = runner.Mock{Duration: *mockDur}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := a.loadOrRegister(ctx, *credPath, *enroll, *name, *country, *price); err != nil {
		log.Fatal(err)
	}
	log.Printf("agent %s running as %s against %s", version, a.creds.HostID, a.server)

	go a.heartbeatLoop(ctx, *beat)
	a.workLoop(ctx, *poll)
	log.Print("agent stopped")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// ---------- registration ----------

func (a *agent) loadOrRegister(ctx context.Context, path, enroll, name, country string, price float64) error {
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &a.creds); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if a.creds.Server == a.server {
			return nil
		}
		log.Printf("credentials are for %s, registering again with %s", a.creds.Server, a.server)
	}
	if enroll == "" || len(country) != 2 {
		return errors.New("first run: pass -enroll-token and -country (two letters, e.g. ZW)")
	}
	cents := int(math.Round(price * 100))
	if cents <= 0 {
		return errors.New("-price-per-hour must be above 0")
	}
	var gpus []api.GPU
	if a.mock {
		gpus = gpu.Mock()
	} else {
		var err error
		if gpus, err = gpu.Detect(ctx); err != nil {
			return err
		}
	}
	for _, g := range gpus {
		log.Printf("found GPU: %s, %d MB", g.Name, g.MemoryMB)
	}
	var resp api.RegisterResponse
	code, err := a.call(ctx, http.MethodPost, "/v1/hosts/register", api.RegisterRequest{
		EnrollToken: enroll, Name: name, Country: strings.ToUpper(country),
		GPUs: gpus, PriceCentsPerHour: cents, AgentVersion: version,
	}, &resp, false)
	if err != nil {
		return fmt.Errorf("register: %w", err)
	}
	if code != http.StatusCreated {
		return fmt.Errorf("register: server answered %d", code)
	}
	a.creds = credentials{Server: a.server, HostID: resp.HostID, HostToken: resp.HostToken}
	b, _ := json.MarshalIndent(a.creds, "", "  ")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}
	log.Printf("registered as %s; credentials saved to %s", resp.HostID, path)
	return nil
}

// ---------- heartbeats ----------

func (a *agent) heartbeatLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		a.heartbeat(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *agent) heartbeat(ctx context.Context) {
	a.mu.Lock()
	jobID := a.currentJob
	a.mu.Unlock()

	util := -1
	if a.mock {
		util = 0
		if jobID != "" {
			util = 95
		}
	} else {
		util = gpu.Utilization(ctx)
	}

	var resp api.HeartbeatResponse
	code, err := a.call(ctx, http.MethodPost, "/v1/agent/heartbeat", api.HeartbeatRequest{RunningJobID: jobID, GPUUtil: util}, &resp, true)
	if err != nil {
		log.Printf("heartbeat failed (will retry): %v", err)
		return
	}
	if code == http.StatusUnauthorized {
		log.Fatal("host token rejected: delete the credentials file and register again")
	}
	for _, id := range resp.CancelJobIDs {
		a.mu.Lock()
		if id == a.currentJob && a.cancelJob != nil {
			log.Printf("control plane asked to stop job %s", id)
			a.cancelJob()
		}
		a.mu.Unlock()
	}
}

// ---------- jobs ----------

func (a *agent) workLoop(ctx context.Context, poll time.Duration) {
	for ctx.Err() == nil {
		var job api.Job
		code, err := a.call(ctx, http.MethodGet, "/v1/agent/jobs/next", nil, &job, true)
		switch {
		case err != nil:
			log.Printf("poll failed (will retry): %v", err)
		case code == http.StatusOK:
			a.runJob(ctx, job)
			continue // ask for the next job straight away
		case code == http.StatusUnauthorized:
			log.Fatal("host token rejected: delete the credentials file and register again")
		case code != http.StatusNoContent:
			log.Printf("poll: server answered %d", code)
		}
		select {
		case <-ctx.Done():
		case <-time.After(poll):
		}
	}
}

func (a *agent) runJob(parent context.Context, job api.Job) {
	log.Printf("job %s: %s %v (attempt %d)", job.ID, job.Spec.Image, job.Spec.Command, job.Attempts)

	ctx, cancel := context.WithCancel(parent)
	if job.Spec.MaxMinutes > 0 {
		ctx, cancel = context.WithTimeout(parent, time.Duration(job.Spec.MaxMinutes)*time.Minute)
	}
	defer cancel()

	a.mu.Lock()
	a.currentJob, a.cancelJob = job.ID, cancel
	a.mu.Unlock()
	// Clear the job only after its final status is reported: until then heartbeats
	// must keep naming it, or the control plane would think the job was lost.
	defer func() {
		a.mu.Lock()
		a.currentJob, a.cancelJob = "", nil
		a.mu.Unlock()
	}()

	code, err := a.call(ctx, http.MethodPost, "/v1/agent/jobs/"+job.ID+"/status", api.JobStatusUpdate{Status: api.StatusRunning}, nil, true)
	if err != nil || code != http.StatusNoContent {
		log.Printf("job %s: could not mark running (%v, %d); skipping it", job.ID, err, code)
		return
	}

	res := a.runner.Run(ctx, job)

	final := api.JobStatusUpdate{Status: api.StatusSucceeded, ExitCode: &res.ExitCode, Output: res.Output}
	switch {
	case res.Err != nil:
		final.Status, final.Error = api.StatusFailed, res.Err.Error()
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		final.Status, final.Error = api.StatusFailed, "time limit reached"
	case res.ExitCode != 0:
		final.Status = api.StatusFailed
	}
	log.Printf("job %s: %s (exit %d)", job.ID, final.Status, res.ExitCode)

	// Report the result, retrying through short network outages. Use the parent
	// context: the job's own context may already be cancelled.
	for wait := 2 * time.Second; ; wait = min(wait*2, time.Minute) {
		code, err := a.call(parent, http.MethodPost, "/v1/agent/jobs/"+job.ID+"/status", final, nil, true)
		if err == nil && code < 500 {
			if code != http.StatusNoContent {
				log.Printf("job %s: server refused the result (%d)", job.ID, code)
			}
			return
		}
		log.Printf("job %s: reporting result failed (%v %d), retrying in %s", job.ID, err, code, wait)
		select {
		case <-parent.Done():
			return
		case <-time.After(wait):
		}
	}
}

// ---------- HTTP ----------

func (a *agent) call(ctx context.Context, method, path string, body, out any, auth bool) (int, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.server+path, rdr)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+a.creds.HostToken)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}
