"""Client for a basalt controller's HTTPS v1 API."""
import base64
import binascii
import json
from http.client import HTTPConnection, HTTPException
import os
import re
import socket
import ssl
import time
import uuid
from urllib import error, parse, request


def _default_local_socket():
    runtime_dir = os.environ.get("XDG_RUNTIME_DIR", "")
    if runtime_dir and os.path.isabs(runtime_dir):
        return os.path.join(runtime_dir, "basalt-local.sock")
    return f"/tmp/basalt-local-{os.getuid()}.sock"


class _UnixHTTPConnection(HTTPConnection):
    def __init__(self, host, socket_path, timeout=None):
        super().__init__(host, timeout=timeout)
        self._socket_path = socket_path

    def connect(self):
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        if self.timeout is not None:
            sock.settimeout(self.timeout)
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
        self.status = status
        self.retry_after = retry_after
        self.outcome_unknown = outcome_unknown


class _NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _process_page(page, process_id, offset):
    if (not isinstance(page, dict) or page.get("process_id") != process_id or
            page.get("state") not in ("running", "exited") or type(page.get("next")) is not int or
            type(page.get("end")) is not int or page["next"] < offset or page["next"] > page["end"]):
        raise APIError(502, "invalid process output")
    earliest = page.get("earliest")
    if type(earliest) is not int or not 0 <= earliest <= page["end"]:
        raise APIError(502, "invalid process replay window")
    expected = max(offset, earliest)
    frames = page.get("frames") or []
    for frame in frames:
        if not isinstance(frame, dict) or frame.get("offset") != expected or frame.get("channel") not in ("stdout", "stderr", "pty"):
            raise APIError(502, "invalid process output frame")
        try:
            frame["data"] = base64.b64decode(frame["data"], validate=True)
        except (KeyError, TypeError, ValueError, binascii.Error) as exc:
            raise APIError(502, "invalid base64 process output") from exc
        expected += len(frame["data"])
    if expected != page["next"]:
        raise APIError(502, "incomplete process output page")
    page["frames"] = frames
    return page


class ProcessAttachment:
    """A connection to one process. The byte offset advances after each successful read."""

    def __init__(self, client, sandbox_id, process_id, offset, connection):
        self._client, self._sandbox, self._process = client, sandbox_id, process_id
        self.offset, self._connection = offset, connection

    def read(self):
        page = json.loads(self._connection.recv(timeout=self._client._timeout))
        if isinstance(page, dict) and "error" in page and "process_id" not in page:
            raise APIError(409, page["error"])
        page = _process_page(page, self._process, self.offset)
        self.offset = page["next"]
        return page

    def write(self, data: bytes, *, eof=False):
        if len(data) > 65536:
            raise ValueError("process input frame exceeds 64 KiB")
        self._connection.send(json.dumps({"data": base64.b64encode(data).decode("ascii"), "eof": eof}))

    def close(self):
        self._connection.close()

    def reconnect(self):
        self.close()
        return self._client.attach_process(self._sandbox, self._process, offset=self.offset)

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, traceback):
        self.close()


class Client:
    def __init__(self, url: str, token: str = "", *, tls: ssl.SSLContext = None, timeout=660):
        address = parse.urlsplit(url)
        self._token = token
        self._timeout = timeout
        self._tls = tls
        if address.scheme in ("local", "unix"):
            sock_path = address.path if address.scheme == "unix" and address.path else _default_local_socket()
            self._base = "http://localhost/v1"
            self._http = request.build_opener(_NoRedirect(), _UnixHTTPHandler(sock_path))
            return
        if address.scheme != "https" or not address.hostname or address.username is not None or address.query or address.fragment:
            raise ValueError("controller URL must be HTTPS or local:///unix://")
        self._base = url.rstrip("/") + "/v1"
        self._http = request.build_opener(_NoRedirect(), request.HTTPSHandler(context=tls))

    @classmethod
    def local(cls, socket_path: str = None, *, timeout=660):
        url = ("unix://" + socket_path) if socket_path else "local://"
        return cls(url, "", timeout=timeout)

    def _request(self, method, path, body=None, key=None, *, timeout=None, on_output=None, claim_info=False):
        headers = {"Accept": "application/json"}
        if self._token:
            headers["Authorization"] = "Bearer " + self._token
        if on_output is not None:
            headers["Accept"] = "application/vnd.basalt.exec-ndjson"
        if key is not None:
            headers["Idempotency-Key"] = key
        data = None
        if body is not None:
            headers["Content-Type"] = "application/json"
            data = json.dumps(body).encode()
        req = request.Request(self._base + path, data=data, headers=headers, method=method)
        try:
            with self._http.open(req, timeout=self._timeout if timeout is None else timeout) as response:
                if on_output is not None:
                    return self._frames(response, on_output)
                try:
                    result = json.load(response)
                except (ValueError, UnicodeDecodeError) as exc:
                    if method == "POST" and path.endswith("/processes"):
                        raise APIError(502, "process start response is incomplete", True) from exc
                    raise
                if claim_info:
                    return {"task": result, "source": response.headers.get("X-Basalt-Claim")}
                return result
        except error.HTTPError as exc:
            with exc:
                raw = exc.read(65536)
            try:
                result = json.loads(raw)
            except (ValueError, UnicodeDecodeError):
                result = {}
            if not isinstance(result, dict):
                result = {}
            if path.endswith("/merge") and exc.code == 409 and result.get("status") == "conflict":
                return result
            raise APIError(exc.code, result.get("error", str(exc)), result.get("outcome_unknown", False), exc.headers.get("Retry-After")) from exc
        except (OSError, HTTPException) as exc:
            if on_output is not None:
                raise APIError(502, "exec outcome unknown after disconnect", True) from exc
            if method == "POST" and path.endswith("/processes"):
                raise APIError(502, "process start outcome unknown after disconnect", True) from exc
            raise

    @staticmethod
    def _id(sandbox_id):
        if not isinstance(sandbox_id, str) or not re.fullmatch("[0-9a-f]{24}", sandbox_id):
            raise ValueError("invalid sandbox ID")
        return sandbox_id

    def _task(self, sandbox_id):
        return "/sandboxes/" + self._id(sandbox_id)

    def create(self, spec: dict, *, idempotency_key=None):
        return self._request("POST", "/sandboxes", spec, idempotency_key or uuid.uuid4().hex)

    def claim(self, template: str, *, workspace=None, idempotency_key=None):
        return self.claim_with_info(template, workspace=workspace, idempotency_key=idempotency_key)["task"]

    def claim_with_info(self, template: str, *, workspace=None, idempotency_key=None):
        body = {"template": template}
        if workspace:
            body["workspace_id"] = workspace
        return self._request("POST", "/sandboxclaims", body, idempotency_key or uuid.uuid4().hex, claim_info=True)

    def release(self, sandbox_id: str):
        return self._request("DELETE", "/sandboxclaims/" + self._id(sandbox_id))

    def get(self, sandbox_id: str):
        return self._request("GET", self._task(sandbox_id))

    def list(self, *, after=None):
        cursor = "?after=" + self._id(after) if after is not None else ""
        return self._request("GET", "/sandboxes" + cursor)

    def wait(self, sandbox_id: str, state="running", *, timeout=120):
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError(f"sandbox {sandbox_id} did not reach {state}")
            task = self._request("GET", self._task(sandbox_id), timeout=min(self._timeout, remaining))
            if task["state"] == state:
                return task
            if task["state"] in {"completed", "failed", "deleted", "faulted"}:
                raise RuntimeError(task.get("error") or f"sandbox entered {task['state']}")
            time.sleep(min(0.25, max(0, deadline - time.monotonic())))

    @staticmethod
    def _command(args, timeout_seconds, env, working_dir):
        if isinstance(args, (str, bytes)) or isinstance(env, (str, bytes)):
            raise TypeError("pass argument and environment vectors")
        cmd = {"op": "exec", "args": list(args), "timeout_seconds": timeout_seconds}
        if env is not None:
            cmd["env"] = list(env)
        if working_dir is not None:
            cmd["working_dir"] = working_dir
        return cmd

    def exec(self, sandbox_id: str, args, *, timeout_seconds=0, env=None, working_dir=None):
        return self._request("POST", self._task(sandbox_id) + "/call", self._command(args, timeout_seconds, env, working_dir))

    def run_code(self, sandbox_id: str, code: str, *, language="python", timeout_seconds=30):
        runners = {
            "python": ["python3", "-c", code],
            "node": ["node", "-e", code],
            "bash": ["bash", "-lc", code],
        }
        if language not in runners:
            raise ValueError(f"unsupported language {language!r}")
        return self.exec(sandbox_id, runners[language], timeout_seconds=timeout_seconds)

    def start_process(self, sandbox_id, args, *, pty=False, rows=0, cols=0, env=None, working_dir=None, timeout_seconds=0):
        cmd = self._command(args, timeout_seconds, env, working_dir)
        del cmd["op"]
        cmd.update(pty=pty, rows=rows, cols=cols)
        return self._request("POST", self._task(sandbox_id) + "/processes", cmd)

    def list_processes(self, sandbox_id):
        return self._request("GET", self._task(sandbox_id) + "/processes")

    def _process(self, sandbox_id, process_id):
        return self._task(sandbox_id) + "/processes/" + self._id(process_id)

    def signal_process(self, sandbox_id, process_id, signal="TERM"):
        return self._request("POST", self._process(sandbox_id, process_id) + "/signal", {"signal": signal})

    def resize_pty(self, sandbox_id, process_id, rows, cols):
        return self._request("POST", self._process(sandbox_id, process_id) + "/resize", {"rows": rows, "cols": cols})

    def process_output(self, sandbox_id, process_id, *, offset=0):
        if type(offset) is not int or offset < 0:
            raise ValueError("expected a nonnegative byte offset")
        page = self._request("GET", self._process(sandbox_id, process_id) + "/output?offset=" + str(offset))
        return _process_page(page, process_id, offset)

    def attach_process(self, sandbox_id, process_id, *, offset=0):
        from websockets.sync.client import connect
        if type(offset) is not int or offset < 0:
            raise ValueError("expected a nonnegative byte offset")
        uri = "wss" + self._base[len("https"):] + self._process(sandbox_id, process_id) + "/attach?offset=" + str(offset)
        conn = connect(uri, ssl=self._tls, additional_headers={"Authorization": "Bearer " + self._token},
                       open_timeout=self._timeout, close_timeout=2, compression=None, max_size=256 << 10)
        return ProcessAttachment(self, sandbox_id, process_id, offset, conn)

    def preview_url(self, sandbox_id, port):
        if type(port) is not int or not 1 <= port <= 65535:
            raise ValueError("invalid preview port")
        return self._request("POST", self._task(sandbox_id) + "/preview/" + str(port))["url"]

    def list_nodes(self):
        return self._request("GET", "/nodes")

    def _resource(self, sandbox_id, op, **fields):
        result = self._request("POST", self._task(sandbox_id) + "/call", {"op": op, **fields})
        return json.loads(base64.b64decode(result["data"], validate=True))

    def workspace_tree(self, sandbox_id, path=".", *, cursor=""):
        return self._resource(sandbox_id, "workspace_tree", path=path, cursor=cursor)

    def execution_logs(self, sandbox_id, *, cursor=""):
        return self._resource(sandbox_id, "execution_logs", cursor=cursor)

    def execution_log(self, sandbox_id, execution_id):
        return self._resource(sandbox_id, "execution_log", path=self._id(execution_id))

    def fork(self, sandbox_id: str, count=1, *, idempotency_key=None, from_checkpoint=None, mode=None):
        body = {"count": count}
        if from_checkpoint is not None:
            body["from_checkpoint"] = self._id(from_checkpoint)
        if mode is not None:
            body["mode"] = mode
        return self._request("POST", self._task(sandbox_id) + "/fork", body, idempotency_key or uuid.uuid4().hex)

    def checkpoint(self, sandbox_id: str, *, name=None):
        body = {"name": name} if name is not None else None
        return self._request("POST", self._task(sandbox_id) + "/checkpoints", body)

    def list_checkpoints(self, sandbox_id: str):
        return self._request("GET", self._task(sandbox_id) + "/checkpoints")

    def rewind(self, sandbox_id: str, checkpoint_id: str):
        return self._request("POST", self._task(sandbox_id) + "/rewind", {"checkpoint_id": self._id(checkpoint_id)})

    def merge(self, child: str):
        return self._request("POST", self._task(child) + "/merge")

    def _workspace(self, sandbox_id, op, revision, resolve):
        body = {"op": op}
        if revision is not None:
            body["revision"] = revision
        if resolve is not None:
            if isinstance(resolve, (str, bytes)):
                raise TypeError("pass a sequence of conflict paths")
            body["resolve"] = list(resolve)
        return self._request("POST", self._task(sandbox_id) + "/call", body)["workspace"]

    def workspace_save(self, sandbox_id: str, *, revision=None, resolve=None):
        return self._workspace(sandbox_id, "workspace_save", revision, resolve)

    def workspace_sync(self, sandbox_id: str, *, revision=None, resolve=None):
        return self._workspace(sandbox_id, "workspace_sync", revision, resolve)

    @staticmethod
    def _frames(response, on_output):
        limit = 12 << 20
        while True:
            try:
                line = response.readline(limit + 1)
            except (OSError, HTTPException) as exc:
                raise APIError(502, "exec outcome unknown after disconnect", True) from exc
            if not line or len(line) > limit:
                raise APIError(502, "incomplete exec stream", True)
            try:
                frame = json.loads(line)
            except (ValueError, UnicodeDecodeError) as exc:
                raise APIError(502, "invalid exec frame", True) from exc
            if not isinstance(frame, dict):
                raise APIError(502, "invalid exec frame", True)
            channel = frame.get("channel")
            if channel == "result":
                result = frame.get("result")
                if not isinstance(result, dict) or type(result.get("exit_code")) is not int:
                    raise APIError(502, "invalid terminal exec result", True)
                if result.get("error"):
                    raise APIError(502, result["error"], bool(result.get("outcome_unknown")))
                return result
            if channel not in ("stdout", "stderr"):
                raise APIError(502, "invalid exec frame", True)
            try:
                value = frame["data"]
                if not isinstance(value, str):
                    raise TypeError("expected base64 string")
                data = base64.b64decode(value, validate=True)
            except (KeyError, ValueError, TypeError, binascii.Error) as exc:
                raise APIError(502, "invalid exec output frame", True) from exc
            on_output(channel, data)

    def exec_stream(self, sandbox_id: str, args, on_output, *, timeout_seconds=0, env=None, working_dir=None):
        if isinstance(args, (str, bytes)) or not callable(on_output):
            raise TypeError("pass an argument vector and an output callback")
        return self._request("POST", self._task(sandbox_id) + "/call",
                             self._command(args, timeout_seconds, env, working_dir), on_output=on_output)

    def put(self, sandbox_id: str, path: str, data: bytes):
        self._request("POST", self._task(sandbox_id) + "/call",
                      {"op": "write", "path": path, "data": base64.b64encode(data).decode("ascii")})

    def read(self, sandbox_id: str, path: str) -> bytes:
        result = self._request("POST", self._task(sandbox_id) + "/call", {"op": "read", "path": path})
        return base64.b64decode(result.get("data", ""), validate=True)

    def install(self, sandbox_id: str, packages):
        if isinstance(packages, (str, bytes)):
            raise TypeError("pass a sequence of package names")
        return self._request("POST", self._task(sandbox_id) + "/install", {"packages": list(packages)})

    def start(self, sandbox_id: str):
        return self._request("POST", self._task(sandbox_id) + "/start")

    def pause(self, sandbox_id: str):
        return self._request("POST", self._task(sandbox_id) + "/pause")

    def resume(self, sandbox_id: str, *, allow_disk_fallback: bool = False):
        return self._request("POST", self._task(sandbox_id) + "/resume",
                             {"allow_disk_fallback": allow_disk_fallback})

    def stop(self, sandbox_id: str):
        return self._request("POST", self._task(sandbox_id) + "/stop")

    def remove(self, sandbox_id: str):
        return self._request("DELETE", self._task(sandbox_id))

    def usage(self, *, since=None, until=None, after=None, limit=None, tenant=None):
        params = {}
        if since is not None:
            params["from"] = since
        if until is not None:
            params["until"] = until
        if after is not None:
            params["after"] = after
        if limit is not None:
            params["limit"] = str(limit)
        if tenant is not None:
            params["tenant"] = tenant
        query = ("?" + parse.urlencode(params)) if params else ""
        return self._request("GET", "/usage" + query)
