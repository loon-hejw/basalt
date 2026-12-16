#!/usr/bin/env bash
# Install on the trusted Linux/KVM host. --bundle uses only local release files.
set -euo pipefail
scripts=$(cd "$(dirname "$0")" && pwd)
case $(uname -m) in
  aarch64) arch=arm64; machine=aarch64 ;;
  x86_64) arch=amd64; machine=x86_64 ;;
  *) echo "unsupported architecture" >&2; exit 1 ;;
esac
if (( EUID != 0 )); then echo "Firecracker host installation requires root" >&2; exit 1; fi
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
if (( $# == 0 )); then
  proxy="$scripts/../bin/basalt-proxy"
  if [[ ! -x $proxy ]]; then proxy="$scripts/../../bin/linux-$arch/basalt-proxy"; fi
  if [[ ! -x $proxy ]]; then proxy=/usr/local/bin/basalt-proxy; fi
  if [[ ! -x $proxy ]]; then
    echo "build basalt-proxy with make build-linux GOARCH=$arch before installation" >&2
    exit 1
  fi
  bash "$scripts/fetch-linux-assets.sh" "$arch" "$work"
  tar -xzf "$work/firecracker.tgz" -C "$work"
  tar -xzf "$work/juicefs.tgz" -C "$work" juicefs
  fc="$work/release-v1.18.0-$machine/firecracker-v1.18.0-$machine"
  jailer="$work/release-v1.18.0-$machine/jailer-v1.18.0-$machine"
  juicefs="$work/juicefs"
  kernel="$work/kernel"
  target=/opt/basalt-sandbox
elif [[ $# == 2 && $1 == --bundle ]]; then
  bundle=$(cd "$2" && pwd)
  [[ $(cat "$bundle/PLATFORM") == "linux/$arch" ]] || { echo "wrong release architecture" >&2; exit 1; }
  proxy="$bundle/runtime/rootfs/usr/local/bin/basalt-proxy"
  fc="$bundle/firecracker/bin/firecracker"
  jailer="$bundle/firecracker/bin/jailer"
  juicefs="$bundle/firecracker/bin/juicefs"
  kernel="$bundle/firecracker/kernel"
  # Guest updates change the VM's template identity independently of native session backups.
  release=$(sha256sum "$bundle/runtime/sources.lock" "$bundle/firecracker/development.ext4" | cut -d' ' -f1 | sha256sum)
  release=${release%% *}
  target="/opt/basalt-sandbox/releases/$release"
  [[ -s $bundle/firecracker/development.ext4 && -x $bundle/basalt && -x $proxy && -x $bundle/runtime/host-tools/ld.so ]]
else
  echo "usage: $0 [--bundle EXTRACTED_LINUX_RELEASE]" >&2
  exit 2
fi
if ! getent group 51001 >/dev/null; then groupadd --system --gid 51001 basalt-vmm; fi
if [[ $(getent group 51001 | cut -d: -f1) != basalt-vmm ]]; then
  echo 'GID 51001 is already assigned to another account' >&2; exit 1
fi
if ! getent passwd 51001 >/dev/null; then
  useradd --system --no-create-home --uid 51001 --gid 51001 --shell /usr/sbin/nologin basalt-vmm
fi
if [[ $(getent passwd 51001 | cut -d: -f1) != basalt-vmm ]]; then
  echo 'UID 51001 is already assigned to another account' >&2; exit 1
fi
install -d /usr/local/bin "$target"
install -m 0755 "$fc" /usr/local/bin/firecracker
install -m 0755 "$jailer" /usr/local/bin/jailer
install -m 0755 "$juicefs" /usr/local/bin/juicefs
install -m 0444 "$kernel" "$target/kernel"
if [[ ! $proxy -ef /usr/local/bin/basalt-proxy ]]; then
  install -m 0755 "$proxy" /usr/local/bin/basalt-proxy
fi
if [[ -n ${bundle:-} ]]; then
  install -m 0755 "$bundle/basalt" /usr/local/bin/basalt
  install -m 0444 "$bundle/firecracker/development.ext4" "$target/development.ext4"
  tools="$target/host-tools"
  install -d "$tools/lib" /etc/basalt-sandbox
  for tool in ld.so cp resize2fs mke2fs mount.nfs; do
    install -m 0755 "$bundle/runtime/host-tools/$tool" "$tools/$tool"
  done
  install -m 0644 "$bundle"/runtime/host-tools/lib/* "$tools/lib/"
  sed -e "s|/opt/basalt-sandbox/|$target/|g" \
      -e "s|debian12-dev-[0-9]*|debian12-$release|" \
      -e "s|\"host_tools\": \"\"|\"host_tools\": \"$tools\"|" \
      "$bundle/examples/config.json" > "$work/config.json"
  install -m 0644 "$work/config.json" "$target/config.example.json"
  # A configured deployment may already own remote disks with a different template identity.
  if [[ ! -e /etc/basalt-sandbox/config.json ]]; then
    install -m 0644 "$work/config.json" /etc/basalt-sandbox/config.json
  fi
  echo "Installed $target. Configure the storage mounts in /etc/basalt-sandbox/config.json."
fi
