#!/usr/bin/env python3
"""Time the public CLI through its first successful command on a pinned OCI image."""
import argparse, hashlib, json, os, platform, re, stat, subprocess, sys, tempfile, time
from pathlib import Path
from harness import percentiles


def run(args, state):
    started = time.monotonic_ns()
    res = subprocess.run(args, env={**os.environ, "BASALT_ROOT": str(state)}, check=False, capture_output=True, text=True)
    if res.returncode: raise RuntimeError(f"{args[1:]} exited {res.returncode}: {res.stderr[-1000:]}")
    return res, (time.monotonic_ns() - started) / 1e6


def materialized_bytes(state):
    seen, total = set(), 0
    for tree in [*[state / p for p in ("layers/sha256", "layers/overlay-v1", "rootfs-cache", "vm-images")],
                 *state.glob("sessions/*/private/upper"), *state.glob("sessions/*/data/private/upper")]:
        for directory, _, names in os.walk(tree):
            for name in names:
                st = os.lstat(os.path.join(directory, name)); key = (st.st_dev, st.st_ino)
                if stat.S_ISREG(st.st_mode) and key not in seen: seen.add(key); total += st.st_blocks * 512
    return total


def trial(opt, root, rows):
    image, cmd, ids = opt.image or "startup-fixture:local", [opt.binary, "sandbox", "--driver", opt.driver], []
    def create():
        try: out, elapsed = run(cmd + ["create", "--timings", "--image", image] + opt.create_flag, root)
        except RuntimeError as error:
            if m := re.search(r"task ([0-9a-f]{24}) created, startup failed", str(error)): ids.append(m.group(1))
            raise
        sid = out.stdout.strip()
        if not re.fullmatch("[0-9a-f]{24}", sid): raise ValueError(f"unexpected sandbox ID {sid!r}")
        ids.append(sid)
        return sid, {**json.loads(out.stderr.strip().splitlines()[-1]), "create_cli_ms": elapsed}
    def remove(sid): run(cmd + ["rm", "-f", sid], root); ids.remove(sid)
    try:
        sid = None
        for scenario in ("cold_create", "cached_create", "disk_restart", "hot_exec"):
            phases = {}
            try:
                if scenario == "disk_restart":
                    if not sid: raise ValueError("cached create failed")
                    run(cmd + ["stop", sid], root)
                started = time.monotonic_ns()
                if scenario in ("cold_create", "cached_create"):
                    if scenario == "cold_create" and opt.archive: _, phases["import_cli_ms"] = run([opt.binary, "image", "import", str(opt.archive), image], root)
                    before = materialized_bytes(root)
                    if scenario == "cold_create" and opt.archive: phases["import_materialized_bytes"] = before
                    started = time.monotonic_ns(); sid, creation = create(); phases.update(creation)
                elif scenario == "disk_restart": _, phases["start_cli_ms"] = run(cmd + ["start", sid], root)
                if not sid: raise ValueError("no running session")
                phases["exec_cli_ms"] = run(cmd + ["exec", sid, "--"] + opt.command, root)[1]
                phases["total_ms"] = (time.monotonic_ns() - started) / 1e6
                if scenario in ("cold_create", "cached_create"):
                    if scenario == "cold_create" and opt.archive:
                        phases["first_create_to_command_ms"] = phases["total_ms"]; phases["total_ms"] += phases["import_cli_ms"]
                    phases["create_materialized_bytes"] = materialized_bytes(root) - before
                rows[scenario].append(phases)
            except (OSError, RuntimeError, ValueError) as error: rows[scenario].append({"error": str(error)})
            if scenario == "cold_create" and sid: remove(sid); sid = None
    finally:
        for rem in ids.copy(): remove(rem)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--progress", action="store_true"); p.add_argument("--binary", default="basalt")
    p.add_argument("--driver", choices=("microvm", "container"), required=True)
    g = p.add_mutually_exclusive_group(required=True)
    g.add_argument("--image"); g.add_argument("--archive", type=Path)
    for f, kw in [("--sha256", {}), ("--iterations", {"type": int, "default": 50}), ("--max-first-create-p50-ms", {"type": float}),
                  ("--root-parent", {"type": Path}), ("--create-flag", {"action": "append", "default": []}), ("command", {"nargs": argparse.REMAINDER})]:
        p.add_argument(f, **kw)
    a = p.parse_args()
    if a.iterations < 1 or a.image and not re.search(r"@sha256:[a-f0-9]{64}$", a.image): p.error("use a pinned image and a positive iteration count")
    if a.max_first_create_p50_ms is not None and (not a.archive or a.max_first_create_p50_ms <= 0): p.error("--max-first-create-p50-ms requires an archive and a positive threshold")
    if a.archive:
        h = hashlib.sha256()
        with a.archive.open("rb") as s:
            for chunk in iter(lambda: s.read(1 << 20), b""): h.update(chunk)
        if h.hexdigest() != a.sha256: p.error("--sha256 must match the input archive")
    a.command = (a.command[1:] if a.command[:1] == ["--"] else a.command) or ["sh", "-c", "exit 0"]
    rows = {k: [] for k in ("cold_create", "cached_create", "disk_restart", "hot_exec")}
    for i in range(a.iterations):
        with tempfile.TemporaryDirectory(dir=a.root_parent, prefix="basalt-latency-") as state: trial(a, Path(state), rows)
        if a.progress: print(json.dumps({"trial": i + 1, "results": {k: v[-1] for k, v in rows.items()}}), file=sys.stderr, flush=True)
    summary = {sc: {"attempts": len(s), "failures": len(s) - len(ok := [r for r in s if "error" not in r]),
                    **{k: percentiles([r[k] for r in ok]) for k in (ok[0] if ok else [])}} for sc, s in rows.items()}
    print(json.dumps({"driver": a.driver, "node": platform.node(), "kernel": platform.release(), "architecture": platform.machine(),
                      "source": a.image or str(a.archive), "sha256": a.sha256, "command": a.command, "creation_flags": a.create_flag, "summary": summary, "samples": rows}))
    if any(s["failures"] for s in summary.values()): return 1
    if a.max_first_create_p50_ms is not None:
        times = sorted(r["first_create_to_command_ms"] for r in rows["cold_create"])
        return int(times[(len(times) - 1) // 2] >= a.max_first_create_p50_ms)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
