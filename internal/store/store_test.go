package store

import (
	"path/filepath"
	"testing"
	"time"

	"gpushare/internal/api"
)

var t0 = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

func newHost(t *testing.T, s *Store, country string, vram, cents int) string {
	t.Helper()
	r, err := s.RegisterHost(api.RegisterRequest{
		Name: "h-" + country, Country: country, PriceCentsPerHour: cents,
		GPUs: []api.GPU{{Name: "RTX 3090", MemoryMB: vram}},
	}, t0)
	if err != nil {
		t.Fatal(err)
	}
	return r.HostID
}

func TestSchedulingRespectsRequirements(t *testing.T) {
	s, _ := Open("")
	small := newHost(t, s, "ZW", 8000, 30)
	big := newHost(t, s, "ZA", 24000, 50)

	j, _ := s.SubmitJob(api.JobSpec{Image: "x", MinVRAMMB: 16000}, t0)
	if got, _ := s.NextJob(small, t0); got != nil {
		t.Fatalf("8 GB host got a 16 GB job")
	}
	got, _ := s.NextJob(big, t0)
	if got == nil || got.ID != j.ID || got.PriceCentsPerHour != 50 {
		t.Fatalf("big host should get the job at its price, got %+v", got)
	}

	pinned, _ := s.SubmitJob(api.JobSpec{Image: "x", Country: "zw"}, t0)
	cheap, _ := s.SubmitJob(api.JobSpec{Image: "x", MaxPriceCentsPerHour: 20}, t0)
	if got, _ := s.NextJob(small, t0); got == nil || got.ID != pinned.ID {
		t.Fatalf("ZW host should get the ZW-pinned job, got %+v", got)
	}
	if g, _ := s.GetJob(cheap.ID); g.Status != api.StatusQueued {
		t.Fatalf("no host is cheap enough; job should stay queued")
	}
}

func TestMeteringSkipsLongGaps(t *testing.T) {
	s, _ := Open("")
	h := newHost(t, s, "ZW", 24000, 360) // 360 c/h = 0.1 c/s
	j, _ := s.SubmitJob(api.JobSpec{Image: "x"}, t0)
	s.NextJob(h, t0)
	if err := s.UpdateJob(h, j.ID, api.JobStatusUpdate{Status: api.StatusRunning}, t0); err != nil {
		t.Fatal(err)
	}
	hb := api.HeartbeatRequest{RunningJobID: j.ID}
	s.Heartbeat(h, hb, t0.Add(15*time.Second))
	s.Heartbeat(h, hb, t0.Add(30*time.Second))
	s.Heartbeat(h, hb, t0.Add(120*time.Second)) // 90 s gap: not billed
	s.Heartbeat(h, hb, t0.Add(135*time.Second))
	code := 0
	s.UpdateJob(h, j.ID, api.JobStatusUpdate{Status: api.StatusSucceeded, ExitCode: &code}, t0.Add(140*time.Second))

	g, _ := s.GetJob(j.ID)
	if g.Status != api.StatusSucceeded || g.GPUSeconds != 50 {
		t.Fatalf("want succeeded with 50 billed seconds, got %s %.0f", g.Status, g.GPUSeconds)
	}
	if g.CostCents != 5 {
		t.Fatalf("want 5 cents, got %d", g.CostCents)
	}
}

func TestOfflineHostJobMovesToAnotherHost(t *testing.T) {
	s, _ := Open("")
	a := newHost(t, s, "ZW", 24000, 40)
	b := newHost(t, s, "ZW", 24000, 40)
	j, _ := s.SubmitJob(api.JobSpec{Image: "x"}, t0)
	s.NextJob(a, t0)
	s.UpdateJob(a, j.ID, api.JobStatusUpdate{Status: api.StatusRunning}, t0)
	s.Heartbeat(a, api.HeartbeatRequest{RunningJobID: j.ID}, t0.Add(15*time.Second))

	// Host b keeps beating, host a goes silent (power cut).
	s.Heartbeat(b, api.HeartbeatRequest{}, t0.Add(2*time.Minute))
	s.Sweep(t0.Add(3 * time.Minute))

	g, _ := s.GetJob(j.ID)
	if g.Status != api.StatusQueued || g.GPUSeconds != 15 {
		t.Fatalf("job should be requeued keeping 15 billed seconds, got %s %.0f", g.Status, g.GPUSeconds)
	}
	got, _ := s.NextJob(b, t0.Add(3*time.Minute))
	if got == nil || got.ID != j.ID || got.Attempts != 2 {
		t.Fatalf("host b should pick up attempt 2, got %+v", got)
	}
	// Host a comes back still running the old copy: it must be told to stop.
	resp, _ := s.Heartbeat(a, api.HeartbeatRequest{RunningJobID: j.ID}, t0.Add(4*time.Minute))
	if len(resp.CancelJobIDs) != 1 || resp.CancelJobIDs[0] != j.ID {
		t.Fatalf("returning host should be told to stop the moved job, got %+v", resp)
	}
	// And it may not report on a job it no longer holds.
	if err := s.UpdateJob(a, j.ID, api.JobStatusUpdate{Status: api.StatusSucceeded}, t0.Add(4*time.Minute)); err != ErrForbidden {
		t.Fatalf("want ErrForbidden, got %v", err)
	}
}

func TestJobFailsAfterMaxAttempts(t *testing.T) {
	s, _ := Open("")
	h := newHost(t, s, "ZW", 24000, 40)
	j, _ := s.SubmitJob(api.JobSpec{Image: "x"}, t0)
	now := t0
	for i := 0; i < MaxAttempts; i++ {
		if got, _ := s.NextJob(h, now); got == nil {
			t.Fatalf("attempt %d not assigned", i+1)
		}
		now = now.Add(5 * time.Minute)
		s.Sweep(now)
	}
	if g, _ := s.GetJob(j.ID); g.Status != api.StatusFailed {
		t.Fatalf("want failed after %d attempts, got %s", MaxAttempts, g.Status)
	}
}

func TestCancelRunningJob(t *testing.T) {
	s, _ := Open("")
	h := newHost(t, s, "ZW", 24000, 40)
	j, _ := s.SubmitJob(api.JobSpec{Image: "x"}, t0)
	s.NextJob(h, t0)
	s.UpdateJob(h, j.ID, api.JobStatusUpdate{Status: api.StatusRunning}, t0)
	s.CancelJob(j.ID, t0)
	resp, _ := s.Heartbeat(h, api.HeartbeatRequest{RunningJobID: j.ID}, t0.Add(10*time.Second))
	if len(resp.CancelJobIDs) != 1 {
		t.Fatalf("agent should be told to stop the job")
	}
	code := 137
	s.UpdateJob(h, j.ID, api.JobStatusUpdate{Status: api.StatusFailed, ExitCode: &code}, t0.Add(12*time.Second))
	if g, _ := s.GetJob(j.ID); g.Status != api.StatusCancelled || g.GPUSeconds != 12 {
		t.Fatalf("want cancelled with 12 s billed, got %s %.0f", g.Status, g.GPUSeconds)
	}
}

func TestSnapshotSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, _ := Open(path)
	r, _ := s.RegisterHost(api.RegisterRequest{Name: "a", Country: "ZW", PriceCentsPerHour: 40, GPUs: []api.GPU{{MemoryMB: 1}}}, t0)
	s.SubmitJob(api.JobSpec{Image: "x"}, t0)

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := s2.AuthHost(r.HostToken); !ok || id != r.HostID {
		t.Fatalf("host token should still work after restart")
	}
	if len(s2.ListJobs()) != 1 {
		t.Fatalf("job should survive restart")
	}
}
