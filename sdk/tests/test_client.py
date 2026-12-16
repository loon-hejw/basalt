import io
import json
import sys
import unittest
from pathlib import Path
from unittest.mock import Mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "python"))
from basalt import APIError, Client


class ClientTests(unittest.TestCase):
    def setUp(self):
        self.client = Client("https://controller.test", "test")
        self.key = "a" * 24

    def test_fork_and_workspace_requests(self):
        self.client._request = Mock(return_value={"workspace": {"status": "saved"}})
        self.client.fork(self.key, 2, idempotency_key="batch")
        self.client._request.assert_called_once_with("POST", "/sandboxes/" + self.key + "/fork", {"count": 2}, "batch")
        self.assertEqual(self.client.workspace_save(self.key, revision="r", resolve=["a"]), {"status": "saved"})
        self.assertEqual(self.client._request.call_args.args[-1]["resolve"], ["a"])

    def test_process_loss_and_replay_offsets(self):
        self.client._http.open = Mock(side_effect=ConnectionError("closed"))
        with self.assertRaises(APIError) as exc:
            self.client.start_process(self.key, ["sh"])
        self.assertTrue(exc.exception.outcome_unknown)
        self.client._http.open.assert_called_once()
        page = dict(process_id=self.key, state="exited", exit_code=1, error="cleanup failed",
                    earliest=9, end=11, next=11, truncated=True,
                    frames=[dict(channel="stderr", offset=9, data="AP8=")])
        self.client._request = Mock(return_value=page)
        out = self.client.process_output(self.key, self.key)
        self.assertEqual(out["frames"][0]["data"], b"\x00\xff")
        self.assertEqual(out["error"], "cleanup failed")
        page["frames"][0].update(offset=10, data="AP8=")
        with self.assertRaises(APIError):
            self.client.process_output(self.key, self.key)

    def test_stream_delivers_output_and_requires_a_result(self):
        records = [{"channel": "stdout", "data": "aGk="}, {"channel": "result", "result": {"exit_code": 7}}]
        stream = io.BytesIO(b"".join(json.dumps(r).encode() + b"\n" for r in records))
        output = Mock()
        self.assertEqual(Client._frames(stream, output)["exit_code"], 7)
        output.assert_called_once_with("stdout", b"hi")
        with self.assertRaises(APIError) as exc:
            Client._frames(io.BytesIO(b'{"channel":"result","result":null}\n'), output)
        self.assertTrue(exc.exception.outcome_unknown)

    def test_connection_error_keeps_outcome_unknown(self):
        stream = Mock()
        stream.readline.side_effect = ConnectionResetError()
        with self.assertRaises(APIError) as exc:
            self.client._frames(stream, Mock())
        self.assertTrue(exc.exception.outcome_unknown)

    def test_output_encoding_errors_preserve_unknown_outcome(self):
        for data in (None, "%", 42):
            with self.subTest(data=data), self.assertRaises(APIError) as caught:
                self.client._frames(io.BytesIO(json.dumps({"channel": "stderr", "data": data}).encode()), Mock())
            self.assertTrue(caught.exception.outcome_unknown)

    def test_claim_metadata_and_request(self):
        response = io.BytesIO(json.dumps({"id": self.key}).encode())
        response.headers = {"X-Basalt-Claim": "warm"}
        self.client._http.open = Mock(return_value=response)
        got = self.client.claim_with_info("python", workspace="project", idempotency_key="batch")
        self.assertEqual(got, {"task": {"id": self.key}, "source": "warm"})
        req = self.client._http.open.call_args.args[0]
        self.assertEqual(req.full_url, "https://controller.test/v1/sandboxclaims")
        self.assertEqual(req.method, "POST")
        self.assertEqual(req.get_header("Authorization"), "Bearer test")
        self.assertEqual(req.get_header("Idempotency-key"), "batch")
        self.assertEqual(json.loads(req.data), {"template": "python", "workspace_id": "project"})

    def test_merge_conflict_and_retry_after(self):
        from urllib.error import HTTPError

        def failure(code, value):
            return HTTPError("https://controller.test", code, "", {"Retry-After": "3"}, io.BytesIO(value))

        self.client._http.open = Mock(side_effect=[failure(409, b'{"status":"conflict"}'), failure(503, b"Unavailable")])
        self.assertEqual(self.client.merge(self.key), {"status": "conflict"})
        with self.assertRaises(APIError) as caught:
            self.client.get(self.key)
        self.assertEqual(caught.exception.status, 503)
        self.assertEqual(caught.exception.retry_after, "3")
        self.assertEqual(self.client._http.open.call_count, 2)

    def test_command_options_resources_and_node_list(self):
        import base64

        sent = []
        def transport(req, *, timeout):
            body = json.loads(req.data) if req.data else {}
            sent.append((req.full_url, body, req.get_header("Accept")))
            data = {"entries": [], "next": "more"} if body.get("op") != "execution_log" else {"exit_code": 2}
            if body.get("op") == "exec":
                if req.get_header("Accept").endswith("ndjson"):
                    return io.BytesIO(b'{"channel":"result","result":{"exit_code":0}}\n')
                return io.BytesIO(b'{"exit_code":0}')
            if req.method == "GET":
                return io.BytesIO(b'[{"id":"node-a"}]')
            return io.BytesIO(json.dumps({"data": base64.b64encode(json.dumps(data).encode()).decode()}).encode())

        self.client._http.open = transport
        opts = {"env": ["A=1"], "working_dir": "/workspace", "timeout_seconds": 2}
        self.client.exec(self.key, ["tool"], **opts)
        self.client.exec_stream(self.key, ["tool"], lambda *_: None, **opts)
        for _, cmd, _ in sent:
            self.assertEqual(cmd, {"op": "exec", "args": ["tool"], **opts})
        self.assertEqual(self.client.workspace_tree(self.key, "src", cursor="a")["next"], "more")
        self.assertEqual(sent[-1][1], {"op": "workspace_tree", "path": "src", "cursor": "a"})
        self.assertEqual(self.client.execution_logs(self.key)["entries"], [])
        self.assertEqual(self.client.execution_log(self.key, self.key)["exit_code"], 2)
        self.assertEqual(self.client.list_nodes(), [{"id": "node-a"}])
        self.assertTrue(sent[-1][0].endswith("/v1/nodes"))
        with self.assertRaises(TypeError):
            self.client.workspace_save(self.key, resolve="file")

    def test_pause_resume_and_usage(self):
        seen = []
        def transport(req, *, timeout):
            body = json.loads(req.data) if req.data else None
            seen.append((req.method, req.full_url, body))
            if req.full_url.startswith("https://controller.test/v1/usage"):
                return io.BytesIO(b'{"tenant":"acme","owner":"user","items":[]}')
            return io.BytesIO(json.dumps({"id": self.key, "state": "paused"}).encode())

        self.client._http.open = transport
        self.assertEqual(self.client.pause(self.key)["state"], "paused")
        self.assertEqual(self.client.resume(self.key, allow_disk_fallback=True)["id"], self.key)
        self.assertEqual(self.client.usage(since="2026-12-01T00:00:00Z", limit=10)["tenant"], "acme")
        self.assertEqual(seen[0], ("POST", f"https://controller.test/v1/sandboxes/{self.key}/pause", None))
        self.assertEqual(seen[1], ("POST", f"https://controller.test/v1/sandboxes/{self.key}/resume", {"allow_disk_fallback": True}))
        self.assertEqual(seen[2][0], "GET")
        self.assertIn("/v1/usage?", seen[2][1])
        self.assertIn("limit=10", seen[2][1])

    def test_checkpoints_rewind_memory_fork_and_local_client(self):
        cp = "111111111111111111111111"
        seen = []
        def transport(req, *, timeout):
            body = json.loads(req.data) if req.data else None
            seen.append((req.method, req.full_url, body))
            if req.full_url.endswith("/checkpoints") and req.method == "GET":
                return io.BytesIO(json.dumps([{"id": cp, "sandbox_id": self.key, "generation": cp}]).encode())
            if req.full_url.endswith("/checkpoints"):
                return io.BytesIO(json.dumps({"id": cp, "sandbox_id": self.key, "name": "before-edit", "generation": cp}).encode())
            if req.full_url.endswith("/fork"):
                return io.BytesIO(json.dumps({"children": [cp]}).encode())
            return io.BytesIO(json.dumps({"id": self.key, "state": "running"}).encode())

        self.client._http.open = transport
        self.assertEqual(self.client.checkpoint(self.key, name="before-edit")["id"], cp)
        self.assertEqual(len(self.client.list_checkpoints(self.key)), 1)
        self.assertEqual(self.client.rewind(self.key, cp)["state"], "running")
        self.assertEqual(self.client.fork(self.key, 2, idempotency_key="k1", from_checkpoint=cp, mode="memory")["children"], [cp])
        self.assertEqual(seen[0], ("POST", f"https://controller.test/v1/sandboxes/{self.key}/checkpoints", {"name": "before-edit"}))
        self.assertEqual(seen[1], ("GET", f"https://controller.test/v1/sandboxes/{self.key}/checkpoints", None))
        self.assertEqual(seen[2], ("POST", f"https://controller.test/v1/sandboxes/{self.key}/rewind", {"checkpoint_id": cp}))
        self.assertEqual(seen[3], ("POST", f"https://controller.test/v1/sandboxes/{self.key}/fork", {"count": 2, "from_checkpoint": cp, "mode": "memory"}))

        local_client = Client.local("/tmp/test-basalt.sock")
        local_client._http.open = transport
        self.assertEqual(local_client.list_checkpoints(self.key)[0]["id"], cp)
        self.assertEqual(seen[-1][1], f"http://localhost/v1/sandboxes/{self.key}/checkpoints")

        self.client.run_code(self.key, "print(1+1)", language="python", timeout_seconds=15)
        self.assertEqual(seen[-1][2], {"op": "exec", "args": ["python3", "-c", "print(1+1)"], "timeout_seconds": 15})
        with self.assertRaises(ValueError):
            self.client.run_code(self.key, "1", language="ruby")
