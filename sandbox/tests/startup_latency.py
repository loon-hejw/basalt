#!/usr/bin/env python3
"""Time the public CLI through its first successful command on a pinned OCI image."""
import argparse
import hashlib
import json
import math
import os
import platform
import re
import stat
import subprocess
import sys
import tempfile
import time
from pathlib import Path


def run(args, state):
    started = time.monotonic_ns()
    result = subprocess.run(args, env={**os.environ, "BASALT_ROOT": str(state)},
                            check=False, capture_output=True, text=True)
    if result.returncode:
        raise RuntimeError(f"{args[1:]} exited {result.returncode}: {result.stderr[-1000:]}")
    return result, (time.monotonic_ns() - started) / 1e6


def materialized_bytes(state):
    """Allocated image payload blocks, counting shared inodes only once."""
    seen = set()
    total = 0
    trees = [state / path for path in ("layers/sha256", "layers/overlay-v1", "rootfs-cache", "vm-images")]
    trees.extend(state.glob("sessions/*/private/upper"))
    trees.extend(state.glob("sessions/*/data/private/upper"))
    for tree in trees:
        for directory, _, names in os.walk(tree):
            for name in names:
                entry = os.lstat(os.path.join(directory, name))
                key = (entry.st_dev, entry.st_ino)
                if stat.S_ISREG(entry.st_mode) and key not in seen:
                    seen.add(key)
                    total += entry.st_blocks * 512
    return total


def trial(options, root, rows):
    image = options.image or "startup-fixture:local"
    command = [options.binary, "sandbox", "--driver", options.driver]
    ids = []

    def create():
        try:
            out, elapsed = run(command + ["create", "--timings", "--image", image] + options.create_flag, root)
        except RuntimeError as error:
            partial = re.search(r"task ([0-9a-f]{24}) created, startup failed", str(error))
            if partial:
                ids.append(partial.group(1))
            raise
        sid = out.stdout.strip()
        if not re.fullmatch("[0-9a-f]{24}", sid):
            raise ValueError(f"unexpected sandbox ID {sid!r}")
        ids.append(sid)
        return sid, {**json.loads(out.stderr.strip().splitlines()[-1]), "create_cli_ms": elapsed}

    def execute(sid):
        return run(command + ["exec", sid, "--"] + options.command, root)[1]

    # Each trial owns its private image store. Remove a session before creating
    # another so CPU/memory pressure is comparable between trials.
    def remove(sid):
        run(command + ["rm", "-f", sid], root)
        ids.remove(sid)

    try:
        sid = None
        for scenario in ("cold_create", "cached_create", "disk_restart", "hot_exec"):
            phases = {}
            try:
                if scenario == "disk_restart":
                    if not sid:
                        raise ValueError("cached create failed")
                    run(command + ["stop", sid], root)
                started = time.monotonic_ns()
                if scenario in ("cold_create", "cached_create"):
                    if scenario == "cold_create" and options.archive:
                        _, phases["import_cli_ms"] = run([options.binary, "image", "import", str(options.archive), image], root)
                    before = materialized_bytes(root)
                    if scenario == "cold_create" and options.archive:
                        phases["import_materialized_bytes"] = before
                    started = time.monotonic_ns()
                    sid, creation = create()
                    phases.update(creation)
                elif scenario == "disk_restart":
                    _, phases["start_cli_ms"] = run(command + ["start", sid], root)
                if not sid:
                    raise ValueError("no running session")
                phases["exec_cli_ms"] = execute(sid)
                phases["total_ms"] = (time.monotonic_ns() - started) / 1e6
                if scenario in ("cold_create", "cached_create"):
                    if scenario == "cold_create" and options.archive:
                        phases["first_create_to_command_ms"] = phases["total_ms"]
                        phases["total_ms"] += phases["import_cli_ms"]
                    phases["create_materialized_bytes"] = materialized_bytes(root) - before
                rows[scenario].append(phases)
            except (OSError, RuntimeError, ValueError) as error:
                rows[scenario].append({"error": str(error)})
            if scenario == "cold_create" and sid:
                remove(sid)
                sid = None
    finally:
        for remaining_id in ids.copy():
            remove(remaining_id)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--progress", action="store_true", help="write one status line per trial to stderr")
    parser.add_argument("--binary", default="basalt")
    parser.add_argument("--driver", choices=("microvm", "container"), required=True)
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--image", help="registry reference pinned with @sha256")
    group.add_argument("--archive", type=Path, help="offline rootfs tar")
    parser.add_argument("--sha256", help="expected SHA256 for an offline tar")
    parser.add_argument("--iterations", type=int, default=50)
    parser.add_argument("--max-first-create-p50-ms", type=float,
                        help="require offline first create through first command to be below this threshold")
    parser.add_argument("--root-parent", type=Path, help="private store location on the benchmark node")
    parser.add_argument("--create-flag", action="append", default=[], help="one CLI argument, e.g. --create-flag=--memory=256")
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    if args.iterations < 1 or args.image and not re.search(r"@sha256:[a-f0-9]{64}$", args.image):
        parser.error("use a pinned image and a positive iteration count")
    if args.max_first_create_p50_ms is not None and (not args.archive or args.max_first_create_p50_ms <= 0):
        parser.error("--max-first-create-p50-ms requires an archive and a positive threshold")
    if args.archive:
        with args.archive.open("rb") as stream:
            digest = hashlib.sha256()
            for chunk in iter(lambda: stream.read(1 << 20), b""):
                digest.update(chunk)
            if digest.hexdigest() != args.sha256:
                parser.error("--sha256 must match the input archive")
    args.command = args.command[1:] if args.command[:1] == ["--"] else args.command
    args.command = args.command or ["sh", "-c", "exit 0"]
    rows = {k: [] for k in ("cold_create", "cached_create", "disk_restart", "hot_exec")}
    for index in range(args.iterations):
        with tempfile.TemporaryDirectory(dir=args.root_parent, prefix="basalt-latency-") as state:
            trial(args, Path(state), rows)
        if args.progress:
            progress = {"trial": index + 1, "results": {k: v[-1] for k, v in rows.items()}}
            print(json.dumps(progress), file=sys.stderr, flush=True)
    summary = {}
    for scenario, samples in rows.items():
        success = [row for row in samples if "error" not in row]
        metrics = {}
        for key in success[0] if success else []:
            ordered = sorted(row[key] for row in success)
            metrics[key] = {f"p{p}": round(ordered[math.ceil(len(ordered)*p/100)-1], 2) for p in (50, 95)}
        summary[scenario] = {"attempts": len(samples), "failures": len(samples)-len(success), **metrics}
    print(json.dumps({"driver": args.driver, "node": platform.node(), "kernel": platform.release(),
                      "architecture": platform.machine(), "source": args.image or str(args.archive),
                      "sha256": args.sha256, "command": args.command, "creation_flags": args.create_flag,
                      "summary": summary, "samples": rows}))
    if any(s["failures"] for s in summary.values()):
        return 1
    if args.max_first_create_p50_ms is not None:
        times = sorted(row["first_create_to_command_ms"] for row in rows["cold_create"])
        return int(times[(len(times) - 1) // 2] >= args.max_first_create_p50_ms)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
