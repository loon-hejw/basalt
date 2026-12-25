#!/usr/bin/env bash
# Two disposable compute nodes, both configured with the same nfs and s3 profiles.
set -euo pipefail
(( $# == 2 )) || { echo "usage: $0 LIMA_NODE_A LIMA_NODE_B" >&2; exit 2; }
a=$1 b=$2; declare -a tasks=()
node(){ limactl shell --workdir=/ "$1" -- "${@:2}"; }
for storage in nfs s3; do
  id=$(node "$a" sudo env BASALT_HOST_CANARY=test-only basalt sandbox create --network egress --storage "$storage" --memory 768 --disk 3)
  [[ "$id" =~ ^[0-9a-f]{24}$ ]]; echo "$storage $id"; tasks+=("$id")
  node "$a" lksb-workload fresh "$id"
  node "$a" bash -ec 'dir=$(mktemp -d); head -c 32768 /dev/urandom > "$dir/in"; basalt sandbox put "$1" "$dir/in" fixtures/binary; basalt sandbox get "$1" fixtures/binary "$dir/out"; cmp "$dir/in" "$dir/out"; rm -r -- "$dir"' bash "$id"
  node "$a" lksb-workload write "$id"
  offset=$(node "$a" lksb-workload offset "$id"); [[ "$offset" =~ ^[0-9]+$ ]]
  node "$b" sudo python3 -c 'import json,os,sys; from pathlib import Path
p,t,o=sys.argv[1:]; m=json.load(open("/etc/basalt-sandbox/config.json"))["profiles"][p]["mount"]
with (Path(m)/t/"root.ext4").open("rb") as d:
  if os.pread(d.fileno(),len(t),int(o))!=t.encode(): sys.exit("second storage client did not see the flushed guest file")
print(p,"live fsync passed")' "$storage" "$id" "$offset"
  ! output=$(node "$b" sudo basalt sandbox start "$id" 2>&1)
  [[ "$output" == *"writer lock"* || "$output" == *"task is running"* ]]
done
for id in "${tasks[@]}"; do
  node "$a" lksb-workload read "$id"; node "$a" sudo basalt sandbox stop "$id"
  node "$b" sudo basalt sandbox start "$id"; node "$b" lksb-workload read "$id"
  node "$b" sudo basalt sandbox stop "$id"; node "$b" sudo basalt sandbox rm "$id"
done
