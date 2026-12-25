#!/usr/bin/env python3
"""Exercise OCI layer sharing, UID mapping and pin lifetime on a Linux test node."""
import argparse, contextlib, ctypes, gzip, hashlib, http.server, io, json, os, platform, subprocess, tarfile, tempfile, threading
from pathlib import Path
from harness import CLI, setup_private_subids

APPLETS = ("sh", "stat", "test", "cat", "sleep", "touch", "readlink", "ls", "id", "true", "mkdir", "rm", "chmod")
DIRS = ("bin", "dev", "etc", "proc", "tmp", "run", "home", "home/sandbox", "workspace")
digest = lambda data: "sha256:" + hashlib.sha256(data).hexdigest()


class Zeros:
    def read(self, count): return bytes(count)


def add_file(tar, name, data, size, mode, uid=0, gid=0):
    h = tarfile.TarInfo(name); h.size, h.mode, h.uid, h.gid = size, mode, uid, gid; tar.addfile(h, data)


def base_files(tar, busybox):
    for d in DIRS: h = tarfile.TarInfo(d); h.type, h.mode = tarfile.DIRTYPE, 0o755; tar.addfile(h)
    with busybox.open("rb") as data: add_file(tar, "bin/busybox", data, busybox.stat().st_size, 0o755)
    for name in APPLETS: h = tarfile.TarInfo("bin/" + name); h.type, h.linkname, h.mode = tarfile.SYMTYPE, "busybox", 0o777; tar.addfile(h)


def large_fixture(path, busybox):
    with path.open("xb") as raw, gzip.GzipFile(filename="", fileobj=raw, mode="wb", mtime=0, compresslevel=1) as comp:
        with tarfile.open(fileobj=comp, mode="w|") as tar: base_files(tar, busybox); add_file(tar, "payload", Zeros(), 1 << 30, 0o644)
    print(hashlib.sha256(path.read_bytes()).hexdigest(), path)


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
            else: base_files(tar, busybox); add_file(tar, "gone", io.BytesIO(b"base"), 4, 0o644)
        data = raw.getvalue(); diff_ids.append(digest(data)); comp = gzip.compress(data, mtime=0); blobs[digest(comp)] = comp
        layers.append({"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": digest(comp), "size": len(comp)})
    arch = {"aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
    config = json.dumps({"architecture": arch, "os": "linux", "config": {"Env": ["PATH=/bin"]}, "rootfs": {"type": "layers", "diff_ids": diff_ids}}).encode()
    blobs[digest(config)] = config; media = "application/vnd.oci.image.manifest.v1+json"
    manifest = json.dumps({"schemaVersion": 2, "mediaType": media, "layers": layers,
                           "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": digest(config), "size": len(config)}}).encode()

    class Registry(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            mime = "application/octet-stream"
            if self.path == "/v2/": data = b"{}"
            elif self.path in ("/v2/multi/manifests/v1", "/v2/multi/manifests/" + digest(manifest)): data, mime = manifest, media
            else: data = blobs.get(self.path.removeprefix("/v2/multi/blobs/"))
            if data is None: return self.send_error(404)
            self.send_response(200)
            for k, v in [("Content-Type", mime), ("Docker-Content-Digest", digest(data)), ("Content-Length", str(len(data)))]: self.send_header(k, v)
            self.end_headers()
            if self.command != "HEAD": self.wfile.write(data)
        do_HEAD = do_GET
        def log_message(self, *_): pass

    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Registry) as server:
        thread = threading.Thread(target=server.serve_forever); thread.start()
        try: yield f"127.0.0.1:{server.server_port}/multi:v1", diff_ids
        finally: server.shutdown(); thread.join()


def verify(binary, busybox, scratch):
    state = scratch / "store"; cli = CLI([binary], env={**os.environ, "BASALT_ROOT": str(state)}, timeout=45)
    sandbox = cli.with_prefix("sandbox", "--driver", "container")
    setup_private_subids(scratch, "root:262144:524288\n", tmpfs_var_lib=True)
    subprocess.run(["ip", "link", "set", "lo", "up"], check=True)
    services, sessions = [], []
    with fixture_registry(busybox) as (ref, diff_ids): cli.run("pull", ref)
    expected = [str(state / "layers/overlay-v1" / i.removeprefix("sha256:")) for i in reversed(diff_ids)]
    try:
        for _ in range(2):
            sid = cli.out("run", "-d", "--network", "none", "--image", ref, "--", "/bin/sleep", "120"); services.append(sid)
            assert json.loads((state / "containers" / sid / "image-root.json").read_text())["image_layers"] == expected
        a, b = services; ua, ub = (cli.json("inspect", sid)["service_uid"] for sid in services)
        assert ua != ub and min(ua, ub) >= 65536, (ua, ub)
        for sid in services: assert cli.out("exec", sid, "--", "sh", "-ec", "test ! -e /gone; stat -c %u:%g /numeric") == "42:23"
        cli.run("exec", a, "--", "sh", "-ec", "echo private >/mutable")
        assert cli.out("exec", a, "--", "cat", "/mutable") == "private" and cli.out("exec", b, "--", "cat", "/mutable") == "original"
        parent = sandbox.out("create", "--writable-root", "--image", ref); sessions.append(parent)
        sandbox.run("exec", parent, "--", "sh", "-ec", "test ! -e /gone; test $(stat -c %u:%g /numeric) = 42:23")
        child = sandbox.out("fork", parent); sessions.append(child)
        for sid in sessions: assert json.loads((state / "sessions" / sid / "task.json").read_text())["workload"]["image_layers"] == expected
        sandbox.run("stop", parent); cli.run("stop", a); cli.run("rmi", ref); cli.run("image", "prune")
        assert all(Path(p).is_dir() for p in expected) and cli.out("exec", b, "--", "cat", "/numeric") == "original"
        sandbox.run("start", parent); assert sandbox.out("exec", parent, "--", "cat", "/numeric") == "original"
        for sid in list(services): cli.run("rm", "-f", sid); services.remove(sid)
        sandbox.run("rm", "-f", parent); sessions.remove(parent); cli.run("image", "prune")
        sandbox.run("start", child); assert sandbox.out("exec", child, "--", "cat", "/numeric") == "original"
        sandbox.run("rm", "-f", child); sessions.remove(child); cli.run("image", "prune")
        assert all(not Path(p).exists() for p in expected) and not list((state / "layers/sha256").glob("[0-9a-f]*")) and not list((state / "rootfs-cache").glob("[0-9a-f]*"))
        print(f"PASS real OCI pull, shared mapped layers for service UIDs {ua} and {ub}, isolated uppers, stopped and fork pins, final GC")
    finally:
        for sid in services: cli.run("rm", "-f", sid)
        for sid in sessions: sandbox.run("rm", "-f", sid)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--binary", type=Path, default=Path("./basalt"))
    p.add_argument("--busybox", type=Path, default=Path("/usr/bin/busybox"))
    p.add_argument("--large-fixture", type=Path)
    a = p.parse_args()
    if a.large_fixture: large_fixture(a.large_fixture, a.busybox)
    else:
        if ctypes.CDLL(None, use_errno=True).unshare(0x00020000 | 0x40000000) < 0: raise OSError(ctypes.get_errno(), "create private mount and network namespaces")
        subprocess.run(["mount", "--make-rprivate", "/"], check=True)
        with tempfile.TemporaryDirectory(prefix="basalt-oci-e2e-") as temp: verify(a.binary.resolve(), a.busybox.resolve(), Path(temp))
