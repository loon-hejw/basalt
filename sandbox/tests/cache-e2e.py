#!/usr/bin/env python3
"""Install an npm tarball from the previous stage's cache with the network off."""
import argparse, base64, hashlib, json, os, subprocess, tempfile, time
from pathlib import Path
from harness import build_npm_fixture_tgz


def main():
    p = argparse.ArgumentParser(); p.add_argument("binary", type=Path)
    p.add_argument("--driver", choices=["native", "container", "microvm"], required=True)
    p.add_argument("--bundle", type=Path); p.add_argument("--server"); p.add_argument("--ca", type=Path); p.add_argument("--image")
    a = p.parse_args()
    with tempfile.TemporaryDirectory(prefix="lksb-cache-test-") as tmp:
        d, name = Path(tmp), "basalt-cache-fixture"; source = d / "src"; source.mkdir()
        tarball = source / "fixture.tgz"; build_npm_fixture_tgz(tarball, name)
        integrity = "sha512-" + base64.b64encode(hashlib.sha512(tarball.read_bytes()).digest()).decode()
        (source / "package.json").write_text(json.dumps({"name": "cache-example", "version": "1.0.0", "dependencies": {name: "1.0.0"}}))
        (source / "package-lock.json").write_text(json.dumps({
            "name": "cache-example", "version": "1.0.0", "lockfileVersion": 3,
            "packages": {"": {"name": "cache-example", "version": "1.0.0", "dependencies": {name: "1.0.0"}},
                         "node_modules/" + name: {"version": "1.0.0", "resolved": f"https://registry.npmjs.org/{name}/-/{name}-1.0.0.tgz", "integrity": integrity}}}))
        env = {**os.environ, "BASALT_ROOT": str(d / "state"), **({"BASALT_BUNDLE": str(a.bundle.resolve())} if a.bundle else {})}
        cmd = [a.binary.resolve(), "pipeline", "run", "--driver", a.driver, "--network", "none",
               *(["--server", a.server] if a.server else []), *(["--ca", a.ca] if a.ca else [])]
        for stage, mode, steps in [
            ("seed", "locked", ["npm cache add --offline ./fixture.tgz"]),
            ("install", "readonly", ['if (printf test > "$npm_config_cache/unexpected") 2>/dev/null; then exit 9; fi',
                                     "npm ci --offline --no-audit --no-fund --ignore-scripts", f'''node -e "if (require('{name}') !== 42) process.exit(1)"''']),
        ]:
            if stage == "install": tarball.unlink()
            plan = {"cache_project": "offline-cache-acceptance", "context": str(source),
                    "stages": [{"name": stage, "cache_mounts": [{"tool": "npm", "mode": mode, "lockfile": "package-lock.json"}], "steps": steps}],
                    **({"image": a.image} if a.image else {})}
            pipeline = d / f"{stage}.yaml"; pipeline.write_text(json.dumps(plan)); start = time.perf_counter()
            subprocess.run([*cmd, pipeline], check=True, env=env)
            print(json.dumps({"stage": stage, "duration_ms": round((time.perf_counter() - start) * 1000, 1)}), flush=True)


if __name__ == "__main__": main()
