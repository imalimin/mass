#!/bin/sh
set -eu

# Cross-compiles a trimmed arm64-v8a QEMU binary (libqemu-system-aarch64.so)
# for Android API 24+ using Android NDK, suitable for packaging into:
#   proj/android/app/src/main/jniLibs/arm64-v8a/libqemu-system-aarch64.so
#
# Notes:
#   - Building QEMU from source for Android NDK requires host meson, ninja, python3,
#     pkg-config, and cross-compiled static dependencies (glib-2.0, pixman-1, libslirp,
#     zlib, pcre2, libffi) under $DEPS_PREFIX (default: .cache/android-qemu-deps/arm64-v8a).
#   - Alternatively, you can extract prebuilt Termux aarch64 qemu-system-aarch64 + libs
#     or build via Docker with the Android NDK toolchain.
#
# Usage:
#   DEPS_PREFIX=/path/to/arm64-android-sysroot sh scripts/build-android-qemu.sh [--qemu-version 9.2.2]

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
QEMU_VERSION="${QEMU_VERSION:-9.2.2}"
API_LEVEL="${ANDROID_API_LEVEL:-24}"
DEPS_PREFIX="${DEPS_PREFIX:-$ROOT/.cache/android-qemu-deps/arm64-v8a}"
OUT_DIR="$ROOT/proj/android/app/src/main/jniLibs/arm64-v8a"
SRC_DIR="${QEMU_SRC_DIR:-$ROOT/.cache/qemu-$QEMU_VERSION}"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --qemu-version)
      QEMU_VERSION="$2"
      SRC_DIR="$ROOT/.cache/qemu-$QEMU_VERSION"
      shift 2
      ;;
    --deps-prefix)
      DEPS_PREFIX="$2"
      shift 2
      ;;
    *)
      echo "Usage: $0 [--qemu-version 9.2.2] [--deps-prefix path]" >&2
      exit 1
      ;;
  esac
done

detect_ndk() {
  if [ -n "${ANDROID_NDK_HOME:-}" ] && [ -d "$ANDROID_NDK_HOME" ]; then
    echo "$ANDROID_NDK_HOME"; return
  fi
  if [ -n "${ANDROID_NDK_ROOT:-}" ] && [ -d "$ANDROID_NDK_ROOT" ]; then
    echo "$ANDROID_NDK_ROOT"; return
  fi
  if [ -d "$HOME/Library/Android/sdk/ndk" ]; then
    latest=$(ls -1 "$HOME/Library/Android/sdk/ndk" | sort -V | tail -n 1)
    if [ -n "$latest" ]; then echo "$HOME/Library/Android/sdk/ndk/$latest"; return; fi
  fi
  echo "Android NDK not found. Set ANDROID_NDK_HOME." >&2
  exit 1
}

NDK_DIR=$(detect_ndk)
PREBUILT=""
for candidate in "$NDK_DIR/toolchains/llvm/prebuilt/darwin-arm64" \
                 "$NDK_DIR/toolchains/llvm/prebuilt/darwin-x86_64" \
                 "$NDK_DIR/toolchains/llvm/prebuilt/linux-x86_64"; do
  if [ -d "$candidate/bin" ]; then PREBUILT="$candidate"; break; fi
done
[ -n "$PREBUILT" ] || { echo "NDK LLVM toolchain not found under $NDK_DIR" >&2; exit 1; }

if [ ! -d "$DEPS_PREFIX/lib/pkgconfig" ]; then
  cat >&2 <<EOF
Missing cross-compiled QEMU dependencies under:
  $DEPS_PREFIX/lib/pkgconfig

Required static arm64-v8a libraries for Android API $API_LEVEL:
  glib-2.0, gthread-2.0, pixman-1, slirp, zlib, pcre2-8, libffi

Place their pkg-config files and .a libraries under \$DEPS_PREFIX and re-run.
EOF
  exit 1
fi

if [ ! -d "$SRC_DIR" ]; then
  mkdir -p "$(dirname "$SRC_DIR")"
  TARBALL="$ROOT/.cache/qemu-${QEMU_VERSION}.tar.xz"
  echo "==> Downloading QEMU $QEMU_VERSION..."
  curl -fsSL "https://download.qemu.org/qemu-${QEMU_VERSION}.tar.xz" -o "$TARBALL"
  tar -xf "$TARBALL" -C "$(dirname "$SRC_DIR")"
fi

BUILD_DIR="$ROOT/.cache/qemu-build-android-arm64"
rm -rf "$BUILD_DIR"
mkdir -p "$BUILD_DIR" "$OUT_DIR"

export CC="$PREBUILT/bin/aarch64-linux-android${API_LEVEL}-clang"
export CXX="$PREBUILT/bin/aarch64-linux-android${API_LEVEL}-clang++"
export AR="$PREBUILT/bin/llvm-ar"
export STRIP="$PREBUILT/bin/llvm-strip"
export PKG_CONFIG_LIBDIR="$DEPS_PREFIX/lib/pkgconfig"
export PKG_CONFIG_PATH="$DEPS_PREFIX/lib/pkgconfig"

echo "==> Configuring trimmed QEMU aarch64-softmmu for Android arm64-v8a..."
(
  cd "$BUILD_DIR"
  "$SRC_DIR/configure" \
    --cross-prefix="aarch64-linux-android-" \
    --cc="$CC" \
    --cxx="$CXX" \
    --host-cc=cc \
    --target-list=aarch64-softmmu \
    --enable-tcg \
    --enable-slirp \
    --enable-virtfs \
    --disable-kvm \
    --disable-hvf \
    --disable-whpx \
    --disable-xen \
    --disable-gtk \
    --disable-sdl \
    --disable-vnc \
    --disable-curses \
    --disable-spice \
    --disable-usb-redir \
    --disable-libusb \
    --disable-docs \
    --disable-tools \
    --disable-guest-agent \
    --disable-werror \
    --extra-cflags="-I$DEPS_PREFIX/include -fPIE" \
    --extra-ldflags="-L$DEPS_PREFIX/lib -pie"
  ninja qemu-system-aarch64
)

cp "$BUILD_DIR/qemu-system-aarch64" "$OUT_DIR/libqemu-system-aarch64.so"
"$STRIP" --strip-unneeded "$OUT_DIR/libqemu-system-aarch64.so" || true
chmod 0755 "$OUT_DIR/libqemu-system-aarch64.so"
ls -lh "$OUT_DIR/libqemu-system-aarch64.so"
