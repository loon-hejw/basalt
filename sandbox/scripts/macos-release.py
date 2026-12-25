#!/usr/bin/env python3
"""Maintainer fetch, build, and packaging tool for the macOS arm64 offline release."""
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import os, platform, shutil, subprocess, sys, tempfile
from go_notices import copy_go_notices, find_notices, go_build, sha256_file

BASE = Path(__file__).resolve().parents[1]
WORK, LOCK, NAME = BASE / "bin/macos-build", BASE / "scripts/macos-sources.lock", "basalt-sandbox-darwin-arm64"
STAGE, RECORDS, JOBS = WORK / "stage", [l.split() for l in LOCK.read_text().splitlines()], os.environ.get("JOBS", "6")
MACH = {bytes.fromhex(h) for h in ("cffaedfe", "feedfacf", "cafebabe", "bebafeca")}
DYLIB_CMDS = {"LC_LOAD_DYLIB", "LC_LOAD_WEAK_DYLIB", "LC_REEXPORT_DYLIB", "LC_LAZY_LOAD_DYLIB", "LC_LOAD_UPWARD_DYLIB"}

_archive = lambda url: WORK / "downloads" / url.rsplit("/", 1)[1]
_src = lambda url: WORK / "src" / url.rsplit("/", 1)[1].split(".tar.")[0].removesuffix(".tgz")


def _checked(rec):
    p = _archive(rec[3])
    if sha256_file(p) != rec[2]: raise ValueError(f"checksum mismatch: {p}")
    return p


def cmd_fetch():
    (WORK / "downloads").mkdir(parents=True, exist_ok=True)
    def one(rec):
        name, ver, csum, url = rec
        target = _archive(url)
        if target.is_file() and sha256_file(target) == csum: return
        temp = target.with_suffix(target.suffix + ".part")
        subprocess.run(["/usr/bin/curl", "-fLsS", "--proto", "=https", "--proto-redir", "=https",
                        "--retry", "3", "--connect-timeout", "15", "--max-time", "600", url, "-o", str(temp)], check=True)
        if sha256_file(temp) != csum: raise ValueError(f"SHA-256 mismatch for {name} {ver}")
        temp.replace(target)
        print(f"verified {name} {ver}", flush=True)
    with ThreadPoolExecutor(max_workers=5) as pool: list(pool.map(one, RECORDS))


def cmd_build(name):
    if platform.system() != "Darwin" or platform.machine() != "arm64": sys.exit("build this release on an Apple Silicon Mac")
    rec = next(r for r in RECORDS if r[0] == name)
    archive, source, stage = _checked(rec), _src(rec[3]), STAGE / name
    source.parent.mkdir(parents=True, exist_ok=True); stage.mkdir(parents=True, exist_ok=True)
    if not source.exists(): subprocess.run(["/usr/bin/tar", "-xf", archive, "-C", source.parent], check=True)
    env = {**os.environ, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "CC": "clang", "CXX": "clang++", "LC_ALL": "C", "PKG_CONFIG": "/usr/bin/false"}
    ssl, curl, cfg, mk, inst = STAGE / "openssl", STAGE / "curl", ["./configure", "--prefix=/"], ["make", "-j" + JOBS], ["make", "install", f"DESTDIR={stage}"]
    git_opts = ["prefix=/", "SHELL_PATH=sh", "NO_RUST=YesPlease", "NO_TCLTK=YesPlease", "NO_GETTEXT=YesPlease", "NO_PERL=YesPlease",
                "NO_PYTHON=YesPlease", "RUNTIME_PREFIX=YesPlease", f"CURLDIR={curl}", f"OPENSSLDIR={ssl}", f"CURL_CFLAGS=-I{curl / 'include'}",
                f"CURL_LDFLAGS={curl / 'lib/libcurl.a'} -L{ssl / 'lib'} -lssl -lcrypto -lz "
                "-framework SystemConfiguration -framework CoreServices -framework CoreFoundation -framework Security"]
    recipes = {
        "openssl": [["./Configure", "darwin64-arm64-cc", "--prefix=/", "--openssldir=/etc/ssl", "--libdir=lib", "no-shared", "no-tests", "no-module"],
                    [*mk, "build_libs"], ["make", "install_dev", f"DESTDIR={stage}"]],
        "node": [[sys.executable, "configure.py", "--prefix=/", "--with-intl=small-icu", "--without-corepack"], mk, inst],
        "bash": [[*cfg, "--disable-nls", "--without-bash-malloc"], mk, inst],
        "coreutils": [[*cfg, "--disable-nls", "--disable-acl", "--without-gmp"], mk, inst],
        "python": [[*cfg, "--without-static-libpython", f"--with-openssl={ssl}", "--with-ensurepip=upgrade"], mk, inst],
        "curl": [[*cfg, "--disable-shared", "--enable-static", f"--with-openssl={ssl}", "--without-libpsl", "--without-libidn2",
                  "--without-brotli", "--without-zstd", "--without-nghttp2", "--without-libssh2", "--disable-ldap", "--with-ca-bundle=/etc/ssl/cert.pem"], mk, inst],
        "git": [[*mk, *git_opts, "all"], [*inst, *git_opts]],
    }
    with (WORK / f"{name}.log").open("a") as log:
        def run(args):
            print("+", *args, file=log, flush=True)
            subprocess.run(args, cwd=source, env=env, stdout=log, stderr=subprocess.STDOUT, check=True)
        if name == "bash":
            for p in (r for r in RECORDS if r[0] == "bash-patch"):
                if not (m := source / f".applied-{p[1]}").exists(): run(["patch", "-p0", "-i", _checked(p)]); m.touch()
        for step in recipes[name]: run(step)
    print("built", name, flush=True)


def _copy_runtime(runtime):
    files = {}
    def copy(src, dst):
        src, dst = Path(src), Path(dst)
        if src.is_symlink(): dst.symlink_to(os.readlink(src))
        elif src.is_dir():
            dst.mkdir(parents=True, exist_ok=True)
            for c in src.iterdir():
                if c.name != "__pycache__": copy(c, dst / c.name)
        else:
            st = src.lstat(); key = (st.st_dev, st.st_ino)
            os.link(files[key], dst) if key in files else (shutil.copy2(src, dst), files.__setitem__(key, dst))
    binary = runtime / "bin"; binary.mkdir(parents=True)
    copy(STAGE / "coreutils/bin", binary); copy(STAGE / "coreutils/libexec/coreutils/libstdbuf.so", binary / "libstdbuf.so")
    for pkg, names in {"bash": ["bash"], "curl": ["curl"], "git": ["git"], "python": ["python3", "python3.13"], "node": ["node", "npm", "npx"]}.items():
        for n in names: copy(STAGE / pkg / "bin" / n, binary / n)
    (binary / "sh").symlink_to("bash"); (binary / "python").symlink_to("python3")
    for pkg, rel in [("python", "lib/python3.13"), ("node", "lib/node_modules/npm"), ("git", "libexec/git-core"), ("git", "share/git-core/templates")]:
        copy(STAGE / pkg / rel, runtime / rel)
    for h in (runtime / "libexec/git-core").iterdir():
        if not h.is_symlink() and h.is_file():
            with h.open("rb") as s: line = s.readline(128)
            if line.strip() in (b"#!sh", b"#!/bin/sh"): h.write_bytes(b"#!/usr/bin/env sh\n" + h.read_bytes()[len(line):])
    shutil.copy2(LOCK, runtime / "sources.lock")


def _audit(folder):
    binaries, seen = [], set()
    for p in folder.rglob("*"):
        if p.is_symlink():
            if not p.resolve().is_relative_to(folder) or not p.exists(): raise ValueError(f"external or broken release symlink: {p}")
        elif p.is_file() and p.stat().st_ino not in seen:
            seen.add(p.stat().st_ino)
            with p.open("rb") as s:
                if s.read(4) in MACH: binaries.append(p)
    for start in range(0, len(binaries), 48):
        cmd = ""
        for line in subprocess.check_output(["/usr/bin/otool", "-l", *binaries[start:start + 48]], text=True).splitlines():
            line = line.strip()
            if line.startswith("cmd "): cmd = line[4:]
            elif cmd in DYLIB_CMDS and line.startswith("name "):
                lib = line[5:].rsplit(" (offset ", 1)[0]
                if not lib.startswith(("/usr/lib/", "/System/Library/")): raise ValueError(f"non-system dynamic dependency: {lib}")


def cmd_package():
    with tempfile.TemporaryDirectory(dir=WORK, prefix="release-") as tmp:
        root = Path(tmp) / NAME; root.mkdir()
        _copy_runtime(root / "runtime")
        packages, env = ["./cmd/basalt"], {**os.environ, "GOOS": "darwin", "GOARCH": "arm64", "CGO_ENABLED": "0"}
        go_build(BASE.parent, root, packages, env)
        dest = root / "licenses"; dest.mkdir()
        for name, _, _, url in (r for r in RECORDS if r[0] != "bash-patch"):
            found = find_notices(_src(url))
            if not found: raise RuntimeError(f"missing notices for {name}")
            for p in found:
                out = dest / name / p.name; out.parent.mkdir(exist_ok=True)
                shutil.copytree(p, out) if p.is_dir() else shutil.copy2(p, out)
        copy_go_notices(BASE.parent, dest, packages, env)
        shutil.copy2(BASE / "README.md", root); _audit(root)
        archive = Path(tmp) / f"{NAME}.tar.gz"
        subprocess.run(["/usr/bin/tar", "--no-xattrs", "-czf", archive, "-C", tmp, NAME], check=True, env={**os.environ, "COPYFILE_DISABLE": "1"})
        output = BASE / "bin" / archive.name; archive.replace(output); print(output)


if __name__ == "__main__":
    a = sys.argv[1] if len(sys.argv) > 1 else ""
    if a == "fetch": cmd_fetch()
    elif a == "build" and len(sys.argv) == 3: cmd_build(sys.argv[2])
    elif a == "package": cmd_package()
    else: sys.exit(f"usage: {sys.argv[0]} fetch | build <name> | package")
