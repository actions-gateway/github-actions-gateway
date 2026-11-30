#!/usr/bin/env python3
"""ci-wait-report.py: how long CI jobs wait for a hosted runner versus run.

Fetches every workflow run created in a window, then each run's jobs, and
reports queue wait against run time, how often the hosted-runner limit is
full, jobs per commit, per-commit wall time, and which job finishes last.

  ci-wait-report.py --since 2026-11-29T00:00Z [--until ...] [--out DIR]
  ci-wait-report.py --from DIR          # re-report a fetched window offline

The runs API returns at most 1,000 runs per query, so the window is fetched
in slices of --slice-hours, and a slice that hits the limit is reported.
"""

from __future__ import annotations

import argparse
import collections
import concurrent.futures
import csv
import datetime as dt
import os
import statistics
import subprocess
import sys
from pathlib import Path

RUN_FIELDS = ["id", "workflow", "event", "conclusion", "created_at", "head_sha", "attempt"]
JOB_FIELDS = ["run_id", "name", "conclusion", "created_at", "started_at", "completed_at"]
API_CAP = 1000


def ts(s: str) -> dt.datetime:
    return dt.datetime.fromisoformat(s.replace("Z", "+00:00"))


def iso(t: dt.datetime) -> str:
    return t.astimezone(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def gh_lines(args: list[str]) -> list[str]:
    out = subprocess.run(["gh", *args], check=True, capture_output=True, text=True).stdout
    return [line for line in out.splitlines() if line]


def fetch_runs(repo: str, since: dt.datetime, until: dt.datetime, slice_hours: int) -> list[list[str]]:
    jq = ".workflow_runs[] | [.id,.name,.event,(.conclusion//\"\"),.created_at,.head_sha,.run_attempt] | @tsv"
    rows: list[list[str]] = []
    start = since
    while start < until:
        end = min(start + dt.timedelta(hours=slice_hours), until)
        got = gh_lines(["api", "-X", "GET", f"repos/{repo}/actions/runs", "-f", "per_page=100",
                        "-f", f"created={iso(start)}..{iso(end)}", "--paginate", "--jq", jq])
        if len(got) >= API_CAP:
            print(f"ci-wait-report: {iso(start)}..{iso(end)} hit the {API_CAP}-run API limit; "
                  "lower --slice-hours", file=sys.stderr)
        rows += [line.split("\t") for line in got]
        start = end
    return rows


def fetch_jobs(repo: str, run_id: str) -> list[list[str]]:
    jq = (".jobs[] | [.run_id,.name,(.conclusion//\"\"),.created_at,(.started_at//\"\"),"
          "(.completed_at//\"\")] | @tsv")
    return [line.split("\t") for line in
            gh_lines(["api", f"repos/{repo}/actions/runs/{run_id}/jobs?per_page=100", "--paginate", "--jq", jq])]


def write_tsv(path: Path, header: list[str], rows: list[list[str]]) -> None:
    with path.open("w", newline="") as f:
        w = csv.writer(f, delimiter="\t", lineterminator="\n")
        w.writerow(header)
        w.writerows(rows)


def read_tsv(path: Path) -> list[dict[str, str]]:
    with path.open(newline="") as f:
        return list(csv.DictReader(f, delimiter="\t"))


def pct(values: list[float], q: float) -> float:
    s = sorted(values)
    return s[min(len(s) - 1, int(len(s) * q))]


def analyze(runs: list[dict[str, str]], jobs: list[dict[str, str]], cap: int) -> list[str]:
    by_id = {r["id"]: r for r in runs}
    done = [j for j in jobs
            if j["run_id"] in by_id and j["started_at"] and j["completed_at"] and j["conclusion"] != "skipped"]
    if not done:
        return ["ci-wait-report: no completed jobs in the window"]
    out: list[str] = []
    events = sorted({by_id[j["run_id"]]["event"] for j in done})
    created = [r["created_at"] for r in runs]
    out.append(f"window: runs created {min(created)} to {max(created)}; "
               f"{len(runs)} runs, {len(done)} jobs that ran")

    out.append("")
    out.append("queue wait vs run time (minutes, summed over jobs):")
    for ev in events:
        js = [j for j in done if by_id[j["run_id"]]["event"] == ev]
        q = sum((ts(j["started_at"]) - ts(j["created_at"])).total_seconds() for j in js) / 60
        r = sum((ts(j["completed_at"]) - ts(j["started_at"])).total_seconds() for j in js) / 60
        under = sum(1 for j in js if (ts(j["completed_at"]) - ts(j["started_at"])).total_seconds() < 60)
        out.append(f"  {ev:13} jobs={len(js):5}  queued={q:8.0f}  ran={r:7.0f}  "
                   f"ratio={q / r if r else 0:4.1f}  under-1-min={under / len(js):.0%}")

    edges = sorted([(ts(j["started_at"]), 1) for j in done] + [(ts(j["completed_at"]), -1) for j in done])
    level, prev, at = 0, None, collections.Counter()
    for t, d in edges:
        if prev is not None:
            at[level] += (t - prev).total_seconds()
        level, prev = level + d, t
    busy = sum(v for k, v in at.items() if k > 0)
    full = sum(v for k, v in at.items() if k >= cap)
    near = sum(v for k, v in at.items() if k > 0 and k >= cap - 2)
    out.append("")
    out.append(f"runner limit {cap}: at the limit {full / busy:.0%} of busy time, "
               f"within 2 of it {near / busy:.0%}; peak {max(at)} running")

    out.append("")
    out.append("per commit, first attempt (wall = first job created to last job done):")
    for ev in events:
        commits: dict[str, list[dict[str, str]]] = collections.defaultdict(list)
        for j in done:
            r = by_id[j["run_id"]]
            if r["event"] == ev and r["attempt"] == "1":
                commits[r["head_sha"]].append(j)
        if not commits:
            continue
        walls, last = [], collections.Counter()
        for js in commits.values():
            walls.append((max(ts(j["completed_at"]) for j in js)
                          - min(ts(j["created_at"]) for j in js)).total_seconds() / 60)
            work = [j for j in js if not j["name"].endswith("gate")] or js
            last[max(work, key=lambda j: ts(j["completed_at"]))["name"]] += 1
        sizes = [len(js) for js in commits.values()]
        top = ", ".join(f"{n} ({c})" for n, c in last.most_common(3))
        out.append(f"  {ev:13} commits={len(commits):4}  jobs p50={statistics.median(sizes):4.0f}  "
                   f"wall p50={statistics.median(walls):5.1f} p90={pct(walls, 0.9):5.1f}  last: {top}")
    return out


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--repo", default="actions-gateway/github-actions-gateway")
    p.add_argument("--since", help="window start, ISO 8601 (default: 24 hours ago)")
    p.add_argument("--until", help="window end, ISO 8601 (default: now)")
    p.add_argument("--events", default="pull_request,merge_group,push",
                   help="comma-separated run events to include; push shares the same runners")
    p.add_argument("--cap", type=int, default=20, help="concurrent hosted-job limit of the plan")
    p.add_argument("--slice-hours", type=int, default=6)
    p.add_argument("--workers", type=int, default=8)
    p.add_argument("--out", default="tmp/ci-wait-report", help="where runs.tsv and jobs.tsv are written")
    p.add_argument("--from", dest="src", help="report from a directory fetched earlier; no API calls")
    a = p.parse_args()

    if a.src:
        src = Path(a.src)
    else:
        until = ts(a.until) if a.until else dt.datetime.now(dt.timezone.utc)
        since = ts(a.since) if a.since else until - dt.timedelta(hours=24)
        wanted = set(a.events.split(","))
        runs = [r for r in fetch_runs(a.repo, since, until, a.slice_hours) if r[2] in wanted]
        with concurrent.futures.ThreadPoolExecutor(a.workers) as pool:
            jobs = [j for batch in pool.map(lambda r: fetch_jobs(a.repo, r[0]), runs) for j in batch]
        src = Path(a.out)
        os.makedirs(src, exist_ok=True)
        write_tsv(src / "runs.tsv", RUN_FIELDS, runs)
        write_tsv(src / "jobs.tsv", JOB_FIELDS, jobs)
        print(f"ci-wait-report: wrote {src}/runs.tsv and {src}/jobs.tsv", file=sys.stderr)

    print("\n".join(analyze(read_tsv(src / "runs.tsv"), read_tsv(src / "jobs.tsv"), a.cap)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
