#!/usr/bin/env python3
"""Exercise OCI layer sharing, UID mapping and pin lifetime on a Linux test node."""
import argparse
import contextlib
import ctypes
import gzip
import hashlib
import http.server
import io
import json
import os
import platform
import subprocess
import tarfile
import tempfile
import threading
from pathlib import Path


class Zeros:
    def read(self, count):
        return bytes(count)


def add_file(tar, name, data, size, mode, uid=0, gid=0):
    header = tarfile.TarInfo(name)
    header.size, header.mode, header.uid, header.gid = size, mode, uid, gid
    tar.addfile(header, data)


def base_files(tar, busybox):
    for directory in ("bin", "dev", "etc", "proc", "tmp", "run", "home", "home/sandbox", "workspace"):
        header = tarfile.TarInfo(directory)
        header.type, header.mode = tarfile.DIRTYPE, 0o755
        tar.addfile(header)
    with busybox.open("rb") as data:
        add_file(tar, "bin/busybox", data, busybox.stat().st_size, 0o755)
    for name in ("sh", "stat", "test", "cat", "sleep", "touch", "readlink", "ls", "id", "true", "mkdir", "rm", "chmod"):
        header = tarfile.TarInfo("bin/" + name)
        header.type, header.linkname, header.mode = tarfile.SYMTYPE, "busybox", 0o777
        tar.addfile(header)


def large_fixture(path, busybox):
    with path.open("xb") as raw, gzip.GzipFile(filename="", fileobj=raw, mode="wb", mtime=0, compresslevel=1) as comp:
        with tarfile.open(fileobj=comp, mode="w|") as tar:
            base_files(tar, busybox)
            add_file(tar, "payload", Zeros(), 1 << 30, 0o644)
    print(hashlib.sha256(path.read_bytes()).hexdigest(), path)


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


@contextlib.contextmanager
def fixture_registry(busybox):
    blobs, layers, diff_ids = {}, [], []
    for top in (False, True):
        raw = io.BytesIO()
        with tarfile.open(fileobj=raw, mode="w") as tar:
            if top:
                add_file(tar, ".wh.gone", io.BytesIO(), 0, 0)
                add_file(tar, "numeric", io.BytesIO(b"original"), 8, 0o644, 42, 23)
                add_file(tar, "mutable", io.BytesIO(b"original"), 8, 0o644)
            else:
                base_files(tar, busybox)
                add_file(tar, "gone", io.BytesIO(b"base"), 4, 0o644)
        data = raw.getvalue()
        diff_ids.append(digest(data))
        compressed = gzip.compress(data, mtime=0)
        blobs[digest(compressed)] = compressed
        layers.append({"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": digest(compressed), "size": len(compressed)})
    arch = {"aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
    config = json.dumps({"architecture": arch, "os": "linux", "config": {"Env": ["PATH=/bin"]},
                         "rootfs": {"type": "layers", "diff_ids": diff_ids}}).encode()
    blobs[digest(config)] = config
    media = "application/vnd.oci.image.manifest.v1+json"
    manifest = json.dumps({"schemaVersion": 2, "mediaType": media, "layers": layers,
                           "config": {"mediaType": "application/vnd.oci.image.config.v1+json",
                                      "digest": digest(config), "size": len(config)}}).encode()

    class Registry(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            mime = "application/octet-stream"
            if self.path == "/v2/":
                data = b"{}"
            elif self.path in ("/v2/multi/manifests/v1", "/v2/multi/manifests/" + digest(manifest)):
                data, mime = manifest, media
            else:
                data = blobs.get(self.path.removeprefix("/v2/multi/blobs/"))
            if data is None:
                self.send_error(404)
                return
            self.send_response(200)
            self.send_header("Content-Type", mime)
            self.send_header("Docker-Content-Digest", digest(data))
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            if self.command != "HEAD":
                self.wfile.write(data)

        do_HEAD = do_GET

        def log_message(self, *_):
            pass

    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Registry) as server:
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            yield f"127.0.0.1:{server.server_port}/multi:v1", diff_ids
        finally:
            server.shutdown()
            thread.join()


def verify(binary, busybox, scratch):
    state = scratch / "store"
    env = {**os.environ, "BASALT_ROOT": str(state)}

    def cli(*args):
        result = subprocess.run([binary, *args], env=env, text=True, capture_output=True, timeout=45)
        if result.returncode:
            raise RuntimeError(f"{args}: {result.stderr} {result.stdout}")
        return result.stdout.strip()

    def sandbox(*args):
        return cli("sandbox", "--driver", "container", *args)

    # This process runs in its own mount and network namespaces.
    subprocess.run(["mount", "-t", "tmpfs", "tmpfs", "/var/lib"], check=True)
    (Path("/var/lib") / "basalt").mkdir(mode=0o700)
    delegated = scratch / "subids"
    delegated.write_text("root:262144:524288\n")
    for target in ("/etc/subuid", "/etc/subgid"):
        subprocess.run(["mount", "--bind", delegated, target], check=True)
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    services, sessions = [], []
    with fixture_registry(busybox) as (ref, diff_ids):
        cli("pull", ref)
    expected = [str(state / "layers/overlay-v1" / i.removeprefix("sha256:")) for i in reversed(diff_ids)]
    try:
        for _ in range(2):
            sid = cli("run", "-d", "--network", "none", "--image", ref, "--", "/bin/sleep", "120")
            services.append(sid)
            pin = json.loads((state / "containers" / sid / "image-root.json").read_text())
            assert pin["image_layers"] == expected, pin
        a, b = services
        ua, ub = (json.loads(cli("inspect", sid))["service_uid"] for sid in services)
        assert ua != ub and min(ua, ub) >= 65536, (ua, ub)
        for sid in services:
            assert cli("exec", sid, "--", "sh", "-ec", "test ! -e /gone; stat -c %u:%g /numeric") == "42:23"
        cli("exec", a, "--", "sh", "-ec", "echo private >/mutable")
        assert cli("exec", a, "--", "cat", "/mutable") == "private"
        assert cli("exec", b, "--", "cat", "/mutable") == "original"
        parent = sandbox("create", "--writable-root", "--image", ref)
        sessions.append(parent)
        sandbox("exec", parent, "--", "sh", "-ec", "test ! -e /gone; test $(stat -c %u:%g /numeric) = 42:23")
        child = sandbox("fork", parent)
        sessions.append(child)
        for sid in sessions:
            task = json.loads((state / "sessions" / sid / "task.json").read_text())
            assert task["workload"]["image_layers"] == expected, task
        sandbox("stop", parent)
        cli("stop", a)
        cli("rmi", ref)
        cli("image", "prune")
        assert all(Path(p).is_dir() for p in expected)
        assert cli("exec", b, "--", "cat", "/numeric") == "original"
        sandbox("start", parent)
        assert sandbox("exec", parent, "--", "cat", "/numeric") == "original"
        for sid in list(services):
            cli("rm", "-f", sid)
            services.remove(sid)
        sandbox("rm", "-f", parent)
        sessions.remove(parent)
        cli("image", "prune")
        sandbox("start", child)
        assert sandbox("exec", child, "--", "cat", "/numeric") == "original"
        sandbox("rm", "-f", child)
        sessions.remove(child)
        cli("image", "prune")
        assert all(not Path(p).exists() for p in expected)
        assert not list((state / "layers/sha256").glob("[0-9a-f]*"))
        assert not list((state / "rootfs-cache").glob("[0-9a-f]*"))
        print(f"PASS real OCI pull, shared mapped layers for service UIDs {ua} and {ub}, isolated uppers, stopped and fork pins, final GC")
    finally:
        for sid in services:
            cli("rm", "-f", sid)
        for sid in sessions:
            sandbox("rm", "-f", sid)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, default=Path("./basalt"))
    parser.add_argument("--busybox", type=Path, default=Path("/usr/bin/busybox"), help="static BusyBox for the node architecture")
    parser.add_argument("--large-fixture", type=Path, help="only write the reproducible 1 GiB benchmark input")
    args = parser.parse_args()
    if args.large_fixture:
        large_fixture(args.large_fixture, args.busybox)
    else:
        # CLONE_NEWNS | CLONE_NEWNET. Set private propagation before changing
        # the service reservation files or starting the fixture registry.
        if ctypes.CDLL(None, use_errno=True).unshare(0x00020000 | 0x40000000) < 0:
            raise OSError(ctypes.get_errno(), "create private mount and network namespaces")
        subprocess.run(["mount", "--make-rprivate", "/"], check=True)
        with tempfile.TemporaryDirectory(prefix="basalt-oci-e2e-") as temp:
            verify(args.binary.resolve(), args.busybox.resolve(), Path(temp))
