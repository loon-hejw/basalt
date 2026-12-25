#!/usr/bin/env python3
"""Build the distribution on a maintainer machine. An extracted release uses no Docker."""
import argparse, os, subprocess, tempfile
from pathlib import Path
from go_notices import copy_go_notices, go_build, sha256_file

BASE = Path(__file__).resolve().parents[1]
SCRIPTS = BASE / "scripts"
mount = lambda src, dst, rw=False: ["--mount", f"type=bind,source={src},target={dst}" + ("" if rw else ",readonly")]


def package(arch):
    platform, name, work = f"linux/{arch}", f"basalt-sandbox-linux-{arch}", BASE / "bin/linux-build" / arch
    tools = work / "bin"; tools.mkdir(exist_ok=True, parents=True)
    env = {**os.environ, "GOOS": "linux", "GOARCH": arch, "CGO_ENABLED": "0"}
    go_build(BASE.parent, tools, ["./cmd/..."], env)
    subprocess.run(["bash", SCRIPTS / "fetch-linux-assets.sh", arch, work / "downloads"], check=True)
    tag = f"basalt-sandbox-toolchain:bookworm-{arch}"
    with (SCRIPTS / "linux-rootfs.Dockerfile").open("rb") as recipe:
        subprocess.run(["docker", "build", "--platform", platform, "-t", tag, "-"], stdin=recipe, check=True)
    with tempfile.TemporaryDirectory(dir=work) as tmp:
        staging = Path(tmp); notices, output = staging / "notices", staging / "out"
        notices.mkdir(); output.mkdir(); copy_go_notices(BASE.parent, notices, ["./cmd/..."], env)
        image = subprocess.check_output(["docker", "image", "inspect", "--format", "{{.Id}}", tag], text=True).strip()
        container = subprocess.check_output(["docker", "create", "--platform", platform, image, "/bin/true"], text=True).strip()
        try:
            with subprocess.Popen(["docker", "export", container], stdout=subprocess.PIPE) as export:
                try:
                    subprocess.run(["docker", "run", "--rm", "-i", "--platform", platform, "--network", "none",
                                    *mount(SCRIPTS, "/recipe"), *mount(BASE / "examples/config.json", "/vm-config.json"),
                                    *mount(BASE / "README.md", "/release-readme"), *mount(tools, "/input"),
                                    *mount(BASE / "tests/cluster_capacity.py", "/cluster-capacity.py"),
                                    *mount(work / "downloads", "/assets"), *mount(notices, "/go-notices"),
                                    *mount(output, "/out", rw=True), image, "bash", "/recipe/assemble-linux.sh", arch, name],
                                   stdin=export.stdout, check=True)
                finally: export.stdout.close()
                if export.wait() != 0: raise RuntimeError("failed to export the Debian tool image")
        finally: subprocess.run(["docker", "rm", container], check=True, stdout=subprocess.DEVNULL)
        tarball = output / f"{name}.tar.gz"; checksum = output / f"{tarball.name}.sha256"
        checksum.write_text(f"{sha256_file(tarball)}  {tarball.name}\n")
        for f in (tarball, checksum): f.replace(BASE / "bin" / f.name)
        print(BASE / "bin" / tarball.name, flush=True)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__); p.add_argument("arch", choices=("arm64", "amd64"))
    package(p.parse_args().arch)
