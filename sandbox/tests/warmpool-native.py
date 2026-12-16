#!/usr/bin/env python3
"""Measure ready-to-use claims against cold claims on a real macOS sandbox worker."""
import argparse
import contextlib
import hashlib
import json
import math
import os
from pathlib import Path
import runpy
import secrets
import subprocess
import tempfile
import time
import urllib.error
import urllib.parse

from cluster_capacity import API, until

lab = runpy.run_path(str(Path(__file__).with_name("cluster-lima.py")))


def main():
    p = argparse.ArgumentParser()
    p.add_argument("binary", type=Path)
    p.add_argument("bundle", type=Path)
    p.add_argument("--samples", type=int, default=5)
    args = p.parse_args()
    if args.samples < 1:
        p.error("samples must be positive")
    binary = args.binary.resolve()
    subprocess.run(["local-pg", "guard", "basalt-sandbox"], check=True)
    dsn = subprocess.check_output(["sh", "-ec",
        'eval "$(local-pg env basalt-sandbox --target host --format shell)"; printf %s "$LOCAL_PG_DSN"'], text=True)
    schema = "lksb_claim_test_" + secrets.token_hex(8)
    config = urllib.parse.urlsplit(dsn)
    scoped = urllib.parse.urlunsplit(config._replace(query=urllib.parse.urlencode(
        dict(urllib.parse.parse_qsl(config.query), search_path=schema))))
    db_env = {**os.environ, "PGHOST":config.hostname, "PGPORT":str(config.port),
              "PGDATABASE":urllib.parse.unquote(config.path.lstrip("/")), "PGUSER":urllib.parse.unquote(config.username),
              "PGPASSWORD":urllib.parse.unquote(config.password), "PGOPTIONS":"-c search_path="+schema}
    def sql(statement):
        return subprocess.check_output(["psql", "-XqtA", "-v", "ON_ERROR_STOP=1", "-c", statement],
                                       env=db_env, text=True).strip()
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="basalt-warm-bench-") as tmp, contextlib.ExitStack() as stack:
        d = Path(tmp)
        sql("CREATE SCHEMA " + schema)
        stack.callback(sql, "DROP SCHEMA " + schema + " CASCADE")
        subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
                        "-days", "1", "-keyout", d/"ca.key", "-out", d/"ca.pem", "-subj", "/CN=claims"],
                       stderr=subprocess.DEVNULL, check=True)
        lab["issue"](d, "basalt-server", ",IP:127.0.0.1")
        port = lab["port"]()
        name, worker = lab["start_native"](stack, d, binary, args.bundle, port, cpus=3, memory=2304)
        spec = {"driver":"native", "storage":"local", "cpus":1, "memory_mib":768}
        template = {"version":"bench-1", "ttl_seconds":180, "spec":spec}
        token = secrets.token_urlsafe(32)
        settings = {
            "tls":{"cert":str(d/"basalt-server.pem"), "key":str(d/"basalt-server.key"), "ca":str(d/"ca.pem")},
            "listen":f"127.0.0.1:{port}", "workers":{name:worker},
            "limits":{"per_user":3, "per_tenant":3, "idle_seconds":-1},
            "credentials":{hashlib.sha256(token.encode()).hexdigest():
                           {"tenant":"test","owner":"bench","permissions":["manage","execute","read","nodes"]}},
            "templates":{"cold":template, "warm":template}, "warm_pools":{"bench":{"template":"warm","replicas":1}}}
        cfg = d/"controller.json"
        cfg.write_text(json.dumps(settings))
        log = stack.enter_context((d/"controller.log").open("w+"))
        process = subprocess.Popen([binary,"server","--config",cfg],stdout=log,stderr=log,
                                   env={**os.environ, "BASALT_DATABASE_URL":scoped})
        stack.callback(lab["stop_process"], process)
        api = API("https://"+settings["listen"],d/"ca.pem",token)
        def ready():
            if process.poll() is not None:
                raise RuntimeError("controller exited")
            try:
                return api.request("GET", "/v1/nodes")
            except urllib.error.URLError:
                return None
        try:
            until(ready, 40)
            for kind in ("cold", "warm"):
                samples = []
                for _ in range(args.samples):
                    if kind == "warm":
                        until(lambda: sql("SELECT count(*) FROM lksb_warm_members m JOIN lksb_tasks t "
                                          "ON t.id=m.sandbox_id WHERE t.state='running' AND NOT t.deleting")=="1", 40)
                    start = time.perf_counter()
                    task = api.request("POST", "/v1/sandboxclaims", {"template":kind}, secrets.token_hex(12),
                                       expected=200 if kind=="warm" else 202)
                    accepted = time.perf_counter()
                    sid = task["id"]
                    if task["state"] != "running":
                        deadline = accepted + 40
                        while time.perf_counter() < deadline:
                            if api.request("GET","/v1/sandboxes/"+sid)["state"] == "running":
                                break
                            time.sleep(.02)
                        else:
                            raise TimeoutError("cold sandbox did not become ready")
                    ready_time = time.perf_counter()
                    result = api.request("POST", "/v1/sandboxes/"+sid+"/call",
                                         {"op":"exec","args":["/bin/sh","-c","printf ready"]})
                    finish = time.perf_counter()
                    assert result["exit_code"] == 0 and result["stdout"] == "ready", result
                    samples.append((accepted-start, ready_time-start, finish-ready_time, finish-start))
                    api.request("DELETE","/v1/sandboxclaims/"+sid,expected=202)
                    api.task(sid,"deleted")
                metrics = {}
                for label, vals in zip(["post_ms","ready_ms","exec_ms","first_exec_from_post_ms"],zip(*samples)):
                    ms = sorted(v*1000 for v in vals)
                    metrics[label] = {f"p{int(q*100)}":round(ms[math.ceil(q*len(ms))-1],1) for q in (.5,.95)}
                print(json.dumps({"kind":kind, "samples":args.samples, **metrics}), flush=True)
        except BaseException:
            log.flush()
            print((d/"controller.log").read_text()[-3000:])
            print((d/"native.log").read_text()[-1500:])
            raise


if __name__ == "__main__":
    main()
