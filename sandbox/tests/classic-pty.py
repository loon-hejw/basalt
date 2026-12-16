#!/usr/bin/env python3
"""Exercise restricted classic exec -it in a real Linux terminal, using a private store."""
import argparse
import fcntl
import os
from pathlib import Path
import pty
import select
import signal
import struct
import subprocess
import sys
import tarfile
import tempfile
import termios
import time


def winsize(fd, rows, cols):
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))


def until(fd, marker):
    output = b""
    end = time.monotonic() + 8
    while marker not in output:
        if not select.select([fd], [], [], max(end - time.monotonic(), 0))[0]:
            raise RuntimeError(f"missing {marker!r} in {output!r}")
        try:
            data = os.read(fd, 4096)
        except OSError as exc:
            raise RuntimeError(f"terminal closed before {marker!r}: {output!r}") from exc
        if not data:
            raise EOFError(output)
        output += data
    return output


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--private-mounts", action="store_true", help=argparse.SUPPRESS)
    args = parser.parse_args()
    binary = str(args.binary.resolve())
    if not args.private_mounts:
        os.execvp("unshare", ["unshare", "--mount", "--propagation", "private", "--",
                              sys.executable, __file__, binary, "--private-mounts"])

    with tempfile.TemporaryDirectory(prefix="basalt-classic-pty-") as scratch:
        root = Path(scratch)
        store = root / "state"
        store.mkdir(mode=0o700)
        subprocess.run(["mount", "--bind", str(store), "/var/lib/basalt"], check=True)
        ids = root / "subids"
        ids.write_text("root:1000000:131072\n")
        for target in ("/etc/subuid", "/etc/subgid"):
            subprocess.run(["mount", "--bind", ids, target], check=True)
        env = dict(os.environ, BASALT_ROOT="/var/lib/basalt")
        archive = root / "fs.tar"
        with tarfile.open(archive, "w") as tar:
            tar.add("/bin/busybox", arcname="bin/busybox")
        def cli(*argv):
            return subprocess.check_output([binary, *argv], env=env, text=True, timeout=15).strip()
        cli("image", "import", str(archive), "classic-pty:test")
        container = cli("run", "-d", "--network", "none", "--image", "classic-pty:test", "--",
                        "/bin/busybox", "sleep", "60")
        try:
            master, slave = pty.openpty()
            winsize(slave, 24, 65)
            shell = ('read -r stat < /proc/self/stat; set -- $stat; '
                     '[ "$5" = "$8" ] || exit 90; /bin/busybox stty size; '
                     'read -r line; printf "received=%s " "$line"; /bin/busybox stty size; exit 37')
            child = subprocess.Popen([binary, "exec", "-it", container, "--", "/bin/busybox", "sh", "-c", shell],
                                     env=env, stdin=slave, stdout=slave, stderr=slave)
            try:
                until(master, b"24 65")
                winsize(slave, 31, 92)
                child.send_signal(signal.SIGWINCH)
                # Send input after the resize loop has applied the new size.
                time.sleep(0.05)
                os.write(master, b"terminal\n")
                until(master, b"received=terminal 31 92")
                assert child.wait(timeout=4) == 37
            finally:
                if child.poll() is None:
                    child.kill()
                    child.wait()
                os.close(slave)
                os.close(master)
        finally:
            cli("stop", container)
            cli("rm", container)
    print("classic exec -it foreground group, input, resize and exit 37 passed")


if __name__ == "__main__":
    main()
