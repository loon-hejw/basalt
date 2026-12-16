#!/usr/bin/env bash
# Runs in the disposable, networkless Debian builder of the target architecture.
set -euo pipefail
arch=$1
name=$2
work=$(mktemp -d)
root=$work/root
bundle=$work/$name
fc=$bundle/firecracker
tools=$bundle/runtime/host-tools
mkdir -p "$root" "$fc/bin" "$tools/lib" "$bundle/runtime/rootfs/etc" "$bundle/scripts" "$bundle/examples" "$bundle/licenses"
tar -xpf - -C "$root" --exclude='dev/*' --exclude='proc/*' --exclude='sys/*'
rm -f "$root/.dockerenv"
case "$arch" in
  arm64) machine=aarch64; loader=/usr/lib/aarch64-linux-gnu/ld-linux-aarch64.so.1 ;;
  amd64) machine=x86_64; loader=/usr/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2 ;;
  *) exit 2 ;;
esac

# Keep the guest's original ownership and image metadata inside ext4.
bash /recipe/pack-template.sh "$root" /input/basalt-guest "$fc/development.ext4"
tar -xf /assets/firecracker.tgz -C "$work"
release=$work/release-v1.18.0-$machine
for program in firecracker jailer; do
  install -m 0755 "$release/$program-v1.18.0-$machine" "$fc/bin/$program"
done
install -d "$bundle/licenses/firecracker" "$bundle/licenses/juicefs"
cp "$release/LICENSE" "$release/NOTICE" "$bundle/licenses/firecracker/"
tar -xf /assets/juicefs.tgz -C "$work" juicefs LICENSE
install -m 0755 "$work/juicefs" "$fc/bin/juicefs"
cp "$work/LICENSE" "$bundle/licenses/juicefs/"
install -m 0444 /assets/kernel "$fc/kernel"

# The host launches these binaries with their packaged loader and shared libraries.
install -m 0755 "$loader" "$tools/ld.so"
for program in /usr/bin/cp /usr/sbin/resize2fs /usr/sbin/mke2fs /usr/sbin/mount.nfs; do
  install -m 0755 "$program" "$tools/"
  while read -r library; do
    install -m 0644 "$library" "$tools/lib/$(basename "$library")"
  done < <(ldd "$program" | awk '$2 == "=>" && $3 ~ /^\// {print $3}')
done

# Only Debian userland and non-secret system configuration are visible to native tasks.
ncfg=$bundle/runtime/rootfs/etc
for item in alternatives passwd group nsswitch.conf hosts resolv.conf ssl ca-certificates.conf ld.so.cache; do
  cp -a "$root/etc/$item" "$ncfg/"
done
rm -rf "$ncfg/ssl/private"
# The ext4 template already contains its guest agent. Native tasks need only the proxy helper.
rm "$root/usr/local/bin/basalt-guest"
install -m 0755 /input/basalt-proxy "$root/usr/local/bin/basalt-proxy"
mv "$root/usr" "$bundle/runtime/rootfs/usr"
find "$bundle/runtime/rootfs" -type f -perm /6000 -exec chmod a-s {} +
install -m 0755 /input/basalt "$bundle/"
cp /release-readme "$bundle/README.md"
install -D -m 0644 /cluster-capacity.py "$bundle/tests/cluster_capacity.py"
cp /vm-config.json "$bundle/examples/config.json"
cp -a /go-notices/. "$bundle/licenses/"
cp /usr/share/common-licenses/GPL-2 "$bundle/licenses/kernel-GPL-2"
for script in install-runtime.sh mount-storage.sh fetch-linux-assets.sh linux-assets.lock; do
  cp "/recipe/$script" "$bundle/scripts/"
done
printf 'linux/%s\n' "$arch" > "$bundle/PLATFORM"
{
  cat "$bundle/PLATFORM" /recipe/linux-rootfs.Dockerfile
  awk -v target="$arch" '$1 == target' /recipe/linux-assets.lock
  sha256sum /input/basalt-proxy
  dpkg-query -W -f='${binary:Package}=${Version}\n' | LC_ALL=C sort
} > "$bundle/runtime/sources.lock"
tar --numeric-owner --sparse -czf "/out/$name.tar.gz" -C "$work" "$name"
