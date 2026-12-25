"""Public HTTPS acceptance with one actual previous-release guest or worker."""
from phase2_roundtrip import PORT


def exercise(api, previous, profile, tracked):
    old_worker = previous == "worker"
    offer = api.get("/v1/nodes")[0]["backends"]["microvm"]
    assert bool(offer.get("preview")) == (not old_worker) and bool(offer.get("processes")) == (not old_worker), offer
    plain = {"driver": "microvm", "kind": "session", "storage": profile, "cpus": 1, "memory_mib": 256, "disk_gib": 3}
    preview_id = api.create({**plain, "policy": {"version": 1, "network": "none", "allow_preview_ports": [PORT]}}, "preview")
    tracked.append((api, preview_id))
    task = api.create(plain, "ordinary") if old_worker else preview_id
    if old_worker:
        tracked.append((api, task))
    api.task(task, "running")
    session = f"/v1/sandboxes/{task}"
    api.get(session + "/processes", expected=409)
    api.post(session + "/processes", {"args": ["/bin/true"]}, expected=409)
    if old_worker:
        assert api.get(f"/v1/sandboxes/{preview_id}")["state"] == "queued"
    api.post(f"{session}/preview/{PORT}", expected=403 if old_worker else 409)
    res = api.exec(task, ["/bin/echo", "sync-ok"])
    assert res["exit_code"] == 0 and res["stdout"].strip() == "sync-ok", res
    print(f"Previous {previous}: interactive processes and preview denied, ordinary synchronous exec passed", flush=True)
