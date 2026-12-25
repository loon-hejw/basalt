#!/usr/bin/env python3
"""Exercise a real backend's fork checkpoint, draft merge, and conflict response."""
import argparse, json, subprocess, time
from concurrent.futures import ThreadPoolExecutor


def main():
    p = argparse.ArgumentParser(); p.add_argument("binary"); p.add_argument("driver", choices=("native", "container", "microvm"))
    p.add_argument("--storage"); p.add_argument("--workspace"); p.add_argument("--stopped", action="store_true")
    a = p.parse_args(); base = [a.binary, "sandbox", "--driver", a.driver]
    def run(*argv, expected=0):
        res = subprocess.run([*base, *argv], capture_output=True, text=True, timeout=360)
        if res.returncode != expected: raise RuntimeError((argv, res.returncode, res.stdout, res.stderr))
        return res.stdout.strip()
    execute = lambda task, prog: run("exec", task, "--", "python3", "-c", "from pathlib import Path as P\n" + prog)
    opts = [*(["--storage", a.storage] if a.storage else []),
            *(["--workspace", a.workspace, "--tenant", "fork-test", "--owner", "owner"] if a.workspace else []),
            *(["--cpus", "1", "--memory", "256", "--disk", "2"] if a.driver == "microvm" else [])]
    parent, children = run("create", *opts), []
    try:
        execute(parent, "P('shared').write_text('base'); P('node_modules').mkdir(exist_ok=True); P('node_modules/dep').write_text('installed'); "
                        "__import__('os').link('node_modules/dep','node_modules/dep-link'); (P.home() / 'profile').write_text('from parent')")
        if a.stopped: run("stop", parent)
        started = time.monotonic(); children = run("fork", "--count", "3", parent).splitlines(); elapsed = time.monotonic() - started
        assert len(set(children)) == 3 and parent not in children
        if a.stopped: assert json.loads(run("inspect", parent))["state"] == "stopped"; run("start", parent)
        execute(parent, "P('parent-only').write_text('keep')")
        def edit(entry):
            i, child = entry; info = json.loads(run("inspect", child))
            assert info["state"] == "running" and info["parent_id"] == parent and "pip" in run("exec", child, "--", "pip", "--version"), info
            execute(child, "assert P('shared').read_text()=='base' and (P.home()/'profile').read_text()=='from parent' "
                           "and P('node_modules/dep').read_text()=='installed' and P('node_modules/dep').samefile('node_modules/dep-link')\n"
                           f"P('shared').write_text('{i}'); P('result-{i}').touch(); P('node_modules/dep').write_text('{i}')")
        with ThreadPoolExecutor(max_workers=3) as pool: list(pool.map(edit, enumerate(children)))
        assert json.loads(run("merge", children[0]))["status"] == "merged"
        assert json.loads(run("merge", children[1], expected=2))["conflicts"] == ["shared"]
        execute(parent, "assert P('parent-only').read_text()=='keep' and P('shared').read_text()=='0' "
                        "and P('node_modules/dep').read_text()=='installed' and P('result-0').exists() and not P('result-1').exists()")
        if a.workspace: assert json.loads(run("workspace", "save", parent))["status"] in ("saved", "unchanged")
        print(f"{a.driver}: forked three independent children in {elapsed:.3f}s; merged one draft and rejected a conflicting sibling")
    finally:
        owned = {item["id"] for item in (json.loads(run("list")) or []) if item.get("parent_id") == parent}
        for task in sorted(owned | set(children)) + [parent]: run("rm", "-f", task)


if __name__ == "__main__": main()
