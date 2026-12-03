// Package api holds the wire types shared by the control plane, the host agent
// and (as JSON) the Python renter CLI.
package api

import "time"

// Job statuses.
const (
	StatusQueued    = "queued"
	StatusAssigned  = "assigned"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// GPU describes one GPU on a host, as reported by nvidia-smi.
type GPU struct {
	Name     string `json:"name"`
	MemoryMB int    `json:"memory_mb"`
	Driver   string `json:"driver"`
	UUID     string `json:"uuid"`
}

// RegisterRequest is sent once by a new host agent.
type RegisterRequest struct {
	EnrollToken       string `json:"enroll_token"`
	Name              string `json:"name"`
	Country           string `json:"country"` // ISO 3166 alpha-2, e.g. "ZW"
	GPUs              []GPU  `json:"gpus"`
	PriceCentsPerHour int    `json:"price_cents_per_hour"` // US cents per GPU-hour
	AgentVersion      string `json:"agent_version"`
}

// RegisterResponse carries the credentials the agent keeps on disk.
type RegisterResponse struct {
	HostID    string `json:"host_id"`
	HostToken string `json:"host_token"`
}

// HeartbeatRequest is sent by the agent every few seconds.
type HeartbeatRequest struct {
	RunningJobID string `json:"running_job_id,omitempty"`
	GPUUtil      int    `json:"gpu_util"` // percent, -1 if unknown
}

// HeartbeatResponse tells the agent which of its jobs to stop.
type HeartbeatResponse struct {
	CancelJobIDs []string `json:"cancel_job_ids,omitempty"`
}

// JobSpec is what a renter submits.
type JobSpec struct {
	Image                string   `json:"image"`
	Command              []string `json:"command,omitempty"`
	MinVRAMMB            int      `json:"min_vram_mb,omitempty"`
	MaxMinutes           int      `json:"max_minutes,omitempty"`
	Country              string   `json:"country,omitempty"`                  // pin to a country (data residency)
	MaxPriceCentsPerHour int      `json:"max_price_cents_per_hour,omitempty"` // 0 = any price
}

// Job is a submitted job and its progress.
type Job struct {
	ID                string     `json:"id"`
	Spec              JobSpec    `json:"spec"`
	Status            string     `json:"status"`
	HostID            string     `json:"host_id,omitempty"`
	Attempts          int        `json:"attempts"`
	PriceCentsPerHour int        `json:"price_cents_per_hour,omitempty"`
	GPUSeconds        float64    `json:"gpu_seconds"`
	CostCents         int64      `json:"cost_cents"`
	CancelRequested   bool       `json:"cancel_requested,omitempty"`
	ExitCode          *int       `json:"exit_code,omitempty"`
	Error             string     `json:"error,omitempty"`
	Output            string     `json:"output,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	FinishedAt        *time.Time `json:"finished_at,omitempty"`
	MeteredUntil      *time.Time `json:"metered_until,omitempty"`
}

// Host is the public view of a registered host.
type Host struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	Country           string    `json:"country"`
	GPUs              []GPU     `json:"gpus"`
	PriceCentsPerHour int       `json:"price_cents_per_hour"`
	AgentVersion      string    `json:"agent_version"`
	Online            bool      `json:"online"`
	GPUUtil           int       `json:"gpu_util"`
	CurrentJobID      string    `json:"current_job_id,omitempty"`
	RegisteredAt      time.Time `json:"registered_at"`
	LastSeen          time.Time `json:"last_seen"`
}

// MaxVRAMMB returns the largest GPU memory on the host.
func (h Host) MaxVRAMMB() int {
	m := 0
	for _, g := range h.GPUs {
		if g.MemoryMB > m {
			m = g.MemoryMB
		}
	}
	return m
}

// JobStatusUpdate is sent by the agent when a job starts or ends.
type JobStatusUpdate struct {
	Status   string `json:"status"` // running | succeeded | failed
	ExitCode *int   `json:"exit_code,omitempty"`
	Output   string `json:"output,omitempty"` // tail of the logs
	Error    string `json:"error,omitempty"`
}
