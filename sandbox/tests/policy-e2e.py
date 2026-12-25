#!/usr/bin/env python3
"""Exercise the installed native or Linux bundle under a workspace-local policy."""
import argparse, json, os, socket, subprocess, tempfile
from pathlib import Path
from harness import CLI, write_credential_catalog

p = argparse.ArgumentParser()
p.add_argument("binary", type=Path); p.add_argument("--bundle", type=Path, required=True)
p.add_argument("--driver", choices=("native", "container"), required=True)
p.add_argument("--expect-isolation", choices=("landlock", "seatbelt", "userns"), required=True)
opt = p.parse_args()

with tempfile.TemporaryDirectory(prefix="basalt-policy-") as directory:
    base = Path(directory).resolve()
    env = {**os.environ, "BASALT_ROOT": str(base / "state"), "BASALT_BUNDLE": str(opt.bundle.resolve())}
    cli, policy = CLI([opt.binary.resolve(), "sandbox", "--driver", opt.driver], env=env, timeout=90), base / "policy.json"
    denied = "/etc/passwd" if opt.expect_isolation == "landlock" else "/workspace/private.txt"
    policy.write_text(json.dumps(dict(version=1, network="none", allow_landlock=True, deny_read=[denied, denied + "/child"], timeout_seconds=30, max_output_bytes=200)))
    assert cli.out("doctor") == opt.expect_isolation
    task = cli.out("create", "--policy", policy)
    try:
        rec = cli.json("inspect", task)
        assert rec["isolation_mode"] == opt.expect_isolation and rec["spec"]["policy_digest"].startswith("sha256:"), rec
        if opt.expect_isolation != "landlock":
            (private := base / "source.txt").write_text("private fixture")
            cli.run("put", task, private, "private.txt"); cli.run("exec", task, "--", "sh", "-c", "ln -s private.txt alias")
            for name in ("private.txt", "alias"):
                assert cli.run("get", task, name, base / "out", check=False).returncode != 0
                assert "private fixture" not in cli.run("exec", task, "--", "cat", name, check=False).stdout, name
        else: assert cli.run("exec", task, "--", "cat", "/etc/passwd", check=False).returncode != 0
        cli.run("exec", task, "--", "sh", "-c", "printf ok > hello")
        script = ("import pathlib, socket, sys\nassert pathlib.Path('hello').read_text() == 'ok'\n"
                  "try: s = socket.create_connection(('127.0.0.1', int(sys.argv[1])), timeout=1)\n"
                  "except OSError: pass\nelse: s.close(); raise AssertionError('unexpected host connection')\nprint('x' * 500)\n")
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0)); listener.listen(1)
            res = cli.run("exec", task, "--", ".venv/bin/python", "-c", script, listener.getsockname()[1])
        assert len(res.stdout.encode()) == 200 and "truncated" in res.stderr, res
        assert cli.run("exec", task, "--", "sh", "-c", "exit 19", check=False).returncode == 19
    finally: cli.run("rm", "-f", task)
    if opt.expect_isolation != "landlock":
        secret, catalog = write_credential_catalog(base, "only-the-host-reads-this-test-value", "api.github.com")
        env["BASALT_CREDENTIALS"] = str(catalog)
        policy.write_text(json.dumps(dict(version=1, allow_domains=["api.github.com"], secrets=["GITHUB_TOKEN"])))
        cli.run("run", "--policy", policy, "--", "python3", "-c",
                "import os, pathlib; assert os.environ['GITHUB_TOKEN']=='BASALT_SECRET_GITHUB_TOKEN' "
                "and 'BEGIN CERTIFICATE' in pathlib.Path(os.environ['SSL_CERT_FILE']).read_text() and 'BASALT_CREDENTIALS' not in os.environ")
        (base / "source").mkdir()
        (pipeline := base / "pipeline.yaml").write_text(json.dumps(dict(context="source", policy=policy.name, stages=[
            dict(name="policy", steps=['test "$GITHUB_TOKEN" = BASALT_SECRET_GITHUB_TOKEN && printf ok'])])))
        (ceiling := base / "limits.yaml").write_text("version: 1\nmax_output_bytes: 16\n")
        res = subprocess.run([str(opt.binary.resolve()), "pipeline", "run", "--driver", opt.driver, "--policy", str(ceiling), str(pipeline)],
                             env=env, capture_output=True, text=True, timeout=90)
        assert res.returncode == 0 and "ok" in res.stdout, (res.stdout, res.stderr)
        assert (records := list((base / "state/pipelines").rglob("run.json")))
        for rec in records:
            for artifact in [rec, *rec.parent.glob("logs/*.log")]: assert secret.read_bytes() not in artifact.read_bytes(), artifact
    print("PASS", opt.driver, opt.expect_isolation, "policy, network and file restrictions, venv, output cap and exit status")
