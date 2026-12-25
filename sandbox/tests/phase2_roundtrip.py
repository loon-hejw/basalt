"""Public client acceptance for cluster-lima.py --phase2 (two real Linux backends)."""
import base64, hashlib, json, os, secrets, subprocess, sys, tarfile
from pathlib import Path
from urllib.parse import urlsplit
from cluster_capacity import until
from harness import CLI, build_busybox_tar

ROOT, PORT = Path(__file__).resolve().parents[2], 23111


def fixture_image(directory, binary, node):
    busybox = subprocess.check_output(["limactl", "shell", "--workdir=/", node, "--", "cat", "/bin/busybox"])
    archive, store = directory / "phase2.tar", directory / "fixture-store"
    build_busybox_tar(archive, busybox, applets=("sh", "cat", "stty", "sleep"),
                      dirs=("bin", "etc", "dev", "proc", "sys", "tmp", "workspace", "home", "home/sandbox", "var", "var/tmp", "root"))
    subprocess.run([binary, "image", "import", archive, "phase2:local"], check=True, env={**os.environ, "BASALT_ROOT": str(store)})
    bundle = directory / "phase2-store.tar.gz"
    with tarfile.open(bundle, "w:gz") as cache:
        for entry in sorted(store.iterdir()): cache.add(entry, arcname=entry.name)
    return bundle


def configure(cfg, directory, profile, image):
    key = directory / "preview.key"; key.write_bytes(secrets.token_bytes(32)); key.chmod(0o600)
    control = cfg["listen"]
    cfg["preview"] = {"control_origin": "https://" + control, "domain": "preview.test:" + control.split(":")[1], "signing_key_file": str(key)}
    policy = {"version": 1, "network": "none", "allow_preview_ports": [PORT]}
    cfg["limits"].update(per_user=4, per_tenant=4)
    cfg["templates"] = {
        d: {"version": "p2", "spec": {"kind": "session", "driver": d, "image": image, "storage": "local" if d == "container" else profile,
                                      "cpus": 0.5 if d == "container" else 1, "memory_mib": 256, "disk_gib": 3, "policy": policy}}
        for d in ("container", "microvm")}


def drain_until_exit(att):
    streams = {}
    while True:
        page = att.read()
        for f in page["frames"]: streams[f["channel"]] = streams.get(f["channel"], b"") + f["data"]
        if page["state"] == "exited" and page["next"] == page["end"]: return page, streams


def terminal(client, sid):
    script = 'stty -echo; printf ready; IFS= read -r word; printf "answer=%s " "$word"; stty size; exit 7'
    pid = client.start_process(sid, ["/bin/sh", "-c", script], pty=True, rows=20, cols=60)["process_id"]
    assert any(p["process_id"] == pid for p in client.list_processes(sid))
    with client.attach_process(sid, pid) as first:
        before = b""
        while b"ready" not in before: before += b"".join(f["data"] for f in first.read()["frames"])
        client.resize_pty(sid, pid, 31, 91)
        second = first.reconnect()
    with second:
        second.write(b"python\n")
        page, streams = drain_until_exit(second)
        assert set(streams) <= {"pty"} and page["exit_code"] == 7 and b"answer=python 31 91" in streams.get("pty", b"") and b"ready" not in streams.get("pty", b"")
    flood = client.start_process(sid, ["/bin/busybox", "head", "-c", "4325376", "/dev/zero"])["process_id"]
    until(lambda: any(p["process_id"] == flood and p["state"] == "exited" for p in client.list_processes(sid)), 30)
    page = client.process_output(sid, flood)
    assert page["end"] == 4325376 and page["earliest"] > 0 and page["truncated"] and page["next"] - page["earliest"] <= 65536
    pipe = client.start_process(sid, ["/bin/sh", "-c", "cat; printf err >&2"])["process_id"]
    with client.attach_process(sid, pipe) as term:
        term.write(b"\x00\xff", eof=True)
        _, streams = drain_until_exit(term)
        assert streams == {"stdout": b"\x00\xff", "stderr": b"err"}, streams
    sleeper = client.start_process(sid, ["/bin/sleep", "90"])["process_id"]
    client.signal_process(sid, sleeper, "TERM")
    until(lambda: client.process_output(sid, sleeper).get("exit_code") == 143, 15)
    return pid


def mcp(api, client, sid):
    assert {"start_process", "stop_process", "read_process_output"} <= {t["name"] for t in api.mcp(sid, "tools/list", {})["tools"]}
    invoke = lambda name, **fields: api.mcp(sid, "tools/call", {"name": name, "arguments": fields})["structuredContent"]
    pid = invoke("start_process", args=["/bin/sh", "-c", "printf mcp-ready; exec /bin/sleep 90"])["process_id"]
    until(lambda: invoke("read_process_output", process_id=pid)["end"] > 0, 20)
    invoke("stop_process", process_id=pid)
    until(lambda: client.process_output(sid, pid).get("exit_code") == 143, 20)


def exercise_clients(apis, ca, binary, tracked):
    sys.path.insert(0, str(ROOT / "sdk/python"))
    from basalt import APIError, Client
    from playwright.sync_api import sync_playwright

    api = apis[0]; client = Client(api.url, api.token, tls=api.ssl, timeout=45)
    env = {**os.environ, "BASALT_SERVER": api.url, "BASALT_TOKEN": api.token, "BASALT_CA": str(ca),
           "NODE_EXTRA_CA_CERTS": str(ca), "NO_PROXY": "127.0.0.1,localhost,.preview.test"}
    cli = CLI([binary, "sandbox"], env=env, timeout=90)
    def denied(fn, statuses):
        try: fn()
        except APIError as exc: assert exc.status in statuses, (exc.status, str(exc))
        else: raise AssertionError("expected the controller to refuse this operation")
    def open_preview(page, url):
        page.goto(url); page.get_by_label("Controller bearer token").fill(api.token)
        page.get_by_role("button", name="Open preview").click()
        page.wait_for_function("document.querySelector('#check')?.textContent === 'preview-ready'")

    pubkey = subprocess.check_output(["openssl", "x509", "-in", ca.with_name("basalt-server.pem"), "-pubkey", "-noout"])
    fp = base64.b64encode(hashlib.sha256(subprocess.check_output(["openssl", "pkey", "-pubin", "-outform", "DER"], input=pubkey)).digest()).decode("ascii")
    with sync_playwright() as pw:
        browser = pw.chromium.launch(args=["--host-resolver-rules=MAP *.preview.test 127.0.0.1", "--no-proxy-server", "--ignore-certificate-errors-spki-list=" + fp])
        for driver in ("microvm", "container"):
            sid = cli.json("claim", "--idempotency-key", driver, driver)["id"]; tracked.append((api, sid))
            assert cli.json("claim", "--idempotency-key", driver, driver)["id"] == sid
            task = api.task(sid, "running"); assert task["spec"]["driver"] == driver and any(t["id"] == sid for t in cli.json("ps"))
            print(driver, "claim and placement passed", flush=True)
            assert client.exec(sid, ["/bin/sh", "-c", "printf recorded"])["stdout"] == "recorded" and cli.json("logs", sid)
            original_pid = terminal(client, sid)
            print(driver, "Python PTY, resize, reconnect, exit and replay window passed", flush=True)
            subprocess.run(["node", ROOT / "sdk/tests/process-roundtrip.mjs", sid], check=True, env=env, timeout=90)
            mcp(api, client, sid); print(driver, "MCP start, output and TERM passed", flush=True)
            child, = cli.json("fork", "--idempotency-key", "fork-" + driver, sid)["children"]; tracked.append((api, child)); api.task(child, "running")
            denied(lambda: client.process_output(child, original_pid), (404,))
            client.put(child, "from-child", b"merged")
            sleeper = client.start_process(sid, ["/bin/sleep", "90"])["process_id"]
            denied(lambda: client.merge(child), (409,))
            client.signal_process(sid, sleeper, "TERM"); until(lambda: client.process_output(sid, sleeper).get("exit_code") == 143, 20)
            assert cli.json("merge", child)["status"] == "merged" and client.read(sid, "from-child") == b"merged"
            client.remove(child); client.wait(child, "deleted"); tracked.remove((api, child))
            client.put(sid, "index.html", b'<p id="check"></p><script src="asset.js"></script>')
            client.put(sid, "asset.js", b'document.getElementById("check").textContent="preview-ready"')
            files = client.exec(sid, ["/bin/sh", "-ec", "cat /workspace/index.html /workspace/asset.js"])
            assert files["exit_code"] == 0 and "preview-ready" in files.get("stdout", ""), files
            httpd = ["/bin/busybox", "httpd", "-f", "-p", f"127.0.0.1:{PORT}", "-h", "/workspace"]
            web = client.start_process(sid, httpd)
            denied(lambda: client.fork(sid), (409,)); denied(lambda: client.preview_url(sid, PORT + 1), (403,)); denied(lambda: client.preview_url(sid, 3128), (400, 403))
            for other in apis[1:]:
                peer = Client(api.url, other.token, tls=api.ssl)
                denied(lambda: peer.preview_url(sid, PORT), (403, 404)); denied(lambda: peer.list_processes(sid), (403, 404))
            url = cli.out("preview", sid, PORT); assert url == client.preview_url(sid, PORT)
            ctx = browser.new_context()
            try:
                page = ctx.new_page(); open_preview(page, url)
                assert urlsplit(page.url).hostname == f"{PORT}-{sid}.preview.test", page.url
                print(driver, "browser main document and relative JS passed", flush=True)
                pid = web["process_id"]
                with client.attach_process(sid, pid) as att: assert att.read()["state"] == "running"; client.stop(sid); client.wait(sid, "stopped")
                assert page.reload().status in (403, 409)
                client.start(sid); client.wait(sid); denied(lambda: client.process_output(sid, pid), (404, 409))
                assert page.reload().status in (403, 409)
                client.start_process(sid, httpd); ctx.clear_cookies(); open_preview(page, url)
                cli.run("release", sid); client.wait(sid, "deleted")
                assert page.reload().status in (403, 404, 409); tracked.remove((api, sid))
            finally: ctx.close()
            print(driver, "fork, merge, ownership, release and revoked handles/preview passed", flush=True)
            spec = {k: task["spec"][k] for k in ("kind", "driver", "image", "storage", "cpus", "memory_mib", "disk_gib")}
            spec["policy"] = {"version": 1, "max_output_bytes": 512}
            limited = client.create(spec)["id"]; tracked.append((api, limited)); client.wait(limited)
            capped = client.start_process(limited, ["/bin/sh", "-c", "read go; /bin/busybox head -c 65536 /dev/zero"])["process_id"]
            with client.attach_process(limited, capped) as live:
                live.write(b"go\n", eof=True); page, streams = drain_until_exit(live)
                assert sum(len(v) for v in streams.values()) == 512 and page["truncated"]
            page = client.process_output(limited, capped)
            assert page["truncated"] and page["end"] == 512 and page["next"] == 512
            client.remove(limited); client.wait(limited, "deleted"); tracked.remove((api, limited))
            print(driver, "explicit process output policy passed", flush=True)
        browser.close()
