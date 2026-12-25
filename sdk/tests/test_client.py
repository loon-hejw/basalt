import base64, io, json, sys, unittest
from pathlib import Path
from unittest.mock import Mock
from urllib.error import HTTPError

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "python"))
from basalt import APIError, Client


def _json_resp(obj, headers=None):
    buf = io.BytesIO(json.dumps(obj).encode())
    if headers is not None: buf.headers = headers
    return buf


def _recording_transport(handler):
    seen = []
    def transport(req, *, timeout):
        body = json.loads(req.data) if req.data else None
        seen.append((req.method, req.full_url, body, req.get_header("Accept")))
        return handler(req, body)
    return seen, transport


class ClientTests(unittest.TestCase):
    def setUp(self): self.client, self.key = Client("https://controller.test", "test"), "a" * 24

    def test_fork_and_workspace_requests(self):
        self.client._request = Mock(return_value={"workspace": {"status": "saved"}})
        self.client.fork(self.key, 2, idempotency_key="batch")
        self.client._request.assert_called_once_with("POST", "/sandboxes/" + self.key + "/fork", {"count": 2}, "batch")
        self.assertEqual(self.client.workspace_save(self.key, revision="r", resolve=["a"]), {"status": "saved"})
        self.assertEqual(self.client._request.call_args.args[-1]["resolve"], ["a"])

    def test_process_loss_and_replay_offsets(self):
        self.client._http.open = Mock(side_effect=ConnectionError("closed"))
        with self.assertRaises(APIError) as exc: self.client.start_process(self.key, ["sh"])
        self.assertTrue(exc.exception.outcome_unknown); self.client._http.open.assert_called_once()
        page = dict(process_id=self.key, state="exited", exit_code=1, error="cleanup failed",
                    earliest=9, end=11, next=11, truncated=True, frames=[dict(channel="stderr", offset=9, data="AP8=")])
        self.client._request = Mock(return_value=page)
        out = self.client.process_output(self.key, self.key)
        self.assertEqual((out["frames"][0]["data"], out["error"]), (b"\x00\xff", "cleanup failed"))
        page["frames"][0].update(offset=10, data="AP8=")
        with self.assertRaises(APIError): self.client.process_output(self.key, self.key)

    def test_stream_delivers_output_and_requires_a_result(self):
        records = [{"channel": "stdout", "data": "aGk="}, {"channel": "result", "result": {"exit_code": 7}}]
        output = Mock()
        self.assertEqual(Client._frames(io.BytesIO(b"".join(json.dumps(r).encode() + b"\n" for r in records)), output)["exit_code"], 7)
        output.assert_called_once_with("stdout", b"hi")
        with self.assertRaises(APIError) as exc: Client._frames(io.BytesIO(b'{"channel":"result","result":null}\n'), output)
        self.assertTrue(exc.exception.outcome_unknown)

    def test_connection_error_keeps_outcome_unknown(self):
        stream = Mock(); stream.readline.side_effect = ConnectionResetError()
        with self.assertRaises(APIError) as exc: self.client._frames(stream, Mock())
        self.assertTrue(exc.exception.outcome_unknown)

    def test_output_encoding_errors_preserve_unknown_outcome(self):
        for data in (None, "%", 42):
            with self.subTest(data=data), self.assertRaises(APIError) as caught:
                self.client._frames(io.BytesIO(json.dumps({"channel": "stderr", "data": data}).encode()), Mock())
            self.assertTrue(caught.exception.outcome_unknown)

    def test_claim_metadata_and_request(self):
        self.client._http.open = Mock(return_value=_json_resp({"id": self.key}, {"X-Basalt-Claim": "warm"}))
        self.assertEqual(self.client.claim_with_info("python", workspace="project", idempotency_key="batch"), {"task": {"id": self.key}, "source": "warm"})
        req = self.client._http.open.call_args.args[0]
        self.assertEqual((req.full_url, req.method, req.get_header("Authorization"), req.get_header("Idempotency-key"), json.loads(req.data)),
                         ("https://controller.test/v1/sandboxclaims", "POST", "Bearer test", "batch", {"template": "python", "workspace_id": "project"}))

    def test_merge_conflict_and_retry_after(self):
        err = lambda code, val: HTTPError("https://controller.test", code, "", {"Retry-After": "3"}, io.BytesIO(val))
        self.client._http.open = Mock(side_effect=[err(409, b'{"status":"conflict"}'), err(503, b"Unavailable")])
        self.assertEqual(self.client.merge(self.key), {"status": "conflict"})
        with self.assertRaises(APIError) as caught: self.client.get(self.key)
        self.assertEqual((caught.exception.status, caught.exception.retry_after, self.client._http.open.call_count), (503, "3", 2))

    def test_command_options_resources_and_node_list(self):
        def handle(req, body):
            if (body or {}).get("op") == "exec":
                return io.BytesIO(b'{"channel":"result","result":{"exit_code":0}}\n') if req.get_header("Accept").endswith("ndjson") else _json_resp({"exit_code": 0})
            if req.method == "GET": return _json_resp([{"id": "node-a"}])
            data = {"entries": [], "next": "more"} if (body or {}).get("op") != "execution_log" else {"exit_code": 2}
            return _json_resp({"data": base64.b64encode(json.dumps(data).encode()).decode()})
        sent, self.client._http.open = _recording_transport(handle)
        opts = {"env": ["A=1"], "working_dir": "/workspace", "timeout_seconds": 2}
        self.client.exec(self.key, ["tool"], **opts); self.client.exec_stream(self.key, ["tool"], lambda *_: None, **opts)
        for _, _, cmd, _ in sent: self.assertEqual(cmd, {"op": "exec", "args": ["tool"], **opts})
        self.assertEqual(self.client.workspace_tree(self.key, "src", cursor="a")["next"], "more")
        self.assertEqual(sent[-1][2], {"op": "workspace_tree", "path": "src", "cursor": "a"})
        self.assertEqual((self.client.execution_logs(self.key)["entries"], self.client.execution_log(self.key, self.key)["exit_code"]), ([], 2))
        self.assertEqual(self.client.list_nodes(), [{"id": "node-a"}]); self.assertTrue(sent[-1][1].endswith("/v1/nodes"))
        with self.assertRaises(TypeError): self.client.workspace_save(self.key, resolve="file")

    def test_pause_resume_and_usage(self):
        seen, self.client._http.open = _recording_transport(
            lambda req, _: _json_resp({"tenant": "acme", "owner": "user", "items": []}
                                      if req.full_url.startswith("https://controller.test/v1/usage") else {"id": self.key, "state": "paused"}))
        self.assertEqual((self.client.pause(self.key)["state"], self.client.resume(self.key, allow_disk_fallback=True)["id"],
                          self.client.usage(since="2026-12-01T00:00:00Z", limit=10)["tenant"]), ("paused", self.key, "acme"))
        self.assertEqual(seen[0][:3], ("POST", f"https://controller.test/v1/sandboxes/{self.key}/pause", None))
        self.assertEqual(seen[1][:3], ("POST", f"https://controller.test/v1/sandboxes/{self.key}/resume", {"allow_disk_fallback": True}))
        self.assertTrue(seen[2][0] == "GET" and "/v1/usage?" in seen[2][1] and "limit=10" in seen[2][1])

    def test_checkpoints_rewind_memory_fork_and_local_client(self):
        cp = "111111111111111111111111"
        def handle(req, _):
            if req.full_url.endswith("/checkpoints"):
                return _json_resp([{"id": cp, "sandbox_id": self.key, "generation": cp}] if req.method == "GET"
                                  else {"id": cp, "sandbox_id": self.key, "name": "before-edit", "generation": cp})
            return _json_resp({"children": [cp]} if req.full_url.endswith("/fork") else {"id": self.key, "state": "running"})
        seen, self.client._http.open = _recording_transport(handle)
        self.assertEqual(self.client.checkpoint(self.key, name="before-edit")["id"], cp)
        self.assertEqual(len(self.client.list_checkpoints(self.key)), 1)
        self.assertEqual(self.client.rewind(self.key, cp)["state"], "running")
        self.assertEqual(self.client.fork(self.key, 2, idempotency_key="k1", from_checkpoint=cp, mode="memory")["children"], [cp])
        self.assertEqual(seen[:4], [
            ("POST", f"https://controller.test/v1/sandboxes/{self.key}/checkpoints", {"name": "before-edit"}, "application/json"),
            ("GET", f"https://controller.test/v1/sandboxes/{self.key}/checkpoints", None, "application/json"),
            ("POST", f"https://controller.test/v1/sandboxes/{self.key}/rewind", {"checkpoint_id": cp}, "application/json"),
            ("POST", f"https://controller.test/v1/sandboxes/{self.key}/fork", {"count": 2, "from_checkpoint": cp, "mode": "memory"}, "application/json"),
        ])
        local_client = Client.local("/tmp/test-basalt.sock"); local_client._http.open = self.client._http.open
        self.assertEqual(local_client.list_checkpoints(self.key)[0]["id"], cp)
        self.assertEqual(seen[-1][1], f"http://localhost/v1/sandboxes/{self.key}/checkpoints")
        self.client.run_code(self.key, "print(1+1)", language="python", timeout_seconds=15)
        self.assertEqual(seen[-1][2], {"op": "exec", "args": ["python3", "-c", "print(1+1)"], "timeout_seconds": 15})
        with self.assertRaises(ValueError): self.client.run_code(self.key, "1", language="ruby")

    def test_browser_session_rollout_pool_and_loopback_http(self):
        from basalt import BrowserSession, RolloutPool, clone_checkpoint, publish_checkpoint
        # Loopback HTTP allowed for `basalt-sandbox up`, remote cleartext HTTP still rejected
        local_http = Client("http://127.0.0.1:8080")
        self.assertEqual(local_http._base, "http://127.0.0.1:8080/v1")
        with self.assertRaises(ValueError):
            Client("http://example.com")

        cp, batch = "111111111111111111111111", "222222222222222222222222"
        def handle(req, _):
            if req.full_url.endswith("/preview/9222"):
                return _json_resp({"url": "https://ctl/p/9222/", "cdp_http_url": "https://cdp.test", "cdp_ws_url": "wss://cdp.test"})
            if req.full_url.endswith("/preview/6080"):
                return _json_resp({"url": "https://ctl/p/6080/"})
            if req.full_url.endswith("/publish"):
                return _json_resp({"checkpoint_id": cp, "published": True})
            if req.full_url.endswith("/clone"):
                return _json_resp({"id": batch, "children": [self.key]})
            if req.full_url.endswith("/exec"):
                return _json_resp({"batch_id": batch, "results": {self.key: {"exit_code": 0, "stdout": "ok\n"}}})
            if req.method == "DELETE" and req.full_url.endswith("/rollouts/" + batch):
                resp = _json_resp({})
                resp.status = 204
                return resp
            return _json_resp({"id": batch, "state": "ready", "children": [self.key]})

        seen, self.client._http.open = _recording_transport(handle)
        bs = BrowserSession(self.client, self.key)
        self.assertEqual(bs.cdp_url(), "https://cdp.test")
        self.assertEqual(bs.cdp_ws_url(), "wss://cdp.test")
        self.assertEqual(bs.connect_options()["headers"]["Authorization"], "Bearer test")
        self.assertEqual(bs.live_view_url(), "https://ctl/p/6080/")

        self.assertTrue(publish_checkpoint(self.client, cp)["published"])
        with clone_checkpoint(self.client, cp, count=1, ttl_seconds=60, idempotency_key="rk1") as pool:
            self.assertIsInstance(pool, RolloutPool)
            self.assertEqual(pool.status()["state"], "ready")
            self.assertEqual(pool.exec_batch(args=["echo", "ok"])["results"][self.key]["exit_code"], 0)
        self.assertEqual(seen[-1][:2], ("DELETE", f"https://controller.test/v1/rollouts/{batch}"))
