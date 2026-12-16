#!/usr/bin/env python3
"""Exercise the installed native or Linux bundle under a workspace-local policy."""
import argparse
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile

parser = argparse.ArgumentParser()
parser.add_argument("binary", type=Path)
parser.add_argument("--bundle", type=Path, required=True)
parser.add_argument("--driver", choices=("native", "container"), required=True)
parser.add_argument("--expect-isolation", choices=("landlock", "seatbelt", "userns"), required=True)
options = parser.parse_args()

with tempfile.TemporaryDirectory(prefix="basalt-policy-") as directory:
    base = Path(directory).resolve()
    env = dict(os.environ, BASALT_ROOT=str(base / "state"),
               BASALT_BUNDLE=str(options.bundle.resolve()))
    entry = [str(options.binary.resolve()), "sandbox", "--driver", options.driver]

    def call(*args, check=True):
        p = subprocess.run([*entry, *args], env=env, capture_output=True, text=True, timeout=90)
        if check and p.returncode:
            raise RuntimeError(f"{args[0]} failed ({p.returncode}) {p.stderr.strip()}")
        return p

    policy = base / "policy.json"
    denied = "/etc/passwd" if options.expect_isolation == "landlock" else "/workspace/private.txt"
    policy.write_text(json.dumps(dict(version=1, network="none", allow_landlock=True, deny_read=[denied, denied + "/child"],
                                      timeout_seconds=30, max_output_bytes=200)))
    assert call("doctor").stdout.strip() == options.expect_isolation
    task = call("create", "--policy", str(policy)).stdout.strip()
    try:
        record = json.loads(call("inspect", task).stdout)
        assert record["isolation_mode"] == options.expect_isolation, record
        assert record["spec"]["policy_digest"].startswith("sha256:")
        if options.expect_isolation != "landlock":
            private = base / "source.txt"
            private.write_text("private fixture")
            call("put", task, str(private), "private.txt")
            call("exec", task, "--", "sh", "-c", "ln -s private.txt alias")
            for name in ("private.txt", "alias"):
                assert call("get", task, name, str(base / "out"), check=False).returncode != 0
                res = call("exec", task, "--", "cat", name, check=False)
                assert "private fixture" not in res.stdout, name
        else:
            assert call("exec", task, "--", "cat", "/etc/passwd", check=False).returncode != 0
        call("exec", task, "--", "sh", "-c", "printf ok > hello")
        script = """import pathlib, socket, sys
assert pathlib.Path('hello').read_text() == 'ok'
try:
    s = socket.create_connection(('127.0.0.1', int(sys.argv[1])), timeout=1)
except OSError:
    pass
else:
    s.close()
    raise AssertionError('unexpected host connection')
print('x' * 500)
"""
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            listener.listen(1)
            result = call("exec", task, "--", ".venv/bin/python", "-c", script,
                          str(listener.getsockname()[1]))
        assert len(result.stdout.encode()) == 200 and "truncated" in result.stderr, result
        result = call("exec", task, "--", "sh", "-c", "exit 19", check=False)
        assert result.returncode == 19, result
    finally:
        call("rm", "-f", task)
    if options.expect_isolation != "landlock":
        secret = base / "host-value"
        secret.write_text("only-the-host-reads-this-test-value")
        catalog = base / "credentials.json"
        catalog.write_text(json.dumps([dict(name="GITHUB_TOKEN", tenant="local", owner=f"uid-{os.getuid()}",
                                            host="api.github.com", file=str(secret))]))
        secret.chmod(0o600)
        catalog.chmod(0o600)
        env["BASALT_CREDENTIALS"] = str(catalog)
        policy.write_text(json.dumps(dict(version=1, allow_domains=["api.github.com"], secrets=["GITHUB_TOKEN"])))
        call("run", "--policy", str(policy), "--", "python3", "-c",
             "import os, pathlib; assert os.environ['GITHUB_TOKEN'] == 'BASALT_SECRET_GITHUB_TOKEN'; "
             "assert 'BEGIN CERTIFICATE' in pathlib.Path(os.environ['SSL_CERT_FILE']).read_text(); "
             "assert 'BASALT_CREDENTIALS' not in os.environ")
        (base / "source").mkdir()
        pipeline = base / "pipeline.yaml"
        pipeline.write_text(json.dumps(dict(context="source", policy=policy.name, stages=[
            dict(name="policy", steps=['test "$GITHUB_TOKEN" = BASALT_SECRET_GITHUB_TOKEN && printf ok'])
        ])))
        ceiling = base / "limits.yaml"
        ceiling.write_text("version: 1\nmax_output_bytes: 16\n")
        result = subprocess.run([str(options.binary.resolve()), "pipeline", "run", "--driver", options.driver,
                                 "--policy", str(ceiling), str(pipeline)], env=env, capture_output=True,
                                text=True, timeout=90)
        assert result.returncode == 0 and "ok" in result.stdout, (result.stdout, result.stderr)
        records = list((base / "state" / "pipelines").rglob("run.json"))
        assert records
        for record in records:
            for artifact in [record, *record.parent.glob("logs/*.log")]:
                assert secret.read_bytes() not in artifact.read_bytes(), artifact
    print("PASS", options.driver, options.expect_isolation, "policy, network and file restrictions, venv, output cap and exit status")
