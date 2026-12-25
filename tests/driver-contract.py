#!/usr/bin/env python3
"""Exercise the same public session and Pipeline contract on each installed driver."""
import argparse, json, os, re, stat, subprocess, tempfile, uuid
from pathlib import Path


def run(argv, expected=0, stdin=None):
    p = subprocess.run(argv, input=stdin, capture_output=True, text=True, timeout=360)
    if p.returncode != expected: raise AssertionError((argv, p.returncode, p.stdout, p.stderr))
    return p


def pipeline(binary, driver, directory, image, storage, remote=()):
    (directory / "context").mkdir(); (directory / "context/input").write_text("source")
    config = directory / "pipeline.yaml"
    spec = {"context": "context", "stages": [
        {"name": "build", "env": {"LABEL": "built"}, "steps": ['test "$(cat input)" = source', 'echo "$LABEL" > artifact', 'echo first-log >&2']},
        {"name": "verify", "steps": ['test "$(cat artifact)" = built', 'echo second-log']}]}
    if image: spec.update(image=image, workdir="/build"); spec["stages"][1]["steps"].insert(0, 'test "$PWD" = /build')
    args = [binary, "pipeline", "run", "--driver", driver, *remote, *(["--storage", storage] if storage else [])]
    def run_pipeline(extra=(), expected=0): config.write_text(json.dumps(spec)); return run([*args, *extra, config], expected)
    out = run_pipeline(); assert "second-log" in out.stdout and "first-log" in out.stderr, out
    if image:
        spec["workdir"] = "/build/work"; assert "top-level" in run_pipeline(expected=1).stderr; spec["workdir"] = "/build"
    spec["stages"] = [{"name": "failure", "steps": ["echo failed-log >&2", "exit 19"]}]
    out = run_pipeline(expected=1); assert "exit 19" in out.stderr and "failed-log" in out.stderr, out
    if driver == "container" and image and not remote:
        if os.geteuid() == 0:
            spec["stages"] = [{"name": "artifacts", "steps": ["echo data > artifact && chmod 6640 artifact && ln artifact linked", "exit 19"]}]
            out = run_pipeline(["--keep-workspace"], 1); assert "exit 19" in out.stderr, out
            kept = Path(re.search(r"\(workspace (.+)\)", out.stdout).group(1)); artifact = kept / "artifact"
            assert artifact.read_text() == "data\n" and stat.S_IMODE(artifact.stat().st_mode) == 0o640 and artifact.samefile(kept / "linked")
        spec.update(workdir="/dev/shm", stages=[{"name": "reserved", "steps": ["true"]}])
        assert "workspace cannot be mounted under /dev" in run_pipeline(["--network", "egress"], 1).stderr


def contract(binary, driver, image, storage):
    base = [binary, "sandbox", "--driver", driver]
    opts = [*(["--storage", storage] if storage else []), *(["--image", image] if image else []),
            *(["--cpus", "1", "--memory", "512", "--disk", "3"] if driver == "microvm" else [])]
    listing = lambda: {i["id"] for i in json.loads(run([*base, "list"]).stdout)}
    key = run([*base, "create", *opts]).stdout.strip()
    with tempfile.TemporaryDirectory() as d:
        directory = Path(d)
        try:
            assert key in listing()
            state = json.loads(run([*base, "inspect", key]).stdout)
            assert state["state"] == "running" and state["driver"] == driver and (driver != "microvm" or not image or "args" not in state["spec"]), state
            (src := directory / "source").write_text("contract-data")
            run([*base, "put", key, src, "state"]); run([*base, "stop", key])
            assert json.loads(run([*base, "inspect", key]).stdout)["state"] == "stopped"
            run([*base, "start", key])
            assert run([*base, "exec", key, "--", "cat", "state" if driver == "native" else "/workspace/state"]).stdout == "contract-data"
            if image == "alpine:latest": print(f"{driver} Alpine {run([*base, 'exec', key, '--', 'cat', '/etc/alpine-release']).stdout.strip()}", flush=True)
        finally: run([*base, "stop", key]); run([*base, "rm", key])
        assert key not in listing()
        if driver == "microvm" and image == "alpine:latest": assert run([*base, "run", *opts], stdin="echo image-default\n").stdout == "image-default\n"
        marker = "CONTRACT_JOB=" + uuid.uuid4().hex
        res = run([*base, "run", *opts, "--env", marker, "--", "/bin/sh", "-c", 'test -n "$CONTRACT_JOB" || exit 2; echo out; echo err >&2; exit 23'], 23)
        assert "out" in res.stdout and "err" in res.stderr, res
        check = "test -L /dev/stdin && test -L /dev/stdout && test -L /dev/stderr && test -w /dev/shm && cat" if driver == "microvm" and image else "cat"
        assert run([*base, "run", *opts, "--", "/bin/sh", "-c", check], stdin="contract-stdin").stdout == "contract-stdin"
        assert all(marker not in (v["spec"].get("env") or []) for v in json.loads(run([*base, "list"]).stdout)), "job was not reclaimed"
        pipeline(binary, driver, directory, image, storage)
    print(f"{driver} passed lifecycle, workspace, job exit and Pipeline contract", flush=True)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__); p.add_argument("binary", type=Path); p.add_argument("driver", choices=["container", "native", "microvm"])
    p.add_argument("--image", default=""); p.add_argument("--storage", default="")
    a = p.parse_args(); contract(a.binary.resolve(), a.driver, a.image, a.storage)
