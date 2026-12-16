#!/usr/bin/env python3
"""Exercise the extracted release as an end user, with a real local S3 endpoint."""
from contextlib import contextmanager
from pathlib import Path
import io
import json
import select
import socket
import subprocess
import sys
import tarfile
import tempfile
import time
import zipfile

ARCHIVE, S3RVER = [Path(p).resolve() for p in sys.argv[1:]]
RELEASE = ARCHIVE.name.removesuffix(".tar.gz")
LINUX = RELEASE.startswith("basalt-sandbox-linux-")


@contextmanager
def local_s3(directory):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    with subprocess.Popen([S3RVER, "-s", "-a", "127.0.0.1", "-p", str(port), "-d", directory,
                           "--configure-bucket", "tasks"], stdout=subprocess.DEVNULL) as server:
        try:
            for _ in range(100):
                if server.poll() is not None:
                    raise RuntimeError("local S3 server exited")
                try:
                    with socket.create_connection(("127.0.0.1", port), 0.1):
                        break
                except OSError:
                    time.sleep(0.1)
            else:
                raise RuntimeError("local S3 server did not start")
            yield port
        finally:
            server.terminate()


def packages(directory):
    wheel = directory / "offline_demo-1.0-py3-none-any.whl"
    info = "offline_demo-1.0.dist-info/"
    with zipfile.ZipFile(wheel, "w") as z:
        z.writestr("offline_demo.py", "value = 42\n")
        z.writestr(info + "METADATA", "Metadata-Version: 2.1\nName: offline-demo\nVersion: 1.0\n")
        z.writestr(info + "WHEEL", "Wheel-Version: 1.0\nGenerator: test\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
        z.writestr(info + "RECORD", "".join(f"{n},,\n" for n in z.namelist() + [info + "RECORD"]))
    tgz = directory / "offline-node.tgz"
    with tarfile.open(tgz, "w:gz") as tar:
        for name, data in {"package.json": b'{"name":"offline-node","version":"1.0.0","main":"index.js"}',
                           "index.js": b"module.exports = 42;\n"}.items():
            header = tarfile.TarInfo("package/" + name)
            header.size = len(data)
            tar.addfile(header, io.BytesIO(data))
    return wheel, tgz


def test(directory, port):
    subprocess.run(["/usr/bin/tar", "-xzf", ARCHIVE, "-C", directory], check=True)
    bundle = directory / RELEASE
    command = [bundle / "basalt", "sandbox", "--driver", "container" if LINUX else "native"]
    shared = directory / "shared"
    shared.mkdir()
    (bundle / "config.json").write_text(json.dumps({"storage": {
        "nas": {"directory": str(shared)},
        "s3": {"endpoint": f"http://127.0.0.1:{port}", "bucket": "tasks", "region": "us-east-1", "prefix": "workspaces"}}}))
    env = {"PATH": "/no-user-tools", "AWS_ACCESS_KEY_ID": "S3RVER", "AWS_SECRET_ACCESS_KEY": "S3RVER",
           "HOST_ONLY_TEST_VALUE": "private-marker"}

    def cli(*args, expected=0, environment=None):
        p = subprocess.run([*command, *args], capture_output=True, text=True,
                           env=env if environment is None else environment, timeout=150)
        if (expected is None and p.returncode == 0) or (expected is not None and p.returncode != expected):
            raise AssertionError((args, p.returncode, p.stdout, p.stderr))
        return p.stdout

    def rpc(proc, method, params, number=None):
        msg = {"jsonrpc": "2.0", "method": method, "params": params}
        if number is not None:
            msg["id"] = number
        proc.stdin.write((json.dumps(msg) + " \n").encode())
        proc.stdin.flush()
        if number is None:
            return
        if not select.select([proc.stdout], [], [], 25)[0]:
            raise TimeoutError(method)
        response = json.loads(proc.stdout.readline())
        assert response["id"] == number and "result" in response, response
        return response["result"]

    cli("doctor")
    task = cli("create").strip()
    assert any(item["id"] == task for item in json.loads(cli("list")))
    cli("exec", task, "--", "sh", "-c", "printf original > retained")
    cli("stop", task)
    cli("start", task)
    assert cli("exec", task, "--", "cat", "retained") == "original"
    cli("exec", task, "--", "rm", "retained")
    other = cli("create").strip()
    work = bundle / "data/tasks" / task / "workspace"
    sibling = bundle / "data/tasks" / other / "workspace/marker"
    marker = directory / "host-only"
    marker.write_text("outside")
    sibling.write_text("other task")
    run = lambda *args, **kwargs: cli("exec", task, "--", *args, **kwargs)
    assert run("ls", "-A") == ".venv\n"
    run(".venv/bin/python", "-c",
        "import os,ssl,sys; assert sys.prefix!=sys.base_prefix; "
        "assert 'HOST_ONLY_TEST_VALUE' not in os.environ and 'AWS_SECRET_ACCESS_KEY' not in os.environ")
    run("python", "-c", "import subprocess; assert subprocess.check_output('printf ok',shell=True)==b'ok'")
    for secret in (marker, sibling, bundle / "config.json"):
        run("bash", "-c", 'cat "$1"', "bash", secret, expected=None)
        run("bash", "-c", 'printf denied > "$1"', "bash", secret, expected=None)
    assert marker.read_text() == "outside" and sibling.read_text() == "other task"
    run("python", "-c", "import errno,socket,sys\ntry: socket.create_connection(('127.0.0.1',int(sys.argv[1])))\n"
        "except OSError as e: assert e.errno in (errno.EPERM,errno.EACCES,errno.ECONNREFUSED,errno.ENETUNREACH)\n"
        "else: raise AssertionError('direct network available')", str(port))
    if LINUX:
        run("python", "-c", "import os,pathlib; assert os.getuid()==1000 and os.getcwd()=='/workspace'; "
            "s=dict(line.split(':',1) for line in pathlib.Path('/proc/self/status').read_text().splitlines() if ':' in line); "
            "assert all(int(s[k],16)==0 for k in ('CapEff','CapPrm','CapInh','CapAmb','CapBnd')); "
            "assert int(s['NoNewPrivs'])==1 and int(s['Seccomp'])==2")
        run("python", "-c", """import os
for path, mib, readonly in [('/dev', 1, True), ('/run', 1, True), ('/dev/shm', 64, False)]:
    mount = os.statvfs(path)
    assert mount.f_flag & os.ST_NOEXEC and bool(mount.f_flag & os.ST_RDONLY) == readonly, path
    assert 0 < mount.f_blocks * mount.f_frsize <= mib * 1024 * 1024, path
with open('/dev/shm/mount-check', 'w') as f:
    f.write('ok')
os.unlink('/dev/shm/mount-check')
""")
        run("unshare","--user","true", expected=1)
        run("touch", "/usr/host-write-test", expected=None)
        run("python", "-c", "import socket\ntry: socket.socket(socket.AF_VSOCK,socket.SOCK_STREAM)\n"
            "except PermissionError: pass\nelse: raise AssertionError('unexpected socket family')")
        run("bash", "-c", "(sleep 2; touch survived-exit) </dev/null >/dev/null 2>&1 &")
    run("bash", "-c", "sleep 0.1; exit 7", expected=7)
    wheel, tgz = packages(directory)
    for package in (wheel, tgz):
        cli("put", task, package, package.name)
    run("python", "-m", "pip", "install", "--no-index", wheel.name)
    run("pip", "--version")
    run("python", "-c", "import offline_demo; assert offline_demo.value==42")
    run("npm", "--offline", "--no-audit", "--no-fund", "install", "./" + tgz.name)
    run("node", "-e", "if(require('offline-node')!==42) process.exit(1)")
    run("node", "-e", "if(require('child_process').execSync('printf ok').toString()!=='ok') process.exit(1)")
    run("git", "init", "-q")
    run("git", "status", "--porcelain")
    run("curl", "--version")
    cli("get", task, wheel.name, directory / "exported.whl")
    assert (directory / "exported.whl").read_bytes() == wheel.read_bytes()
    cli("get", task, wheel.name, directory / "exported.whl", expected=None)
    print("PASS offline release, Python/pip, Node/npm, Git, curl, file and network policy", flush=True)

    with subprocess.Popen([*command, "mcp", task], stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env) as proc:
        try:
            init = rpc(proc, "initialize", {"protocolVersion":"2025-06-18", "capabilities":{},
                                            "clientInfo":{"name":"release-test","version":"1"}}, 1)
            assert init["serverInfo"]["name"] == "basalt-sandbox"
            rpc(proc, "notifications/initialized", {})
            assert sorted(t["name"] for t in rpc(proc, "tools/list", {}, 2)["tools"]) == ["exec","read_file","write_file"]
            def tool(name, args, number):
                out = rpc(proc, "tools/call", {"name":name, "arguments":args}, number)
                assert not out.get("isError"), out
                return out
            tool("write_file", {"path":"mcp.txt","text":"hello"}, 3)
            assert tool("read_file", {"path":"mcp.txt"}, 4)["structuredContent"]["text"] == "hello"
            assert tool("exec", {"args":["cat","mcp.txt"]}, 5)["structuredContent"]["stdout"] == "hello"
            result = tool("exec", {"args":["bash","-c","(sleep 3; touch leaked) & wait"],"timeout_seconds":1}, 6)
            assert result["structuredContent"]["timed_out"], result
        finally:
            proc.stdin.close()
            proc.wait(timeout=5)
    public = cli("create", "--network", "egress").strip()
    assert cli("exec", public, "--", "curl", "-s", "-o", "/dev/null", "-w", "%{http_code}",
               f"http://127.0.0.1:{port}/") == "403"
    time.sleep(2.3)
    assert not (work / "leaked").exists()
    assert not (work / "survived-exit").exists()
    print("PASS MCP, command timeout with children, opt-in filtered HTTP proxy", flush=True)

    for profile in ("nas", "s3"):
        remote = cli("create", "--storage", profile).strip()
        cli("put", remote, wheel, wheel.name)
        cli("exec", remote, "--", "python", "-m", "pip", "install", "--no-index", wheel.name)
        cli("exec", remote, "--", "bash", "-c",
            "printf persisted > result && mkdir assets && printf sample > assets/data && chmod 0550 assets")
        cli("sync", remote)
        if profile == "nas":
            shared.rename(directory / "unavailable")
            try:
                cli("stop", remote, expected=None)
            finally:
                (directory / "unavailable").rename(shared)
        else:
            cli("stop", remote, expected=None, environment={"PATH":"/no-tools"})
        assert (bundle / "data/tasks" / remote / "workspace/result").read_text() == "persisted"
        cli("start", remote, expected=None)
        cli("sync", remote)
        cli("rm", remote)
        cli("start", "--storage", profile, remote)
        assert cli("exec", remote, "--", "cat", "result") == "persisted"
        assert cli("exec", remote, "--", "stat", "-c", "%a", "assets").strip() == "550"
        cli("exec", remote, "--", ".venv/bin/python", "-c", "import offline_demo; assert offline_demo.value==42")
        cli("stop", remote)
        if profile == "nas":
            snapshot = shared / (remote + ".tar.gz")
            intact = snapshot.read_bytes()
            snapshot.write_bytes(intact[:-8])
            try:
                cli("start", remote, expected=None)
                assert (bundle / "data/tasks" / remote / "workspace/result").read_text() == "persisted"
            finally:
                snapshot.write_bytes(intact)
        cli("start", remote)
        print("PASS", profile, "snapshot, interrupted upload, retry, restore with venv", flush=True)
    assert cli("list").strip().startswith("[")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="basalt release test ") as temp:
        directory = Path(temp).resolve()
        with local_s3(directory / "s3-objects") as port:
            test(directory, port)
