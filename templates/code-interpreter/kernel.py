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
        req_id, ok, out, err, exc = "", True, "", "", ""
        try:
            req = json.loads(line)
            req_id, code = str(req.get("id", "")), req.get("code", "")
            if not isinstance(code, str):
                raise TypeError("code must be a string")
            out_buf, err_buf = io.StringIO(), io.StringIO()
            with contextlib.redirect_stdout(out_buf), contextlib.redirect_stderr(err_buf):
                exec(compile(code, "<sandbox>", "exec"), ns, ns)
            out, err = out_buf.getvalue(), err_buf.getvalue()
        except Exception:
            ok, exc = False, traceback.format_exc()
        sys.stdout.write(json.dumps({"id": req_id, "ok": ok, "stdout": out, "stderr": err, "error": exc}) + "\n")
        sys.stdout.flush()


if __name__ == "__main__":
    main()
