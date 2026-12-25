"""Exercise basalt's OCI CLI with a local, static BusyBox in a private bundle."""
import argparse, json, os, shutil, tempfile
from pathlib import Path

from cluster_capacity import until
from harness import CLI


def exercise(binary):
    with tempfile.TemporaryDirectory(prefix="basalt-oci-") as temp:
        base = Path(temp)
        base.chmod(0o711)
        bundle = base / "bundle"
        root = bundle / "rootfs"
        for d in ("bin", "proc", "dev", "sys", "tmp"):
            (root / d).mkdir(parents=True)
        shutil.copy2(shutil.which("busybox"), root / "bin/busybox")
        cfg = {"ociVersion": "1.2.0", "root": {"path": "rootfs", "readonly": True},
               "process": {"terminal": False, "args": ["/bin/busybox", "sleep", "60"], "cwd": "/",
                           "user": {"uid": 0, "gid": 0}, "env": ["PATH=/bin"]},
               "mounts": [{"destination": "/proc", "type": "proc", "source": "proc", "options": ["nosuid", "noexec", "nodev"]}],
               "linux": {"namespaces": [{"type": n} for n in ("user", "mount", "network", "ipc", "uts", "pid")],
                         "uidMappings": [{"containerID": 0, "hostID": 200000, "size": 65536}],
                         "gidMappings": [{"containerID": 0, "hostID": 200000, "size": 65536}],
                         "maskedPaths": ["/proc/kcore"], "readonlyPaths": ["/proc/sys"]}}
        (bundle / "config.json").write_text(json.dumps(cfg))
        cli, ident = CLI([binary, "oci", "--root", base / "state"]), "lifecycle"
        cli.run("create", "--bundle", bundle, ident)
        try:
            assert cli.json("state", ident)["status"] == "created"
            cli.run("start", ident)
            state = cli.json("state", ident)
            assert state["status"] == "running" and state["bundle"] == str(bundle)
            probe = 'test ! -w /bin && /bin/busybox grep -q "^Seccomp:.*2" /proc/self/status && echo sandboxed'
            assert cli.out("exec", ident, "/bin/busybox", "sh", "-c", probe) == "sandboxed"
            cli.run("kill", ident, "TERM")
            until(lambda: cli.json("state", ident)["status"] == "stopped", 4, 0.05)
        finally:
            cli.run("delete", "--force", ident)
        print("OCI create, start, state, exec, seccomp, read-only root, kill and delete passed")


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("binary")
    exercise(os.path.abspath(p.parse_args().binary))
