#!/usr/bin/env python3
"""Exercise restricted classic exec -it in a real Linux terminal, using a private store."""
import argparse, fcntl, os, pty, select, signal, struct, subprocess, sys, tarfile, tempfile, termios, time
from pathlib import Path
from harness import CLI, setup_private_subids, stop_process

winsize = lambda fd, r, c: fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", r, c, 0, 0))


def wait_marker(fd, marker):
    output, end = b"", time.monotonic() + 8
    while marker not in output:
        if not select.select([fd], [], [], max(end - time.monotonic(), 0))[0]: raise RuntimeError(f"missing {marker!r} in {output!r}")
        try: data = os.read(fd, 4096)
        except OSError as exc: raise RuntimeError(f"terminal closed before {marker!r}: {output!r}") from exc
        if not data: raise EOFError(output)
        output += data
    return output


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("binary", type=Path); p.add_argument("--private-mounts", action="store_true", help=argparse.SUPPRESS)
    a = p.parse_args(); binary = str(a.binary.resolve())
    if not a.private_mounts:
        os.execvp("unshare", ["unshare", "--mount", "--propagation", "private", "--", sys.executable, __file__, binary, "--private-mounts"])
    with tempfile.TemporaryDirectory(prefix="basalt-classic-pty-") as scratch:
        root = Path(scratch); setup_private_subids(root, "root:1000000:131072\n", bind_basalt=True)
        env = {**os.environ, "BASALT_ROOT": "/var/lib/basalt"}; archive = root / "fs.tar"
        with tarfile.open(archive, "w") as tar: tar.add("/bin/busybox", arcname="bin/busybox")
        cli = CLI([binary], env=env, timeout=15); cli.out("image", "import", archive, "classic-pty:test")
        container = cli.out("run", "-d", "--network", "none", "--image", "classic-pty:test", "--", "/bin/busybox", "sleep", "60")
        try:
            master, slave = pty.openpty(); winsize(slave, 24, 65)
            shell = ('read -r stat < /proc/self/stat; set -- $stat; [ "$5" = "$8" ] || exit 90; /bin/busybox stty size; '
                     'read -r line; printf "received=%s " "$line"; /bin/busybox stty size; exit 37')
            child = subprocess.Popen([binary, "exec", "-it", container, "--", "/bin/busybox", "sh", "-c", shell], env=env, stdin=slave, stdout=slave, stderr=slave)
            try:
                wait_marker(master, b"24 65"); winsize(slave, 31, 92); child.send_signal(signal.SIGWINCH)
                time.sleep(0.05); os.write(master, b"terminal\n"); wait_marker(master, b"received=terminal 31 92")
                assert child.wait(timeout=4) == 37
            finally: stop_process(child, timeout=2); os.close(slave); os.close(master)
        finally: cli.out("stop", container); cli.out("rm", container)
    print("classic exec -it foreground group, input, resize and exit 37 passed")


if __name__ == "__main__":
    main()
