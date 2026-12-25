#!/usr/bin/env python3
"""Measure ready-to-use claims against cold claims on a real macOS sandbox worker."""
import argparse, contextlib, hashlib, json, os, secrets, tempfile, time
from pathlib import Path
from cluster_capacity import until
from harness import TempPKI, ephemeral_pg, free_port, percentiles, start_controller, start_native_worker


def main():
    p = argparse.ArgumentParser(); p.add_argument("binary", type=Path); p.add_argument("bundle", type=Path); p.add_argument("--samples", type=int, default=5)
    a = p.parse_args()
    if a.samples < 1: p.error("samples must be positive")
    binary = a.binary.resolve(); os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="basalt-warm-bench-") as tmp, contextlib.ExitStack() as stack:
        d = Path(tmp); dsn, _, _, sql = ephemeral_pg(stack, "lksb_claim_test_")
        pki = TempPKI(d, cn="claims"); pki.issue("basalt-server", ",IP:127.0.0.1"); port = free_port()
        name, worker = start_native_worker(stack, pki, d, binary, a.bundle, port, cpus=3, memory=2304)
        template = {"version": "bench-1", "ttl_seconds": 180, "spec": {"driver": "native", "storage": "local", "cpus": 1, "memory_mib": 768}}
        token = secrets.token_urlsafe(32)
        settings = {"tls": pki.tls_dict("basalt-server"), "listen": f"127.0.0.1:{port}", "workers": {name: worker},
                    "limits": {"per_user": 3, "per_tenant": 3, "idle_seconds": -1},
                    "credentials": {hashlib.sha256(token.encode()).hexdigest(): {"tenant": "test", "owner": "bench", "permissions": ["manage", "execute", "read", "nodes"]}},
                    "templates": {"cold": template, "warm": template}, "warm_pools": {"bench": {"template": "warm", "replicas": 1}}}
        _, [api], log = start_controller(stack, pki, d, binary, settings, dsn, [token], log_name="controller.log")
        try:
            for kind in ("cold", "warm"):
                samples = []
                for _ in range(a.samples):
                    if kind == "warm":
                        until(lambda: sql("SELECT count(*) FROM lksb_warm_members m JOIN lksb_tasks t ON t.id=m.sandbox_id WHERE t.state='running' AND NOT t.deleting") == "1", 40)
                    start = time.perf_counter()
                    task = api.post("/v1/sandboxclaims", {"template": kind}, secrets.token_hex(12), expected=200 if kind == "warm" else 202)
                    accepted, sid = time.perf_counter(), task["id"]
                    if task["state"] != "running": until(lambda: api.get("/v1/sandboxes/" + sid)["state"] == "running", 40, 0.02)
                    ready_time = time.perf_counter(); res = api.exec(sid, ["/bin/sh", "-c", "printf ready"]); finish = time.perf_counter()
                    assert res["exit_code"] == 0 and res["stdout"] == "ready", res
                    samples.append((accepted - start, ready_time - start, finish - ready_time, finish - start))
                    api.delete("/v1/sandboxclaims/" + sid); api.task(sid, "deleted")
                metrics = {label: percentiles([v * 1000 for v in vals], ndigits=1) for label, vals in zip(["post_ms", "ready_ms", "exec_ms", "first_exec_from_post_ms"], zip(*samples))}
                print(json.dumps({"kind": kind, "samples": a.samples, **metrics}), flush=True)
        except BaseException:
            log.flush(); print((d / "controller.log").read_text()[-3000:]); print((d / "native.log").read_text()[-1500:]); raise


if __name__ == "__main__": main()
