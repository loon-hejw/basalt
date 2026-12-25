"""Shared test harness helpers for basalt sandbox E2E scripts."""
import filecmp, io, json, math, os, secrets, select, shutil, socket, subprocess, tarfile, urllib.error, urllib.parse
from pathlib import Path
from cluster_capacity import API, until


class CLI:
    def __init__(self, prefix, env=None, timeout=150):
        self.prefix, self.env, self.timeout = [str(x) for x in prefix], env, timeout
    def with_prefix(self, *extra): return CLI([*self.prefix, *extra], self.env, self.timeout)
    def run(self, *args, check=True, expected=0, stdin=None, env=None):
        p = subprocess.run([*self.prefix, *(str(a) for a in args)], input=stdin, capture_output=True, text=True,
                           env=self.env if env is None else env, timeout=self.timeout)
        if check and ((p.returncode == 0) if expected is None else (p.returncode != expected)):
            raise AssertionError((args, p.returncode, p.stdout, p.stderr))
        return p
    def out(self, *args, **kw): return self.run(*args, **kw).stdout.strip()
    def json(self, *args, **kw): return json.loads(self.out(*args, **kw))


def stop_process(process, timeout=15):
    if process and process.poll() is None:
        process.terminate()
        try: process.wait(timeout=timeout)
        except subprocess.TimeoutExpired: process.kill(); process.wait()


def free_port():
    with socket.socket() as sock: sock.bind(("127.0.0.1", 0)); return sock.getsockname()[1]


class TempPKI:
    def __init__(self, directory, cn="pilot-ca"):
        self.dir = Path(directory)
        subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "1",
                        "-keyout", self.dir / "ca.key", "-out", self.dir / "ca.pem", "-subj", "/CN=" + cn], stderr=subprocess.DEVNULL, check=True)
    def issue(self, name, extra=""):
        path, opts = self.dir / name, self.dir / f"{name}.ext"
        opts.write_text(f"subjectAltName=DNS:{name}{extra}\nextendedKeyUsage=serverAuth,clientAuth\n")
        subprocess.run(["openssl", "req", "-new", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
                        "-keyout", f"{path}.key", "-out", f"{path}.csr", "-subj", "/CN=" + name], stderr=subprocess.DEVNULL, check=True)
        subprocess.run(["openssl", "x509", "-req", "-in", f"{path}.csr", "-CA", self.dir / "ca.pem", "-CAkey", self.dir / "ca.key",
                        "-CAcreateserial", "-days", "1", "-extfile", opts, "-out", f"{path}.pem"], stderr=subprocess.DEVNULL, check=True)
    def tls_dict(self, name, prefix=None):
        b = str(self.dir if prefix is None else prefix)
        return {"cert": f"{b}/{name}.pem", "key": f"{b}/{name}.key", "ca": f"{b}/ca.pem"}


def ephemeral_pg(stack, prefix="lksb_probe_"):
    subprocess.run(["local-pg", "guard", "basalt-sandbox"], check=True)
    dsn = subprocess.check_output(["sh", "-ec", 'eval "$(local-pg env basalt-sandbox --target host --format shell)"; printf %s "$LOCAL_PG_DSN"'], text=True)
    schema, u = prefix + secrets.token_hex(6), urllib.parse.urlsplit(dsn)
    scoped = urllib.parse.urlunsplit(u._replace(query=urllib.parse.urlencode(dict(urllib.parse.parse_qsl(u.query), search_path=schema))))
    db_env = {**os.environ, "PGHOST": u.hostname or "", "PGPORT": str(u.port or 5432), "PGDATABASE": urllib.parse.unquote(u.path.lstrip("/")),
              "PGUSER": urllib.parse.unquote(u.username or ""), "PGPASSWORD": urllib.parse.unquote(u.password or ""), "PGOPTIONS": "-c search_path=" + schema}
    sql = lambda q: subprocess.check_output(["psql", "-XqtA", "-v", "ON_ERROR_STOP=1", "-c", q], env=db_env, text=True).strip()
    sql("CREATE SCHEMA " + schema); stack.callback(sql, "DROP SCHEMA " + schema + " CASCADE")
    return scoped, db_env, schema, sql


def start_native_worker(stack, pki, directory, binary, bundle, control_port, name="node-native", cpus=1, memory=768):
    pki.issue(name)
    listen = f"127.0.0.1:{free_port()}"
    path = directory / f"{name}.json"
    path.write_text(json.dumps({"id": name, "listen": listen, "server": f"https://127.0.0.1:{control_port}", "cpus": cpus,
                                "memory_mib": memory, "start_slots": 1, "drivers": ["native"], "bundle": str(Path(bundle).resolve()),
                                "state_root": str(directory / "native-state"), "tls": pki.tls_dict(name)}))
    log = stack.enter_context((directory / "native.log").open("w+"))
    proc = subprocess.Popen([binary, "worker", "--config", path], stdout=log, stderr=log)
    stack.callback(stop_process, proc)
    return name, "https://" + listen


def start_controller(stack, pki, directory, binary, cfg, dsn, tokens, extra_env=None, log_name="server.log"):
    config = directory / "server.json"; config.write_text(json.dumps(cfg))
    log = stack.enter_context((directory / log_name).open("w+"))
    proc = subprocess.Popen([binary, "server", "--config", config], env={**os.environ, "BASALT_DATABASE_URL": dsn, **(extra_env or {})}, stdout=log, stderr=log)
    stack.callback(stop_process, proc)
    apis = [API("https://" + cfg["listen"], pki.dir / "ca.pem", tok) for tok in tokens]
    def ready():
        if proc.poll() is not None: raise RuntimeError("control service exited")
        try: return len(apis[0].get("/v1/nodes")) == len(cfg["workers"])
        except urllib.error.URLError: return False
    until(ready, 45)
    return proc, apis, log


class StdioMCP:
    def __init__(self, command, task, env=None, timeout=180, client_name="test"):
        self._cmd, self._env, self._timeout, self._name, self._seq, self._proc = [*command, "mcp", task], env, timeout, client_name, 0, None
    def __enter__(self):
        self._proc = subprocess.Popen(self._cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=self._env)
        self.init = self.rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": self._name, "version": "1"}})
        self.rpc("notifications/initialized", {}, notify=True)
        return self
    def __exit__(self, *_):
        if self._proc: self._proc.stdin.close(); self._proc.wait(timeout=15)
    def rpc(self, method, params, notify=False):
        frame = {"jsonrpc": "2.0", "method": method, "params": params}
        if not notify: self._seq += 1; frame["id"] = self._seq
        self._proc.stdin.write((json.dumps(frame) + "\n").encode()); self._proc.stdin.flush()
        if notify: return None
        if not select.select([self._proc.stdout], [], [], self._timeout)[0]: raise TimeoutError(method)
        resp = json.loads(self._proc.stdout.readline())
        assert resp["id"] == self._seq and "result" in resp, resp
        return resp["result"]
    def tools(self): return {t["name"] for t in self.rpc("tools/list", {})["tools"]}
    def call(self, tool, arguments=None, rejected=False):
        out = self.rpc("tools/call", {"name": tool, "arguments": arguments or {}})
        assert bool(out.get("isError")) == rejected, (tool, out)
        return out.get("structuredContent", {})


def build_busybox_tar(dest, busybox, applets=(), dirs=("bin", "dev", "etc", "proc", "sys", "tmp"), extra_files=None):
    data = busybox if isinstance(busybox, (bytes, bytearray)) else Path(busybox).read_bytes()
    with tarfile.open(dest, "w") as tar:
        for d in dirs:
            ti = tarfile.TarInfo(d); ti.type, ti.mode = tarfile.DIRTYPE, 0o1777 if d in ("tmp", "var/tmp") else 0o755; tar.addfile(ti)
        for name, raw, mode in [("bin/busybox", data, 0o755), *(extra_files or ())]:
            ti = tarfile.TarInfo(name); ti.size, ti.mode = len(raw), mode; tar.addfile(ti, io.BytesIO(raw))
        for applet in applets:
            ti = tarfile.TarInfo("bin/" + applet); ti.type, ti.mode, ti.linkname = tarfile.SYMTYPE, 0o777, "busybox"; tar.addfile(ti)


def build_npm_fixture_tgz(dest, name, extra_pkg=None):
    with tarfile.open(dest, "w:gz") as tar:
        for fname, raw in {"package.json": json.dumps({"name": name, "version": "1.0.0", **(extra_pkg or {})}).encode(), "index.js": b"module.exports = 42;\n"}.items():
            ti = tarfile.TarInfo("package/" + fname); ti.size, ti.mode = len(raw), 0o644; tar.addfile(ti, io.BytesIO(raw))


def write_credential_catalog(directory, secret_value, host, name="GITHUB_TOKEN", catalog_name="credentials.json"):
    secret, catalog = Path(directory) / "host-secret", Path(directory) / catalog_name
    secret.write_text(secret_value); secret.chmod(0o600)
    catalog.write_text(json.dumps([{"name": name, "tenant": "local", "owner": f"uid-{os.getuid()}", "host": host, "file": str(secret)}]))
    catalog.chmod(0o600)
    return secret, catalog


def setup_private_subids(scratch, subids="root:200000:655360\n", bind_basalt=False, tmpfs_var_lib=False):
    if tmpfs_var_lib:
        subprocess.run(["mount", "-t", "tmpfs", "tmpfs", "/var/lib"], check=True); (Path("/var/lib") / "basalt").mkdir(mode=0o700)
    elif bind_basalt:
        store = Path(scratch) / "state"; store.mkdir(mode=0o700)
        subprocess.run(["mount", "--bind", str(store), "/var/lib/basalt"], check=True)
    ids = Path(scratch) / "subids"; ids.write_text(subids)
    for target in ("/etc/subuid", "/etc/subgid"): subprocess.run(["mount", "--bind", ids, target], check=True)


def inject_guest_ext4(disk, guest_binary, verify=False):
    disk = Path(disk); staged = disk.parent / "candidate-guest"; shutil.copyfile(guest_binary, staged)
    target = "/usr/local/bin/basalt-guest"
    ops = [f"rm {target}", f"write {staged.name} {target}", f"sif {target} mode 0100755", *([f"dump {target} guest-check"] if verify else [])]
    for op in ops:
        subprocess.run(["debugfs", "-w", "-R", op, disk.name], cwd=disk.parent, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    if verify and not filecmp.cmp(staged, disk.parent / "guest-check", shallow=False):
        raise RuntimeError("guest binary was not installed in the disposable disk")


def percentiles(values, qs=(50, 95), ndigits=2):
    ordered = sorted(values)
    return {f"p{q}": round(ordered[math.ceil(len(ordered) * q / 100) - 1], ndigits) for q in qs}
