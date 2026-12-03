#!/usr/bin/env python3
"""Renter CLI for the GPU sharing pilot. Standard library only.

    export GPUSHARE_URL=http://localhost:8080
    export GPUSHARE_API_KEY=...
    python3 gpushare.py hosts
    python3 gpushare.py submit --image pytorch/pytorch --vram 12000 --max-minutes 30 -- python -c "import torch; print(torch.cuda.is_available())"
    python3 gpushare.py jobs
    python3 gpushare.py logs JOB_ID
    python3 gpushare.py wait JOB_ID
    python3 gpushare.py cancel JOB_ID
"""
import argparse
import json
import os
import sys
import time
import urllib.error
import urllib.request

FINAL = {"succeeded", "failed", "cancelled"}


def api(method, path, body=None):
    url = os.environ.get("GPUSHARE_URL", "http://localhost:8080").rstrip("/") + path
    key = os.environ.get("GPUSHARE_API_KEY")
    if not key:
        sys.exit("set GPUSHARE_API_KEY")
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Authorization", "Bearer " + key)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            raw = resp.read()
            return json.loads(raw) if raw else None
    except urllib.error.HTTPError as e:
        try:
            msg = json.loads(e.read()).get("error", "")
        except Exception:
            msg = ""
        sys.exit(f"error {e.code}: {msg}")
    except urllib.error.URLError as e:
        sys.exit(f"cannot reach {url}: {e.reason}")


def money(cents):
    return f"${cents / 100:.2f}"


def cmd_hosts(args):
    hosts = api("GET", "/v1/hosts")
    if not hosts:
        print("no hosts registered yet")
        return
    print(f"{'HOST':22} {'NAME':16} {'CC':3} {'GPU':24} {'VRAM':>7} {'$/h':>6} {'STATE':8} JOB")
    for h in hosts:
        g = h["gpus"][0] if h["gpus"] else {"name": "?", "memory_mb": 0}
        state = "online" if h["online"] else "offline"
        print(f"{h['id']:22} {h['name'][:16]:16} {h['country']:3} {g['name'][:24]:24} "
              f"{g['memory_mb'] // 1024:>5}GB {h['price_cents_per_hour'] / 100:>6.2f} {state:8} {h.get('current_job_id', '')}")


def cmd_submit(args):
    spec = {"image": args.image}
    if args.command:
        spec["command"] = args.command
    if args.vram:
        spec["min_vram_mb"] = args.vram
    if args.max_minutes:
        spec["max_minutes"] = args.max_minutes
    if args.country:
        spec["country"] = args.country
    if args.max_price is not None:
        spec["max_price_cents_per_hour"] = round(args.max_price * 100)
    job = api("POST", "/v1/jobs", spec)
    print(job["id"])
    if args.wait:
        cmd_wait(argparse.Namespace(job_id=job["id"]))


def cmd_jobs(args):
    jobs = api("GET", "/v1/jobs")
    if not jobs:
        print("no jobs yet")
        return
    print(f"{'JOB':21} {'STATUS':10} {'TRY':>3} {'GPU-MIN':>8} {'COST':>7} {'HOST':22} IMAGE")
    for j in jobs:
        print(f"{j['id']:21} {j['status']:10} {j['attempts']:>3} {j['gpu_seconds'] / 60:>8.1f} "
              f"{money(j['cost_cents']):>7} {j.get('host_id', ''):22} {j['spec']['image']}")


def cmd_show(args):
    print(json.dumps(api("GET", f"/v1/jobs/{args.job_id}"), indent=2))


def cmd_logs(args):
    j = api("GET", f"/v1/jobs/{args.job_id}")
    print(j.get("output") or "(no output yet: logs arrive when the job ends)")


def cmd_wait(args):
    last = None
    while True:
        j = api("GET", f"/v1/jobs/{args.job_id}")
        line = f"{j['status']} (attempt {j['attempts']}, {j['gpu_seconds'] / 60:.1f} GPU-min, {money(j['cost_cents'])})"
        if line != last:
            print(line, flush=True)
            last = line
        if j["status"] in FINAL:
            if j.get("error"):
                print("error:", j["error"])
            if j.get("output"):
                print("--- output ---")
                print(j["output"], end="" if j["output"].endswith("\n") else "\n")
            sys.exit(0 if j["status"] == "succeeded" else 1)
        time.sleep(3)


def cmd_cancel(args):
    j = api("POST", f"/v1/jobs/{args.job_id}/cancel")
    print(j["status"] + (" (stop requested)" if j.get("cancel_requested") else ""))


def main():
    p = argparse.ArgumentParser(description="GPU sharing pilot: renter CLI")
    sub = p.add_subparsers(dest="cmd", required=True)

    sub.add_parser("hosts", help="list hosts").set_defaults(fn=cmd_hosts)

    s = sub.add_parser("submit", help="submit a job; put the command after --")
    s.add_argument("--image", required=True, help="container image, e.g. pytorch/pytorch")
    s.add_argument("--vram", type=int, help="minimum GPU memory in MB")
    s.add_argument("--max-minutes", type=int, help="stop the job after this many minutes")
    s.add_argument("--country", help="run only on hosts in this country, e.g. ZW")
    s.add_argument("--max-price", type=float, help="highest price in USD per GPU-hour")
    s.add_argument("--wait", action="store_true", help="wait for the job and print its output")
    s.add_argument("command", nargs=argparse.REMAINDER, help="command to run in the container")
    s.set_defaults(fn=cmd_submit)

    sub.add_parser("jobs", help="list jobs").set_defaults(fn=cmd_jobs)
    for name, fn, hlp in [("show", cmd_show, "show a job as JSON"), ("logs", cmd_logs, "print a job's output"),
                          ("wait", cmd_wait, "wait for a job to finish"), ("cancel", cmd_cancel, "cancel a job")]:
        c = sub.add_parser(name, help=hlp)
        c.add_argument("job_id")
        c.set_defaults(fn=fn)

    args = p.parse_args()
    if getattr(args, "command", None) and args.command[:1] == ["--"]:
        args.command = args.command[1:]
    args.fn(args)


if __name__ == "__main__":
    main()
