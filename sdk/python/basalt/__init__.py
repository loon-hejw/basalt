"""Client for a basalt controller's HTTPS v1 API."""
import base64, binascii, json, os, re, socket, ssl, time, uuid
from http.client import HTTPConnection, HTTPException
from urllib import error, parse, request

_RUNNERS = {"python": ["python3", "-c"], "node": ["node", "-e"], "bash": ["bash", "-lc"]}


def _default_local_socket():
    rd = os.environ.get("XDG_RUNTIME_DIR", "")
    return os.path.join(rd, "basalt-local.sock") if rd and os.path.isabs(rd) else f"/tmp/basalt-local-{os.getuid()}.sock"


def _b64decode(value, msg, unknown=False):
    try:
        if not isinstance(value, str): raise TypeError("expected base64 string")
        return base64.b64decode(value, validate=True)
    except (KeyError, TypeError, ValueError, binascii.Error) as exc:
        raise APIError(502, msg, unknown) from exc


def _checked_offset(offset):
    if type(offset) is not int or offset < 0: raise ValueError("expected a nonnegative byte offset")
    return offset


class _UnixHTTPConnection(HTTPConnection):
    def __init__(self, host, socket_path, timeout=None):
        super().__init__(host, timeout=timeout)
        self._socket_path = socket_path
    def connect(self):
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        if self.timeout is not None: sock.settimeout(self.timeout)
        sock.connect(self._socket_path)
        self.sock = sock


class _UnixHTTPHandler(request.AbstractHTTPHandler):
    def __init__(self, socket_path):
        super().__init__()
        self._socket_path = socket_path
    def http_open(self, req):
        return self.do_open(lambda host, **kw: _UnixHTTPConnection(host, self._socket_path, timeout=kw.get("timeout")), req)
    http_request = request.AbstractHTTPHandler.do_request_


class APIError(RuntimeError):
    def __init__(self, status, message, outcome_unknown=False, retry_after=None):
        super().__init__(message)
        self.status, self.retry_after, self.outcome_unknown = status, retry_after, outcome_unknown


class _NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, *args): return None


def _process_page(page, process_id, offset):
    if (not isinstance(page, dict) or page.get("process_id") != process_id or
            page.get("state") not in ("running", "exited") or type(page.get("next")) is not int or
            type(page.get("end")) is not int or not offset <= page["next"] <= page["end"]):
        raise APIError(502, "invalid process output")
    earliest = page.get("earliest")
    if type(earliest) is not int or not 0 <= earliest <= page["end"]:
        raise APIError(502, "invalid process replay window")
    expected, frames = max(offset, earliest), page.get("frames") or []
    for frame in frames:
        if not isinstance(frame, dict) or frame.get("offset") != expected or frame.get("channel") not in ("stdout", "stderr", "pty"):
            raise APIError(502, "invalid process output frame")
        frame["data"] = _b64decode(frame.get("data"), "invalid base64 process output")
        expected += len(frame["data"])
    if expected != page["next"]: raise APIError(502, "incomplete process output page")
    page["frames"] = frames
    return page


class ProcessAttachment:
    """A connection to one process. The byte offset advances after each successful read."""
    def __init__(self, client, sandbox_id, process_id, offset, connection):
        self._client, self._sandbox, self._process = client, sandbox_id, process_id
        self.offset, self._connection = offset, connection
    def read(self):
        page = json.loads(self._connection.recv(timeout=self._client._timeout))
        if isinstance(page, dict) and "error" in page and "process_id" not in page: raise APIError(409, page["error"])
        page = _process_page(page, self._process, self.offset)
        self.offset = page["next"]
        return page
    def write(self, data: bytes, *, eof=False):
        if len(data) > 65536: raise ValueError("process input frame exceeds 64 KiB")
        self._connection.send(json.dumps({"data": base64.b64encode(data).decode("ascii"), "eof": eof}))
    def close(self): self._connection.close()
    def reconnect(self):
        self.close()
        return self._client.attach_process(self._sandbox, self._process, offset=self.offset)
    def __enter__(self): return self
    def __exit__(self, *_): self.close()


class Client:
    def __init__(self, url: str, token: str = "", *, tls: ssl.SSLContext = None, timeout=660):
        address = parse.urlsplit(url)
        self._token, self._timeout, self._tls = token, timeout, tls
        if address.scheme in ("local", "unix"):
            sock_path = address.path if address.scheme == "unix" and address.path else _default_local_socket()
            self._base, self._http = "http://localhost/v1", request.build_opener(_NoRedirect(), _UnixHTTPHandler(sock_path))
            return
        if address.scheme == "http" and address.hostname in ("127.0.0.1", "localhost", "::1") and address.username is None and not address.query and not address.fragment:
            self._base, self._http = url.rstrip("/") + "/v1", request.build_opener(_NoRedirect(), request.HTTPHandler())
            return
        if address.scheme != "https" or not address.hostname or address.username is not None or address.query or address.fragment:
            raise ValueError("controller URL must be HTTPS, loopback HTTP, or local:///unix://")
        self._base, self._http = url.rstrip("/") + "/v1", request.build_opener(_NoRedirect(), request.HTTPSHandler(context=tls))

    @property
    def token(self) -> str: return self._token

    @classmethod
    def local(cls, socket_path: str = None, *, timeout=660):
        return cls(("unix://" + socket_path) if socket_path else "local://", "", timeout=timeout)

    def _request(self, method, path, body=None, key=None, *, timeout=None, on_output=None, claim_info=False):
        headers = {"Accept": "application/vnd.basalt.exec-ndjson" if on_output is not None else "application/json"}
        if self._token: headers["Authorization"] = "Bearer " + self._token
        if key is not None: headers["Idempotency-Key"] = key
        data = None
        if body is not None:
            headers["Content-Type"], data = "application/json", json.dumps(body).encode()
        req = request.Request(self._base + path, data=data, headers=headers, method=method)
        try:
            with self._http.open(req, timeout=self._timeout if timeout is None else timeout) as resp:
                if on_output is not None: return self._frames(resp, on_output)
                if getattr(resp, "status", 200) == 204:
                    return None
                raw = resp.read()
                if not raw:
                    return None
                try:
                    result = json.loads(raw.decode("utf-8"))
                except (ValueError, UnicodeDecodeError) as exc:
                    if method == "POST" and path.endswith("/processes"):
                        raise APIError(502, "process start response is incomplete", True) from exc
                    raise
                return {"task": result, "source": resp.headers.get("X-Basalt-Claim")} if claim_info else result
        except error.HTTPError as exc:
            with exc: raw = exc.read(65536)
            try: result = json.loads(raw)
            except (ValueError, UnicodeDecodeError): result = {}
            if not isinstance(result, dict): result = {}
            if path.endswith("/merge") and exc.code == 409 and result.get("status") == "conflict": return result
            raise APIError(exc.code, result.get("error", str(exc)), result.get("outcome_unknown", False), exc.headers.get("Retry-After")) from exc
        except (OSError, HTTPException) as exc:
            if on_output is not None: raise APIError(502, "exec outcome unknown after disconnect", True) from exc
            if method == "POST" and path.endswith("/processes"): raise APIError(502, "process start outcome unknown after disconnect", True) from exc
            raise

    @staticmethod
    def _id(sandbox_id):
        if not isinstance(sandbox_id, str) or not re.fullmatch("[0-9a-f]{24}", sandbox_id): raise ValueError("invalid sandbox ID")
        return sandbox_id

    def _task(self, sid): return "/sandboxes/" + self._id(sid)
    def _process(self, sid, pid): return self._task(sid) + "/processes/" + self._id(pid)
    def _call(self, sid, body, **kw): return self._request("POST", self._task(sid) + "/call", body, **kw)
    def call(self, sandbox_id: str, body: dict, **kw): return self._call(sandbox_id, body, **kw)
    def _post(self, sid, suffix, body=None, key=None): return self._request("POST", self._task(sid) + suffix, body, key)
    def create(self, spec: dict, *, idempotency_key=None): return self._request("POST", "/sandboxes", spec, idempotency_key or uuid.uuid4().hex)
    def claim(self, template: str, *, workspace=None, idempotency_key=None): return self.claim_with_info(template, workspace=workspace, idempotency_key=idempotency_key)["task"]
    def claim_with_info(self, template: str, *, workspace=None, idempotency_key=None):
        return self._request("POST", "/sandboxclaims", {"template": template, **({"workspace_id": workspace} if workspace else {})},
                             idempotency_key or uuid.uuid4().hex, claim_info=True)
    def release(self, sandbox_id: str): return self._request("DELETE", "/sandboxclaims/" + self._id(sandbox_id))
    def get(self, sandbox_id: str): return self._request("GET", self._task(sandbox_id))
    def list(self, *, after=None): return self._request("GET", "/sandboxes" + (f"?after={self._id(after)}" if after is not None else ""))

    def wait(self, sandbox_id: str, state="running", *, timeout=120):
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0: raise TimeoutError(f"sandbox {sandbox_id} did not reach {state}")
            task = self._request("GET", self._task(sandbox_id), timeout=min(self._timeout, remaining))
            if task["state"] == state: return task
            if task["state"] in {"completed", "failed", "deleted", "faulted"}: raise RuntimeError(task.get("error") or f"sandbox entered {task['state']}")
            time.sleep(min(0.25, max(0, deadline - time.monotonic())))

    @staticmethod
    def _command(args, timeout_seconds, env, working_dir):
        if isinstance(args, (str, bytes)) or isinstance(env, (str, bytes)): raise TypeError("pass argument and environment vectors")
        return {"op": "exec", "args": list(args), "timeout_seconds": timeout_seconds,
                **({"env": list(env)} if env is not None else {}), **({"working_dir": working_dir} if working_dir is not None else {})}

    def exec(self, sandbox_id: str, args, *, timeout_seconds=0, env=None, working_dir=None):
        return self._call(sandbox_id, self._command(args, timeout_seconds, env, working_dir))
    def run_code(self, sandbox_id: str, code: str, *, language="python", timeout_seconds=30):
        if language not in _RUNNERS: raise ValueError(f"unsupported language {language!r}")
        return self.exec(sandbox_id, [*_RUNNERS[language], code], timeout_seconds=timeout_seconds)
    def start_process(self, sandbox_id, args, *, pty=False, rows=0, cols=0, env=None, working_dir=None, timeout_seconds=0):
        cmd = self._command(args, timeout_seconds, env, working_dir); del cmd["op"]; cmd.update(pty=pty, rows=rows, cols=cols)
        return self._post(sandbox_id, "/processes", cmd)
    def list_processes(self, sandbox_id): return self._request("GET", self._task(sandbox_id) + "/processes")
    def signal_process(self, sandbox_id, process_id, signal="TERM"): return self._request("POST", self._process(sandbox_id, process_id) + "/signal", {"signal": signal})
    def resize_pty(self, sandbox_id, process_id, rows, cols): return self._request("POST", self._process(sandbox_id, process_id) + "/resize", {"rows": rows, "cols": cols})
    def process_output(self, sandbox_id, process_id, *, offset=0):
        return _process_page(self._request("GET", f"{self._process(sandbox_id, process_id)}/output?offset={_checked_offset(offset)}"), process_id, offset)
    def attach_process(self, sandbox_id, process_id, *, offset=0):
        from websockets.sync.client import connect
        uri = f"wss{self._base[len('https'):]}{self._process(sandbox_id, process_id)}/attach?offset={_checked_offset(offset)}"
        conn = connect(uri, ssl=self._tls, additional_headers={"Authorization": "Bearer " + self._token},
                       open_timeout=self._timeout, close_timeout=2, compression=None, max_size=256 << 10)
        return ProcessAttachment(self, sandbox_id, process_id, offset, conn)
    def preview(self, sandbox_id: str, port: int):
        if type(port) is not int or not 1 <= port <= 65535: raise ValueError("invalid preview port")
        return self._post(sandbox_id, f"/preview/{port}")
    def preview_url(self, sandbox_id, port): return self.preview(sandbox_id, port)["url"]
    def list_nodes(self): return self._request("GET", "/nodes")
    def _resource(self, sid, op, **fields): return json.loads(base64.b64decode(self._call(sid, {"op": op, **fields})["data"], validate=True))
    def workspace_tree(self, sandbox_id, path=".", *, cursor=""): return self._resource(sandbox_id, "workspace_tree", path=path, cursor=cursor)
    def execution_logs(self, sandbox_id, *, cursor=""): return self._resource(sandbox_id, "execution_logs", cursor=cursor)
    def execution_log(self, sandbox_id, execution_id): return self._resource(sandbox_id, "execution_log", path=self._id(execution_id))
    def fork(self, sandbox_id: str, count=1, *, idempotency_key=None, from_checkpoint=None, mode=None):
        body = {"count": count, **({"from_checkpoint": self._id(from_checkpoint)} if from_checkpoint is not None else {}),
                **({"mode": mode} if mode is not None else {})}
        return self._post(sandbox_id, "/fork", body, idempotency_key or uuid.uuid4().hex)
    def checkpoint(self, sandbox_id: str, *, name=None): return self._post(sandbox_id, "/checkpoints", {"name": name} if name is not None else None)
    def list_checkpoints(self, sandbox_id: str): return self._request("GET", self._task(sandbox_id) + "/checkpoints")
    def rewind(self, sandbox_id: str, checkpoint_id: str): return self._post(sandbox_id, "/rewind", {"checkpoint_id": self._id(checkpoint_id)})
    def merge(self, child: str): return self._post(child, "/merge")
    def _workspace(self, sid, op, revision, resolve):
        if resolve is not None and isinstance(resolve, (str, bytes)): raise TypeError("pass a sequence of conflict paths")
        return self._call(sid, {"op": op, **({"revision": revision} if revision is not None else {}),
                                **({"resolve": list(resolve)} if resolve is not None else {})})["workspace"]
    def workspace_save(self, sandbox_id: str, *, revision=None, resolve=None): return self._workspace(sandbox_id, "workspace_save", revision, resolve)
    def workspace_sync(self, sandbox_id: str, *, revision=None, resolve=None): return self._workspace(sandbox_id, "workspace_sync", revision, resolve)

    @staticmethod
    def _frames(response, on_output):
        limit = 12 << 20
        while True:
            try: line = response.readline(limit + 1)
            except (OSError, HTTPException) as exc: raise APIError(502, "exec outcome unknown after disconnect", True) from exc
            if not line or len(line) > limit: raise APIError(502, "incomplete exec stream", True)
            try: frame = json.loads(line)
            except (ValueError, UnicodeDecodeError) as exc: raise APIError(502, "invalid exec frame", True) from exc
            if not isinstance(frame, dict): raise APIError(502, "invalid exec frame", True)
            ch = frame.get("channel")
            if ch == "result":
                res = frame.get("result")
                if not isinstance(res, dict) or type(res.get("exit_code")) is not int: raise APIError(502, "invalid terminal exec result", True)
                if res.get("error"): raise APIError(502, res["error"], bool(res.get("outcome_unknown")))
                return res
            if ch not in ("stdout", "stderr"): raise APIError(502, "invalid exec frame", True)
            on_output(ch, _b64decode(frame.get("data"), "invalid exec output frame", True))

    def exec_stream(self, sandbox_id: str, args, on_output, *, timeout_seconds=0, env=None, working_dir=None):
        if isinstance(args, (str, bytes)) or not callable(on_output): raise TypeError("pass an argument vector and an output callback")
        return self._call(sandbox_id, self._command(args, timeout_seconds, env, working_dir), on_output=on_output)
    def put(self, sandbox_id: str, path: str, data: bytes):
        self._call(sandbox_id, {"op": "write", "path": path, "data": base64.b64encode(data).decode("ascii")})
    def read(self, sandbox_id: str, path: str) -> bytes:
        return base64.b64decode(self._call(sandbox_id, {"op": "read", "path": path}).get("data", ""), validate=True)
    def install(self, sandbox_id: str, packages):
        if isinstance(packages, (str, bytes)): raise TypeError("pass a sequence of package names")
        return self._post(sandbox_id, "/install", {"packages": list(packages)})
    def start(self, sandbox_id: str): return self._post(sandbox_id, "/start")
    def pause(self, sandbox_id: str): return self._post(sandbox_id, "/pause")
    def resume(self, sandbox_id: str, *, allow_disk_fallback: bool = False): return self._post(sandbox_id, "/resume", {"allow_disk_fallback": allow_disk_fallback})
    def stop(self, sandbox_id: str): return self._post(sandbox_id, "/stop")
    def remove(self, sandbox_id: str): return self._request("DELETE", self._task(sandbox_id))
    def usage(self, *, since=None, until=None, after=None, limit=None, tenant=None):
        params = {k: str(v) if k == "limit" else v for k, v in
                  (("from", since), ("until", until), ("after", after), ("limit", limit), ("tenant", tenant)) if v is not None}
        return self._request("GET", "/usage" + (("?" + parse.urlencode(params)) if params else ""))


from .browser import BrowserSession
from .rl import RolloutPool, clone_checkpoint, publish_checkpoint
