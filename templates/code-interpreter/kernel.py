#!/usr/bin/env python3
"""Minimal zero-dependency stateful JSON-lines Python REPL kernel for basalt."""
import contextlib
import io
import json
import sys
import traceback


def main():
    ns = {"__name__": "__main__"}
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        req_id = ""
        try:
            req = json.loads(line)
            req_id = str(req.get("id", ""))
            code = req.get("code", "")
            if not isinstance(code, str):
                raise TypeError("code must be a string")
            out_buf, err_buf = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(out_buf), contextlib.redirect_stderr(err_buf):
                exec(compile(code, "<sandbox>", "exec"), ns, ns)
            resp = {
                "id": req_id,
                "ok": True,
                "stdout": out_buf.getvalue(),
                "stderr": err_buf.getvalue(),
                "error": "",
            }
        except Exception:
            resp = {
                "id": req_id,
                "ok": False,
                "stdout": "",
                "stderr": "",
                "error": traceback.format_exc(),
            }
        sys.stdout.write(json.dumps(resp) + "\n")
        sys.stdout.flush()


if __name__ == "__main__":
    main()
