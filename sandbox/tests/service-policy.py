#!/usr/bin/env python3
"""Exercise restricted classic services with an installed static busybox on Linux."""
import argparse, json, os, tempfile
from pathlib import Path

from cluster_capacity import until
from harness import CLI, build_busybox_tar, write_credential_catalog

PROBE = b"""set -eu
test "$APP_SETTING" = active
test ! -s /private
test "$GITHUB_TOKEN" = BASALT_SECRET_GITHUB_TOKEN
test "$HTTPS_PROXY" = http://127.0.0.1:3128
/bin/busybox grep -q 'BEGIN CERTIFICATE' "$SSL_CERT_FILE"
case "$(/bin/busybox cat /proc/net/dev)" in *eth0*) exit 1;; esac
printf 'CONNECT blocked.example:443 HTTP/1.1\\r\\nHost: blocked.example:443\\r\\n\\r\\n' | /bin/busybox nc -w 3 127.0.0.1 3128 | /bin/busybox grep -q '403 Forbidden'
echo policy-probe-passed
"""

p = argparse.ArgumentParser()
p.add_argument("binary", type=Path)
p.add_argument("--busybox", type=Path, default=Path("/usr/bin/busybox"))
a = p.parse_args()

with tempfile.TemporaryDirectory(prefix="basalt-classic-policy-") as work:
    base = Path(work)
    _, catalog = write_credential_catalog(base, "private-test-value", "api.example.test", catalog_name="catalog.json")
    cli = CLI([a.binary.resolve()], env={**os.environ, "BASALT_ROOT": str(base / "state"), "BASALT_CREDENTIALS": str(catalog)}, timeout=40)
    image = base / "image.tar"
    build_busybox_tar(image, a.busybox, extra_files=[("probe", PROBE, 0o444), ("private", b"fixture-secret", 0o444)])
    cli.run("image", "import", image, "policy-fixture:local")
    policy = base / "policy.json"
    policy.write_text(json.dumps(dict(version=1, network="egress", cpus=0.5, memory_mib=128, pids_max=128,
                                      deny_read=["/private"], secrets=["GITHUB_TOKEN"], allow_domains=["api.example.test"])))
    start = ["run", "--image", "policy-fixture:local", "--policy", str(policy)]
    for flags in (["--privileged"], ["--network", "bridge"], ["-p", "8080:8080"], ["-e", "GITHUB_TOKEN=override"]):
        assert cli.run(*start, *flags, "--", "/bin/busybox", "true", check=False).returncode != 0, flags
    key = cli.out(*start, "-d", "-e", "APP_SETTING=active", "--", "/bin/busybox", "sh", "-ec",
                  "/bin/busybox sh /probe && exec /bin/busybox sleep 120")
    try:
        until(lambda: "policy-probe-passed" in cli.run("logs", key).stdout, 5, 0.1)
        assert "policy-probe-passed" in cli.run("exec", key, "--", "/bin/busybox", "sh", "/probe").stdout
        group = Path("/sys/fs/cgroup/basalt") / key
        assert (group / "pids.max").read_text().strip() == "128"
        assert (group / "memory.max").read_text().strip() == str(128 << 20)
        quota, period = (group / "cpu.max").read_text().split()
        assert int(quota) / int(period) == 0.5
    finally:
        cli.run("rm", "-f", key)
    print("classic main and exec passed network, credentials, read mask, environment and cgroup checks")
