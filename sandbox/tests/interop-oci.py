"""Exercise Podman and BuildKit with basalt OCI archive import and export."""
import argparse, contextlib, json, os, shutil, subprocess, tarfile, tempfile, uuid
from pathlib import Path


def exercise(binary, engines, drivers):
    with tempfile.TemporaryDirectory(prefix="basalt-interop-") as tmp, contextlib.ExitStack() as cleanup:
        d = Path(tmp); ctx = d / "build"; ctx.mkdir()
        engine, env = "localhost/lksb-interop-" + uuid.uuid4().hex[:12], {**os.environ, "BASALT_ROOT": str(d / "state")}
        run = lambda *args, capture=False: subprocess.run(args, check=True, env=env, text=True, stdout=subprocess.PIPE if capture else None).stdout
        shutil.copy2(shutil.which("busybox"), ctx / "busybox"); (ctx / "removed").write_text("lower")
        (ctx / "Dockerfile").write_text(
            'FROM scratch\nCOPY busybox /bin/busybox\nCOPY removed /removed\n'
            'RUN ["/bin/busybox","sh","-c","/bin/busybox rm /removed && echo carried >/value && /bin/busybox ln /value /hard"]\n'
            'ENV INTEROP=preserved\nWORKDIR /bin\n'
            'CMD ["/bin/busybox","sh","-c","test ! -e /removed && test /value -ef /hard && test \\"$INTEROP\\" = preserved && /bin/busybox cat /value"]\n')
        for source in engines:
            archive, exported, source_tag, tag = d / f"{source}.tar", d / f"{source}-out.tar", f"{engine}:{source}", f"{engine}:{source}-return"
            if source == "podman":
                run("podman", "build", "--pull=never", "--network=none", "--layers", "-t", source_tag, str(ctx))
                cleanup.callback(subprocess.run, ["podman", "rmi", source_tag], check=False)
                run("podman", "save", "--format", "oci-archive", "-o", str(archive), source_tag)
            else:
                run("buildctl", "build", "--frontend", "dockerfile.v0", "--local", f"context={ctx}", "--local", f"dockerfile={ctx}", "--output", f"type=oci,dest={archive}")
            run(binary, "image", "load", "-i", str(archive), "--tag", tag)
            for drv in drivers:
                argv = [binary, "run", "--network", "none", "--image", tag] if drv == "classic" else [binary, "sandbox", "--driver", drv, "run", "--image", tag]
                assert run(*argv, capture=True).strip() == "carried", (source, drv)
            run(binary, "image", "save", tag, "-o", str(exported))
            if "podman" in engines:
                run("podman", "load", "-i", str(exported)); cleanup.callback(subprocess.run, ["podman", "rmi", tag], check=False)
                assert run("podman", "run", "--rm", "--network=none", tag, capture=True).strip() == "carried"
            if "buildkit" in engines:
                layout, target, output = d / f"{source}-layout", d / f"{source}-consumer", d / f"{source}-result"
                with tarfile.open(exported) as af: af.extractall(layout, filter="data")
                digest = json.loads((layout / "index.json").read_text())["manifests"][0]["digest"]
                target.mkdir(); (target / "Dockerfile").write_text("FROM upstream AS input\nFROM scratch\nCOPY --from=input /hard /proof\n")
                run("buildctl", "build", "--frontend", "dockerfile.v0", "--local", f"context={target}", "--local", f"dockerfile={target}",
                    "--oci-layout", f"basalt={layout}", "--opt", f"context:upstream=oci-layout://basalt@{digest}", "--output", f"type=local,dest={output}")
                assert (output / "proof").read_text() == "carried\n"
            print(f"{source} OCI archive passed for {', '.join(drivers)}", flush=True)


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__); p.add_argument("binary")
    p.add_argument("--engines", default="podman,buildkit"); p.add_argument("--drivers", default="classic,container,microvm")
    a = p.parse_args(); exercise(os.path.abspath(a.binary), a.engines.split(","), [x for x in a.drivers.split(",") if x])
