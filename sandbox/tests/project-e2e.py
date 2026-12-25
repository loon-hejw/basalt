#!/usr/bin/env python3
"""Exercise two real MCP clients against an installed sandbox and storage profile."""
import argparse, os, tempfile, time, uuid
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from pathlib import Path
from harness import CLI, StdioMCP

open_mcp = lambda command, task: StdioMCP(command, task, timeout=180, client_name="workspace-test")


def run_test(command, profile, vm):
    cli, admin = CLI(command, timeout=240), CLI((["sudo", "-n"] if vm and os.getuid() != 0 else []) + command, timeout=240)
    workspace, tasks = "qa-" + uuid.uuid4().hex, []
    def create(owner="alice", tenant="engineering"):
        task = admin.out("create", "--workspace", workspace, "--tenant", tenant, "--owner", owner, "--storage", profile,
                         *(["--memory", "448", "--cpus", "1", "--disk", "2"] if vm else []))
        tasks.append(task); return task
    def remove(task): admin.run("stop", task); admin.run("rm", task); tasks.remove(task)
    write = lambda m, path, text: m.call("write_file", {"path": path, "text": text})
    content = lambda m, path: m.call("read_file", {"path": path})["text"]
    def execute(m, *args):
        res = m.call("exec", {"args": list(args)}); assert res["exit_code"] == 0, res; return res.get("stdout", "")

    try:
        a, b = create(), create()
        with ExitStack() as stack, tempfile.TemporaryDirectory() as tmp:
            left, right = stack.enter_context(open_mcp(command, a)), stack.enter_context(open_mcp(command, b))
            assert {"workspace_save", "workspace_sync"} <= left.tools() and {"workspace_save", "workspace_sync"} <= right.tools()
            with ThreadPoolExecutor(1) as pool:
                running = pool.submit(cli.run, "exec", a, "--", "sh", "-c", "echo writing > in-flight; sleep 2; echo complete > in-flight")
                for _ in range(100):
                    if cli.run("exec", a, "--", "test", "-f", "in-flight", check=False).returncode == 0: break
                    time.sleep(0.05)
                left.call("workspace_save"); running.result()
            right.call("workspace_sync"); assert content(right, "in-flight").strip() == "complete"
            execute(left, "python", "-c", "from pathlib import Path as P; P('asset.bin').write_bytes(b'\\x00\\xff'*(5<<20)); "
                    "P('nested/node_modules').mkdir(parents=True); P('nested/node_modules/local').touch(); P('.venv/private').touch()")
            (input_file := Path(tmp) / "input.bin").write_bytes(b"\xff\x00project")
            cli.run("put", a, input_file, "input.bin"); write(right, "notes.md", "meeting")
            with ThreadPoolExecutor(2) as pool: results = list(pool.map(lambda c: c.call("workspace_save"), (left, right)))
            assert all(r["status"] == "saved" for r in results), results
            left.call("workspace_sync"); right.call("workspace_sync"); assert content(left, "notes.md") == "meeting"
            execute(right, "python", "-c", "from pathlib import Path as P; assert P('asset.bin').read_bytes()==b'\\x00\\xff'*(5<<20) "
                    "and not P('.venv/private').exists() and not P('nested/node_modules').exists()")
            execute(left, "sh", "-c", "test -f .venv/private && test -f nested/node_modules/local")
            cli.run("get", b, "input.bin", Path(tmp) / "out"); assert (Path(tmp) / "out").read_bytes() == input_file.read_bytes()

            for s in (left, right): write(s, "notes.md", "identical")
            assert left.call("workspace_save")["revision"] == right.call("workspace_save")["revision"]
            write(left, "notes.md", "published"); rev = left.call("workspace_save")["revision"]
            write(right, "notes.md", "draft"); write(right, "batch.txt", "private until resolved")
            for act in ("workspace_save", "workspace_sync"):
                rep = right.call(act, rejected=True); assert rep["conflicts"] == ["notes.md"] and rep["revision"] == rev, rep
            assert content(right, "notes.md") == "draft"
            c = create()
            with open_mcp(command, c) as fresh: assert content(fresh, "notes.md") == "published"; execute(fresh, "sh", "-c", "test ! -e batch.txt")
            remove(c)
            write(left, "later", "advance"); now = left.call("workspace_save")["revision"]
            args = {"revision": rev, "resolve": ["notes.md"]}
            assert right.call("workspace_sync", args, rejected=True)["status"] == "stale_revision"
            execute(right, "cp", "notes.md", "notes-copy.md"); right.call("workspace_sync", {**args, "revision": now})
            assert content(right, "notes.md") == "published" and content(right, "notes-copy.md") == "draft"
            right.call("workspace_save"); left.call("workspace_sync"); execute(left, "rm", "notes.md")
            deleted = left.call("workspace_save")["revision"]; write(right, "notes.md", "keep my edit")
            assert right.call("workspace_save", rejected=True)["conflicts"] == ["notes.md"]
            cli.run("workspace", "save", b, "--revision", deleted, "--resolve", "notes.md"); cli.run("workspace", "sync", a)
            assert content(left, "notes.md") == "keep my edit"
            if not vm and profile != "local": write(right, "unpublished", "resume my private draft")
        remove(a); remove(b)
        if not vm and profile != "local":
            admin.run("start", "--storage", profile, "--workspace", workspace, "--tenant", "engineering", "--owner", "alice", b); tasks.append(b)
            with open_mcp(command, b) as rec:
                assert content(rec, "unpublished") == "resume my private draft"
                rec.call("workspace_sync"); assert content(rec, "unpublished") == "resume my private draft"
            remove(b)
        for owner, tenant, expect_file in (("bob", "engineering", False), ("alice", "other", False), ("alice", "engineering", True)):
            c = create(owner, tenant)
            with open_mcp(command, c) as fresh:
                execute(fresh, "sh", "-c", ("test -f" if expect_file else "test ! -e") + " notes.md")
                execute(fresh, "sh", "-c", "test ! -e unpublished")
            remove(c)
        print("PASS", profile, "two MCP sessions, concurrent merge, binary, private dependencies, conflicts, stale resolution, delete/edit, ownership, persistence", flush=True)
    finally:
        for task in list(tasks): remove(task)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--profile", required=True); p.add_argument("--vm", action="store_true"); p.add_argument("command", nargs="+")
    a = p.parse_args(); run_test(a.command, a.profile, a.vm)
