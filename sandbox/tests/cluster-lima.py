#!/usr/bin/env python3
"""Run a disposable control service and two real Workers on the existing KVM lab."""
import argparse
import concurrent.futures
import contextlib
import hashlib
import json
import runpy
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tarfile
import tempfile
import urllib.error
import urllib.parse


from cluster_capacity import API, measurements, sample, until


def run(*args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def issue(directory, name, extra=""):
    path = directory / name
    opts = directory / (name + ".ext")
    opts.write_text(f"subjectAltName=DNS:{name}{extra}\nextendedKeyUsage=serverAuth,clientAuth\n")
    run("openssl", "req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
        "-nodes", "-keyout", str(path) + ".key", "-out", str(path) + ".csr", "-subj", "/CN=" + name,
        stderr=subprocess.DEVNULL)
    run("openssl", "x509", "-req", "-in", str(path) + ".csr", "-CA", directory / "ca.pem",
        "-CAkey", directory / "ca.key", "-CAcreateserial", "-days", "1", "-extfile", opts,
        "-out", str(path) + ".pem", stderr=subprocess.DEVNULL)


def stop_process(process):
    if process and process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


class Node:
    def __init__(self, lima, name, directory, worker_bin, control_port, tag, guest_bin, profile, *, driver="microvm", image_cache=None, writable_fork=False, quota_volume=False, memory_mib=768, memory_backend="File"):
        self.lima, self.name = lima, name
        self.host_port, self.local_port, self.uplink = port(), port(), port()
        self.unit = "lksb-pilot-" + tag
        self.remote = "/var/tmp/" + self.unit
        self.tunnel = None
        self.control_port = control_port
        self.project_dir = None
        self.quota_mounted = False
        self.writable_fork = writable_fork
        self.memory_backend = memory_backend
        self.ssh_config = Path(os.environ.get("LIMA_HOME", Path.home() / ".lima")) / lima / "ssh.config"
        issue(directory, name)
        cfg = {"id": name, "listen": f"127.0.0.1:{self.local_port}", "server": f"https://127.0.0.1:{self.uplink}",
               "cpus": 2 if writable_fork else 1, "memory_mib": memory_mib, "start_slots": 1,
               "tls": {k: f"{self.remote}/{v}" for k, v in
                       {"cert": name + ".pem", "key": name + ".key", "ca": "ca.pem"}.items()}}
        cfg.update(drivers=[driver], state_root=self.remote+"/state")
        config = directory / (name + ".json")
        config.write_text(json.dumps(cfg))
        self.shell("sudo", "mkdir", "-m", "0700", self.remote)
        try:
            bundle = directory / (name + ".tar")
            with tarfile.open(bundle, "w") as archive:
                for src, dst in [(worker_bin, "worker"), (config, "config.json"),
                                 (directory / "ca.pem", "ca.pem"), (directory / (name + ".key"), name + ".key"),
                                 (directory / (name + ".pem"), name + ".pem")]:
                    archive.add(src, arcname=dst)
                if guest_bin:
                    archive.add(guest_bin, arcname="guest")
                if image_cache:
                    archive.add(image_cache, arcname="cache.tgz")
            with bundle.open("rb") as f:
                self.shell("sudo", "tar", "-xf", "-", "-C", self.remote, stdin=f)
            if quota_volume or image_cache:
                self.shell("sudo","mkdir",self.remote+"/state")
            if quota_volume:
                volume = self.remote+"/quota.xfs"
                self.shell("sudo", "truncate", "-s", "4G", volume)
                self.shell("sudo", "mkfs.xfs", "-q", volume)
                self.shell("sudo", "mount", "-o", "loop,prjquota", volume, self.remote+"/state")
                self.quota_mounted = True
            if image_cache:
                self.shell("sudo","tar","-xzf",self.remote+"/cache.tgz","-C",self.remote+"/state")
            properties = ["--property=KillMode=process"]
            if guest_bin:
                self.prepare_template(tag, profile)
                properties.append("--property=BindReadOnlyPaths="+self.remote+"/host.json:/etc/basalt-sandbox/config.json")
            self.connect()
            self.shell("sudo", "systemd-run", "--quiet", "--collect", "--unit", self.unit,
                       *properties, self.remote + "/worker", "worker", "--config", self.remote + "/config.json")
        except BaseException:
            self.close()
            raise

    def shell(self, *args, **kwargs):
        return run("limactl", "shell", "--workdir=/", self.lima, "--", *args, **kwargs)

    def prepare_template(self, tag, profile):
        # The lab may have an older guest. Bind a private template and host
        # config into this unit only; its supervisor inherits the same mount.
        script = """
import json,os,subprocess,sys
from pathlib import Path
root,tag,profile,node,writable,mount,backend=sys.argv[1:]
cfg=json.load(open('/etc/basalt-sandbox/config.json'))
if mount:
    cfg['profiles'][profile]['mount']=mount
disk=root+'/test.ext4'
subprocess.run(['cp','--sparse=always','--reflink=auto',cfg['template'],disk],check=True)
for op in ['rm /usr/local/bin/basalt-guest','write '+root+'/guest /usr/local/bin/basalt-guest',
           'set_inode_field /usr/local/bin/basalt-guest mode 0100755']:
    subprocess.run(['debugfs','-w','-R',op,disk],check=True,stdout=subprocess.DEVNULL)
cfg.update(template=disk,template_version='cluster-pilot-'+tag,memory_backend=backend)
if writable=='1':
    cfg.update(guest_init=True,guest_writable_root=True)
shared=Path(cfg['profiles'][profile]['mount'])/('.cluster-pilot-projects-'+tag)
if node=='node-a':
    shared.mkdir(mode=0o700)
cfg['profiles'][profile]['workspace_storage']={'directory':str(shared)}
Path(root+'/host.json').write_text(json.dumps(cfg))
print(shared)
"""
        path = self.shell("sudo","python3","-c",script,self.remote,tag,profile,self.name,"1" if self.writable_fork else "0",
                          os.environ.get("BASALT_TEST_PROFILE_MOUNT",""), self.memory_backend,
                          capture_output=True,text=True).stdout.strip()
        if self.name == "node-a":
            self.project_dir = path

    def connect(self):
        self.tunnel = subprocess.Popen(["ssh", "-F", str(self.ssh_config), "-S", "none", "-N",
            "-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=5",
            "-L", f"127.0.0.1:{self.host_port}:127.0.0.1:{self.local_port}",
            "-R", f"127.0.0.1:{self.uplink}:127.0.0.1:{self.control_port}", "lima-" + self.lima])

    def disconnect(self):
        stop_process(self.tunnel)
        self.tunnel = None

    def close(self):
        self.disconnect()
        subprocess.run(["limactl", "shell", "--workdir=/", self.lima, "--", "sudo", "systemctl", "stop", self.unit],
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if self.quota_mounted:
            self.shell("sudo", "umount", self.remote+"/state")
        self.shell("sudo", "rm", "-r", "--", self.remote)
        if self.project_dir:
            self.shell("sudo","rm","-r","--",self.project_dir)


def exercise(apis, nodes, tracked, profile, workspace):
    alice, teammate, bob = apis
    base = "/v1/sandboxes"
    spec = {"storage": profile, "cpus": 1, "memory_mib": 768, "disk_gib": 3}
    if workspace:
        spec["workspace_id"] = workspace
    with concurrent.futures.ThreadPoolExecutor(4) as pool:
        ids = list(pool.map(lambda _: alice.request("POST", base, spec, "same", 202)["id"], range(4)))
    assert len(set(ids)) == 1
    sid = ids[0]
    tracked.append((alice, sid))
    session = alice.task(sid, "running")
    first = session["node_id"]
    for outsider in (teammate, bob):
        outsider.request("GET", f"{base}/{sid}", expected=404)
        assert outsider.request("GET", base) == []
        outsider.request("POST", f"{base}/{sid}/call", {"op": "read", "path": "file"}, expected=404)
    alice.request("POST", base, spec, "over-quota", 429)
    alice.mcp(sid, "initialize", {"protocolVersion": "2025-06-18", "clientInfo": {"name": "pilot", "version": "1"}, "capabilities": {}})
    assert "write_file" in [t["name"] for t in alice.mcp(sid, "tools/list", {})["tools"]]
    alice.mcp(sid, "tools/call", {"name": "write_file", "arguments": {"path":"state.txt", "text":sid}})
    if workspace:
        saved=alice.mcp(sid,"tools/call",{"name":"workspace_save","arguments":{}})
        assert saved["structuredContent"]["status"]=="saved",saved
    first_result = alice.mcp(sid, "tools/call", {"name":"exec","arguments":{"args":["cat","state.txt"]}})
    assert first_result["structuredContent"]["stdout"] == sid
    metrics = [alice.task(sid, "running")]
    # Another tenant writes and fsyncs 4 MiB through its own guest root disk.
    probe = ("import os,time; assert not os.path.exists('state.txt'); p=os.urandom(4*1024*1024); f=open('probe.bin','wb'); t=time.monotonic(); "
             "f.write(p); f.flush(); os.fsync(f.fileno()); f.close(); print(round(4/(time.monotonic()-t),2))")
    job = bob.request("POST",base,dict(spec,kind="job",args=["python3","-c",probe]),"job",202)["id"]
    tracked.append((bob,job))
    result = bob.task(job,"completed")
    assert result["result"]["exit_code"] == 0 and not result["provisioned"] and "error" not in result["result"], result
    print("Guest write+fsync MiB/s", float(result["result"]["stdout"]), flush=True)
    metrics.append(result)
    # Confirm the backing disk of the completed job disappeared from shared storage.
    nodes[first].shell("sudo","python3","-c",
        "import json,os,sys; p=json.load(open('/etc/basalt-sandbox/config.json'))['profiles'][sys.argv[1]]; "
        "assert not os.path.exists(os.path.join(p['mount'],sys.argv[2]))",profile,job)
    nodes[first].disconnect()
    try:
        alice.task(sid,"unknown")
        alice.request("POST",f"{base}/{sid}/call",{"op":"exec","args":["true"]},expected=503)
        other = next(n for key,n in nodes.items() if key != first)
        launcher=["limactl","shell","--workdir=/",other.lima,"--","sudo",other.remote+"/worker"]
        attempt=subprocess.run([*launcher,"sandbox","--driver","microvm","start",sid],capture_output=True,text=True)
        assert attempt.returncode != 0 and ("writer lock" in attempt.stderr or "task is running" in attempt.stderr), attempt.stderr
    finally:
        nodes[first].connect()
    assert alice.task(sid,"running")["node_id"]==first
    alice.request("POST",f"{base}/{sid}/stop",expected=202)
    alice.task(sid,"stopped")
    alice.request("POST",f"{base}/{sid}/start",expected=202)
    resumed=alice.task(sid,"running")
    assert resumed["node_id"]!=first, resumed
    text=alice.mcp(sid,"tools/call",{"name":"read_file","arguments":{"path":"state.txt"}})
    assert text["structuredContent"]["text"]==sid,text
    print("Verified MCP, tenant isolation, quota, distinct writer and cold resume",first,"->",resumed["node_id"], flush=True)
    print("Worker MemAvailable MiB", {n["id"]:n["host_available_memory_mib"] for n in alice.request("GET","/v1/nodes")}, flush=True)
    measurements(metrics)



def writable_fork(api, profile, tracked):
    base = "/v1/sandboxes"
    spec = dict(kind="session", image="alpine:latest", storage=profile,
                cpus=1, memory_mib=256, disk_gib=3, writable_root=True)
    parent = api.request("POST", base, spec, "writable-parent", 202)["id"]
    tracked.append((api, parent))
    source = api.task(parent, "running")["node_id"]

    def execute(sid, command):
        result = api.request("POST", f"{base}/{sid}/call",
                             {"op": "exec", "args": ["sh", "-ec", command]})
        assert result["exit_code"] == 0 and not result.get("timed_out"), result
        return result.get("stdout", "")

    execute(parent, "echo parent > /var/tmp/fork-marker")
    child, = api.request("POST", f"{base}/{parent}/fork", {"count": 1}, "fork", 202)["children"]
    tracked.append((api, child))
    api.task(child, "running")
    assert execute(child, "cat /var/tmp/fork-marker").strip() == "parent"
    execute(child, "echo child > /var/tmp/fork-marker; echo merged > /workspace/from-child")
    assert execute(parent, "cat /var/tmp/fork-marker").strip() == "parent"
    api.request("POST", f"{base}/{child}/stop", expected=202)
    api.task(child, "stopped")
    api.request("POST", f"{base}/{child}/start", expected=202)
    destination = api.task(child, "running")["node_id"]
    assert destination != source, (source, destination)
    assert execute(child, "cat /var/tmp/fork-marker").strip() == "child"
    assert api.request("POST", f"{base}/{child}/merge")["status"] == "merged"
    assert execute(parent, "cat /workspace/from-child").strip() == "merged"
    print(f"Verified writable OCI fork, cold resume {source} -> {destination} and cross-node merge", flush=True)


def remote_pipeline(alice, directory, binary, driver, image, storage="local"):
    run_dir=directory/("pipeline-"+driver)
    run_dir.mkdir()
    with contextlib.ExitStack() as cleanup:
        for key,value in {"BASALT_TOKEN":alice.token,"BASALT_ROOT":str(run_dir/"coordinator")}.items():
            old=os.environ.get(key)
            if old is None: cleanup.callback(os.environ.pop,key,None)
            else: cleanup.callback(os.environ.__setitem__,key,old)
            os.environ[key]=value
        contract=runpy.run_path(str(Path(__file__).resolve().parents[2]/"tests/driver-contract.py"))
        contract["pipeline"](binary,driver,run_dir,image,storage,["--server",alice.url,"--ca",str(directory/"ca.pem")])


def start_native(stack, directory, binary, bundle, control, cpus=1, memory=768):
    name="node-native"
    issue(directory,name)
    listen=f"127.0.0.1:{port()}"
    cfg={"id":name,"listen":listen,"server":f"https://127.0.0.1:{control}","cpus":cpus,"memory_mib":memory,"start_slots":1,
         "drivers":["native"],"bundle":str(bundle.resolve()),"state_root":str(directory/"native-state"),
         "tls":{k:str(directory/v) for k,v in {"ca":"ca.pem","cert":name+".pem","key":name+".key"}.items()}}
    path=directory/"native.json"
    path.write_text(json.dumps(cfg))
    log=stack.enter_context((directory/"native.log").open("w+"))
    proc=subprocess.Popen([binary,"worker","--config",path],stdout=log,stderr=log)
    stack.callback(stop_process,proc)
    return name,"https://"+listen


def test_container(apis, node, tracked, directory, binary, db_env, schema):
    alice, other, _ = apis
    node.shell("test","!","-e","/dev/kvm")
    base = "/v1/sandboxes"
    spec = {"driver":"container","image":"alpine:latest","cpus":0.5,"memory_mib":512,"disk_gib":3}
    job = alice.request("POST",base,dict(spec,kind="job",args=["cat","/etc/alpine-release"]),"alpine-job",202)["id"]
    tracked.append((alice,job))
    result = alice.task(job,"completed")
    assert result["node_id"]==node.name and result["result"]["exit_code"]==0 and result["result"]["stdout"].strip(),result
    session = alice.request("POST",base,spec,"container-session",202)["id"]
    tracked.append((alice,session))
    ready = alice.task(session,"running")
    assert ready["node_id"] == node.name and not ready.get("kernel_sha256"), ready
    assert ready["spec"]["cpus"] == 0.5 and ready["spec"]["network"] == "none", ready
    other.request("POST",f"{base}/{session}/call",{"op":"read","path":"file"},expected=404)
    endpoint = f"{base}/{session}/call"
    alice.request("POST", endpoint, {"op": "exec", "args": ["mkdir", "-p", "/workspace/sub"]})
    result = alice.request("POST", endpoint, {
        "op": "exec",
        "args": ["/bin/sh", "-c", 'printf "%s" "$LABEL" > ../file && pwd'],
        "working_dir": "/workspace/sub",
        "env": ["LABEL=owned"],
    })
    assert result["exit_code"] == 0 and result["stdout"] == "/workspace/sub\n", result
    alice.request("POST",f"{base}/{session}/stop",expected=202)
    alice.task(session,"stopped")
    alice.request("POST",f"{base}/{session}/start",expected=202)
    assert alice.task(session,"running")["node_id"]==node.name
    assert alice.request("POST",f"{base}/{session}/call",{"op":"exec","args":["cat","/workspace/file"]})["stdout"]=="owned"
    alice.request("DELETE",f"{base}/{session}",expected=202)
    alice.task(session,"deleted")
    remote_pipeline(alice,directory,binary,"container","alpine:latest")
    stage_ids=subprocess.check_output(["psql","-XAt","-c",f"SELECT id FROM {schema}.lksb_tasks WHERE spec->>'kind'='stage'"],env=db_env,text=True).splitlines()
    stages=[alice.task(key,"deleted") for key in stage_ids]
    assert len(stages)==3 and all(t["state"]=="deleted" and t["node_id"]==node.name for t in stages),stages
    print("Verified no-KVM container session, Alpine job, remote Pipeline artifacts, exit and cleanup",flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server-bin", required=True, type=Path)
    parser.add_argument("--worker-bin", required=True, type=Path)
    parser.add_argument("--guest-bin", type=Path, help="verify project MCP with a private copy of the node template")
    parser.add_argument("--profile", default="nfs", choices=("nfs", "s3"))
    parser.add_argument("--native-bundle",type=Path,help="run a local macOS worker using this offline bundle")
    parser.add_argument("--container-node", help="additional Linux worker without KVM for OCI and remote Pipeline checks")
    parser.add_argument("--image-cache", type=Path, help="tar.gz of a basalt image store containing alpine:latest")
    parser.add_argument("--levels", default="1,2", help="comma-separated burst sizes after the recovery test")
    parser.add_argument("nodes", nargs="+")
    parser.add_argument("--snapshot-memory-mib", type=int, choices=(256, 1024, 4096), default=256)
    parser.add_argument("--snapshot-backend", choices=("File", "Uffd"), default="File")
    parser.add_argument("--snapshot-rounds", type=int, help="measure resident Python across this many pause/resume cycles on one KVM worker")
    parser.add_argument("--phase2", action="store_true", help="exercise both SDKs, CLI, MCP and Chromium with a container and a Firecracker worker")
    parser.add_argument("--phase2-compat", choices=("guest","worker"), help="use one KVM node and previous-release binaries to verify rolling upgrades")
    parser.add_argument("--image", default="alpine:latest", help="Phase 2 fixture image with BusyBox sh, stty, head and httpd")
    parser.add_argument("--writable-fork", action="store_true",
                        help="exercise writable OCI fork, cold migration and merge using the supplied image cache")
    args = parser.parse_args()
    if args.writable_fork and (not args.guest_bin or not args.image_cache):
        parser.error("--writable-fork requires --guest-bin and --image-cache")
    if args.snapshot_rounds is not None:
        if args.snapshot_rounds < 1 or len(args.nodes) != 1 or not args.guest_bin or args.container_node or args.phase2 or args.phase2_compat:
            parser.error("--snapshot-rounds requires one KVM node and --guest-bin")
    elif args.phase2_compat:
        if args.phase2 or len(args.nodes) != 1 or not args.guest_bin or args.container_node:
            parser.error("--phase2-compat requires exactly one KVM node and a previous-release --guest-bin")
    elif args.phase2:
        if len(args.nodes) != 1 or not (args.guest_bin and args.container_node):
            parser.error("--phase2 requires one KVM node, --container-node and --guest-bin")
    elif len(args.nodes) != 2 or args.nodes[0] == args.nodes[1]:
        parser.error("two different test nodes are required")
    run("local-pg", "guard", "basalt-sandbox")
    # Evaluate only the configuration emitted by the local-pg project manager.
    names = ["LOCAL_PG_"+x for x in ("HOST", "PORT", "DATABASE", "USER", "PASSWORD", "DSN")]
    output = subprocess.check_output(["sh", "-ec",
        'eval "$(local-pg env basalt-sandbox --target host --format shell)"; printf "%s\\0" '
        + " ".join('"$'+key+'"' for key in names)])
    pg = dict(zip(names, output.decode().split("\0")))
    tag = secrets.token_hex(6)
    schema = "lksb_probe_" + tag
    db_env = {**os.environ, **{"PG"+dest: pg["LOCAL_PG_"+src] for dest,src in {
        "HOST":"HOST","PORT":"PORT","DATABASE":"DATABASE","USER":"USER","PASSWORD":"PASSWORD"}.items()}}
    def sql(query):
        return run("psql","-Xq","-v","ON_ERROR_STOP=1","-c",query,env=db_env)
    url = urllib.parse.urlsplit(pg["LOCAL_PG_DSN"])
    query = dict(urllib.parse.parse_qsl(url.query), search_path=schema)
    dsn = urllib.parse.urlunsplit(url._replace(query=urllib.parse.urlencode(query)))
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="lksb-pilot-") as tmp, contextlib.ExitStack() as stack:
        directory = Path(tmp)
        if args.phase2 and not args.image_cache:
            from phase2_roundtrip import fixture_image
            args.image_cache = fixture_image(directory, args.server_bin, args.nodes[0])
            args.image = "phase2:local"
        run("openssl","req","-x509","-newkey","ec","-pkeyopt","ec_paramgen_curve:P-256","-nodes","-days","1",
            "-keyout",directory/"ca.key","-out",directory/"ca.pem","-subj","/CN=pilot-ca",stderr=subprocess.DEVNULL)
        issue(directory,"basalt-server",",IP:127.0.0.1" + (",DNS:*.preview.test" if args.phase2 else ""))
        control = port()
        nodes = {}
        for i,lima in enumerate(args.nodes):
            name = ("node-a","node-b")[i]
            node = Node(lima,name,directory,args.worker_bin,control,tag,args.guest_bin,args.profile,image_cache=args.image_cache,writable_fork=bool(args.writable_fork or args.phase2 or args.phase2_compat or args.snapshot_rounds), memory_mib=max(768, args.snapshot_memory_mib), memory_backend=args.snapshot_backend)
            stack.callback(node.close)
            nodes[name] = node
        if args.container_node:
            if not args.image_cache:
                parser.error("--container-node requires --image-cache")
            extra = Node(args.container_node,"node-container",directory,args.worker_bin,control,tag+"-ctr",None,args.profile,
                         driver="container",image_cache=args.image_cache,quota_volume=args.phase2)
            stack.callback(extra.close)
            nodes[extra.name] = extra
        tokens = [secrets.token_urlsafe(32) for _ in range(3)]
        cfg = {"listen":f"127.0.0.1:{control}", "workers":{k:f"https://127.0.0.1:{v.host_port}" for k,v in nodes.items()},
               "limits":{"per_user":2 if args.writable_fork else 1,"per_tenant":2,"queue":8,"idle_seconds":-1},
               "credentials":{}, "tls":{k:str(directory/v) for k,v in
                   {"cert":"basalt-server.pem","key":"basalt-server.key","ca":"ca.pem"}.items()}}
        if args.native_bundle:
            name,url=start_native(stack,directory,args.server_bin,args.native_bundle,control)
            cfg["workers"][name]=url
        for token,(tenant,owner) in zip(tokens,[("red","alice"),("red","other"),("blue","bob")]):
            cfg["credentials"][hashlib.sha256(token.encode()).hexdigest()] = {
                "tenant":tenant,"owner":owner,"permissions":["read","execute","manage","nodes"]}
        config = directory/"server.json"
        if args.phase2 or args.phase2_compat:
            from phase2_roundtrip import configure
            configure(cfg, directory, args.profile, args.image)
        config.write_text(json.dumps(cfg))
        sql("CREATE SCHEMA "+schema)
        stack.callback(sql,"DROP SCHEMA "+schema+" CASCADE")
        log = stack.enter_context((directory/"server.log").open("w+"))
        process = subprocess.Popen([args.server_bin,"server","--config",config],
                                   env={**os.environ,"BASALT_DATABASE_URL":dsn,"BASALT_PILOT_METRICS":"1"},stdout=log,stderr=log)
        stack.callback(stop_process, process)
        apis = [API("https://"+cfg["listen"],directory/"ca.pem",tok) for tok in tokens]
        def ready():
            if process.poll() is not None:
                raise RuntimeError("control service exited")
            try:
                return len(apis[0].request("GET","/v1/nodes")) == len(cfg["workers"])
            except urllib.error.URLError:
                return False
        tracked = []
        try:
            until(ready, 45)
            print("Registered workers:", ", ".join(cfg["workers"]), flush=True)
            if args.snapshot_rounds:
                from snapshot_roundtrip import exercise_snapshot
                exercise_snapshot(apis, tracked, args.profile, args.snapshot_rounds, args.snapshot_memory_mib, args.snapshot_backend)
                return
            if args.phase2_compat:
                from phase2_compat import exercise as exercise_compat
                exercise_compat(apis[0], args.phase2_compat, args.profile, tracked)
                return
            if args.phase2:
                from phase2_roundtrip import exercise_clients
                exercise_clients(apis, directory/"ca.pem", args.server_bin, tracked)
                return
            if args.writable_fork:
                writable_fork(apis[0], args.profile, tracked)
                return
            if args.container_node:
                test_container(apis,nodes["node-container"],tracked,directory,args.server_bin,db_env,schema)
            if args.image_cache and args.guest_bin:
                remote_pipeline(apis[0],directory,args.server_bin,"microvm","alpine:latest",args.profile)
                print("Verified remote Firecracker Pipeline with Alpine",flush=True)
            if args.native_bundle:
                remote_pipeline(apis[0],directory,args.server_bin,"native","")
                print("Verified remote macOS native Pipeline",flush=True)
            exercise(apis,{k:v for k,v in nodes.items() if k!="node-container"},tracked,args.profile,tag if args.guest_bin else None)
        except BaseException:
            log.seek(0)
            print(log.read()[-4000:],flush=True)
            for node in nodes.values():
                node.shell("sudo","journalctl","-u",node.unit,"-n","8","--no-pager")
            raise
        finally:
            for api,task in tracked:
                api.request("DELETE","/v1/sandboxes/"+task,expected=202)
                api.task(task,"deleted")
        for n in map(int, args.levels.split(",")):
            sample([apis[0], apis[2]], n, {"storage":args.profile, "cpus":1, "memory_mib":768, "disk_gib":3}, 120)
        log.flush()
        lines = Path(log.name).read_text().splitlines()
        active = [int(line.rsplit("pilot_reconcile_active=", 1)[1])
                  for line in lines if "pilot_reconcile_active=" in line]
        if active:
            print(json.dumps({"peak_reconciles": max(active)}), flush=True)


if __name__ == "__main__":
    main()
