#!/bin/sh
set -eu

# Builds the ARM64 (aarch64) Alpine Linux VM image artifacts for Android QEMU TCG:
#   - vmlinuz       (Alpine linux-virt aarch64 kernel)
#   - initrd.img    (minimal initramfs loading virtio/9p/squashfs/overlay and switching root)
#   - rootfs.sqsh   (zstd SquashFS containing Alpine + python3 + nodejs + go + mass-guest-agent)
#   - manifest.json (SHA-256 manifest matching MASS TOS prefix <tos.prefix>android-vm/)
#
# Requirements:
#   - Docker with linux/arm64 support (Apple Silicon Mac or Linux with binfmt/qemu-user-static)
#   - Go toolchain (via scripts/go.sh)
#
# Usage:
#   sh scripts/build-android-vm-image.sh [--version v1] [--out output/android-vm] [--upload-tos]

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
VERSION="${VM_IMAGE_VERSION:-v1}"
OUT_DIR="${OUT_DIR:-$ROOT/output/android-vm}"
ALPINE_VERSION="${ALPINE_VERSION:-3.21}"
TOS_PREFIX="${MASS_TOS_PREFIX:-mass/}"
UPLOAD_TOS=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --version)
      VERSION="$2"
      shift 2
      ;;
    --out)
      OUT_DIR="$2"
      shift 2
      ;;
    --prefix)
      TOS_PREFIX="$2"
      shift 2
      ;;
    --upload-tos)
      UPLOAD_TOS=1
      shift
      ;;
    *)
      echo "Usage: $0 [--version v1] [--out dir] [--prefix mass/] [--upload-tos]" >&2
      exit 1
      ;;
  esac
done

mkdir -p "$OUT_DIR"
WORK_DIR=$(mktemp -d "${TMPDIR:-/tmp}/mass-android-vm.XXXXXX")
trap 'rm -rf "$WORK_DIR"' EXIT

echo "==> [1/3] Building static linux/arm64 mass-guest-agent..."
(
  cd "$ROOT"
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
    sh scripts/go.sh build -mod=readonly -trimpath -ldflags="-s -w" \
    -o "$WORK_DIR/mass-guest-agent" ./cmd/mass-guest-agent
)

echo "==> [2/3] Building Alpine $ALPINE_VERSION aarch64 kernel, initrd, and rootfs.sqsh via Docker..."
cat > "$WORK_DIR/build-in-docker.sh" <<'EOF'
#!/bin/sh
set -eu

apk add --no-cache \
  linux-virt \
  squashfs-tools \
  cpio \
  gzip \
  busybox-static \
  alpine-base \
  bash \
  coreutils \
  curl \
  jq \
  git \
  tar \
  ca-certificates \
  python3 \
  py3-pip \
  nodejs \
  npm \
  go

update-ca-certificates || true

# 1. Copy kernel
cp /boot/vmlinuz-virt /out/vmlinuz

# 2. Build minimal initramfs that loads virtio/9p/squashfs/overlay, mounts
#    rootfs.sqsh + tmpfs overlayfs, mounts virtio-9p /mnt/mass, brings up SLiRP eth0,
#    and switch_root into /sbin/mass-guest-agent.
KVER=$(ls -1 /lib/modules | head -n 1)
INITRD_DIR=/tmp/initrd
mkdir -p "$INITRD_DIR/bin" "$INITRD_DIR/sbin" "$INITRD_DIR/dev" "$INITRD_DIR/proc" \
         "$INITRD_DIR/sys" "$INITRD_DIR/mnt/lower" "$INITRD_DIR/mnt/overlay" \
         "$INITRD_DIR/newroot" "$INITRD_DIR/lib/modules/$KVER"

cp /bin/busybox.static "$INITRD_DIR/bin/busybox"
for cmd in sh mount umount mkdir ip ifconfig route modprobe insmod switch_root sleep cat mknod ln ls; do
  ln -s busybox "$INITRD_DIR/bin/$cmd"
done

# Copy only required module subtrees and modules.dep metadata.
for sub in kernel/drivers/virtio kernel/drivers/block kernel/drivers/net kernel/net/9p kernel/fs/9p kernel/fs/squashfs kernel/fs/overlayfs kernel/crypto kernel/lib; do
  if [ -d "/lib/modules/$KVER/$sub" ]; then
    mkdir -p "$INITRD_DIR/lib/modules/$KVER/$sub"
    cp -a "/lib/modules/$KVER/$sub/." "$INITRD_DIR/lib/modules/$KVER/$sub/"
  fi
done
cp -a "/lib/modules/$KVER"/modules.* "$INITRD_DIR/lib/modules/$KVER/" 2>/dev/null || true

cat > "$INITRD_DIR/init" <<'INITEOF'
#!/bin/sh
export PATH=/bin:/sbin
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev

for mod in virtio_pci virtio_mmio virtio_blk virtio_net 9pnet 9pnet_virtio 9p squashfs overlay; do
  modprobe "$mod" 2>/dev/null || true
done

# Wait briefly for /dev/vda to appear.
i=0
while [ ! -b /dev/vda ] && [ "$i" -lt 50 ]; do
  sleep 0.1
  i=$((i + 1))
done

mount -t squashfs -o ro /dev/vda /mnt/lower
mount -t tmpfs tmpfs /mnt/overlay
mkdir -p /mnt/overlay/upper /mnt/overlay/work
mount -t overlay overlay -o lowerdir=/mnt/lower,upperdir=/mnt/overlay/upper,workdir=/mnt/overlay/work /newroot

mkdir -p /newroot/proc /newroot/sys /newroot/dev /newroot/tmp /newroot/mnt/mass
mount --move /proc /newroot/proc
mount --move /sys /newroot/sys
mount --move /dev /newroot/dev
mount -t tmpfs tmpfs /newroot/tmp

# Mount Android host workspace_temp_root via virtio-9p.
mount -t 9p -o trans=virtio,version=9p2000.L,msize=131072 mass_root /newroot/mnt/mass || true

# Configure QEMU SLiRP static networking (zero DHCP delay).
ip link set lo up || true
ip link set eth0 up || true
ip addr add 10.0.2.15/24 dev eth0 || true
ip route add default via 10.0.2.2 dev eth0 || true
/bin/busybox ping -c 1 -W 1 10.0.2.2 >/dev/null 2>&1 || true
printf 'nameserver 223.5.5.5\nnameserver 8.8.8.8\nnameserver 119.29.29.29\n' > /newroot/etc/resolv.conf

export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
exec switch_root /newroot /sbin/mass-guest-agent
INITEOF
chmod 0755 "$INITRD_DIR/init"

(cd "$INITRD_DIR" && find . -print0 | cpio --null -ov --format=newc 2>/dev/null | gzip -9 > /out/initrd.img)

# 3. Assemble clean rootfs tree and pack as zstd SquashFS.
ROOTFS_DIR=/tmp/rootfs
mkdir -p "$ROOTFS_DIR"
apk --root "$ROOTFS_DIR" --initdb --no-cache \
  --keys-dir /etc/apk/keys \
  --repositories-file /etc/apk/repositories \
  add \
  alpine-base \
  bash \
  coreutils \
  curl \
  jq \
  git \
  tar \
  gzip \
  ca-certificates \
  python3 \
  py3-pip \
  nodejs \
  npm \
  go

cp /work/mass-guest-agent "$ROOTFS_DIR/sbin/mass-guest-agent"
chmod 0755 "$ROOTFS_DIR/sbin/mass-guest-agent"
mkdir -p "$ROOTFS_DIR/mnt/mass" "$ROOTFS_DIR/tmp" "$ROOTFS_DIR/proc" "$ROOTFS_DIR/sys" "$ROOTFS_DIR/dev"
rm -rf "$ROOTFS_DIR/var/cache/apk"/*

mksquashfs "$ROOTFS_DIR" /out/rootfs.sqsh -comp zstd -Xcompression-level 12 -noappend -no-progress
ls -lh /out/vmlinuz /out/initrd.img /out/rootfs.sqsh
EOF
chmod +x "$WORK_DIR/build-in-docker.sh"

if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
  echo "==> [2/3] Building Alpine $ALPINE_VERSION aarch64 kernel, initrd, and rootfs.sqsh via Docker..."
  docker run --rm --platform linux/arm64 \
    -v "$WORK_DIR:/work:ro" \
    -v "$OUT_DIR:/out" \
    "alpine:${ALPINE_VERSION}" \
    /bin/sh /work/build-in-docker.sh
else
  echo "==> [2/3] Docker unavailable; building Alpine $ALPINE_VERSION aarch64 image natively..."
  python3 "$ROOT/scripts/build-android-vm-image-native.py" \
    --alpine-version "$ALPINE_VERSION" \
    --guest-agent "$WORK_DIR/mass-guest-agent" \
    --out "$OUT_DIR" \
    --cache "$ROOT/.cache/alpine-aarch64"
fi

echo "==> [3/3] Generating manifest.json..."
UPLOAD_FLAG="--dry-run"
if [ "$UPLOAD_TOS" -eq 1 ]; then
  UPLOAD_FLAG=""
fi
(
  cd "$ROOT"
  sh scripts/go.sh run ./scripts/upload-android-vm-tos \
    --dir "$OUT_DIR" \
    --version "$VERSION" \
    --prefix "$TOS_PREFIX" \
    $UPLOAD_FLAG
)
