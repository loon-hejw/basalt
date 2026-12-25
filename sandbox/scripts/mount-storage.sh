#!/usr/bin/env bash
# Mount previously provisioned storage on a trusted Linux compute node.
set -euo pipefail
prepare_mountpoint() {
  [[ "$1" == /* ]] && ! mountpoint -q "$1" || { echo "expected an unmounted absolute directory: $1" >&2; exit 2; }
  mkdir -p -- "$1"
}
case "${1:-}" in
  nfs)
    (( $# == 3 )) || { echo "usage: $0 nfs SERVER:/EXPORT MOUNTPOINT" >&2; exit 2; }
    prepare_mountpoint "$3"
    tools="$(dirname "$0")/../runtime/host-tools"
    if [[ -x $tools/mount.nfs ]]; then "$tools/ld.so" --inhibit-cache --library-path "$tools/lib" "$tools/mount.nfs" "$2" "$3" -o vers=4.1,hard
    else mount -t nfs4 -o vers=4.1,hard "$2" "$3"; fi ;;
  s3)
    (( $# == 2 )) || { echo "usage: META_URL=... META_PASSWORD=... $0 s3 MOUNTPOINT" >&2; exit 2; }
    : "${META_URL:?set the password-free PostgreSQL URI for the existing JuiceFS volume}"
    : "${META_PASSWORD:?set the metadata role password on the compute node}"
    prepare_mountpoint "$2"
    juicefs mount -d -o allow_other "$META_URL" "$2" ;;
  *) echo "expected nfs or s3" >&2; exit 2 ;;
esac
