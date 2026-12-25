#!/usr/bin/env python3
"""Measure Firecracker launch to guest health using disposable copies of two images."""
import argparse, base64, http.client, io, json, os, socket, statistics, subprocess, tarfile, tempfile, time
from pathlib import Path
from cluster_capacity import until
from harness import inject_guest_ext4, percentiles


def exchange(path, method, route, body, timeout, headers, incomplete=False, chunked=False):
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(timeout); sock.connect(str(path)); sock.sendall(b"CONNECT 7000\n")
        with sock.makefile("rb") as s:
            if not s.readline().startswith(b"OK "): raise ConnectionError("guest is starting")
        extra = "".join(f"{k}: {v}\r\n" for k, v in headers.items())
        if chunked:
            sock.sendall(f"{method} {route} HTTP/1.1\r\nHost: guest\r\n{extra}Transfer-Encoding: chunked\r\n\r\n{len(body):x}\r\n".encode() + body + b"\r\n0\r\n\r\n")
        else:
            sock.sendall(f"{method} {route} HTTP/1.0\r\nHost: guest\r\n{extra}Content-Length: {len(body) + int(incomplete)}\r\n\r\n".encode() + body)
        if incomplete: sock.shutdown(socket.SHUT_WR)
        resp = http.client.HTTPResponse(sock); resp.begin()
        return resp.status, resp.read()


post = lambda path, route, req, timeout: exchange(path, "POST", route, json.dumps(req).encode(), timeout, {"Content-Type": "application/json"})


def call(path, req, timeout):
    status, body = post(path, "/call", req, timeout)
    res = json.loads(body)
    if status != 200 or res.get("error"): raise RuntimeError(res)
    return res


def check_cache_cleanup(sock):
    route, seq_h, archive = "/dependency-cache/v2/123456789abcdef012345678/pip", "X-Basalt-Cache-Seq", io.BytesIO()
    headers = {"X-Basalt-Stage-Bytes": "1048576", seq_h: "1"}
    with tarfile.open(fileobj=archive, mode="w:gz") as tar:
        data = b"basalt-dependencies-v1"; ti = tarfile.TarInfo("runtime"); ti.size = len(data); tar.addfile(ti, io.BytesIO(data))
    body = archive.getvalue()
    for method, payload, inc, exp in [("PUT", b"invalid archive", False, 400), ("PUT", body[:10], True, 400), ("PUT", body, False, 204),
                                      ("PUT", body, False, 409), ("GET", b"", False, 200), ("DELETE", b"", False, 204), ("DELETE", b"", False, 204), ("GET", b"", False, 404)]:
        try: status, res = exchange(sock, method, route, payload, 10, headers, inc)
        except (ConnectionError, http.client.RemoteDisconnected):
            if inc: continue
            raise
        if status != exp: raise RuntimeError((method, status, res))
    for method, seq, exp in [("DELETE", None, 400), ("PUT", "0", 400), ("DELETE", "invalid", 400), ("DELETE", "2", 204), ("DELETE", "1", 204),
                             ("PUT", "2", 410), ("GET", None, 404), ("PUT", "3", 204), ("GET", None, 200), ("DELETE", "3", 204)]:
        put = method == "PUT"
        status, res = exchange(sock, method, route, body if put else b"", 10, {"X-Basalt-Stage-Bytes": "1048576", **({seq_h: seq} if seq is not None else {})}, chunked=put)
        if status != exp: raise RuntimeError((method, seq, status, res))


def check_stage_mount(sock, pwd):
    for target, exp in [("/cache", 400), ("/workspace", 200)]:
        status, body = post(sock, "/pipeline-stage", {"args": pwd, "workspace_at": target, "working_dir": target}, 20)
        if status != exp: raise RuntimeError((target, status, body))
        if status == 200:
            frames = [json.loads(l) for l in body.splitlines()]
            if frames[-1] != {"channel": "exit"} or b"".join(base64.b64decode(f["data"]) for f in frames if f["channel"] == "stdout").strip() != target.encode():
                raise RuntimeError((target, frames))


def check_preview(sock, image):
    port, headers = 18080, {"X-Basalt-Preview-Path": "/phase2-preview.txt"}
    assert exchange(sock, "HEAD", "/preview", b"", 5, {})[0] == 204 and call(sock, {"op": "process_capabilities"}, 5)["stdout"] == "process-v1"
    assert exchange(sock, "GET", f"/preview/{port}", b"", 5, headers)[0] == 403
    cfg = {"policy": {"version": 1, "network": "none", "allow_preview_ports": [port]}}
    call(sock, {"op": "configure_policy_v1", "data": base64.b64encode(json.dumps(cfg).encode()).decode()}, 5)
    for denied in (3128, port + 1): assert exchange(sock, "GET", f"/preview/{denied}", b"", 5, headers)[0] == 403
    serve = (["/bin/busybox", "sh", "-ec", f"echo workspace-preview > /workspace/phase2-preview.txt; exec /bin/busybox httpd -f -p 127.0.0.1:{port} -h /workspace"]
             if image else ["python3", "-c", "import http.server, os; os.chdir('/workspace'); open('phase2-preview.txt','w').write('workspace-preview'); "
                            f"http.server.HTTPServer(('127.0.0.1',{port}),http.server.SimpleHTTPRequestHandler).serve_forever()"])
    pid = json.loads(base64.b64decode(call(sock, {"op": "process_start", "args": serve}, 5)["data"]))["process_id"]
    try: until(lambda: (r := exchange(sock, "GET", f"/preview/{port}", b"", 5, headers))[0] == 200 and r[1].strip() == b"workspace-preview", 10, 0.05)
    finally: call(sock, {"op": "process_signal", "process_id": pid, "signal": "TERM"}, 5)


def check_processes(sock, image):
    assert call(sock, {"op": "process_capabilities"}, 3)["stdout"] == "process-v1"
    control = lambda op, **f: json.loads(base64.b64decode(call(sock, {"op": "process_" + op, **f}, 5)["data"]))
    shell, stty = (["/bin/busybox", "sh", "-ec"], "/bin/busybox stty") if image else (["/bin/sh", "-ec"], "stty")
    tty = control("start", args=[*shell, f'{stty} size; read -r line; printf "received=%s " "$line"; {stty} size; exit 17'], pty=True, rows=20, cols=61)["process_id"]
    def read_until(key, offset, marker, exited=False):
        output = bytearray()
        def step():
            nonlocal offset
            page = control("read", process_id=key, offset=offset)
            for f in page["frames"]:
                assert f["offset"] == offset; raw = base64.b64decode(f["data"]); output.extend(raw); offset += len(raw)
            if marker in output and (not exited or page["state"] == "exited"): return page
            if page["state"] == "exited": raise RuntimeError((page, output))
        return until(step, 6, 0.02)
    first = read_until(tty, 0, b"20 61")
    control("resize", process_id=tty, rows=31, cols=92); control("input", process_id=tty, data=base64.b64encode(b"reconnect\n").decode())
    end = read_until(tty, first["next"], b"received=reconnect 31 92", True)
    assert end["exit_code"] == 17 and not ({f["channel"] for f in end["frames"]} - {"pty"})
    cmd = "/bin/busybox " if image else ""
    for _ in range(5):
        early = control("start", args=[*shell, f"exec {cmd}sleep 60"])["process_id"]
        control("signal", process_id=early, signal="TERM"); assert read_until(early, 0, b"", True)["exit_code"] == 143
    long = control("start", args=[*shell, f"echo ready; {cmd}sleep 60"])["process_id"]
    read_until(long, 0, b"ready")
    assert exchange(sock, "GET", "/project-files", b"", 3, {})[0] == 409 and long in [p["process_id"] for p in control("list")]
    control("signal", process_id=long, signal="TERM"); assert read_until(long, 0, b"ready", True)["exit_code"] == 143
    flood = control("start", args=[*shell, f"{cmd}dd if=/dev/zero bs=65536 count=70 2>/dev/null"])["process_id"]
    page = until(lambda: (p := control("read", process_id=flood, offset=0)) if p["state"] == "exited" else None, 8, 0.02)
    assert page["truncated"] and page["earliest"] == (70 - 64) * 65536 and page["next"] - page["earliest"] <= 65536


def measure(args, template, pid1):
    with tempfile.TemporaryDirectory(dir=args.tmpdir, prefix="fc-boot-") as name:
        directory, disk = Path(name), Path(name) / "root.ext4"
        subprocess.run(["cp", "--sparse=always", "--reflink=auto", "--", template, disk], check=True); disk.chmod(0o600)
        if pid1 and args.guest_binary: inject_guest_ext4(disk, args.guest_binary, verify=True)
        if disk.stat().st_size > (cap := args.disk_gib << 30): raise ValueError("template exceeds --disk-gib")
        with disk.open("r+b") as img: img.truncate(cap)
        subprocess.run(["resize2fs", "-f", disk], check=True, stdout=subprocess.DEVNULL)
        sock = directory / "guest.sock"
        boot_args = "console=ttyS0 reboot=k panic=1 pci=off quiet random.trust_cpu=on"
        if os.uname().machine == "aarch64": boot_args = "keep_bootcon " + boot_args.replace("ttyS0", "ttyAMA0")
        if pid1: boot_args += " init=/usr/local/bin/basalt-guest"
        config = {"boot-source": {"kernel_image_path": str(args.kernel.resolve()), "boot_args": boot_args},
                  "machine-config": {"vcpu_count": 1, "mem_size_mib": 256},
                  "drives": [{"drive_id": "rootfs", "path_on_host": str(disk), "is_root_device": True, "is_read_only": False, "cache_type": "Writeback"}],
                  "vsock": {"guest_cid": 3, "uds_path": str(sock)}}
        if args.workload_image and pid1:
            config["boot-source"]["boot_args"] += " basalt.writable-root=1 basalt.cache=vdc"
            scratch = directory / "cache.ext4"
            with scratch.open("wb") as out: out.truncate(64 << 20)
            subprocess.run(["mkfs.ext4", "-q", "-F", scratch], check=True)
            config["drives"] += [{"drive_id": "workload", "path_on_host": str(args.workload_image.resolve()), "is_root_device": False, "is_read_only": True},
                                 {"drive_id": "dependencies", "path_on_host": str(scratch), "is_root_device": False, "is_read_only": False}]
        config_file = directory / "vm.json"; config_file.write_text(json.dumps(config))
        samples, boots = [], max(args.iterations, 2) if args.clone_after_stop else args.iterations
        for i in range(boots):
            sock.unlink(missing_ok=True)
            with tempfile.TemporaryFile() as console:
                started = time.monotonic()
                with subprocess.Popen([args.firecracker, "--no-api", "--config-file", config_file], stdin=subprocess.DEVNULL, stdout=console, stderr=console) as vm:
                    try:
                        while True:
                            try: health = call(sock, {"op": "health"}, 0.15); break
                            except (OSError, http.client.HTTPException):
                                if vm.poll() is not None or time.monotonic() - started > 120:
                                    console.seek(0); raise RuntimeError(console.read()[-4096:].decode(errors="replace"))
                                time.sleep(0.01)
                        if i < args.iterations: samples.append(round((time.monotonic() - started) * 1000, 1))
                        if pid1:
                            if args.processes and i == 0: check_processes(sock, args.workload_image)
                            if args.preview and i == 0: check_preview(sock, args.workload_image)
                            program = ("from pathlib import Path as P; import os, sys\nassert os.getuid()==1000 and os.getpid()==1 "
                                       "and P('/sys/fs/cgroup/cgroup.controllers').is_file() and (int(P('/sys/class/net/lo/flags').read_text(),16)&1)\n"
                                       "m=P('/workspace/.boot-test')\nif int(sys.argv[1])==0: m.write_text('persisted')\nelse: assert m.read_text()=='persisted'\n"
                                       "c=os.fork()\nif c==0: os._exit(0)\nassert os.waitpid(c,0)[1]==0\n")
                            if args.workload_image:
                                assert health["stdout"] == "ready:oci:rw"; check_cache_cleanup(sock)
                                args_exec = ["/bin/busybox", "sh", "-ec", "echo sealed > /draft/marker" if i == 0 else 'read value < /draft/marker && test "$value" = sealed']
                            else: args_exec = ["python3", "-c", program, str(i)]
                            if (res := call(sock, {"op": "exec", "args": args_exec}, 20))["exit_code"]: raise RuntimeError(res)
                            check_stage_mount(sock, ["/bin/busybox", "pwd"] if args.workload_image else ["/bin/pwd"])
                        if pid1 and call(sock, {"op": "shutdown"}, 30).get("stdout") != "sealed": raise RuntimeError("missing sealed disk receipt")
                        if vm.wait(timeout=30) != 0: raise RuntimeError("VM did not shut down cleanly")
                    finally:
                        if vm.poll() is None: vm.kill()
            if i == 0 and args.clone_after_stop:
                clone = directory / "child.ext4"; subprocess.run(["cp", "--reflink=auto", "--sparse=always", disk, clone], check=True)
                config["drives"][0]["path_on_host"] = str(clone); config_file.write_text(json.dumps(config))
        print(json.dumps({"template": str(template), "samples_ms": samples, "median_ms": statistics.median(samples),
                          "p95_ms": percentiles(samples, (95,), ndigits=1)["p95"]}), flush=True)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    for f, kw in [("--kernel", {"type": Path, "required": True}), ("--candidate", {"type": Path, "required": True}), ("--guest-binary", {"type": Path}),
                  ("--workload-image", {"type": Path}), ("--clone-after-stop", {"action": "store_true"}), ("--processes", {"action": "store_true"}),
                  ("--baseline", {"type": Path}), ("--preview", {"action": "store_true"}), ("--iterations", {"type": int, "default": 5}),
                  ("--disk-gib", {"type": int, "default": 2}), ("--firecracker", {"default": "firecracker"}), ("--tmpdir", {"type": Path})]:
        p.add_argument(f, **kw)
    a = p.parse_args()
    if a.iterations <= 0: p.error("--iterations must be positive")
    measure(a, a.candidate, True)
    if a.baseline: measure(a, a.baseline, False)
