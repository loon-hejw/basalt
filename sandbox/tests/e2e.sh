#!/usr/bin/env bash
# Two disposable compute nodes, both configured with the same nfs and s3 profiles.
set -euo pipefail
if (( $# != 2 )); then echo "usage: $0 LIMA_NODE_A LIMA_NODE_B" >&2; exit 2; fi
a=$1; b=$2
node(){ limactl shell --workdir=/ "$1" -- "${@:2}"; }
declare -a tasks=()
for storage in nfs s3; do
  id=$(node "$a" sudo env BASALT_HOST_CANARY=test-only basalt sandbox create --network egress --storage "$storage" --memory 768 --disk 3)
  [[ "$id" =~ ^[0-9a-f]{24}$ ]]
  echo "$storage $id"
  tasks+=("$id")
  node "$a" lksb-workload fresh "$id"
  node "$a" bash -ec '
    dir=$(mktemp -d)
    head -c 32768 /dev/urandom > "$dir/input"
    basalt sandbox put "$1" "$dir/input" fixtures/binary
    basalt sandbox get "$1" fixtures/binary "$dir/output"
    cmp "$dir/input" "$dir/output"
    rm -r -- "$dir"
  ' bash "$id"
  node "$a" lksb-workload write "$id"
  offset=$(node "$a" lksb-workload offset "$id")
  [[ "$offset" =~ ^[0-9]+$ ]]
  node "$b" sudo python3 -c '
import json, os, sys
from pathlib import Path
profile, task, offset = sys.argv[1:]
with open("/etc/basalt-sandbox/config.json") as config:
    mount = json.load(config)["profiles"][profile]["mount"]
with (Path(mount) / task / "root.ext4").open("rb") as disk:
    if os.pread(disk.fileno(), len(task), int(offset)) != task.encode():
        sys.exit("second storage client did not see the flushed guest file")
print(profile, "live fsync passed")
' "$storage" "$id" "$offset"
  if output=$(node "$b" sudo basalt sandbox start "$id" 2>&1); then echo "duplicate start succeeded" >&2; exit 1; fi
  [[ "$output" == *"writer lock"* || "$output" == *"task is running"* ]]
done
for id in "${tasks[@]}"; do
  node "$a" lksb-workload read "$id"
  node "$a" sudo basalt sandbox stop "$id"
  node "$b" sudo basalt sandbox start "$id"
  node "$b" lksb-workload read "$id"
  node "$b" sudo basalt sandbox stop "$id"
  node "$b" sudo basalt sandbox rm "$id"
done
