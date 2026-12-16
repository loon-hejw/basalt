#!/usr/bin/env python3
"""Measure Firecracker launch to guest health using disposable copies of two images."""
import argparse
import base64
import filecmp
import http.client
import io
import json
import math
import os
import shutil
import socket
import statistics
import subprocess
import tarfile
import tempfile
import time
from pathlib import Path


def post(path, route, request, timeout):
    return exchange(path, "POST", route, json.dumps(request).encode(), timeout, {"Content-Type": "application/json"})


def exchange(path, method, route, body, timeout, headers, incomplete=False, chunked=False):
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(timeout)
        sock.connect(str(path))
        sock.sendall(b"CONNECT 7000\n")
        with sock.makefile("rb") as stream:
            if not stream.readline().startswith(b"OK "):
                raise ConnectionError("guest is starting")
        extra = "".join(f"{key}: {value}\r\n" for key, value in headers.items())
        if chunked:
            head = f"{method} {route} HTTP/1.1\r\nHost: guest\r\n{extra}Transfer-Encoding: chunked\r\n\r\n"
            sock.sendall(head.encode() + f"{len(body):x}\r\n".encode() + body + b"\r\n0\r\n\r\n")
        else:
            size = len(body) + int(incomplete)
            head = f"{method} {route} HTTP/1.0\r\nHost: guest\r\n{extra}Content-Length: {size}\r\n\r\n"
            sock.sendall(head.encode() + body)
        if incomplete:
            sock.shutdown(socket.SHUT_WR)
        response = http.client.HTTPResponse(sock)
        response.begin()
        return response.status, response.read()


def call(path, request, timeout):
    status, body = post(path, "/call", request, timeout)
    result = json.loads(body)
    if status != 200 or result.get("error"):
        raise RuntimeError(result)
    return result


def check_cache_cleanup(sock):
    route = "/dependency-cache/v2/123456789abcdef012345678/pip"
    seq_header = "X-Basalt-Cache-Seq"
    headers = {"X-Basalt-Stage-Bytes": "1048576", seq_header: "1"}
    archive = io.BytesIO()
    with tarfile.open(fileobj=archive, mode="w:gz") as tar:
        data = b"basalt-dependencies-v1"
        marker = tarfile.TarInfo("runtime")
        marker.size = len(data)
        tar.addfile(marker, io.BytesIO(data))
    body = archive.getvalue()
    for method, payload, incomplete, expected in [
        ("PUT", b"invalid archive", False, 400),
        ("PUT", body[:10], True, 400),
        ("PUT", body, False, 204),
        ("PUT", body, False, 409),
        ("GET", b"", False, 200),
        ("DELETE", b"", False, 204),
        ("DELETE", b"", False, 204),
        ("GET", b"", False, 404),
    ]:
        try:
            status, result = exchange(sock, method, route, payload, 10, headers, incomplete)
        except (ConnectionError, http.client.RemoteDisconnected):
            if incomplete:
                continue
            raise
        if status != expected:
            raise RuntimeError((method, status, result))

    # A full small upload may already be buffered when its DELETE wins the gate.
    for method, seq, expected in [
        ("DELETE", None, 400), ("PUT", "0", 400), ("DELETE", "invalid", 400),
        ("DELETE", "2", 204), ("DELETE", "1", 204), ("PUT", "2", 410),
        ("GET", None, 404), ("PUT", "3", 204), ("GET", None, 200), ("DELETE", "3", 204),
    ]:
        request_headers = {"X-Basalt-Stage-Bytes": "1048576"}
        if seq is not None:
            request_headers[seq_header] = seq
        put = method == "PUT"
        status, result = exchange(sock, method, route, body if put else b"", 10, request_headers, chunked=put)
        if status != expected:
            raise RuntimeError((method, seq, status, result))


def check_stage_mount(sock, pwd):
    for target, expected in [("/cache", 400), ("/workspace", 200)]:
        status, body = post(sock, "/pipeline-stage", {"args": pwd, "workspace_at": target,
                            "working_dir": target}, 20)
        if status != expected:
            raise RuntimeError((target, status, body))
        if status == 200:
            frames = [json.loads(line) for line in body.splitlines()]
            stdout = b"".join(base64.b64decode(f["data"]) for f in frames if f["channel"] == "stdout")
            if frames[-1] != {"channel": "exit"} or stdout.strip() != target.encode():
                raise RuntimeError((target, frames))


def check_preview(sock, image):
    port = 18080
    headers = {"X-Basalt-Preview-Path": "/phase2-preview.txt"}
    status, _ = exchange(sock, "HEAD", "/preview", b"", 5, {})
    assert status == 204, status
    assert call(sock, {"op": "process_capabilities"}, 5)["stdout"] == "process-v1"
    assert exchange(sock, "GET", f"/preview/{port}", b"", 5, headers)[0] == 403
    cfg = {"policy": {"version": 1, "network": "none", "allow_preview_ports": [port]}}
    call(sock, {"op": "configure_policy_v1", "data": base64.b64encode(json.dumps(cfg).encode()).decode()}, 5)
    for denied in [3128, port + 1]:
        assert exchange(sock, "GET", f"/preview/{denied}", b"", 5, headers)[0] == 403
    serve = (["/bin/busybox", "sh", "-ec", "echo workspace-preview > /workspace/phase2-preview.txt; "
              f"exec /bin/busybox httpd -f -p 127.0.0.1:{port} -h /workspace"] if image else
             ["python3", "-c", "import http.server, os; os.chdir('/workspace'); "
              "open('phase2-preview.txt','w').write('workspace-preview'); "
              f"http.server.HTTPServer(('127.0.0.1',{port}),http.server.SimpleHTTPRequestHandler).serve_forever()"])
    result = call(sock, {"op": "process_start", "args": serve}, 5)
    pid = json.loads(base64.b64decode(result["data"]))["process_id"]
    try:
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            status, body = exchange(sock, "GET", f"/preview/{port}", b"", 5, headers)
            if status == 200 and body.strip() == b"workspace-preview":
                break
            time.sleep(.05)
        else:
            raise RuntimeError(("guest preview", status, body))
    finally:
        call(sock, {"op": "process_signal", "process_id": pid, "signal": "TERM"}, 5)


def check_processes(sock, image):
    capability = call(sock, {"op": "process_capabilities"}, 3)
    assert capability["stdout"] == "process-v1"

    def control(op, **fields):
        result = call(sock, {"op": "process_" + op, **fields}, 5)
        return json.loads(base64.b64decode(result["data"]))

    shell = ["/bin/busybox", "sh", "-ec"] if image else ["/bin/sh", "-ec"]
    stty = "/bin/busybox stty" if image else "stty"
    tty = control("start", args=shell + [
        f'{stty} size; read -r line; printf "received=%s " "$line"; {stty} size; exit 17'],
        pty=True, rows=20, cols=61)["process_id"]

    def read_until(key, offset, marker, exited=False):
        output = bytearray()
        deadline = time.monotonic() + 6
        while time.monotonic() < deadline:
            page = control("read", process_id=key, offset=offset)
            for frame in page["frames"]:
                assert frame["offset"] == offset
                raw = base64.b64decode(frame["data"])
                output.extend(raw)
                offset += len(raw)
            if marker in output and (not exited or page["state"] == "exited"):
                return page
            if page["state"] == "exited":
                raise RuntimeError((page, output))
            time.sleep(0.02)
        raise TimeoutError((marker, output))

    first = read_until(tty, 0, b"20 61")
    control("resize", process_id=tty, rows=31, cols=92)
    control("input", process_id=tty, data=base64.b64encode(b"reconnect\n").decode())
    end = read_until(tty, first["next"], b"received=reconnect 31 92", True)
    assert end["exit_code"] == 17 and len({frame["channel"] for frame in end["frames"]} - {"pty"}) == 0
    command = "/bin/busybox " if image else ""
    for _ in range(5):
        early = control("start", args=shell + [f"exec {command}sleep 60"])["process_id"]
        control("signal", process_id=early, signal="TERM")
        assert read_until(early, 0, b"", True)["exit_code"] == 143
    long = control("start", args=shell + [f'echo ready; {command}sleep 60'])["process_id"]
    read_until(long, 0, b"ready")
    status, _ = exchange(sock, "GET", "/project-files", b"", 3, {})
    assert status == 409
    assert long in [p["process_id"] for p in control("list")]
    control("signal", process_id=long, signal="TERM")
    assert read_until(long, 0, b"ready", True)["exit_code"] == 143
    flood = control("start", args=shell + [f'{command}dd if=/dev/zero bs=65536 count=70 2>/dev/null'])["process_id"]
    deadline = time.monotonic() + 8
    while time.monotonic() < deadline:
        page = control("read", process_id=flood, offset=0)
        if page["state"] == "exited":
            assert page["truncated"] and page["earliest"] == (70 - 64) * 65536
            assert page["next"] - page["earliest"] <= 65536
            return
        time.sleep(0.02)
    raise TimeoutError("process output did not finish")


def measure(args, template, pid1):
    with tempfile.TemporaryDirectory(dir=args.tmpdir, prefix="fc-boot-") as name:
        directory = Path(name)
        disk = directory / "root.ext4"
        subprocess.run(["cp", "--sparse=always", "--reflink=auto", "--", template, disk], check=True)
        disk.chmod(0o600)
        if pid1 and args.guest_binary:
            staged = directory / "candidate-guest"
            shutil.copyfile(args.guest_binary, staged)
            target = "/usr/local/bin/basalt-guest"
            for command in (f"rm {target}", f"write candidate-guest {target}", f"sif {target} mode 0100755",
                            f"dump {target} guest-check"):
                subprocess.run(["debugfs", "-w", "-R", command, "root.ext4"], cwd=directory,
                               check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
            if not filecmp.cmp(staged, directory / "guest-check", shallow=False):
                raise RuntimeError("guest binary was not installed in the disposable disk")

        capacity = args.disk_gib << 30
        if disk.stat().st_size > capacity:
            raise ValueError("template exceeds --disk-gib")
        with disk.open("r+b") as image:
            image.truncate(capacity)
        subprocess.run(["resize2fs", "-f", disk], check=True, stdout=subprocess.DEVNULL)
        sock = directory / "guest.sock"
        boot_args = "console=ttyS0 reboot=k panic=1 pci=off quiet random.trust_cpu=on"
        if os.uname().machine == "aarch64":
            boot_args = "keep_bootcon " + boot_args.replace("ttyS0", "ttyAMA0")
        if pid1:
            boot_args += " init=/usr/local/bin/basalt-guest"
        config = {"boot-source": {"kernel_image_path": str(args.kernel.resolve()), "boot_args": boot_args},
                  "machine-config": {"vcpu_count": 1, "mem_size_mib": 256},
                  "drives": [{"drive_id": "rootfs", "path_on_host": str(disk), "is_root_device": True,
                              "is_read_only": False, "cache_type": "Writeback"}],
                  "vsock": {"guest_cid": 3, "uds_path": str(sock)}}
        if args.workload_image and pid1:
            config["boot-source"]["boot_args"] += " basalt.writable-root=1 basalt.cache=vdc"
            config["drives"].append({"drive_id": "workload", "path_on_host": str(args.workload_image.resolve()),
                                     "is_root_device": False, "is_read_only": True})
            scratch = directory / "cache.ext4"
            with scratch.open("wb") as out:
                out.truncate(64 << 20)
            subprocess.run(["mkfs.ext4", "-q", "-F", scratch], check=True)
            config["drives"].append({"drive_id": "dependencies", "path_on_host": str(scratch),
                                     "is_root_device": False, "is_read_only": False})
        config_file = directory / "vm.json"
        config_file.write_text(json.dumps(config))
        samples = []
        boots = max(args.iterations, 2) if args.clone_after_stop else args.iterations
        for iteration in range(boots):
            sock.unlink(missing_ok=True)
            with tempfile.TemporaryFile() as console:
                started = time.monotonic()
                with subprocess.Popen([args.firecracker, "--no-api", "--config-file", config_file],
                                      stdin=subprocess.DEVNULL, stdout=console, stderr=console) as vm:
                    try:
                        while True:
                            try:
                                health = call(sock, {"op": "health"}, 0.15)
                                break
                            except (OSError, http.client.HTTPException):
                                if vm.poll() is not None or time.monotonic() - started > 120:
                                    console.seek(0)
                                    raise RuntimeError(console.read()[-4096:].decode(errors="replace"))
                                time.sleep(0.01)
                        if iteration < args.iterations:
                            samples.append(round((time.monotonic() - started) * 1000, 1))
                        if pid1:
                            if args.processes and iteration == 0:
                                check_processes(sock, args.workload_image)
                            if args.preview and iteration == 0:
                                check_preview(sock, args.workload_image)
                            program = """from pathlib import Path as P
import os, sys, time
assert os.getuid() == 1000
assert os.getpid() == 1
assert P('/sys/fs/cgroup/cgroup.controllers').is_file()
assert int(P('/sys/class/net/lo/flags').read_text(), 16) & 1
marker = P("/workspace/.boot-test")
if int(sys.argv[1]) == 0:
    marker.write_text("persisted")
else:
    assert marker.read_text() == "persisted"
child = os.fork()
if child == 0:
    os._exit(0)
assert os.waitpid(child, 0)[1] == 0
"""
                            args_exec = ["python3", "-c", program, str(iteration)]
                            if args.workload_image:
                                assert health["stdout"] == "ready:oci:rw"
                                check_cache_cleanup(sock)
                                shell = "echo sealed > /draft/marker" if iteration == 0 else 'read value < /draft/marker && test "$value" = sealed'
                                args_exec = ["/bin/busybox", "sh", "-ec", shell]
                            result = call(sock, {"op": "exec", "args": args_exec}, 20)
                            if result["exit_code"]:
                                raise RuntimeError(result)
                            check_stage_mount(sock, ["/bin/busybox", "pwd"] if args.workload_image else ["/bin/pwd"])
                        receipt = call(sock, {"op": "shutdown"}, 30)
                        if pid1 and receipt.get("stdout") != "sealed":
                            raise RuntimeError("missing sealed disk receipt")
                        if vm.wait(timeout=30) != 0:
                            raise RuntimeError("VM did not shut down cleanly")
                    finally:
                        if vm.poll() is None:
                            vm.kill()
            if iteration == 0 and args.clone_after_stop:
                clone = directory / "child.ext4"
                subprocess.run(["cp", "--reflink=auto", "--sparse=always", disk, clone], check=True)
                config["drives"][0]["path_on_host"] = str(clone)
                config_file.write_text(json.dumps(config))
        print(json.dumps({"template": str(template), "samples_ms": samples,
                          "median_ms": statistics.median(samples),
                          "p95_ms": sorted(samples)[math.ceil(len(samples) * 0.95) - 1]}), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--kernel", type=Path, required=True)
    parser.add_argument("--candidate", type=Path, required=True)
    parser.add_argument("--guest-binary", type=Path, help="install this static guest in the disposable candidate disk")
    parser.add_argument("--workload-image", type=Path, help="OCI test drive containing /bin/busybox and a writable /draft directory")
    parser.add_argument("--clone-after-stop", action="store_true", help="boot a fresh copy of the sealed disk on the second iteration")
    parser.add_argument("--processes", action="store_true", help="verify asynchronous processes and PTY using a process-v1 guest")
    parser.add_argument("--baseline", type=Path)
    parser.add_argument("--preview", action="store_true", help="verify the guest vsock application preview and its port policy")
    parser.add_argument("--iterations", type=int, default=5)
    parser.add_argument("--disk-gib", type=int, default=2)
    parser.add_argument("--firecracker", default="firecracker")
    parser.add_argument("--tmpdir", type=Path)
    args = parser.parse_args()
    if args.iterations <= 0:
        parser.error("--iterations must be positive")
    measure(args, args.candidate, True)
    if args.baseline:
        measure(args, args.baseline, False)


if __name__ == "__main__":
    main()
