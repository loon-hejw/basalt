"""Shared build, hashing, and notice-collection helpers for release packaging."""
import hashlib, shutil, subprocess
from pathlib import Path


def sha256_file(path):
    h = hashlib.sha256()
    with Path(path).open("rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()


def go_build(base, out, packages, env):
    subprocess.run(["go", "build", "-mod=readonly", "-trimpath", "-ldflags=-s -w", "-o", str(out) + "/", *packages],
                   cwd=base, env=env, check=True)


def find_notices(directory, files_only=False):
    return [p for p in Path(directory).iterdir()
            if (not files_only or (p.is_file() and p.suffix.lower() != ".go"))
            and p.name.upper().startswith(("LICENSE", "COPYING", "NOTICE"))]


def copy_go_notices(base, dest, packages, env=None):
    listing = subprocess.check_output(
        ["go", "list", "-deps", "-f", "{{with .Module}}{{if .Version}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}", *packages],
        cwd=base, text=True, env=env)
    for line in sorted(set(listing.splitlines()) - {""}):
        mod, version, directory = line.split(" ", 2)
        notices = find_notices(directory, files_only=True)
        if not notices:
            raise RuntimeError(f"missing notices for {mod}")
        folder = dest / "go" / f"{mod}@{version}"
        folder.mkdir(parents=True)
        for p in notices:
            shutil.copy2(p, folder / p.name)
    for name in ("LICENSE", "go.sum"):
        shutil.copy2(base / name, dest / name)
    go_root = Path(subprocess.check_output(["go", "env", "GOROOT"], text=True).strip())
    shutil.copy2(go_root / "LICENSE", dest / "go/LICENSE")
