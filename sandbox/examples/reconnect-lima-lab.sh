#!/usr/bin/env bash
# Restore the loopback transports and mounts of the preconfigured local lab.
set -euo pipefail
a=basalt-sandbox-a
b=basalt-sandbox-b
store=basalt-sandbox-store
lima_home=${LIMA_HOME:-"$HOME/.lima"}

for node in "$a" "$b" "$store"; do
  if [[ ! -f "$lima_home/$node/lima.yaml" ]]; then
    echo "Missing preconfigured Lima node: $node" >&2
    exit 1
  fi
done
local-pg guard basalt-sandbox
eval "$(local-pg env basalt-sandbox --target host --format shell)"
for node in "$store" "$a" "$b"; do
  if [[ $(limactl list --format '{{.Status}}' "$node") != Running ]]; then
    limactl start -y "$node"
  fi
done

tunnels="$lima_home/$a/lab-tunnels"
mkdir -p -m 0700 "$tunnels"
tunnel() {
  local node=$1 socket="$tunnels/$1"
  shift
  local ssh_args=(-F "$lima_home/$node/ssh.config" -S "$socket")
  if ssh "${ssh_args[@]}" -O check "lima-$node" >/dev/null 2>&1; then return; fi
  if [[ -S "$socket" ]]; then rm -- "$socket"; fi
  ssh "${ssh_args[@]}" -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 \
    -o ServerAliveCountMax=3 -fMN "$@" "lima-$node"
}
tunnel "$store" -L 127.0.0.1:38250:127.0.0.1:2049
pg="127.0.0.1:55433:127.0.0.1:$LOCAL_PG_PORT"
nfs=127.0.0.1:12050:127.0.0.1:38250
tunnel "$a" -R "$pg" -R "$nfs" -L 127.0.0.1:38333:127.0.0.1:8333
tunnel "$b" -R "$pg" -R "$nfs" -R 127.0.0.1:8333:127.0.0.1:38333

limactl shell --workdir=/ "$store" -- sudo systemctl start nfs-server
limactl shell --workdir=/ "$a" -- sudo systemctl start basalt-lab-object
meta="postgres://${LOCAL_PG_USER}:@127.0.0.1:55433/${LOCAL_PG_DATABASE}?sslmode=disable"
for node in "$a" "$b"; do
  printf 'export META_URL=%q META_PASSWORD=%q\n' "$meta" "$LOCAL_PG_PASSWORD" |
    limactl shell --workdir=/ "$node" -- sudo bash -ec '
      source /dev/stdin
      mountpoint -q /mnt/lksb-remote-nfs ||
        mount -t nfs4 -o vers=4.1,hard,port=12050 127.0.0.1:/srv/sandbox-disks /mnt/lksb-remote-nfs
      mountpoint -q /mnt/lksb-s3 ||
        juicefs mount -d -o allow_other --cache-size 128 "$META_URL" /mnt/lksb-s3
      test -c /dev/kvm
      findmnt -n -o TARGET,FSTYPE /mnt/lksb-remote-nfs
      findmnt -n -o TARGET,FSTYPE /mnt/lksb-s3
    '
done
