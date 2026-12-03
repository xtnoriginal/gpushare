// Package store keeps the control plane's state: hosts, jobs, scheduling,
// metering and failover. It is in memory with a JSON snapshot on disk, which
// is enough for a pilot with tens of hosts. Swap it for PostgreSQL before the
// MVP: the method set is the interface the HTTP layer depends on.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gpushare/internal/api"
)

// Tunables, taken from the technical design.
const (
	OfflineAfter   = 2 * time.Minute  // host silent this long = offline, its job is moved
	MaxMeterGap    = 60 * time.Second // gaps longer than this between heartbeats are not billed
	MaxAttempts    = 3                // times a job is tried before it fails
	MaxOutputBytes = 64 * 1024        // log tail kept per job
)

var (
	ErrNotFound     = errors.New("not found")
	ErrForbidden    = errors.New("forbidden")
	ErrBadRequest   = errors.New("bad request")
	ErrInvalidState = errors.New("invalid state for this action")
)

type hostRecord struct {
	api.Host
	TokenHash string `json:"token_hash"`
}

type snapshot struct {
	Hosts    map[string]*hostRecord `json:"hosts"`
	Jobs     map[string]*api.Job    `json:"jobs"`
	JobOrder []string               `json:"job_order"`
}

// Store is safe for concurrent use.
type Store struct {
	mu       sync.Mutex
	path     string // snapshot file, "" = memory only
	hosts    map[string]*hostRecord
	jobs     map[string]*api.Job
	jobOrder []string // submission order, oldest first (FIFO scheduling)
}

// Open loads the snapshot at path if it exists. An empty path keeps state in memory only.
func Open(path string) (*Store, error) {
	s := &Store{path: path, hosts: map[string]*hostRecord{}, jobs: map[string]*api.Job{}}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var snap snapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil, err
	}
	if snap.Hosts != nil {
		s.hosts = snap.Hosts
	}
	if snap.Jobs != nil {
		s.jobs = snap.Jobs
	}
	s.jobOrder = snap.JobOrder
	return s, nil
}

func (s *Store) persistLocked() {
	if s.path == "" {
		return
	}
	b, err := json.MarshalIndent(snapshot{Hosts: s.hosts, Jobs: s.jobs, JobOrder: s.jobOrder}, "", "  ")
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

func newID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// ---------- hosts ----------

// RegisterHost adds a host and returns its id and a secret token (shown once).
func (s *Store) RegisterHost(req api.RegisterRequest, now time.Time) (api.RegisterResponse, error) {
	if len(req.GPUs) == 0 || req.PriceCentsPerHour <= 0 {
		return api.RegisterResponse{}, ErrBadRequest
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return api.RegisterResponse{}, err
	}
	token := hex.EncodeToString(tokenBytes)
	h := &hostRecord{
		Host: api.Host{
			ID:                newID("host"),
			Name:              req.Name,
			Country:           strings.ToUpper(req.Country),
			GPUs:              req.GPUs,
			PriceCentsPerHour: req.PriceCentsPerHour,
			AgentVersion:      req.AgentVersion,
			Online:            true,
			GPUUtil:           -1,
			RegisteredAt:      now,
			LastSeen:          now,
		},
		TokenHash: hashToken(token),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hosts[h.ID] = h
	s.persistLocked()
	return api.RegisterResponse{HostID: h.ID, HostToken: token}, nil
}

// AuthHost returns the host id for a bearer token.
func (s *Store) AuthHost(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	want := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, h := range s.hosts {
		if subtle.ConstantTimeCompare([]byte(h.TokenHash), []byte(want)) == 1 {
			return id, true
		}
	}
	return "", false
}

// Heartbeat records that a host is alive, meters its running job and returns
// any jobs the agent must stop.
func (s *Store) Heartbeat(hostID string, req api.HeartbeatRequest, now time.Time) (api.HeartbeatResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hosts[hostID]
	if !ok {
		return api.HeartbeatResponse{}, ErrNotFound
	}
	h.LastSeen = now
	h.Online = true
	h.GPUUtil = req.GPUUtil

	var resp api.HeartbeatResponse
	if h.CurrentJobID != "" {
		if j, ok := s.jobs[h.CurrentJobID]; ok && j.Status == api.StatusRunning {
			if req.RunningJobID == j.ID {
				meterLocked(j, now)
				if j.CancelRequested {
					resp.CancelJobIDs = append(resp.CancelJobIDs, j.ID)
				}
			} else {
				// The agent no longer has the job (it restarted, or the container vanished).
				s.requeueLocked(j, h, "agent lost the job", now)
			}
		}
	}
	// A job the agent reports that we no longer consider its own (cancelled, or moved
	// to another host after an outage) must be stopped on this machine.
	if req.RunningJobID != "" && req.RunningJobID != h.CurrentJobID {
		resp.CancelJobIDs = append(resp.CancelJobIDs, req.RunningJobID)
	}
	s.persistLocked()
	return resp, nil
}

// meterLocked adds the time since the last metering point to the job, skipping gaps
// longer than MaxMeterGap so renters never pay for time a host was unreachable.
func meterLocked(j *api.Job, now time.Time) {
	if j.MeteredUntil == nil {
		t := now
		j.MeteredUntil = &t
		return
	}
	gap := now.Sub(*j.MeteredUntil)
	if gap > 0 && gap <= MaxMeterGap {
		j.GPUSeconds += gap.Seconds()
	}
	t := now
	j.MeteredUntil = &t
	// cost = seconds × cents/hour ÷ 3600, rounded down to whole cents
	j.CostCents = int64(j.GPUSeconds * float64(j.PriceCentsPerHour) / 3600)
}

// requeueLocked returns a job to the queue after its host failed, or fails it after MaxAttempts.
// GPU-seconds already metered stay billed: the renter pays only for completed minutes.
func (s *Store) requeueLocked(j *api.Job, h *hostRecord, reason string, now time.Time) {
	if h != nil && h.CurrentJobID == j.ID {
		h.CurrentJobID = ""
	}
	j.HostID = ""
	j.MeteredUntil = nil
	if j.CancelRequested {
		s.finishLocked(j, api.StatusCancelled, now)
		return
	}
	if j.Attempts >= MaxAttempts {
		j.Error = "gave up after " + reason
		s.finishLocked(j, api.StatusFailed, now)
		return
	}
	j.Status = api.StatusQueued
	j.Error = "retrying: " + reason
}

func (s *Store) finishLocked(j *api.Job, status string, now time.Time) {
	j.Status = status
	t := now
	j.FinishedAt = &t
	j.MeteredUntil = nil
}

// ---------- scheduling ----------

func fits(h *hostRecord, spec api.JobSpec) bool {
	if spec.MinVRAMMB > 0 && h.MaxVRAMMB() < spec.MinVRAMMB {
		return false
	}
	if spec.Country != "" && !strings.EqualFold(spec.Country, h.Country) {
		return false
	}
	if spec.MaxPriceCentsPerHour > 0 && h.PriceCentsPerHour > spec.MaxPriceCentsPerHour {
		return false
	}
	return true
}

// NextJob is called by an idle agent. It assigns the oldest queued job that fits
// the host, or returns nil. Agents pull work, so hosts need no open ports.
func (s *Store) NextJob(hostID string, now time.Time) (*api.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hosts[hostID]
	if !ok {
		return nil, ErrNotFound
	}
	h.LastSeen = now
	h.Online = true
	if h.CurrentJobID != "" {
		j := s.jobs[h.CurrentJobID]
		if j != nil && j.Status == api.StatusAssigned {
			c := *j // agent restarted before starting it: hand the same job back
			return &c, nil
		}
		return nil, nil
	}
	for _, id := range s.jobOrder {
		j := s.jobs[id]
		if j == nil || j.Status != api.StatusQueued || !fits(h, j.Spec) {
			continue
		}
		j.Status = api.StatusAssigned
		j.HostID = h.ID
		j.Attempts++
		j.PriceCentsPerHour = h.PriceCentsPerHour
		h.CurrentJobID = j.ID
		s.persistLocked()
		c := *j
		return &c, nil
	}
	return nil, nil
}

// UpdateJob applies a status report from the host that holds the job.
func (s *Store) UpdateJob(hostID, jobID string, u api.JobStatusUpdate, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[jobID]
	if !ok {
		return ErrNotFound
	}
	h := s.hosts[hostID]
	if h == nil || j.HostID != hostID {
		return ErrForbidden
	}
	switch u.Status {
	case api.StatusRunning:
		if j.Status != api.StatusAssigned {
			return ErrInvalidState
		}
		j.Status = api.StatusRunning
		if j.StartedAt == nil {
			t := now
			j.StartedAt = &t
		}
		t := now
		j.MeteredUntil = &t
		j.Error = ""
	case api.StatusSucceeded, api.StatusFailed:
		if j.Status != api.StatusRunning && j.Status != api.StatusAssigned {
			return ErrInvalidState
		}
		if j.Status == api.StatusRunning {
			meterLocked(j, now)
		}
		j.ExitCode = u.ExitCode
		j.Error = u.Error
		j.Output = tail(u.Output, MaxOutputBytes)
		status := u.Status
		if j.CancelRequested {
			status = api.StatusCancelled
		}
		s.finishLocked(j, status, now)
		if h.CurrentJobID == j.ID {
			h.CurrentJobID = ""
		}
	default:
		return ErrBadRequest
	}
	s.persistLocked()
	return nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// Sweep marks silent hosts offline, moves their jobs, and asks hosts to stop jobs
// that passed their time limit. Call it every few seconds.
func (s *Store) Sweep(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, h := range s.hosts {
		if h.Online && now.Sub(h.LastSeen) > OfflineAfter {
			h.Online = false
			changed = true
			if j := s.jobs[h.CurrentJobID]; j != nil {
				s.requeueLocked(j, h, "host went offline", now)
			}
		}
	}
	for _, j := range s.jobs {
		if j.Status == api.StatusRunning && j.Spec.MaxMinutes > 0 && j.StartedAt != nil &&
			now.Sub(*j.StartedAt) > time.Duration(j.Spec.MaxMinutes)*time.Minute && !j.CancelRequested {
			j.CancelRequested = true
			j.Error = "time limit reached"
			changed = true
		}
	}
	if changed {
		s.persistLocked()
	}
}

// ---------- renter side ----------

// SubmitJob queues a job.
func (s *Store) SubmitJob(spec api.JobSpec, now time.Time) (api.Job, error) {
	if strings.TrimSpace(spec.Image) == "" || spec.MinVRAMMB < 0 || spec.MaxMinutes < 0 || spec.MaxPriceCentsPerHour < 0 {
		return api.Job{}, ErrBadRequest
	}
	spec.Country = strings.ToUpper(spec.Country)
	j := &api.Job{ID: newID("job"), Spec: spec, Status: api.StatusQueued, CreatedAt: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[j.ID] = j
	s.jobOrder = append(s.jobOrder, j.ID)
	s.persistLocked()
	return *j, nil
}

// CancelJob cancels a queued job at once, or asks the host to stop a running one.
func (s *Store) CancelJob(id string, now time.Time) (api.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return api.Job{}, ErrNotFound
	}
	switch j.Status {
	case api.StatusQueued:
		s.finishLocked(j, api.StatusCancelled, now)
	case api.StatusAssigned:
		// Not started yet: free the host now; if the agent starts it anyway,
		// the next heartbeat tells the agent to stop it.
		if h := s.hosts[j.HostID]; h != nil && h.CurrentJobID == j.ID {
			h.CurrentJobID = ""
		}
		s.finishLocked(j, api.StatusCancelled, now)
	case api.StatusRunning:
		j.CancelRequested = true
	default:
		return api.Job{}, ErrInvalidState
	}
	s.persistLocked()
	return *j, nil
}

// GetJob returns one job.
func (s *Store) GetJob(id string) (api.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return api.Job{}, ErrNotFound
	}
	return *j, nil
}

// ListJobs returns jobs newest first, without their log output.
func (s *Store) ListJobs() []api.Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]api.Job, 0, len(s.jobs))
	for i := len(s.jobOrder) - 1; i >= 0; i-- {
		if j := s.jobs[s.jobOrder[i]]; j != nil {
			c := *j
			c.Output = ""
			out = append(out, c)
		}
	}
	return out
}

// ListHosts returns hosts, online first, then by name.
func (s *Store) ListHosts() []api.Host {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]api.Host, 0, len(s.hosts))
	for _, h := range s.hosts {
		out = append(out, h.Host)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Online != out[b].Online {
			return out[a].Online
		}
		return out[a].Name < out[b].Name
	})
	return out
}
