#!/usr/bin/env python3
"""
Downloads official Termux aarch64 qemu-system-aarch64-headless and the exact
minimal transitive closure of shared libraries it needs, normalizes SONAME /
DT_NEEDED / RUNPATH with patchelf so Android PackageManager (jniLibs/arm64-v8a)
extracts every library cleanly under targetSdk 34, and writes them into:
  proj/android/app/src/main/jniLibs/arm64-v8a/
"""

import collections
import os
import re
import shutil
import subprocess
import sys
import urllib.parse
import urllib.request
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
CACHE_DIR = REPO_ROOT / ".cache" / "termux-qemu"
OUT_DIR = REPO_ROOT / "proj" / "android" / "app" / "src" / "main" / "jniLibs" / "arm64-v8a"
BASE_URL = "https://packages.termux.dev/apt/termux-main/"
PACKAGES_URL = BASE_URL + "dists/stable/main/binary-aarch64/Packages"

READELF = shutil.which("llvm-readelf") or "/opt/homebrew/opt/llvm/bin/llvm-readelf"
PATCHELF = shutil.which("patchelf") or "/opt/homebrew/bin/patchelf"

# Android system libraries provided by /system/lib64 on API 24+ (must NOT be bundled).
ANDROID_SYSTEM_LIBS = {
    "libc.so",
    "libm.so",
    "libdl.so",
    "liblog.so",
    "libandroid.so",
    "libOpenSLES.so",
    "libmediandk.so",
    "libGLESv2.so",
    "libEGL.so",
}

# Libraries whose base name exists on Android /system/lib64 or could collide with
# system libraries; rename them with a _tmx suffix so linker64 loads our bundled copy.
RENAME_COLLISION_BASES = {
    "libz.so",
    "libcrypto.so",
    "libssl.so",
    "libsqlite3.so",
    "libpcre2-8.so",
}


def download(url: str, dst: Path) -> Path:
    if dst.exists() and dst.stat().st_size > 0:
        return dst
    dst.parent.mkdir(parents=True, exist_ok=True)
    tmp = dst.with_suffix(dst.suffix + ".part")
    print(f"  downloading {url}")
    req = urllib.request.Request(url, headers={"User-Agent": "mass-builder/1.0"})
    with urllib.request.urlopen(req, timeout=60) as resp, open(tmp, "wb") as f:
        shutil.copyfileobj(resp, f)
    tmp.replace(dst)
    return dst


def parse_packages(path: Path) -> dict[str, dict[str, str]]:
    pkgs: dict[str, dict[str, str]] = {}
    cur: dict[str, str] = {}
    with open(path, "r", encoding="utf-8", errors="replace") as f:
        for raw in f:
            line = raw.rstrip("\n")
            if not line:
                if "Package" in cur:
                    pkgs[cur["Package"]] = cur
                cur = {}
                continue
            if line[0] in (" ", "\t"):
                continue
            if ":" in line:
                k, v = line.split(":", 1)
                cur[k.strip()] = v.strip()
        if "Package" in cur:
            pkgs[cur["Package"]] = cur
    return pkgs


def parse_depends(dep_str: str) -> list[str]:
    if not dep_str:
        return []
    out = []
    for part in dep_str.split(","):
        first = part.split("|")[0].strip()
        name = re.split(r"[\s(]", first)[0].strip()
        if name:
            out.append(name)
    return out


def read_needed(elf_path: Path) -> list[str]:
    proc = subprocess.run([READELF, "-d", str(elf_path)], capture_output=True, text=True, check=True)
    needed = []
    for line in proc.stdout.splitlines():
        m = re.search(r"\(NEEDED\)\s+Shared library:\s+\[([^\]]+)\]", line)
        if m:
            needed.append(m.group(1))
    return needed


def extract_deb(deb_path: Path, dst_root: Path) -> None:
    tmp_dir = CACHE_DIR / "tmp_extract"
    if tmp_dir.exists():
        shutil.rmtree(tmp_dir)
    tmp_dir.mkdir(parents=True)
    subprocess.run(["tar", "-xf", str(deb_path)], cwd=tmp_dir, check=True)
    data_archives = list(tmp_dir.glob("data.tar.*"))
    if not data_archives:
        raise RuntimeError(f"no data.tar.* inside {deb_path}")
    subprocess.run(["tar", "-xf", str(data_archives[0]), "-C", str(dst_root)], check=True)
    shutil.rmtree(tmp_dir)


def normalize_lib_name(soname: str) -> str:
    if soname in ANDROID_SYSTEM_LIBS:
        return soname
    # Handle versioned SONAMEs like libglib-2.0.so.0 -> libglib-2.0_0.so
    # and collision-prone libs like libz.so.1 -> libz_tmx1.so
    m = re.match(r"^(lib[^/]+?)\.so(?:\.(.+))?$", soname)
    if not m:
        safe = re.sub(r"[^A-Za-z0-9._-]", "_", soname)
        if not safe.startswith("lib"):
            safe = "lib" + safe
        if not safe.endswith(".so"):
            safe += ".so"
        return safe
    base = m.group(1)
    ver = m.group(2)
    base_so = base + ".so"
    if base_so in RENAME_COLLISION_BASES:
        suffix = ("_" + ver.replace(".", "_")) if ver else ""
        return f"{base}_tmx{suffix}.so"
    if ver:
        return f"{base}_{ver.replace('.', '_')}.so"
    return base_so


def main() -> None:
    if not Path(READELF).exists():
        sys.exit(f"llvm-readelf not found: {READELF}")
    if not Path(PATCHELF).exists():
        sys.exit(f"patchelf not found: {PATCHELF}")

    CACHE_DIR.mkdir(parents=True, exist_ok=True)
    packages_file = download(PACKAGES_URL, CACHE_DIR / "Packages")
    pkgs = parse_packages(packages_file)

    root_pkg = "qemu-system-aarch64-headless"
    if root_pkg not in pkgs:
        sys.exit(f"Package {root_pkg} not found in Termux index")

    # Collect transitive apt dependency closure (skipping huge non-library data/doc packages).
    skip_pkgs = {
        "qemu-common",
        "resolv-conf",
        "ca-certificates",
        "ncurses-ui-libs",
        "alsa-plugins",
        "pulseaudio-glib",
        "edk2-qemu-aarch64",
    }
    queue = collections.deque([root_pkg])
    visited_pkgs: set[str] = set()
    while queue:
        name = queue.popleft()
        if name in visited_pkgs or name in skip_pkgs or name not in pkgs:
            continue
        visited_pkgs.add(name)
        for dep in parse_depends(pkgs[name].get("Depends", "")):
            if dep not in visited_pkgs and dep not in skip_pkgs:
                queue.append(dep)

    print(f"==> Resolving {len(visited_pkgs)} Termux packages for {root_pkg}...")
    sysroot = CACHE_DIR / "sysroot"
    if sysroot.exists():
        shutil.rmtree(sysroot)
    sysroot.mkdir(parents=True)

    debs_dir = CACHE_DIR / "debs"
    for name in sorted(visited_pkgs):
        rel = pkgs[name]["Filename"]
        url = BASE_URL + urllib.parse.quote(rel, safe="/")
        deb_file = download(url, debs_dir / Path(rel).name)
        extract_deb(deb_file, sysroot)

    termux_usr = sysroot / "data" / "data" / "com.termux" / "files" / "usr"
    qemu_src = termux_usr / "bin" / "qemu-system-aarch64"
    lib_dir = termux_usr / "lib"
    if not qemu_src.is_file():
        sys.exit(f"qemu-system-aarch64 not found after extraction: {qemu_src}")

    # Index all shared libraries available under usr/lib (including subdirs like pulseaudio).
    lib_index: dict[str, Path] = {}
    for search_dir in [lib_dir, lib_dir / "pulseaudio"]:
        if not search_dir.is_dir():
            continue
        for entry in search_dir.iterdir():
            if ".so" in entry.name and (entry.is_file() or entry.is_symlink()):
                real = entry.resolve()
                if real.is_file():
                    lib_index[entry.name] = real

    # BFS over actual DT_NEEDED entries starting from qemu-system-aarch64.
    needed_map: dict[str, Path] = {}
    bfs = collections.deque(read_needed(qemu_src))
    seen_libs: set[str] = set()
    missing: set[str] = set()
    while bfs:
        lib_name = bfs.popleft()
        if lib_name in ANDROID_SYSTEM_LIBS or lib_name in seen_libs:
            continue
        seen_libs.add(lib_name)
        src = lib_index.get(lib_name)
        if src is None:
            missing.add(lib_name)
            continue
        needed_map[lib_name] = src
        for sub in read_needed(src):
            if sub not in seen_libs and sub not in ANDROID_SYSTEM_LIBS:
                bfs.append(sub)

    if missing:
        sys.exit(f"Missing required shared libraries: {sorted(missing)}")

    # Build deterministic rename table (original DT_NEEDED -> jniLibs lib*.so).
    rename_map: dict[str, str] = {}
    used_targets: set[str] = {"libmassbridge.so", "libqemu-system-aarch64.so"}
    for orig in sorted(needed_map):
        target = normalize_lib_name(orig)
        if target in used_targets:
            stem = target[:-3]
            idx = 2
            while f"{stem}_{idx}.so" in used_targets:
                idx += 1
            target = f"{stem}_{idx}.so"
        used_targets.add(target)
        rename_map[orig] = target

    print(f"==> Packaging libqemu-system-aarch64.so + {len(rename_map)} required libraries into {OUT_DIR}...")
    OUT_DIR.mkdir(parents=True, exist_ok=True)
    # Clean any previously packaged QEMU libs while keeping libmassbridge.so intact.
    for existing in OUT_DIR.iterdir():
        if existing.name != "libmassbridge.so":
            existing.unlink()

    def patch_elf(path: Path, soname: str | None) -> None:
        os.chmod(path, 0o755)
        cmd = [PATCHELF, "--set-rpath", "$ORIGIN"]
        if soname:
            cmd += ["--set-soname", soname]
        for dep in read_needed(path):
            if dep in rename_map and rename_map[dep] != dep:
                cmd += ["--replace-needed", dep, rename_map[dep]]
        cmd.append(str(path))
        subprocess.run(cmd, check=True)

    qemu_dst = OUT_DIR / "libqemu-system-aarch64.so"
    shutil.copy2(qemu_src, qemu_dst)
    patch_elf(qemu_dst, None)

    for orig, new_name in sorted(rename_map.items()):
        dst = OUT_DIR / new_name
        shutil.copy2(needed_map[orig], dst)
        patch_elf(dst, new_name)

    # Final verification: every DT_NEEDED of every file in OUT_DIR must resolve!
    packaged_names = {p.name for p in OUT_DIR.iterdir() if p.is_file()}
    for elf in sorted(OUT_DIR.iterdir()):
        if elf.name == "libmassbridge.so" or not elf.is_file():
            continue
        if not (elf.name.startswith("lib") and elf.name.endswith(".so")):
            sys.exit(f"Invalid jniLibs filename: {elf.name}")
        for dep in read_needed(elf):
            if dep not in ANDROID_SYSTEM_LIBS and dep not in packaged_names:
                sys.exit(f"Unresolved DT_NEEDED {dep} in {elf.name}")

    total_bytes = sum(p.stat().st_size for p in OUT_DIR.iterdir() if p.name != "libmassbridge.so")
    print(f"==> Done! Packaged {len(rename_map) + 1} ELF files ({total_bytes / (1024*1024):.1f} MiB uncompressed).")


if __name__ == "__main__":
    main()
