#!/usr/bin/env python3
"""Assemble a relocatable offline archive from this project's source-build stages."""
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

from go_notices import copy_go_notices

BASE = Path(__file__).resolve().parents[1]
WORK = BASE / "bin/macos-build"
STAGE = WORK / "stage"
NAME = "basalt-sandbox-darwin-arm64"
LOCK = BASE / "scripts/macos-sources.lock"
MACH = {bytes.fromhex(h) for h in ("cffaedfe", "feedfacf", "cafebabe", "bebafeca")}


def copy_runtime(runtime):
    # Preserve Git's hardlinked helpers without linking writable build files into the release.
    files = {}

    def copy(src, dst):
        src, dst = Path(src), Path(dst)
        st = src.lstat()
        if src.is_symlink():
            dst.symlink_to(os.readlink(src))
        elif src.is_dir():
            dst.mkdir(parents=True, exist_ok=True)
            for child in src.iterdir():
                if child.name != "__pycache__":
                    copy(child, dst / child.name)
        else:
            key = (st.st_dev, st.st_ino)
            if key in files:
                os.link(files[key], dst)
            else:
                shutil.copy2(src, dst)
                files[key] = dst

    binary = runtime / "bin"
    binary.mkdir(parents=True)
    copy(STAGE / "coreutils/bin", binary)
    # stdbuf discovers its preload library alongside the executable after relocation.
    copy(STAGE / "coreutils/libexec/coreutils/libstdbuf.so", binary / "libstdbuf.so")
    for package, names in {"bash": ["bash"], "curl": ["curl"], "git": ["git"],
                           "python": ["python3", "python3.13"], "node": ["node", "npm", "npx"]}.items():
        for name in names:
            copy(STAGE / package / "bin" / name, binary / name)
    (binary / "sh").symlink_to("bash")
    (binary / "python").symlink_to("python3")
    for package, rel in [("python", "lib/python3.13"), ("node", "lib/node_modules/npm"),
                         ("git", "libexec/git-core"), ("git", "share/git-core/templates")]:
        copy(STAGE / package / rel, runtime / rel)
    # Scripts installed by make use a build-time POSIX shell spelling. Use the task PATH.
    for helper in (runtime / "libexec/git-core").iterdir():
        if helper.is_symlink() or not helper.is_file():
            continue
        with helper.open("rb") as stream:
            line = stream.readline(128)
        if line.strip() in (b"#!sh", b"#!/bin/sh"):
            helper.write_bytes(b"#!/usr/bin/env sh\n" + helper.read_bytes()[len(line):])
    shutil.copy2(LOCK, runtime / "sources.lock")


def licenses(dest, packages, env):
    dest.mkdir()
    for record in LOCK.read_text().splitlines():
        name, _, _, url = record.split()
        if name == "bash-patch":
            continue
        source = WORK / "src" / url.rsplit("/", 1)[1].split(".tar.")[0].removesuffix(".tgz")
        found = [p for p in source.iterdir() if p.name.upper().startswith(("LICENSE", "COPYING", "NOTICE"))]
        if not found:
            raise RuntimeError(f"missing notices for {name}")
        for p in found:
            out = dest / name / p.name
            out.parent.mkdir(exist_ok=True)
            if p.is_dir():
                shutil.copytree(p, out)
            else:
                shutil.copy2(p, out)
    copy_go_notices(BASE.parent, dest, packages, env)


def audit(folder):
    binaries = []
    seen = set()
    for p in folder.rglob("*"):
        if p.is_symlink():
            if not p.resolve().is_relative_to(folder) or not p.exists():
                raise ValueError(f"external or broken release symlink: {p}")
        elif p.is_file() and p.stat().st_ino not in seen:
            seen.add(p.stat().st_ino)
            with p.open("rb") as stream:
                if stream.read(4) in MACH:
                    binaries.append(p)
    for start in range(0, len(binaries), 48):
        out = subprocess.check_output(["/usr/bin/otool", "-l", *binaries[start:start+48]], text=True)
        command = ""
        for line in out.splitlines():
            line = line.strip()
            if line.startswith("cmd "):
                command = line[4:]
            elif command in {"LC_LOAD_DYLIB", "LC_LOAD_WEAK_DYLIB", "LC_REEXPORT_DYLIB",
                             "LC_LAZY_LOAD_DYLIB", "LC_LOAD_UPWARD_DYLIB"} and line.startswith("name "):
                library = line[5:].rsplit(" (offset ", 1)[0]
                if not library.startswith(("/usr/lib/", "/System/Library/")):
                    raise ValueError(f"non-system dynamic dependency: {library}")


def package():
    with tempfile.TemporaryDirectory(dir=WORK, prefix="release-") as tmp:
        root = Path(tmp) / NAME
        root.mkdir()
        copy_runtime(root / "runtime")
        packages = ["./cmd/basalt"]
        env = {**os.environ, "GOOS": "darwin", "GOARCH": "arm64", "CGO_ENABLED": "0"}
        subprocess.run(["go", "build", "-mod=readonly", "-trimpath", "-ldflags=-s -w", "-o",
                        str(root) + "/", *packages], cwd=BASE.parent, check=True, env=env)
        licenses(root / "licenses", packages, env)
        shutil.copy2(BASE / "README.md", root)
        audit(root)
        archive = Path(tmp) / (NAME + ".tar.gz")
        subprocess.run(["/usr/bin/tar", "--no-xattrs", "-czf", archive, "-C", tmp, NAME], check=True,
                       env={**os.environ, "COPYFILE_DISABLE": "1"})
        output = BASE / "bin" / archive.name
        archive.replace(output)
        print(output)


if __name__ == "__main__":
    package()
