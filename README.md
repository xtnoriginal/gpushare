# gpushare: peer GPU sharing pilot

Starter code for the pilot described in the technical design. It has three parts:

| Part | Language | What it does |
| --- | --- | --- |
| `cmd/controlplane` | Go | API, scheduler, metering, failover. Keeps state in memory with a JSON snapshot on disk |
| `cmd/agent` | Go | Runs on each host. Registers its GPUs, sends heartbeats, pulls jobs and runs them in Docker |
| `cli/gpushare.py` | Python | Renter command line: list hosts, submit, watch, cancel |

Only the Go and Python standard libraries are used. There are no dependencies to download.

## What already works

- **Host registration** with a shared enrolment token. Each host gets its own secret token, and the control plane stores only its hash.
- **Outbound-only agents.** Agents pull work and push heartbeats, so hosts behind home routers or mobile networks need no open ports.
- **Scheduling** that runs the oldest job first on the first idle host that fits. A job can require minimum GPU memory, a country (data residency) and a maximum price.
- **Metering:** GPU-seconds come from heartbeats. Gaps longer than 60 seconds are not billed. Cost is GPU-seconds × the host's hourly price.
- **Failover:** a host silent for 2 minutes is marked offline, and its job goes back in the queue for another host. Seconds already metered stay billed. A job is tried at most 3 times. If the original host comes back still running the old copy, it is told to stop.
- **Cancellation and time limits** (`--max-minutes`).
- **Mock mode** (`-mock`) fakes the GPU and the job, so you can test everything on a laptop without a GPU or Docker.

## Quick start on one machine (mock mode)

Needs Go 1.22 or later and Python 3.8 or later.

```bash
make build                                 # builds bin/controlplane and bin/agent

export ENROLL_TOKEN=change-me-enroll-0001  # at least 16 characters
export RENTER_API_KEY=change-me-renter-0001
./bin/controlplane -addr :8080 -state state.json &

./bin/agent -server http://localhost:8080 -country ZW -name harare-rig \
    -price-per-hour 0.30 -mock -credentials harare.json &

export GPUSHARE_URL=http://localhost:8080 GPUSHARE_API_KEY=$RENTER_API_KEY
python3 cli/gpushare.py hosts
python3 cli/gpushare.py submit --image pytorch/pytorch --vram 12000 --wait -- python -c "print('hi')"
python3 cli/gpushare.py jobs
```

To see failover, start two agents, submit a job, kill the agent that took it with `kill -9`, and run `python3 cli/gpushare.py wait JOB_ID`. After about 2 minutes the other agent picks the job up.

## Running a real host

Requirements: Linux, an NVIDIA driver (`nvidia-smi` works), Docker, and the [NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html). Check them with `docker run --rm --gpus all nvidia/cuda:12.4.1-base-ubuntu22.04 nvidia-smi`.

```bash
./bin/agent -server https://your-control-plane -enroll-token $ENROLL_TOKEN \
    -country ZW -name my-rig -price-per-hour 0.30
```

The first run saves `agent-credentials.json`. Later runs only need `-server`. To run it as a service, use a systemd unit with `Restart=always`, so the agent comes back after a power cut.

## API

Hosts authenticate with `Authorization: Bearer <host token>`, and renters with `Bearer <RENTER_API_KEY>`.

| Method and path | Who | Purpose |
| --- | --- | --- |
| `POST /v1/hosts/register` | new host | Body includes `enroll_token`. Returns `host_id` and `host_token` |
| `POST /v1/agent/heartbeat` | host | Reports the running job and GPU use. The reply lists jobs to stop |
| `GET /v1/agent/jobs/next` | host | Returns 200 with a job, or 204 when there is nothing to do |
| `POST /v1/agent/jobs/{id}/status` | host | Reports `running`, `succeeded` or `failed`, with an exit code and the log tail |
| `POST /v1/jobs` | renter | Submits a job: `image`, `command`, `min_vram_mb`, `max_minutes`, `country`, `max_price_cents_per_hour` |
| `GET /v1/jobs`, `GET /v1/jobs/{id}` | renter | Lists jobs or shows one, including its output |
| `POST /v1/jobs/{id}/cancel` | renter | Cancels a job |
| `GET /v1/hosts` | renter | Lists hosts |

## Tests

```bash
make test   # scheduling, metering gaps, failover, max attempts, cancel, restart
```

## Before strangers use it (pilot to MVP)

This code is fine for a pilot with hosts and renters you know. It is **not** safe yet for anonymous renters on home machines. In rough order, it still needs:

1. **Stronger sandboxing:** gVisor or Kata (`--runtime`), memory and disk limits, and an egress firewall that blocks the host's LAN. The Docker flags in `internal/runner` are only a baseline.
2. **Renter accounts and a wallet** to replace the single API key. That means escrow, prepaid balance checks and the mobile money top-up flow.
3. **PostgreSQL** to replace the JSON snapshot (`internal/store` already has the method set to keep), and a double-entry ledger.
4. **TLS** in front of the control plane, for example Caddy or nginx. Never run it over plain HTTP on the internet.
5. **Checkpointing:** jobs restart from scratch today. Add an object storage mount (S3/MinIO) and templates that save checkpoints.
6. **Renter access to running jobs** (Jupyter, SSH) over a WireGuard overlay, and live log streaming.
7. **Benchmark verification** of the GPU specs a host reports.

## Layout

```
cmd/controlplane   HTTP server and sweeper loop
cmd/agent          host agent
internal/api       shared wire types
internal/store     state, scheduling, metering, failover (+ tests)
internal/server    HTTP handlers and auth
internal/gpu       nvidia-smi parsing (+ tests)
internal/runner    Docker and mock job runners
cli/gpushare.py    renter CLI
```
