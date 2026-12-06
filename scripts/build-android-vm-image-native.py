#!/usr/bin/env python3
from __future__ import annotations

"""
Builds the ARM64 (aarch64) Alpine Linux VM image artifacts natively on macOS
(without requiring Docker):
  - vmlinuz       (Alpine linux-virt aarch64 kernel)
  - initrd.img    (minimal busybox initramfs with uncompressed virtio/9p/squashfs/overlay .ko)
  - rootfs.sqsh   (zstd SquashFS containing Alpine + python3 + nodejs + go + mass-guest-agent)

Uses a temporary Case-sensitive APFS disk image on macOS to avoid case collisions
when extracting Linux packages.
"""

import argparse
import collections
import gzip
import io
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request
import zlib
from pathlib import Path

ALPINE_MIRROR = os.environ.get("ALPINE_MIRROR", "https://dl-cdn.alpinelinux.org/alpine")
MKSQUASHFS = shutil.which("mksquashfs") or "/opt/homebrew/bin/mksquashfs"
ZSTD = shutil.which("zstd") or "/opt/homebrew/bin/zstd"

ROOT_TARGET_PACKAGES = [
    "alpine-base",
    "busybox",
    "bash",
    "coreutils",
    "curl",
    "jq",
    "git",
    "tar",
    "gzip",
    "ca-certificates",
    "python3",
    "py3-pip",
    "nodejs",
    "npm",
    "go",
]

INITRD_TARGET_MODULES = [
    "virtio_pci",
    "virtio_mmio",
    "virtio_blk",
    "virtio_net",
    "9p",
    "9pnet_virtio",
    "squashfs",
    "overlay",
]

BUSYBOX_APPLETS = [
    "sh", "ash", "ls", "cat", "cp", "mv", "rm", "mkdir", "rmdir", "ln",
    "chmod", "chown", "ps", "kill", "killall", "sleep", "env", "pwd", "echo",
    "printf", "grep", "egrep", "fgrep", "sed", "awk", "find", "xargs", "head",
    "tail", "sort", "uniq", "wc", "cut", "tr", "which", "id", "whoami",
    "uname", "hostname", "date", "mktemp", "true", "false", "test", "[",
    "basename", "dirname", "readlink", "realpath", "touch", "stat", "du",
    "df", "free", "uptime", "mount", "umount", "ip", "ifconfig", "route",
    "ping", "nc", "wget", "diff", "tee", "seq", "expr", "md5sum", "sha256sum",
    "base64", "od", "hexdump", "strings", "unzip", "gunzip", "zcat", "vi",
]

# Preferred package names when multiple packages provide the same virtual symbol.
PREFERRED_PROVIDERS = [
    "musl",
    "busybox",
    "ca-certificates",
    "ca-certificates-bundle",
    "libcrypto3",
    "libssl3",
    "libstdc++",
    "libgcc",
    "zlib",
    "zstd-libs",
    "xz-libs",
    "lz4-libs",
    "libcurl",
    "ncurses-libs",
    "readline",
    "sqlite-libs",
    "expat",
    "gdbm",
    "libffi",
    "mpdecimal",
    "libbz2",
    "brotli-libs",
    "nghttp2-libs",
    "libidn2",
    "libunistring",
    "c-ares",
    "icu-libs",
    "libuv",
    "simdjson",
    "ada-libs",
    "oniguruma",
    "pcre2",
    "scanelf",
    "apk-tools",
    "alpine-baselayout",
    "alpine-baselayout-data",
    "alpine-keys",
    "alpine-release",
]


def download(url: str, dst: Path) -> Path:
    if dst.exists() and dst.stat().st_size > 0:
        return dst
    dst.parent.mkdir(parents=True, exist_ok=True)
    tmp = dst.with_suffix(dst.suffix + ".part")
    print(f"  downloading {url}", flush=True)
    req = urllib.request.Request(url, headers={"User-Agent": "mass-vm-builder/1.0"})
    with urllib.request.urlopen(req, timeout=120) as resp, open(tmp, "wb") as f:
        shutil.copyfileobj(resp, f)
    tmp.replace(dst)
    return dst


def parse_apkindex(index_tar_gz: Path, repo: str) -> list[dict]:
    entries = []
    with tarfile.open(index_tar_gz, "r:gz") as tf:
        member = tf.getmember("APKINDEX")
        raw = tf.extractfile(member).read().decode("utf-8", errors="replace")
    cur: dict = {"repo": repo}
    for line in raw.splitlines():
        if not line:
            if "P" in cur and "V" in cur:
                entries.append(cur)
            cur = {"repo": repo}
            continue
        if ":" in line:
            k, v = line.split(":", 1)
            cur[k] = v
    if "P" in cur and "V" in cur:
        entries.append(cur)
    return entries


def strip_constraint(tok: str) -> str:
    return re.split(r"[<>=~]", tok, maxsplit=1)[0].strip()


def resolve_apk_closure(entries: list[dict], roots: list[str]) -> list[dict]:
    by_name: dict[str, dict] = {}
    by_provide: dict[str, list[dict]] = collections.defaultdict(list)
    for e in entries:
        name = e["P"]
        # Prefer main repo or later version if duplicate.
        if name not in by_name or (by_name[name]["repo"] != "main" and e["repo"] == "main"):
            by_name[name] = e
        by_provide[name].append(e)
        for prov in e.get("p", "").split():
            key = strip_constraint(prov)
            if key:
                by_provide[key].append(e)

    pref_rank = {name: idx for idx, name in enumerate(PREFERRED_PROVIDERS)}

    def pick_provider(dep_key: str) -> dict | None:
        if dep_key in by_name:
            return by_name[dep_key]
        cands = by_provide.get(dep_key)
        if not cands:
            return None
        def score(pkg: dict) -> tuple:
            p_name = pkg["P"]
            return (
                0 if p_name in pref_rank else 1,
                pref_rank.get(p_name, 9999),
                0 if pkg["repo"] == "main" else 1,
                len(p_name),
                p_name,
            )
        return sorted(cands, key=score)[0]

    selected: dict[str, dict] = {}
    queue = collections.deque(roots)
    while queue:
        req = strip_constraint(queue.popleft())
        if not req or req.startswith("!"):
            continue
        if req.startswith("/"):
            # e.g. /bin/sh -> busybox
            if req == "/bin/sh":
                req = "busybox"
            else:
                continue
        pkg = pick_provider(req)
        if pkg is None:
            print(f"  [warn] unresolved virtual dep: {req}", file=sys.stderr)
            continue
        pname = pkg["P"]
        if pname in selected:
            continue
        selected[pname] = pkg
        for dep in pkg.get("D", "").split():
            if not dep or dep.startswith("!"):
                continue
            queue.append(dep)
    return [selected[k] for k in sorted(selected)]


def iter_concatenated_gzip_streams(data: bytes):
    """Alpine .apk files consist of 2-3 concatenated gzip streams (optional sig + control + data)."""
    buf = memoryview(data)
    offset = 0
    while offset < len(buf):
        dec = zlib.decompressobj(16 + zlib.MAX_WBITS)
        chunk = dec.decompress(buf[offset:])
        chunk += dec.flush()
        consumed = len(buf) - offset - len(dec.unused_data)
        if consumed <= 0:
            break
        offset += consumed
        if chunk:
            yield chunk


def extract_apk(apk_path: Path, dst_root: Path) -> None:
    raw = apk_path.read_bytes()
    for tar_bytes in iter_concatenated_gzip_streams(raw):
        with tarfile.open(fileobj=io.BytesIO(tar_bytes), mode="r:") as tf:
            for m in tf.getmembers():
                name = m.name.lstrip("./")
                if not name or name.startswith(".SIGN.") or name in (".PKGINFO", ".pre-install", ".post-install", ".pre-upgrade", ".post-upgrade", ".pre-deinstall", ".post-deinstall", ".trigger"):
                    continue
                target = dst_root / name
                # Ensure target stays inside dst_root
                try:
                    target.resolve().relative_to(dst_root.resolve())
                except ValueError:
                    # Symlink parent might resolve outside; check lexical normalization.
                    if ".." in Path(name).parts:
                        continue
                if m.isdir():
                    target.mkdir(parents=True, exist_ok=True)
                    try:
                        os.chmod(target, m.mode & 0o7777)
                    except OSError:
                        pass
                elif m.issym():
                    target.parent.mkdir(parents=True, exist_ok=True)
                    if target.exists() or target.is_symlink():
                        if target.is_dir() and not target.is_symlink():
                            shutil.rmtree(target)
                        else:
                            target.unlink()
                    os.symlink(m.linkname, target)
                elif m.islnk():
                    target.parent.mkdir(parents=True, exist_ok=True)
                    link_src = dst_root / m.linkname.lstrip("./")
                    if target.exists() or target.is_symlink():
                        target.unlink()
                    if link_src.exists():
                        os.link(link_src, target)
                elif m.isreg():
                    target.parent.mkdir(parents=True, exist_ok=True)
                    if target.exists() or target.is_symlink():
                        target.unlink()
                    src_f = tf.extractfile(m)
                    if src_f is not None:
                        with open(target, "wb") as out_f:
                            shutil.copyfileobj(src_f, out_f)
                        os.chmod(target, m.mode & 0o7777)


def decompress_ko(ko_path: Path) -> bytes:
    name = ko_path.name
    if name.endswith(".ko.gz"):
        return gzip.decompress(ko_path.read_bytes())
    if name.endswith(".ko.zst"):
        proc = subprocess.run([ZSTD, "-dc", str(ko_path)], capture_output=True, check=True)
        return proc.stdout
    return ko_path.read_bytes()


def module_canonical_name(filename: str) -> str:
    stem = re.sub(r"\.ko(\.(gz|zst|xz))?$", "", filename)
    return stem.replace("-", "_")


def parse_ko_depends(ko_bytes: bytes) -> list[str]:
    # Extract all 'depends=a,b,c\0' entries from ELF .modinfo strings.
    deps = []
    for m in re.finditer(rb"\x00depends=([^\x00]+)\x00", ko_bytes):
        raw = m.group(1).decode("ascii", errors="ignore").strip()
        for item in raw.split(","):
            item = item.strip().replace("-", "_")
            if item:
                deps.append(item)
    return deps


def build_initrd(kernel_root: Path, busybox_static: Path, out_initrd: Path, work_dir: Path) -> None:
    modules_root = kernel_root / "lib" / "modules"
    kver_dirs = [p for p in modules_root.iterdir() if p.is_dir()]
    if not kver_dirs:
        raise RuntimeError(f"no kernel modules found in {modules_root}")
    kver_dir = kver_dirs[0]

    # Index all .ko* files by canonical module name.
    mod_files: dict[str, Path] = {}
    for p in kver_dir.rglob("*.ko*"):
        if p.is_file():
            mod_files[module_canonical_name(p.name)] = p

    # Resolve transitive module dependencies in topological order.
    ko_bytes_cache: dict[str, bytes] = {}
    load_order: list[str] = []
    visiting: set[str] = set()
    visited: set[str] = set()

    def visit_mod(mod: str) -> None:
        mod = mod.replace("-", "_")
        if mod in visited or mod in visiting:
            return
        path = mod_files.get(mod)
        if path is None:
            print(f"  [info] kernel module {mod} not separate .ko (likely built-in)", flush=True)
            visited.add(mod)
            return
        visiting.add(mod)
        raw = decompress_ko(path)
        ko_bytes_cache[mod] = raw
        for dep in parse_ko_depends(raw):
            visit_mod(dep)
        visiting.remove(mod)
        visited.add(mod)
        load_order.append(mod)

    for target in INITRD_TARGET_MODULES:
        visit_mod(target)

    print(f"==> Initrd module load order ({len(load_order)} modules): {' '.join(load_order)}", flush=True)

    initrd_dir = work_dir / "initrd"
    if initrd_dir.exists():
        shutil.rmtree(initrd_dir)
    for sub in ["bin", "sbin", "dev", "proc", "sys", "mnt/lower", "mnt/overlay", "newroot", "lib/modules"]:
        (initrd_dir / sub).mkdir(parents=True, exist_ok=True)

    bb_dst = initrd_dir / "bin" / "busybox"
    shutil.copy2(busybox_static, bb_dst)
    os.chmod(bb_dst, 0o755)
    for cmd in ["sh", "mount", "umount", "mkdir", "ip", "insmod", "switch_root", "sleep", "cat", "ln", "ls"]:
        os.symlink("busybox", initrd_dir / "bin" / cmd)

    for mod in load_order:
        mod_dst = initrd_dir / "lib" / "modules" / f"{mod}.ko"
        mod_dst.write_bytes(ko_bytes_cache[mod])
        os.chmod(mod_dst, 0o644)

    insmod_lines = "\n".join(f"insmod /lib/modules/{mod}.ko 2>/dev/null || true" for mod in load_order)
    init_script = f"""#!/bin/sh
export PATH=/bin:/sbin
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev

{insmod_lines}

i=0
while [ ! -b /dev/vda ] && [ "$i" -lt 80 ]; do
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

mount -t 9p -o trans=virtio,version=9p2000.L,msize=131072 mass_root /newroot/mnt/mass || true

ip link set lo up || true
ip link set eth0 up || true
ip addr add 10.0.2.15/24 dev eth0 || true
ip route add default via 10.0.2.2 dev eth0 || true
/bin/busybox ping -c 1 -W 1 10.0.2.2 >/dev/null 2>&1 || true
mkdir -p /newroot/etc
printf 'nameserver 223.5.5.5\\nnameserver 8.8.8.8\\nnameserver 119.29.29.29\\n' > /newroot/etc/resolv.conf

export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
exec switch_root /newroot /sbin/mass-guest-agent
"""
    init_path = initrd_dir / "init"
    init_path.write_text(init_script, encoding="utf-8")
    os.chmod(init_path, 0o755)

    # Pack initramfs as newc cpio + gzip.
    rel_paths = []
    for root, dirs, files in os.walk(initrd_dir):
        rel_root = os.path.relpath(root, initrd_dir)
        if rel_root != ".":
            rel_paths.append(rel_root)
        for d in sorted(dirs):
            p = os.path.join(rel_root, d) if rel_root != "." else d
            if os.path.islink(os.path.join(root, d)):
                rel_paths.append(p)
        for f in sorted(files):
            p = os.path.join(rel_root, f) if rel_root != "." else f
            rel_paths.append(p)

    # Deduplicate preserving order
    seen = set()
    ordered = ["."]
    for p in rel_paths:
        if p not in seen:
            seen.add(p)
            ordered.append(p)

    cpio_input = ("\n".join(ordered) + "\n").encode("utf-8")
    cpio_proc = subprocess.run(
        ["cpio", "-o", "-H", "newc", "-R", "0:0"],
        cwd=initrd_dir,
        input=cpio_input,
        capture_output=True,
        check=True,
    )
    out_initrd.write_bytes(gzip.compress(cpio_proc.stdout, compresslevel=9))


def finalize_rootfs(rootfs_dir: Path, guest_agent_bin: Path) -> None:
    # Ensure busybox applets exist where not provided by fuller utilities (bash/coreutils/tar/gzip).
    bin_dir = rootfs_dir / "bin"
    bin_dir.mkdir(parents=True, exist_ok=True)
    if (bin_dir / "busybox").exists():
        for applet in BUSYBOX_APPLETS:
            candidates = [
                rootfs_dir / "bin" / applet,
                rootfs_dir / "sbin" / applet,
                rootfs_dir / "usr" / "bin" / applet,
                rootfs_dir / "usr" / "sbin" / applet,
            ]
            if any(c.exists() or c.is_symlink() for c in candidates):
                continue
            os.symlink("busybox", bin_dir / applet)

    # Build /etc/ssl/certs/ca-certificates.crt bundle (equivalent to update-ca-certificates).
    certs_dir = rootfs_dir / "etc" / "ssl" / "certs"
    certs_dir.mkdir(parents=True, exist_ok=True)
    bundle_path = certs_dir / "ca-certificates.crt"
    if not bundle_path.exists() or bundle_path.stat().st_size == 0:
        mozilla_dir = rootfs_dir / "usr" / "share" / "ca-certificates" / "mozilla"
        parts = []
        if mozilla_dir.is_dir():
            for crt in sorted(mozilla_dir.glob("*.crt")):
                parts.append(crt.read_bytes().rstrip() + b"\n")
        if parts:
            bundle_path.write_bytes(b"".join(parts))
            os.chmod(bundle_path, 0o644)
    cert_pem = rootfs_dir / "etc" / "ssl" / "cert.pem"
    if bundle_path.exists() and not (cert_pem.exists() or cert_pem.is_symlink()):
        os.symlink("certs/ca-certificates.crt", cert_pem)

    # Basic /etc files for Go/Python/Node user & DNS lookup.
    etc_dir = rootfs_dir / "etc"
    etc_dir.mkdir(parents=True, exist_ok=True)
    if not (etc_dir / "passwd").exists():
        (etc_dir / "passwd").write_text("root:x:0:0:root:/root:/bin/sh\nnobody:x:65534:65534:nobody:/:/sbin/nologin\n", encoding="utf-8")
    if not (etc_dir / "group").exists():
        (etc_dir / "group").write_text("root:x:0:root\nnobody:x:65534:\n", encoding="utf-8")
    if not (etc_dir / "hosts").exists():
        (etc_dir / "hosts").write_text("127.0.0.1 localhost\n::1 localhost\n", encoding="utf-8")
    if not (etc_dir / "nsswitch.conf").exists():
        (etc_dir / "nsswitch.conf").write_text("hosts: files dns\n", encoding="utf-8")

    # Install static linux/arm64 mass-guest-agent.
    sbin_dir = rootfs_dir / "sbin"
    sbin_dir.mkdir(parents=True, exist_ok=True)
    agent_dst = sbin_dir / "mass-guest-agent"
    shutil.copy2(guest_agent_bin, agent_dst)
    os.chmod(agent_dst, 0o755)

    for d in ["mnt/mass", "tmp", "proc", "sys", "dev", "root", "run", "var/tmp"]:
        (rootfs_dir / d).mkdir(parents=True, exist_ok=True)


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--alpine-version", default="3.21")
    parser.add_argument("--guest-agent", required=True)
    parser.add_argument("--out", required=True)
    parser.add_argument("--cache", required=True)
    args = parser.parse_args()

    if not Path(MKSQUASHFS).exists():
        sys.exit(f"mksquashfs not found at {MKSQUASHFS}; install squashfs")

    out_dir = Path(args.out).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    cache_dir = Path(args.cache).resolve()
    cache_dir.mkdir(parents=True, exist_ok=True)
    guest_agent = Path(args.guest_agent).resolve()

    print(f"==> Fetching Alpine v{args.alpine_version} aarch64 package indexes...", flush=True)
    all_entries: list[dict] = []
    for repo in ("main", "community"):
        url = f"{ALPINE_MIRROR}/v{args.alpine_version}/{repo}/aarch64/APKINDEX.tar.gz"
        idx_file = download(url, cache_dir / f"v{args.alpine_version}-{repo}-APKINDEX.tar.gz")
        all_entries.extend(parse_apkindex(idx_file, repo))

    kernel_pkgs = resolve_apk_closure(all_entries, ["linux-virt", "busybox-static"])
    rootfs_pkgs = resolve_apk_closure(all_entries, ROOT_TARGET_PACKAGES)
    print(f"==> Resolved {len(kernel_pkgs)} kernel/initrd packages and {len(rootfs_pkgs)} rootfs packages.", flush=True)

    # Download all needed .apk files into local cache.
    unique_pkgs = {p["P"]: p for p in kernel_pkgs + rootfs_pkgs}
    apk_paths: dict[str, Path] = {}
    for pname in sorted(unique_pkgs):
        p = unique_pkgs[pname]
        fname = f"{p['P']}-{p['V']}.apk"
        url = f"{ALPINE_MIRROR}/v{args.alpine_version}/{p['repo']}/aarch64/{fname}"
        apk_paths[pname] = download(url, cache_dir / "apks" / f"v{args.alpine_version}" / fname)

    # Create a temporary Case-sensitive APFS sparseimage on macOS so Linux filenames never collide.
    tmp_base = Path(tempfile.mkdtemp(prefix="mass-alpine-dmg-"))
    dmg_path = tmp_base / "work.sparseimage"
    mnt_dir = tmp_base / "mnt"
    mnt_dir.mkdir()
    attached = False
    try:
        if sys.platform == "darwin":
            print("==> Creating temporary Case-sensitive APFS volume for rootfs staging...", flush=True)
            subprocess.run(
                ["hdiutil", "create", "-size", "4g", "-type", "SPARSE", "-fs", "Case-sensitive APFS", "-volname", "mass-alpine", str(dmg_path)],
                check=True,
                stdout=subprocess.DEVNULL,
            )
            subprocess.run(
                ["hdiutil", "attach", "-nobrowse", "-mountpoint", str(mnt_dir), str(dmg_path)],
                check=True,
                stdout=subprocess.DEVNULL,
            )
            attached = True
        work_dir = mnt_dir

        kernel_root = work_dir / "kernel-root"
        kernel_root.mkdir()
        for p in kernel_pkgs:
            extract_apk(apk_paths[p["P"]], kernel_root)

        vmlinuz_src = kernel_root / "boot" / "vmlinuz-virt"
        if not vmlinuz_src.is_file():
            sys.exit(f"vmlinuz-virt not found in {kernel_root / 'boot'}")
        shutil.copy2(vmlinuz_src, out_dir / "vmlinuz")

        busybox_static = kernel_root / "bin" / "busybox.static"
        if not busybox_static.is_file():
            sys.exit(f"busybox.static not found in {kernel_root / 'bin'}")

        print("==> Building initrd.img...", flush=True)
        build_initrd(kernel_root, busybox_static, out_dir / "initrd.img", work_dir)

        print("==> Assembling Alpine aarch64 rootfs (python3 + nodejs + go + mass-guest-agent)...", flush=True)
        rootfs_dir = work_dir / "rootfs"
        rootfs_dir.mkdir()
        for p in rootfs_pkgs:
            extract_apk(apk_paths[p["P"]], rootfs_dir)
        finalize_rootfs(rootfs_dir, guest_agent)

        print("==> Packing rootfs.sqsh (zstd SquashFS)...", flush=True)
        rootfs_sqsh = out_dir / "rootfs.sqsh"
        if rootfs_sqsh.exists():
            rootfs_sqsh.unlink()
        subprocess.run(
            [MKSQUASHFS, str(rootfs_dir), str(rootfs_sqsh), "-comp", "zstd", "-Xcompression-level", "12", "-all-root", "-no-xattrs", "-noappend", "-no-progress"],
            check=True,
        )
        for name in ("vmlinuz", "initrd.img", "rootfs.sqsh"):
            sz = (out_dir / name).stat().st_size
            print(f"  {name}: {sz / (1024*1024):.1f} MiB ({sz} bytes)", flush=True)
    finally:
        if attached:
            subprocess.run(["hdiutil", "detach", "-force", str(mnt_dir)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        shutil.rmtree(tmp_base, ignore_errors=True)


if __name__ == "__main__":
    main()
