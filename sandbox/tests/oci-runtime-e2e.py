"""Exercise basalt's OCI CLI with a local, static BusyBox in a private bundle."""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time


def exercise(binary):
    with tempfile.TemporaryDirectory(prefix="basalt-oci-") as temp:
        base = Path(temp)
        base.chmod(0o711)  # mapped root must traverse to its bundle
        bundle = base / "bundle"
        root = bundle / "rootfs"
        for d in ("bin", "proc", "dev", "sys", "tmp"):
            (root / d).mkdir(parents=True)
        shutil.copy2(shutil.which("busybox"), root / "bin/busybox")
        cfg = {"ociVersion": "1.2.0", "root": {"path": "rootfs", "readonly": True},
               "process": {"terminal": False, "args": ["/bin/busybox", "sleep", "60"], "cwd": "/",
                           "user": {"uid": 0, "gid": 0}, "env": ["PATH=/bin"]},
               "mounts": [{"destination": "/proc", "type": "proc", "source": "proc",
                           "options": ["nosuid", "noexec", "nodev"]}],
               "linux": {"namespaces": [{"type": n} for n in ("user", "mount", "network", "ipc", "uts", "pid")],
                         "uidMappings": [{"containerID": 0, "hostID": 200000, "size": 65536}],
                         "gidMappings": [{"containerID": 0, "hostID": 200000, "size": 65536}],
                         "maskedPaths": ["/proc/kcore"], "readonlyPaths": ["/proc/sys"]}}
        (bundle / "config.json").write_text(json.dumps(cfg))
        ident = "lifecycle"
        def call(*args, **opts):
            return subprocess.run([binary, "oci", "--root", str(base / "state"), *args],
                                  check=True, text=True, **opts)
        call("create", "--bundle", str(bundle), ident)
        try:
            assert json.loads(call("state", ident, capture_output=True).stdout)["status"] == "created"
            call("start", ident)
            state = json.loads(call("state", ident, capture_output=True).stdout)
            assert state["status"] == "running" and state["bundle"] == str(bundle)
            probe = 'test ! -w /bin && /bin/busybox grep -q "^Seccomp:.*2" /proc/self/status && echo sandboxed'
            assert call("exec", ident, "/bin/busybox", "sh", "-c", probe, capture_output=True).stdout.strip() == "sandboxed"
            call("kill", ident, "TERM")
            for _ in range(80):
                if json.loads(call("state", ident, capture_output=True).stdout)["status"] == "stopped":
                    break
                time.sleep(.05)
            else:
                raise RuntimeError("OCI init did not stop")
        finally:
            call("delete", "--force", ident)
        print("OCI create, start, state, exec, seccomp, read-only root, kill and delete passed")


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("binary")
    exercise(os.path.abspath(p.parse_args().binary))
