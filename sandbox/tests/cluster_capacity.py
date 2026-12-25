#!/usr/bin/env python3
"""Measure simultaneous VM admission and burst readiness through the deployed HTTPS API."""
import argparse, concurrent.futures, datetime, json, math, os, secrets, ssl, time, urllib.error, urllib.request


class APIError(RuntimeError):
    def __init__(self, status, message):
        super().__init__(message); self.status = status


def until(check, seconds=240, interval=0.5):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if value := check(): return value
        time.sleep(interval)
    raise TimeoutError(f"timed out waiting for {getattr(check, '__name__', 'predicate')}")


class API:
    def __init__(self, url, ca, token):
        self.url, self.token, self.ssl = url, token, ssl.create_default_context(cafile=str(ca))

    def request(self, method, path, body=None, key=None, expected=200):
        headers = {"Authorization": "Bearer " + self.token, "Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
        if key: headers["Idempotency-Key"] = key
        req = urllib.request.Request(self.url + path, data=json.dumps(body).encode() if body is not None else None, method=method, headers=headers)
        try: response = urllib.request.urlopen(req, context=self.ssl, timeout=150)
        except urllib.error.HTTPError as exc:
            if exc.code == expected: return None
            raise APIError(exc.code, f"{method} {path}: {exc.read()[:500]}") from exc
        with response:
            assert response.status == expected, (response.status, expected)
            return json.load(response)

    def get(self, path, expected=200): return self.request("GET", path, expected=expected)
    def post(self, path, body=None, key=None, expected=200): return self.request("POST", path, body, key, expected)
    def delete(self, path, expected=202): return self.request("DELETE", path, expected=expected)
    def create(self, spec, key=None, expected=202): return self.post("/v1/sandboxes", spec, key, expected)["id"]
    def call(self, sid, body, expected=200): return self.post(f"/v1/sandboxes/{sid}/call", body, expected=expected)
    def exec(self, sid, args, **extra): return self.call(sid, {"op": "exec", "args": list(args), **extra})

    def task(self, task, state):
        def observed():
            t = self.get("/v1/sandboxes/" + task)
            if t["state"] in ("recovery", "failed") and t["state"] != state: raise RuntimeError(t)
            return t if t["state"] == state else None
        return until(observed)

    def mcp(self, task, method, params):
        resp = self.post(f"/v1/sandboxes/{task}/mcp", {"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
        if "error" in resp or resp["result"].get("isError"): raise RuntimeError(resp)
        return resp["result"]


def measurements(tasks):
    stamp = lambda t, k: datetime.datetime.strptime(t[k], "%Y-%m-%dT%H:%M:%S.%f%z" if "." in t[k] else "%Y-%m-%dT%H:%M:%S%z").timestamp()
    phases = {"queue_ms": [1000 * (stamp(t, "placed_at") - stamp(t, "queued_at")) for t in tasks], "disk_ms": [t["disk_ms"] for t in tasks],
              "guest_ready_ms": [t["boot_ms"] for t in tasks], "first_exec_ms": [1000 * (stamp(t, "first_exec_at") - stamp(t, "queued_at")) for t in tasks]}
    metrics = {"samples": len(tasks)}
    for phase, values in phases.items():
        ordered = sorted(values)
        for p in (50, 95): metrics[f"p{p}_{phase}"] = round(ordered[math.ceil(p / 100 * len(ordered)) - 1], 2)
    print(json.dumps(metrics), flush=True)


def sample(apis, concurrency, spec, window):
    if concurrency < 1 or window < 1: raise ValueError("concurrency and measurement window must be positive")
    tasks, burst = [], secrets.token_hex(12)
    def submit(i):
        api = apis[i % len(apis)]
        try: return api, api.create(spec, f"{burst}-{i}")
        except APIError as exc:
            if exc.status == 429: return None
            raise
    def first_command(item):
        api, sid = item
        if (first := api.exec(sid, ["sh", "-c", "exit 0"]))["exit_code"] or first.get("timed_out"): raise RuntimeError(first)
        cmd = ("import os,time,tempfile; b=os.urandom(4*1024*1024); f=tempfile.TemporaryFile(dir='.'); "
               "t=time.monotonic(); f.write(b); f.flush(); os.fsync(f.fileno()); print(round(4/(time.monotonic()-t),2))")
        if (res := api.exec(sid, ["python3", "-c", cmd]))["exit_code"] != 0: raise RuntimeError(res)
        return float(res["stdout"])

    with concurrent.futures.ThreadPoolExecutor(max_workers=min(concurrency, 64)) as pool:
        try:
            errors = []
            for f in concurrent.futures.as_completed([pool.submit(submit, i) for i in range(concurrency)]):
                try:
                    if item := f.result(): tasks.append(item)
                except Exception as exc: errors.append(exc)
            if errors: raise errors[0]
            end, launched = time.monotonic() + window, {}
            while True:
                current = [api.get(f"/v1/sandboxes/{sid}") for api, sid in tasks]
                for item, state in zip(tasks, current):
                    if state["state"] == "running" and item[1] not in launched: launched[item[1]] = pool.submit(first_command, item)
                if all(t["state"] not in ("starting", "queued") for t in current) or time.monotonic() >= end: break
                time.sleep(0.25)
            bandwidth = [job.result() for job in launched.values()]
            stats = [api.get(f"/v1/sandboxes/{sid}") for api, sid in tasks]
            result = {"requested": concurrency, "quota_or_queue_rejected": concurrency - len(tasks),
                      "simultaneously_running": sum(t["state"] == "running" for t in stats),
                      "pending": sum(t["state"] in ("queued", "starting") for t in stats), "guest_write_fsync_MiB_s": bandwidth}
            try: result["host_available_memory_mib"] = {n["id"]: n["host_available_memory_mib"] for n in apis[0].get("/v1/nodes")}
            except APIError as exc:
                if exc.status != 403: raise
            print(json.dumps(result), flush=True)
            if finished := [t for t in stats if t.get("first_exec_at")]: measurements(finished)
            return result
        finally:
            for api, sid in tasks: api.delete(f"/v1/sandboxes/{sid}")
            for api, sid in tasks: api.task(sid, "deleted")


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    for f, kw in [("--url", {"required": True}), ("--ca", {"required": True}), ("--storage", {"required": True}),
                  ("--levels", {"default": "1,2,4"}), ("--rounds", {"type": int, "default": 1}), ("--window", {"type": int, "default": 120}),
                  ("--cpus", {"type": int, "default": 2}), ("--memory-mib", {"type": int, "default": 2048}), ("--disk-gib", {"type": int, "default": 8})]:
        p.add_argument(f, **kw)
    a = p.parse_args()
    clients = [API(a.url.rstrip("/"), a.ca, tok) for tok in os.environ.get("BASALT_PILOT_TOKENS", "").split()]
    if not clients: p.error("set BASALT_PILOT_TOKENS to space-separated test-user tokens")
    spec = {"storage": a.storage, "cpus": a.cpus, "memory_mib": a.memory_mib, "disk_gib": a.disk_gib}
    for _ in range(a.rounds):
        for level in map(int, a.levels.split(",")): sample(clients, level, spec, a.window)
