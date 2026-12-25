"""Measure public resume through an IPC round trip to the original Python process."""
import base64, json, statistics, time
from cluster_capacity import until
from harness import percentiles

RESIDENT = (
    "import hashlib, secrets, socket, tempfile\nsecret, h = secrets.token_bytes(32), tempfile.TemporaryFile()\n"
    "h.write(secrets.token_bytes(32)); h.flush()\n"
    "token = lambda: (h.seek(0), hashlib.sha256(secret + h.read()).hexdigest())[1]\n"
    "s = socket.socket(socket.AF_UNIX); s.bind('memory-probe.sock'); s.listen(); print(token(), flush=True)\n"
    "while True:\n  c, _ = s.accept()\n  with c: c.sendall((token() + ' ' + open('/proc/sys/kernel/random/uuid').read().strip()).encode())\n"
)
READ = "import socket\nwith socket.socket(socket.AF_UNIX) as s: s.connect('memory-probe.sock'); print(s.recv(128).decode())"


def exercise_snapshot(apis, tracked, profile, rounds, memory_mib, backend):
    alice, *others = apis
    sid = alice.create({"driver": "microvm", "kind": "session", "storage": profile, "cpus": 1, "memory_mib": memory_mib, "disk_gib": 2}, "memory-roundtrip")
    tracked.append((alice, sid)); alice.task(sid, "running"); root = "/v1/sandboxes/" + sid
    for outsider in others:
        for op in ("pause", "resume"): outsider.post(f"{root}/{op}", expected=404)
    pid = alice.post(root + "/processes", {"args": ["python3", "-u", "-c", RESIDENT], "timeout_seconds": 600}, expected=201)["process_id"]
    def ready():
        page = alice.get(f"{root}/processes/{pid}/output")
        data = b"".join(base64.b64decode(f["data"]) for f in page["frames"])
        if page["state"] == "exited": raise RuntimeError(data.decode(errors="replace"))
        return data.decode().strip() or None
    original, samples, uuids = until(ready, 30), [], set()
    for i in range(rounds):
        assert alice.post(root + "/pause")["state"] == "paused"
        begin = time.monotonic_ns(); restored = alice.post(root + "/resume")
        assert restored["state"] == "running" and restored["resume_mode"] == "memory", restored
        ready_ms = (time.monotonic_ns() - begin) / 1e6
        read = alice.exec(sid, ["python3", "-c", READ]); elapsed = (time.monotonic_ns() - begin) / 1e6
        assert read.get("exit_code", 0) == 0, read
        token, uid = read["stdout"].split(); assert token == original and uid not in uuids
        uuids.add(uid); samples.append(round(elapsed, 2))
        print(json.dumps({"round": i + 1, "resume_ready_ms": round(ready_ms, 2), "resume_to_python_ms": samples[-1]}), flush=True)
    p50 = statistics.median(samples)
    print(json.dumps({"rounds": rounds, "failures": 0, "backend": backend, "memory_mib": memory_mib, "p50_ms": p50, "p95_ms": percentiles(samples, (95,))["p95"]}), flush=True)
    if rounds >= 50 and p50 >= 150: raise AssertionError(f"resume P50 {p50} ms exceeds the 150 ms release gate")
