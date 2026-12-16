"""Exercise the installed Python client against a configured HTTPS test controller."""
import json
import os
import ssl
import uuid

from basalt import APIError, Client


def main():
    client = Client(os.environ["BASALT_SERVER"], os.environ["BASALT_TOKEN"],
                    tls=ssl.create_default_context(cafile=os.getenv("BASALT_CA")))
    spec = json.loads(os.environ["BASALT_TEST_SPEC"])
    key = uuid.uuid4().hex
    sid = client.create(spec, idempotency_key=key)["id"]
    try:
        assert client.create(spec, idempotency_key=key)["id"] == sid
        client.wait(sid)
        assert any(t["id"] == sid for t in client.list())
        payload = bytes(range(256)) * 81
        client.put(sid, "roundtrip.bin", payload)
        assert client.read(sid, "roundtrip.bin") == payload
        result = client.exec(sid, ["sh", "-c", "printf ready; exit 7"])
        assert (result["stdout"], result["exit_code"]) == ("ready", 7), result
        try:
            client.install(sid, ["unused"])
        except APIError as err:
            assert err.status == 403 and not err.outcome_unknown, err
        else:
            raise AssertionError("expected package management to require an explicit grant")
        client.stop(sid)
        client.wait(sid, "stopped")
        client.start(sid)
        client.wait(sid)
        assert client.read(sid, "roundtrip.bin") == payload
    finally:
        client.remove(sid)
        client.wait(sid, "deleted")
    if template := os.getenv("BASALT_TEST_TEMPLATE"):
        sid = client.claim(template)["id"]
        try:
            client.wait(sid)
        finally:
            client.release(sid)
            client.wait(sid, "deleted")
    print("Python SDK round trip passed")


if __name__ == "__main__":
    main()
