#!/usr/bin/env python3
"""Measure simultaneous VM admission and burst readiness through the deployed HTTPS API."""
import argparse
import concurrent.futures
import datetime
import json
import math
import os
import secrets
import ssl
import time
import urllib.error
import urllib.request


class APIError(RuntimeError):
    def __init__(self, status, message):
        super().__init__(message)
        self.status = status


def until(check, seconds=240):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        value = check()
        if value:
            return value
        time.sleep(0.5)
    raise TimeoutError(f"timed out waiting for {check.__name__}")


class API:
    def __init__(self, url, ca, token):
        self.url, self.token = url, token
        self.ssl = ssl.create_default_context(cafile=str(ca))

    def request(self, method, path, body=None, key=None, expected=200):
        headers = {"Authorization": "Bearer " + self.token, "Content-Type": "application/json",
                   "Accept": "application/json, text/event-stream"}
        if key:
            headers["Idempotency-Key"] = key
        req = urllib.request.Request(self.url + path, data=json.dumps(body).encode() if body is not None else None,
                                     method=method, headers=headers)
        try:
            response = urllib.request.urlopen(req, context=self.ssl, timeout=150)
        except urllib.error.HTTPError as exc:
            if exc.code == expected:
                return None
            raise APIError(exc.code, f"{method} {path}: {exc.read()[:500]}") from exc
        with response:
            assert response.status == expected, (response.status, expected)
            return json.load(response)

    def task(self, task, state):
        def observed():
            t = self.request("GET", "/v1/sandboxes/" + task)
            if t["state"] in ("recovery", "failed") and t["state"] != state:
                raise RuntimeError(t)
            return t if t["state"] == state else None
        return until(observed)

    def mcp(self, task, method, params):
        response = self.request("POST", f"/v1/sandboxes/{task}/mcp", {
            "jsonrpc": "2.0", "id": 1, "method": method, "params": params})
        if "error" in response or response["result"].get("isError"):
            raise RuntimeError(response)
        return response["result"]


def measurements(tasks):
    def stamp(t, key):
        raw = t[key]
        fmt = "%Y-%m-%dT%H:%M:%S.%f%z" if "." in raw else "%Y-%m-%dT%H:%M:%S%z"
        return datetime.datetime.strptime(raw, fmt).timestamp()
    phases = {
        "queue_ms": [1000*(stamp(t,"placed_at")-stamp(t,"queued_at")) for t in tasks],
        "disk_ms": [t["disk_ms"] for t in tasks],
        "guest_ready_ms": [t["boot_ms"] for t in tasks],
        "first_exec_ms": [1000*(stamp(t,"first_exec_at")-stamp(t,"queued_at")) for t in tasks],
    }
    metrics = {"samples": len(tasks)}
    for phase, values in phases.items():
        ordered = sorted(values)
        for percentile in (50, 95):
            metrics[f"p{percentile}_{phase}"] = round(ordered[math.ceil(percentile/100 * len(ordered)) - 1], 2)
    print(json.dumps(metrics), flush=True)


def sample(apis, concurrency, spec, window):
    if concurrency < 1 or window < 1:
        raise ValueError("concurrency and measurement window must be positive")
    tasks = []
    prefix = "/v1/sandboxes"
    burst = secrets.token_hex(12)
    def submit(i):
        api = apis[i % len(apis)]
        try:
            obj = api.request("POST", prefix, spec, f"{burst}-{i}", 202)
            return api, obj["id"]
        except APIError as exc:
            if exc.status == 429:
                return None
            raise
    def first_command(item):
        api, sid = item
        # Guest-generated data, followed by fsync on the remote root disk.
        first = api.request("POST", f"{prefix}/{sid}/call", {"op": "exec", "args": ["sh", "-c", "exit 0"]})
        if first["exit_code"] or first.get("timed_out"):
            raise RuntimeError(first)
        command = ("import os,time,tempfile; b=os.urandom(4*1024*1024); f=tempfile.TemporaryFile(dir='.'); "
                   "t=time.monotonic(); f.write(b); f.flush(); os.fsync(f.fileno()); "
                   "print(round(4/(time.monotonic()-t),2))")
        result = api.request("POST", f"{prefix}/{sid}/call", {"op":"exec", "args":["python3","-c",command]})
        if result["exit_code"] != 0:
            raise RuntimeError(result)
        return float(result["stdout"])

    with concurrent.futures.ThreadPoolExecutor(max_workers=min(concurrency,64)) as pool:
        try:
            pending = [pool.submit(submit,i) for i in range(concurrency)]
            errors = []
            for future in concurrent.futures.as_completed(pending):
                try:
                    item = future.result()
                    if item:
                        tasks.append(item)
                except Exception as exc:
                    errors.append(exc)
            if errors:
                raise errors[0]
            end = time.monotonic()+window
            launched = {}
            while True:
                current = [api.request("GET", f"{prefix}/{sid}") for api,sid in tasks]
                for item, state in zip(tasks,current):
                    if state["state"] == "running" and item[1] not in launched:
                        launched[item[1]] = pool.submit(first_command,item)
                if all(t["state"] not in ("starting","queued") for t in current) or time.monotonic() >= end:
                    break
                time.sleep(.25)
            bandwidth = [job.result() for job in launched.values()]
            stats = [api.request("GET",f"{prefix}/{sid}") for api,sid in tasks]
            result = {"requested":concurrency,"quota_or_queue_rejected":concurrency-len(tasks),
                      "simultaneously_running":sum(t["state"]=="running" for t in stats),
                      "pending":sum(t["state"] in ("queued","starting") for t in stats),
                      "guest_write_fsync_MiB_s":bandwidth}
            try:
                result["host_available_memory_mib"]={n["id"]:n["host_available_memory_mib"] for n in apis[0].request("GET","/v1/nodes")}
            except APIError as exc:
                if exc.status != 403:
                    raise
            print(json.dumps(result),flush=True)
            finished=[t for t in stats if t.get("first_exec_at")]
            if finished:
                measurements(finished)
            return result
        finally:
            for api,sid in tasks:
                api.request("DELETE",f"{prefix}/{sid}",expected=202)
            for api,sid in tasks:
                api.task(sid,"deleted")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True)
    parser.add_argument("--ca", required=True)
    parser.add_argument("--storage", required=True)
    parser.add_argument("--levels", default="1,2,4")
    parser.add_argument("--rounds", type=int, default=1)
    parser.add_argument("--window", type=int, default=120)
    parser.add_argument("--cpus", type=int,default=2)
    parser.add_argument("--memory-mib",type=int,default=2048)
    parser.add_argument("--disk-gib",type=int,default=8)
    args=parser.parse_args()
    clients=[API(args.url.rstrip("/"),args.ca,token) for token in os.environ.get("BASALT_PILOT_TOKENS","").split()]
    if not clients:
        parser.error("set BASALT_PILOT_TOKENS to space-separated test-user tokens")
    for _ in range(args.rounds):
        for level in map(int,args.levels.split(",")):
            sample(clients,level,{"storage":args.storage,"cpus":args.cpus,"memory_mib":args.memory_mib,
                                  "disk_gib":args.disk_gib},args.window)
