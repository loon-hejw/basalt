#!/usr/bin/env python3
"""Build the distribution on a maintainer machine. An extracted release uses no Docker."""
import argparse
import hashlib
import os
from pathlib import Path
import subprocess
import tempfile

from go_notices import copy_go_notices

BASE = Path(__file__).resolve().parents[1]
SCRIPTS = BASE / "scripts"


def mount(source, dest, writable=False):
    return ["--mount", f"type=bind,source={source},target={dest}" + ("" if writable else ",readonly")]


def package(arch):
    platform = "linux/" + arch
    name = "basalt-sandbox-linux-" + arch
    work = BASE / "bin/linux-build" / arch
    tools = work / "bin"
    tools.mkdir(exist_ok=True, parents=True)
    env = dict(os.environ, GOOS="linux", GOARCH=arch, CGO_ENABLED="0")
    subprocess.run(["go", "build", "-mod=readonly", "-trimpath", "-ldflags=-s -w", "-o",
                    str(tools) + "/", "./cmd/..."], cwd=BASE.parent, env=env, check=True)
    subprocess.run(["bash", SCRIPTS / "fetch-linux-assets.sh", arch, work / "downloads"], check=True)
    tag = "basalt-sandbox-toolchain:bookworm-" + arch
    with (SCRIPTS / "linux-rootfs.Dockerfile").open("rb") as recipe:
        subprocess.run(["docker", "build", "--platform", platform, "-t", tag, "-"], stdin=recipe, check=True)
    with tempfile.TemporaryDirectory(dir=work) as tmp:
        staging = Path(tmp)
        notices = staging / "notices"
        notices.mkdir()
        copy_go_notices(BASE.parent, notices, ["./cmd/..."], env)
        output = staging / "out"
        output.mkdir()
        image = subprocess.check_output(["docker", "image", "inspect", "--format", "{{.Id}}", tag], text=True).strip()
        container = subprocess.check_output(["docker", "create", "--platform", platform, image, "/bin/true"], text=True).strip()
        try:
            # Keep Linux ownership, case-sensitive paths and hardlinks on Linux through the final tar.
            with subprocess.Popen(["docker", "export", container], stdout=subprocess.PIPE) as export:
                try:
                    subprocess.run(["docker", "run", "--rm", "-i", "--platform", platform, "--network", "none",
                                    *mount(SCRIPTS, "/recipe"), *mount(BASE / "examples/config.json", "/vm-config.json"),
                                    *mount(BASE / "README.md", "/release-readme"), *mount(tools, "/input"),
                                    *mount(BASE / "tests/cluster_capacity.py", "/cluster-capacity.py"),
                                    *mount(work / "downloads", "/assets"), *mount(notices, "/go-notices"),
                                    *mount(output, "/out", writable=True), image, "bash", "/recipe/assemble-linux.sh",
                                    arch, name], stdin=export.stdout, check=True)
                finally:
                    export.stdout.close()
                if export.wait() != 0:
                    raise RuntimeError("failed to export the Debian tool image")
        finally:
            subprocess.run(["docker", "rm", container], check=True, stdout=subprocess.DEVNULL)
        tarball = output / (name + ".tar.gz")
        digest = hashlib.sha256()
        with tarball.open("rb") as stream:
            for block in iter(lambda: stream.read(1024 * 1024), b""):
                digest.update(block)
        checksum = output / (tarball.name + ".sha256")
        checksum.write_text(f"{digest.hexdigest()}  {tarball.name}\n")
        for f in (tarball, checksum):
            target = BASE / "bin" / f.name
            f.replace(target)
        print(BASE / "bin" / tarball.name, flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("arch", choices=("arm64", "amd64"))
    package(parser.parse_args().arch)
