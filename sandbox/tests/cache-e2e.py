#!/usr/bin/env python3
"""Install an npm tarball from the previous stage's cache with the network off."""
import argparse
import base64
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import time


def main():
    p = argparse.ArgumentParser()
    p.add_argument("binary", type=Path)
    p.add_argument("--driver", choices=["native", "container", "microvm"], required=True)
    p.add_argument("--bundle", type=Path)
    p.add_argument("--server", help="test a running cluster with BASALT_TOKEN")
    p.add_argument("--ca", type=Path)
    p.add_argument("--image", help="optional OCI image that contains npm")
    args = p.parse_args()
    with tempfile.TemporaryDirectory(prefix="lksb-cache-test-") as tmp:
        d = Path(tmp)
        source = d/"src"
        source.mkdir()
        tarball = source/"fixture.tgz"
        name = "basalt-cache-fixture"
        with tarfile.open(tarball,"w:gz") as archive:
            for path, raw in {"package.json":json.dumps({"name":name,"version":"1.0.0"}),"index.js":"module.exports = 42"}.items():
                data = raw.encode()
                entry = tarfile.TarInfo("package/"+path)
                entry.size = len(data)
                entry.mode = 0o644
                archive.addfile(entry,io.BytesIO(data))
        integrity = "sha512-"+base64.b64encode(hashlib.sha512(tarball.read_bytes()).digest()).decode()
        (source/"package.json").write_text(json.dumps({"name":"cache-example","version":"1.0.0","dependencies":{name:"1.0.0"}}))
        (source/"package-lock.json").write_text(json.dumps({"name":"cache-example","version":"1.0.0","lockfileVersion":3,
            "packages":{"":{"name":"cache-example","version":"1.0.0","dependencies":{name:"1.0.0"}},
            "node_modules/"+name:{"version":"1.0.0","resolved":f"https://registry.npmjs.org/{name}/-/{name}-1.0.0.tgz","integrity":integrity}}}))
        env = {**os.environ, "BASALT_ROOT":str(d/"state")}
        if args.bundle:
            env["BASALT_BUNDLE"] = str(args.bundle.resolve())
        for stage, mode, steps in [
            ("seed", "locked", ["npm cache add --offline ./fixture.tgz"]),
            ("install", "readonly", [
                'if (printf test > "$npm_config_cache/unexpected") 2>/dev/null; then exit 9; fi',
                "npm ci --offline --no-audit --no-fund --ignore-scripts",
                f'''node -e "if (require('{name}') !== 42) process.exit(1)"'''])]:
            if stage=="install":
                tarball.unlink()  # Only the committed dependency cache can satisfy this install.
            stage_spec = {"name":stage,"cache_mounts":[{"tool":"npm","mode":mode,"lockfile":"package-lock.json"}],"steps":steps}
            plan = {"cache_project":"offline-cache-acceptance", "context":str(source),"stages":[stage_spec]}
            if args.image: plan["image"] = args.image
            pipeline = d/(stage+".yaml")
            pipeline.write_text(json.dumps(plan))
            start = time.perf_counter()
            cmd = [args.binary.resolve(),"pipeline","run","--driver",args.driver,"--network","none"]
            if args.server:
                cmd.extend(["--server",args.server])
            if args.ca:
                cmd.extend(["--ca",args.ca])
            subprocess.run([*cmd,pipeline],check=True,env=env)
            print(json.dumps({"stage":stage, "duration_ms":round((time.perf_counter()-start)*1000,1)}),flush=True)


if __name__ == "__main__":
    main()
