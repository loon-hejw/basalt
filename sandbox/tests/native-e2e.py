#!/usr/bin/env python3
"""Exercise the extracted release as an end user, with a real local S3 endpoint."""
import json, socket, subprocess, sys, tempfile, time, zipfile
from contextlib import contextmanager
from pathlib import Path
from cluster_capacity import until
from harness import CLI, StdioMCP, build_npm_fixture_tgz, free_port

ARCHIVE, S3RVER = [Path(p).resolve() for p in sys.argv[1:]]
RELEASE = ARCHIVE.name.removesuffix(".tar.gz")
LINUX = RELEASE.startswith("basalt-sandbox-linux-")


@contextmanager
def local_s3(directory):
    port = free_port()
    with subprocess.Popen([S3RVER, "-s", "-a", "127.0.0.1", "-p", str(port), "-d", directory, "--configure-bucket", "tasks"], stdout=subprocess.DEVNULL) as srv:
        try:
            def up():
                if srv.poll() is not None: raise RuntimeError("local S3 server exited")
                try:
                    with socket.create_connection(("127.0.0.1", port), 0.1): return True
                except OSError: return False
            until(up, 10, 0.1); yield port
        finally: srv.terminate()


def packages(directory):
    wheel, info = directory / "offline_demo-1.0-py3-none-any.whl", "offline_demo-1.0.dist-info/"
    with zipfile.ZipFile(wheel, "w") as z:
        z.writestr("offline_demo.py", "value = 42\n")
        z.writestr(info + "METADATA", "Metadata-Version: 2.1\nName: offline-demo\nVersion: 1.0\n")
        z.writestr(info + "WHEEL", "Wheel-Version: 1.0\nGenerator: test\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
        z.writestr(info + "RECORD", "".join(f"{n},,\n" for n in z.namelist() + [info + "RECORD"]))
    tgz = directory / "offline-node.tgz"; build_npm_fixture_tgz(tgz, "offline-node", {"main": "index.js"})
    return wheel, tgz


def test(directory, port):
    subprocess.run(["/usr/bin/tar", "-xzf", ARCHIVE, "-C", directory], check=True)
    bundle, shared = directory / RELEASE, directory / "shared"; shared.mkdir()
    (bundle / "config.json").write_text(json.dumps({"storage": {"nas": {"directory": str(shared)},
        "s3": {"endpoint": f"http://127.0.0.1:{port}", "bucket": "tasks", "region": "us-east-1", "prefix": "workspaces"}}}))
    env = {"PATH": "/no-user-tools", "AWS_ACCESS_KEY_ID": "S3RVER", "AWS_SECRET_ACCESS_KEY": "S3RVER", "HOST_ONLY_TEST_VALUE": "private-marker"}
    command = [bundle / "basalt", "sandbox", "--driver", "container" if LINUX else "native"]
    cli = CLI(command, env=env, timeout=150)

    cli.run("doctor"); task = cli.out("create")
    assert any(item["id"] == task for item in cli.json("list"))
    cli.run("exec", task, "--", "sh", "-c", "printf original > retained"); cli.run("stop", task); cli.run("start", task)
    assert cli.run("exec", task, "--", "cat", "retained").stdout == "original"; cli.run("exec", task, "--", "rm", "retained")
    other = cli.out("create"); work = bundle / "data/tasks" / task / "workspace"; sibling = bundle / "data/tasks" / other / "workspace/marker"
    (marker := directory / "host-only").write_text("outside"); sibling.write_text("other task")
    run = lambda *args, **kw: cli.run("exec", task, "--", *args, **kw).stdout
    assert run("ls", "-A") == ".venv\n"
    run(".venv/bin/python", "-c", "import os,ssl,sys; assert sys.prefix!=sys.base_prefix and 'HOST_ONLY_TEST_VALUE' not in os.environ and 'AWS_SECRET_ACCESS_KEY' not in os.environ")
    run("python", "-c", "import subprocess; assert subprocess.check_output('printf ok',shell=True)==b'ok'")
    for secret in (marker, sibling, bundle / "config.json"):
        run("bash", "-c", 'cat "$1"', "bash", secret, expected=None); run("bash", "-c", 'printf denied > "$1"', "bash", secret, expected=None)
    assert marker.read_text() == "outside" and sibling.read_text() == "other task"
    run("python", "-c", "import errno,socket,sys\ntry: socket.create_connection(('127.0.0.1',int(sys.argv[1])))\n"
        "except OSError as e: assert e.errno in (errno.EPERM,errno.EACCES,errno.ECONNREFUSED,errno.ENETUNREACH)\n"
        "else: raise AssertionError('direct network available')", port)
    if LINUX:
        run("python", "-c", "import os,pathlib; assert os.getuid()==1000 and os.getcwd()=='/workspace'; "
            "s=dict(line.split(':',1) for line in pathlib.Path('/proc/self/status').read_text().splitlines() if ':' in line); "
            "assert all(int(s[k],16)==0 for k in ('CapEff','CapPrm','CapInh','CapAmb','CapBnd')) and int(s['NoNewPrivs'])==1 and int(s['Seccomp'])==2")
        run("python", "-c", "import os\nfor p,m,ro in [('/dev',1,True),('/run',1,True),('/dev/shm',64,False)]:\n"
            "  st=os.statvfs(p); assert st.f_flag&os.ST_NOEXEC and bool(st.f_flag&os.ST_RDONLY)==ro and 0<st.f_blocks*st.f_frsize<=m<<20, p\n"
            "open('/dev/shm/mount-check','w').write('ok'); os.unlink('/dev/shm/mount-check')")
        run("unshare", "--user", "true", expected=1); run("touch", "/usr/host-write-test", expected=None)
        run("python", "-c", "import socket\ntry: socket.socket(socket.AF_VSOCK,socket.SOCK_STREAM)\nexcept PermissionError: pass\nelse: raise AssertionError('unexpected socket family')")
        run("bash", "-c", "(sleep 2; touch survived-exit) </dev/null >/dev/null 2>&1 &")
    run("bash", "-c", "sleep 0.1; exit 7", expected=7)
    wheel, tgz = packages(directory)
    for pkg in (wheel, tgz): cli.run("put", task, pkg, pkg.name)
    run("python", "-m", "pip", "install", "--no-index", wheel.name); run("pip", "--version"); run("python", "-c", "import offline_demo; assert offline_demo.value==42")
    run("npm", "--offline", "--no-audit", "--no-fund", "install", "./" + tgz.name)
    run("node", "-e", "if(require('offline-node')!==42) process.exit(1)"); run("node", "-e", "if(require('child_process').execSync('printf ok').toString()!=='ok') process.exit(1)")
    run("git", "init", "-q"); run("git", "status", "--porcelain"); run("curl", "--version")
    cli.run("get", task, wheel.name, directory / "exported.whl"); assert (directory / "exported.whl").read_bytes() == wheel.read_bytes()
    cli.run("get", task, wheel.name, directory / "exported.whl", expected=None)
    print("PASS offline release, Python/pip, Node/npm, Git, curl, file and network policy", flush=True)

    with StdioMCP(command, task, env=env, timeout=25, client_name="release-test") as m:
        assert m.init["serverInfo"]["name"] == "basalt-sandbox" and sorted(m.tools()) == ["exec", "read_file", "write_file"]
        m.call("write_file", {"path": "mcp.txt", "text": "hello"})
        assert m.call("read_file", {"path": "mcp.txt"})["text"] == "hello" and m.call("exec", {"args": ["cat", "mcp.txt"]})["stdout"] == "hello"
        assert m.call("exec", {"args": ["bash", "-c", "(sleep 3; touch leaked) & wait"], "timeout_seconds": 1})["timed_out"]
    public = cli.out("create", "--network", "egress")
    assert cli.run("exec", public, "--", "curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", f"http://127.0.0.1:{port}/").stdout == "403"
    time.sleep(2.3); assert not (work / "leaked").exists() and not (work / "survived-exit").exists()
    print("PASS MCP, command timeout with children, opt-in filtered HTTP proxy", flush=True)

    for profile in ("nas", "s3"):
        remote = cli.out("create", "--storage", profile); cli.run("put", remote, wheel, wheel.name)
        cli.run("exec", remote, "--", "python", "-m", "pip", "install", "--no-index", wheel.name)
        cli.run("exec", remote, "--", "bash", "-c", "printf persisted > result && mkdir assets && printf sample > assets/data && chmod 0550 assets")
        cli.run("sync", remote)
        if profile == "nas":
            shared.rename(directory / "unavailable")
            try: cli.run("stop", remote, expected=None)
            finally: (directory / "unavailable").rename(shared)
        else: cli.run("stop", remote, expected=None, env={"PATH": "/no-tools"})
        assert (bundle / "data/tasks" / remote / "workspace/result").read_text() == "persisted"
        cli.run("start", remote, expected=None); cli.run("sync", remote); cli.run("rm", remote); cli.run("start", "--storage", profile, remote)
        assert cli.run("exec", remote, "--", "cat", "result").stdout == "persisted" and cli.out("exec", remote, "--", "stat", "-c", "%a", "assets") == "550"
        cli.run("exec", remote, "--", ".venv/bin/python", "-c", "import offline_demo; assert offline_demo.value==42"); cli.run("stop", remote)
        if profile == "nas":
            snap = shared / f"{remote}.tar.gz"; intact = snap.read_bytes(); snap.write_bytes(intact[:-8])
            try: cli.run("start", remote, expected=None); assert (bundle / "data/tasks" / remote / "workspace/result").read_text() == "persisted"
            finally: snap.write_bytes(intact)
        cli.run("start", remote)
        print("PASS", profile, "snapshot, interrupted upload, retry, restore with venv", flush=True)
    assert cli.out("list").startswith("[")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="basalt release test ") as temp:
        directory = Path(temp).resolve()
        with local_s3(directory / "s3-objects") as port: test(directory, port)
