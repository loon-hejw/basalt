#!/usr/bin/env python3
"""Run a disposable control service and two real Workers on the existing KVM lab."""
import argparse, concurrent.futures, contextlib, hashlib, json, os, runpy, secrets, subprocess, tarfile, tempfile
from pathlib import Path
from cluster_capacity import measurements, sample
from harness import TempPKI, ephemeral_pg, free_port, start_controller, start_native_worker, stop_process

run = lambda *args, **kw: subprocess.run(args, check=True, **kw)


class Node:
    def __init__(self, lima, name, pki, directory, worker_bin, control_port, tag, guest_bin, profile, *,
                 driver="microvm", image_cache=None, writable_fork=False, quota_volume=False, memory_mib=768, memory_backend="File"):
        self.lima, self.name, self.control_port = lima, name, control_port
        self.host_port, self.local_port, self.uplink = free_port(), free_port(), free_port()
        self.unit, self.remote = "lksb-pilot-" + tag, "/var/tmp/lksb-pilot-" + tag
        self.tunnel = self.project_dir = None
        self.quota_mounted, self.writable_fork, self.memory_backend = False, writable_fork, memory_backend
        self.ssh_config = Path(os.environ.get("LIMA_HOME", Path.home() / ".lima")) / lima / "ssh.config"
        pki.issue(name)
        config = directory / f"{name}.json"
        config.write_text(json.dumps({"id": name, "listen": f"127.0.0.1:{self.local_port}", "server": f"https://127.0.0.1:{self.uplink}",
                                      "cpus": 2 if writable_fork else 1, "memory_mib": memory_mib, "start_slots": 1,
                                      "drivers": [driver], "state_root": self.remote + "/state", "tls": pki.tls_dict(name, self.remote)}))
        self.shell("sudo", "mkdir", "-m", "0700", self.remote)
        try:
            bundle = directory / f"{name}.tar"
            with tarfile.open(bundle, "w") as archive:
                for src, dst in [(worker_bin, "worker"), (config, "config.json"), (directory / "ca.pem", "ca.pem"),
                                 (directory / f"{name}.key", f"{name}.key"), (directory / f"{name}.pem", f"{name}.pem"),
                                 *([(guest_bin, "guest")] if guest_bin else []), *([(image_cache, "cache.tgz")] if image_cache else [])]:
                    archive.add(src, arcname=dst)
            with bundle.open("rb") as f: self.shell("sudo", "tar", "-xf", "-", "-C", self.remote, stdin=f)
            if quota_volume or image_cache: self.shell("sudo", "mkdir", self.remote + "/state")
            if quota_volume:
                vol = self.remote + "/quota.xfs"
                self.shell("sudo", "sh", "-ec", f"truncate -s 4G {vol} && mkfs.xfs -q {vol} && mount -o loop,prjquota {vol} {self.remote}/state")
                self.quota_mounted = True
            if image_cache: self.shell("sudo", "tar", "-xzf", self.remote + "/cache.tgz", "-C", self.remote + "/state")
            props = ["--property=KillMode=process"]
            if guest_bin:
                self.prepare_template(tag, profile)
                props.append(f"--property=BindReadOnlyPaths={self.remote}/host.json:/etc/basalt-sandbox/config.json")
            self.connect()
            self.shell("sudo", "systemd-run", "--quiet", "--collect", "--unit", self.unit, *props, self.remote + "/worker", "worker", "--config", self.remote + "/config.json")
        except BaseException: self.close(); raise

    def shell(self, *args, **kwargs): return run("limactl", "shell", "--workdir=/", self.lima, "--", *args, **kwargs)

    def prepare_template(self, tag, profile):
        script = ("import json,subprocess,sys; from pathlib import Path\nroot,tag,profile,node,writable,mount,backend=sys.argv[1:]\n"
                  "cfg=json.load(open('/etc/basalt-sandbox/config.json'))\nif mount: cfg['profiles'][profile]['mount']=mount\n"
                  "disk=root+'/test.ext4'; subprocess.run(['cp','--sparse=always','--reflink=auto',cfg['template'],disk],check=True)\n"
                  "for op in ['rm /usr/local/bin/basalt-guest','write '+root+'/guest /usr/local/bin/basalt-guest','set_inode_field /usr/local/bin/basalt-guest mode 0100755']:\n"
                  "    subprocess.run(['debugfs','-w','-R',op,disk],check=True,stdout=subprocess.DEVNULL)\n"
                  "cfg.update(template=disk,template_version='cluster-pilot-'+tag,memory_backend=backend)\n"
                  "if writable=='1': cfg.update(guest_init=True,guest_writable_root=True)\n"
                  "shared=Path(cfg['profiles'][profile]['mount'])/('.cluster-pilot-projects-'+tag)\n"
                  "if node=='node-a': shared.mkdir(mode=0o700)\ncfg['profiles'][profile]['workspace_storage']={'directory':str(shared)}\n"
                  "Path(root+'/host.json').write_text(json.dumps(cfg)); print(shared)\n")
        path = self.shell("sudo", "python3", "-c", script, self.remote, tag, profile, self.name, "1" if self.writable_fork else "0",
                          os.environ.get("BASALT_TEST_PROFILE_MOUNT", ""), self.memory_backend, capture_output=True, text=True).stdout.strip()
        if self.name == "node-a": self.project_dir = path

    def connect(self):
        self.tunnel = subprocess.Popen(["ssh", "-F", str(self.ssh_config), "-S", "none", "-N", "-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=5",
            "-L", f"127.0.0.1:{self.host_port}:127.0.0.1:{self.local_port}", "-R", f"127.0.0.1:{self.uplink}:127.0.0.1:{self.control_port}", "lima-" + self.lima])

    def disconnect(self): stop_process(self.tunnel); self.tunnel = None

    def close(self):
        self.disconnect()
        subprocess.run(["limactl", "shell", "--workdir=/", self.lima, "--", "sudo", "systemctl", "stop", self.unit], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if self.quota_mounted: self.shell("sudo", "umount", self.remote + "/state")
        self.shell("sudo", "rm", "-r", "--", self.remote)
        if self.project_dir: self.shell("sudo", "rm", "-r", "--", self.project_dir)


def exercise(apis, nodes, tracked, profile, workspace):
    alice, teammate, bob = apis
    base, spec = "/v1/sandboxes", {"storage": profile, "cpus": 1, "memory_mib": 768, "disk_gib": 3, **({"workspace_id": workspace} if workspace else {})}
    with concurrent.futures.ThreadPoolExecutor(4) as pool: ids = list(pool.map(lambda _: alice.create(spec, "same"), range(4)))
    assert len(set(ids)) == 1
    sid = ids[0]; tracked.append((alice, sid)); first = alice.task(sid, "running")["node_id"]
    for out in (teammate, bob):
        out.get(f"{base}/{sid}", expected=404); assert out.get(base) == []; out.call(sid, {"op": "read", "path": "file"}, expected=404)
    alice.post(base, spec, "over-quota", 429)
    alice.mcp(sid, "initialize", {"protocolVersion": "2025-06-18", "clientInfo": {"name": "pilot", "version": "1"}, "capabilities": {}})
    assert "write_file" in [t["name"] for t in alice.mcp(sid, "tools/list", {})["tools"]]
    alice.mcp(sid, "tools/call", {"name": "write_file", "arguments": {"path": "state.txt", "text": sid}})
    if workspace: assert alice.mcp(sid, "tools/call", {"name": "workspace_save", "arguments": {}})["structuredContent"]["status"] == "saved"
    assert alice.mcp(sid, "tools/call", {"name": "exec", "arguments": {"args": ["cat", "state.txt"]}})["structuredContent"]["stdout"] == sid
    metrics = [alice.task(sid, "running")]
    probe = ("import os,time; assert not os.path.exists('state.txt'); p=os.urandom(4*1024*1024); f=open('probe.bin','wb'); t=time.monotonic(); "
             "f.write(p); f.flush(); os.fsync(f.fileno()); f.close(); print(round(4/(time.monotonic()-t),2))")
    job = bob.create({**spec, "kind": "job", "args": ["python3", "-c", probe]}, "job"); tracked.append((bob, job))
    res = bob.task(job, "completed")
    assert res["result"]["exit_code"] == 0 and not res["provisioned"] and "error" not in res["result"], res
    print("Guest write+fsync MiB/s", float(res["result"]["stdout"]), flush=True); metrics.append(res)
    nodes[first].shell("sudo", "python3", "-c", "import json,os,sys; p=json.load(open('/etc/basalt-sandbox/config.json'))['profiles'][sys.argv[1]]; "
                       "assert not os.path.exists(os.path.join(p['mount'],sys.argv[2]))", profile, job)
    nodes[first].disconnect()
    try:
        alice.task(sid, "unknown"); alice.call(sid, {"op": "exec", "args": ["true"]}, expected=503)
        other = next(n for k, n in nodes.items() if k != first)
        attempt = subprocess.run(["limactl", "shell", "--workdir=/", other.lima, "--", "sudo", other.remote + "/worker",
                                  "sandbox", "--driver", "microvm", "start", sid], capture_output=True, text=True)
        assert attempt.returncode != 0 and ("writer lock" in attempt.stderr or "task is running" in attempt.stderr), attempt.stderr
    finally: nodes[first].connect()
    assert alice.task(sid, "running")["node_id"] == first
    alice.post(f"{base}/{sid}/stop", expected=202); alice.task(sid, "stopped")
    alice.post(f"{base}/{sid}/start", expected=202); resumed = alice.task(sid, "running")
    assert resumed["node_id"] != first, resumed
    assert alice.mcp(sid, "tools/call", {"name": "read_file", "arguments": {"path": "state.txt"}})["structuredContent"]["text"] == sid
    print("Verified MCP, tenant isolation, quota, distinct writer and cold resume", first, "->", resumed["node_id"], flush=True)
    print("Worker MemAvailable MiB", {n["id"]: n["host_available_memory_mib"] for n in alice.get("/v1/nodes")}, flush=True)
    measurements(metrics)


def writable_fork(api, profile, tracked):
    parent = api.create(dict(kind="session", image="alpine:latest", storage=profile, cpus=1, memory_mib=256, disk_gib=3, writable_root=True), "writable-parent")
    tracked.append((api, parent)); source = api.task(parent, "running")["node_id"]
    def execute(sid, cmd):
        res = api.exec(sid, ["sh", "-ec", cmd]); assert res["exit_code"] == 0 and not res.get("timed_out"), res; return res.get("stdout", "")
    execute(parent, "echo parent > /var/tmp/fork-marker")
    child, = api.post(f"/v1/sandboxes/{parent}/fork", {"count": 1}, "fork", 202)["children"]; tracked.append((api, child)); api.task(child, "running")
    assert execute(child, "cat /var/tmp/fork-marker").strip() == "parent"
    execute(child, "echo child > /var/tmp/fork-marker; echo merged > /workspace/from-child")
    assert execute(parent, "cat /var/tmp/fork-marker").strip() == "parent"
    api.post(f"/v1/sandboxes/{child}/stop", expected=202); api.task(child, "stopped")
    api.post(f"/v1/sandboxes/{child}/start", expected=202); dest = api.task(child, "running")["node_id"]
    assert dest != source and execute(child, "cat /var/tmp/fork-marker").strip() == "child"
    assert api.post(f"/v1/sandboxes/{child}/merge")["status"] == "merged" and execute(parent, "cat /workspace/from-child").strip() == "merged"
    print(f"Verified writable OCI fork, cold resume {source} -> {dest} and cross-node merge", flush=True)


def remote_pipeline(alice, directory, binary, driver, image, storage="local"):
    run_dir = directory / f"pipeline-{driver}"; run_dir.mkdir()
    with contextlib.ExitStack() as cleanup:
        for k, v in {"BASALT_TOKEN": alice.token, "BASALT_ROOT": str(run_dir / "coordinator")}.items():
            old = os.environ.get(k)
            cleanup.callback(os.environ.pop if old is None else os.environ.__setitem__, k, *([] if old is None else [old]))
            os.environ[k] = v
        runpy.run_path(str(Path(__file__).resolve().parents[2] / "tests/driver-contract.py"))["pipeline"](
            binary, driver, run_dir, image, storage, ["--server", alice.url, "--ca", str(directory / "ca.pem")])


def test_container(apis, node, tracked, directory, binary, sql):
    alice, other, _ = apis
    node.shell("test", "!", "-e", "/dev/kvm")
    spec = {"driver": "container", "image": "alpine:latest", "cpus": 0.5, "memory_mib": 512, "disk_gib": 3}
    job = alice.create({**spec, "kind": "job", "args": ["cat", "/etc/alpine-release"]}, "alpine-job"); tracked.append((alice, job))
    res = alice.task(job, "completed"); assert res["node_id"] == node.name and res["result"]["exit_code"] == 0 and res["result"]["stdout"].strip(), res
    session = alice.create(spec, "container-session"); tracked.append((alice, session)); ready = alice.task(session, "running")
    assert ready["node_id"] == node.name and not ready.get("kernel_sha256") and ready["spec"]["cpus"] == 0.5 and ready["spec"]["network"] == "none", ready
    other.call(session, {"op": "read", "path": "file"}, expected=404)
    alice.exec(session, ["mkdir", "-p", "/workspace/sub"])
    res = alice.exec(session, ["/bin/sh", "-c", 'printf "%s" "$LABEL" > ../file && pwd'], working_dir="/workspace/sub", env=["LABEL=owned"])
    assert res["exit_code"] == 0 and res["stdout"] == "/workspace/sub\n", res
    alice.post(f"/v1/sandboxes/{session}/stop", expected=202); alice.task(session, "stopped")
    alice.post(f"/v1/sandboxes/{session}/start", expected=202); assert alice.task(session, "running")["node_id"] == node.name
    assert alice.exec(session, ["cat", "/workspace/file"])["stdout"] == "owned"
    alice.delete(f"/v1/sandboxes/{session}"); alice.task(session, "deleted")
    remote_pipeline(alice, directory, binary, "container", "alpine:latest")
    stages = [alice.task(k, "deleted") for k in sql("SELECT id FROM lksb_tasks WHERE spec->>'kind'='stage'").splitlines() if k]
    assert len(stages) == 3 and all(t["state"] == "deleted" and t["node_id"] == node.name for t in stages), stages
    print("Verified no-KVM container session, Alpine job, remote Pipeline artifacts, exit and cleanup", flush=True)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    for f, kw in [("--server-bin", {"required": True, "type": Path}), ("--worker-bin", {"required": True, "type": Path}),
                  ("--guest-bin", {"type": Path}), ("--profile", {"default": "nfs", "choices": ("nfs", "s3")}),
                  ("--native-bundle", {"type": Path}), ("--container-node", {}), ("--image-cache", {"type": Path}),
                  ("--levels", {"default": "1,2"}), ("nodes", {"nargs": "+"}),
                  ("--snapshot-memory-mib", {"type": int, "choices": (256, 1024, 4096), "default": 256}),
                  ("--snapshot-backend", {"choices": ("File", "Uffd"), "default": "File"}), ("--snapshot-rounds", {"type": int}),
                  ("--phase2", {"action": "store_true"}), ("--phase2-compat", {"choices": ("guest", "worker")}),
                  ("--image", {"default": "alpine:latest"}), ("--writable-fork", {"action": "store_true"})]:
        p.add_argument(f, **kw)
    a = p.parse_args()
    if a.writable_fork and (not a.guest_bin or not a.image_cache): p.error("--writable-fork requires --guest-bin and --image-cache")
    if a.snapshot_rounds is not None:
        if a.snapshot_rounds < 1 or len(a.nodes) != 1 or not a.guest_bin or a.container_node or a.phase2 or a.phase2_compat: p.error("--snapshot-rounds requires one KVM node and --guest-bin")
    elif a.phase2_compat:
        if a.phase2 or len(a.nodes) != 1 or not a.guest_bin or a.container_node: p.error("--phase2-compat requires exactly one KVM node and a previous-release --guest-bin")
    elif a.phase2:
        if len(a.nodes) != 1 or not (a.guest_bin and a.container_node): p.error("--phase2 requires one KVM node, --container-node and --guest-bin")
    elif len(a.nodes) != 2 or a.nodes[0] == a.nodes[1]: p.error("two different test nodes are required")
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="lksb-pilot-") as tmp, contextlib.ExitStack() as stack:
        directory, tag = Path(tmp), secrets.token_hex(6)
        dsn, _, _, sql = ephemeral_pg(stack)
        if a.phase2 and not a.image_cache:
            from phase2_roundtrip import fixture_image
            a.image_cache, a.image = fixture_image(directory, a.server_bin, a.nodes[0]), "phase2:local"
        pki = TempPKI(directory); pki.issue("basalt-server", ",IP:127.0.0.1" + (",DNS:*.preview.test" if a.phase2 else ""))
        control, nodes = free_port(), {}
        for i, lima in enumerate(a.nodes):
            name = ("node-a", "node-b")[i]
            node = Node(lima, name, pki, directory, a.worker_bin, control, tag, a.guest_bin, a.profile, image_cache=a.image_cache,
                        writable_fork=bool(a.writable_fork or a.phase2 or a.phase2_compat or a.snapshot_rounds),
                        memory_mib=max(768, a.snapshot_memory_mib), memory_backend=a.snapshot_backend)
            stack.callback(node.close); nodes[name] = node
        if a.container_node:
            if not a.image_cache: p.error("--container-node requires --image-cache")
            extra = Node(a.container_node, "node-container", pki, directory, a.worker_bin, control, tag + "-ctr",
                         None, a.profile, driver="container", image_cache=a.image_cache, quota_volume=a.phase2)
            stack.callback(extra.close); nodes[extra.name] = extra
        tokens = [secrets.token_urlsafe(32) for _ in range(3)]
        cfg = {"listen": f"127.0.0.1:{control}", "workers": {k: f"https://127.0.0.1:{v.host_port}" for k, v in nodes.items()},
               "limits": {"per_user": 2 if a.writable_fork else 1, "per_tenant": 2, "queue": 8, "idle_seconds": -1},
               "credentials": {hashlib.sha256(tok.encode()).hexdigest(): {"tenant": t, "owner": o, "permissions": ["read", "execute", "manage", "nodes"]}
                               for tok, (t, o) in zip(tokens, [("red", "alice"), ("red", "other"), ("blue", "bob")])},
               "tls": pki.tls_dict("basalt-server")}
        if a.native_bundle:
            n, u = start_native_worker(stack, pki, directory, a.server_bin, a.native_bundle, control); cfg["workers"][n] = u
        if a.phase2 or a.phase2_compat:
            from phase2_roundtrip import configure; configure(cfg, directory, a.profile, a.image)
        _, apis, log = start_controller(stack, pki, directory, a.server_bin, cfg, dsn, tokens, extra_env={"BASALT_PILOT_METRICS": "1"})
        tracked = []
        try:
            print("Registered workers:", ", ".join(cfg["workers"]), flush=True)
            if a.snapshot_rounds:
                from snapshot_roundtrip import exercise_snapshot
                exercise_snapshot(apis, tracked, a.profile, a.snapshot_rounds, a.snapshot_memory_mib, a.snapshot_backend); return
            if a.phase2_compat:
                from phase2_compat import exercise as exercise_compat; exercise_compat(apis[0], a.phase2_compat, a.profile, tracked); return
            if a.phase2:
                from phase2_roundtrip import exercise_clients; exercise_clients(apis, directory / "ca.pem", a.server_bin, tracked); return
            if a.writable_fork: writable_fork(apis[0], a.profile, tracked); return
            if a.container_node: test_container(apis, nodes["node-container"], tracked, directory, a.server_bin, sql)
            if a.image_cache and a.guest_bin:
                remote_pipeline(apis[0], directory, a.server_bin, "microvm", "alpine:latest", a.profile); print("Verified remote Firecracker Pipeline with Alpine", flush=True)
            if a.native_bundle:
                remote_pipeline(apis[0], directory, a.server_bin, "native", ""); print("Verified remote macOS native Pipeline", flush=True)
            exercise(apis, {k: v for k, v in nodes.items() if k != "node-container"}, tracked, a.profile, tag if a.guest_bin else None)
        except BaseException:
            log.seek(0); print(log.read()[-4000:], flush=True)
            for node in nodes.values(): node.shell("sudo", "journalctl", "-u", node.unit, "-n", "8", "--no-pager")
            raise
        finally:
            for api, task in tracked: api.delete("/v1/sandboxes/" + task); api.task(task, "deleted")
        for n in map(int, a.levels.split(",")):
            sample([apis[0], apis[2]], n, {"storage": a.profile, "cpus": 1, "memory_mib": 768, "disk_gib": 3}, 120)
        log.flush()
        if active := [int(l.rsplit("pilot_reconcile_active=", 1)[1]) for l in Path(log.name).read_text().splitlines() if "pilot_reconcile_active=" in l]:
            print(json.dumps({"peak_reconciles": max(active)}), flush=True)


if __name__ == "__main__":
    main()
