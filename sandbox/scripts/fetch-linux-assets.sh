#!/usr/bin/env bash
set -euo pipefail
[[ $# == 2 && ( $1 == arm64 || $1 == amd64 ) ]] || { echo "usage: $0 arm64|amd64 CACHE_DIR" >&2; exit 2; }
arch=$1 cache=$2; mkdir -p "$cache"
work=$(mktemp -d "$cache/.fetch-XXXXXX"); trap 'rm -rf -- "$work"' EXIT
verify() {
  local hash; hash=$(command -v sha256sum >/dev/null && sha256sum < "$2" || shasum -a 256 < "$2")
  [[ ${hash%% *} == "$1" ]]
}
while read -r target name checksum url; do
  [[ $target == "$arch" ]] || continue
  [[ -f $cache/$name ]] && verify "$checksum" "$cache/$name" && continue
  curl -fLsS --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 15 --max-time 600 "$url" -o "$work/$name"
  verify "$checksum" "$work/$name" || { echo "SHA-256 mismatch: $arch/$name" >&2; exit 1; }
  mv "$work/$name" "$cache/$name"
done < "$(dirname "$0")/linux-assets.lock"
