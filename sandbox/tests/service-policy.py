#!/usr/bin/env python3
"""Exercise restricted classic services with an installed static busybox on Linux."""
import argparse
import io
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import time

parser = argparse.ArgumentParser()
parser.add_argument("binary", type=Path)
parser.add_argument("--busybox", type=Path, default=Path("/usr/bin/busybox"))
options = parser.parse_args()

with tempfile.TemporaryDirectory(prefix="basalt-classic-policy-") as work:
    base = Path(work)
    env = dict(os.environ, BASALT_ROOT=str(base / "state"),
               BASALT_CREDENTIALS=str(base / "catalog.json"))

    def call(*args, check=True):
        result = subprocess.run([str(options.binary.resolve()), *args], env=env, text=True,
                                capture_output=True, timeout=40)
        if check and result.returncode:
            raise RuntimeError(f"{args[0]} failed: {result.stderr}")
        return result

    def data(tar, name, contents, mode):
        entry = tarfile.TarInfo(name)
        entry.mode, entry.size = mode, len(contents)
        tar.addfile(entry, io.BytesIO(contents))

    image = base / "image.tar"
    probe = b"""set -eu
test "$APP_SETTING" = active
test ! -s /private
test "$GITHUB_TOKEN" = BASALT_SECRET_GITHUB_TOKEN
test "$HTTPS_PROXY" = http://127.0.0.1:3128
/bin/busybox grep -q 'BEGIN CERTIFICATE' "$SSL_CERT_FILE"
case "$(/bin/busybox cat /proc/net/dev)" in *eth0*) exit 1;; esac
printf 'CONNECT blocked.example:443 HTTP/1.1\\r\\nHost: blocked.example:443\\r\\n\\r\\n' | /bin/busybox nc -w 3 127.0.0.1 3128 | /bin/busybox grep -q '403 Forbidden'
echo policy-probe-passed
"""
    with tarfile.open(image, "w") as tar:
        for name in ["bin", "dev", "etc", "proc", "sys", "tmp"]:
            entry = tarfile.TarInfo(name)
            entry.type, entry.mode = tarfile.DIRTYPE, 0o755
            tar.addfile(entry)
        data(tar, "bin/busybox", options.busybox.read_bytes(), 0o755)
        data(tar, "probe", probe, 0o444)
        data(tar, "private", b"fixture-secret", 0o444)
    call("image", "import", str(image), "policy-fixture:local")
    secret = base / "value"
    secret.write_text("private-test-value")
    secret.chmod(0o600)
    catalog = base / "catalog.json"
    catalog.write_text(json.dumps([dict(name="GITHUB_TOKEN", tenant="local", owner=f"uid-{os.getuid()}",
                                        host="api.example.test", file=str(secret))]))
    catalog.chmod(0o600)
    policy = base / "policy.json"
    policy.write_text(json.dumps(dict(version=1, network="egress", cpus=0.5, memory_mib=128, pids_max=128,
                                      deny_read=["/private"], secrets=["GITHUB_TOKEN"], allow_domains=["api.example.test"])))
    start = ["run", "--image", "policy-fixture:local", "--policy", str(policy)]
    for flags in (["--privileged"], ["--network", "bridge"], ["-p", "8080:8080"], ["-e", "GITHUB_TOKEN=override"]):
        assert call(*start, *flags, "--", "/bin/busybox", "true", check=False).returncode != 0, flags
    key = call(*start, "-d", "-e", "APP_SETTING=active", "--", "/bin/busybox", "sh", "-ec",
               "/bin/busybox sh /probe && exec /bin/busybox sleep 120").stdout.strip()
    try:
        for _ in range(50):
            logs = call("logs", key).stdout
            if "policy-probe-passed" in logs:
                break
            time.sleep(.1)
        assert "policy-probe-passed" in logs, logs
        assert "policy-probe-passed" in call("exec", key, "--", "/bin/busybox", "sh", "/probe").stdout
        group = Path("/sys/fs/cgroup/basalt") / key
        assert (group / "pids.max").read_text().strip() == "128"
        assert (group / "memory.max").read_text().strip() == str(128 << 20)
        quota, period = (group / "cpu.max").read_text().split()
        assert int(quota) / int(period) == 0.5
    finally:
        call("rm", "-f", key)
    print("classic main and exec passed network, credentials, read mask, environment and cgroup checks")
