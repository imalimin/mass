#!/usr/bin/env python3
"""MASS Space Resource Query & Skill Download CLI.

Queries read-only resources and downloads published Skill version packages in
the current MASS space using the runtime-injected environment variables
MASS_API_URL, MASS_SPACE_ID, and MASS_RUN_TOKEN.
"""

from __future__ import annotations

import argparse
import io
import json
import os
import posixpath
import shutil
import stat
import sys
import urllib.error
import urllib.parse
import urllib.request
import uuid
import zipfile
from datetime import datetime, timezone
from pathlib import Path, PurePosixPath
from typing import Any


def get_config() -> tuple[str, str, str]:
    api_url = os.environ.get("MASS_API_URL", "").strip().rstrip("/")
    space_id = os.environ.get("MASS_SPACE_ID", "").strip()
    token = os.environ.get("MASS_RUN_TOKEN", "").strip()
    missing = [
        name
        for name, value in (
            ("MASS_API_URL", api_url),
            ("MASS_SPACE_ID", space_id),
            ("MASS_RUN_TOKEN", token),
        )
        if not value
    ]
    if missing:
        fail(
            f"Missing required environment variables: {', '.join(missing)}. "
            "Run this CLI via MASS run_command inside a session."
        )
    return api_url, space_id, token


def fail(message: str, code: int = 1) -> None:
    sys.stderr.write(json.dumps({"error": message}, ensure_ascii=False) + "\n")
    sys.exit(code)


def _format_http_error(exc: urllib.error.HTTPError, path: str) -> str:
    body = exc.read().decode("utf-8", errors="replace").strip()
    detail = body
    try:
        parsed = json.loads(body)
        if isinstance(parsed, dict) and parsed.get("code"):
            detail = f"{parsed.get('code')}: {parsed.get('message', '')}".strip(": ")
    except json.JSONDecodeError:
        pass
    return f"HTTP {exc.code} on GET {path}: {detail}"


def http_get_json(api_url: str, token: str, path: str, params: dict[str, str] | None = None) -> dict[str, Any]:
    url = f"{api_url}{path}"
    if params:
        query = urllib.parse.urlencode({k: v for k, v in params.items() if v != ""})
        if query:
            url = f"{url}?{query}"
    req = urllib.request.Request(
        url,
        method="GET",
        headers={
            "Authorization": f"Bearer {token}",
            "Accept": "application/json",
        },
    )
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            raw = resp.read().decode("utf-8")
            return json.loads(raw) if raw else {}
    except urllib.error.HTTPError as exc:
        fail(_format_http_error(exc, path))
    except urllib.error.URLError as exc:
        fail(f"Request failed on GET {path}: {exc.reason}")
    except Exception as exc:  # noqa: BLE001
        fail(f"Unexpected error on GET {path}: {exc}")
    raise AssertionError("unreachable")


def http_get_bytes(api_url: str, token: str, path: str) -> tuple[bytes, dict[str, str]]:
    url = f"{api_url}{path}"
    req = urllib.request.Request(
        url,
        method="GET",
        headers={
            "Authorization": f"Bearer {token}",
            "Accept": "application/zip",
        },
    )
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            headers = {k.lower(): v for k, v in resp.headers.items()}
            return resp.read(), headers
    except urllib.error.HTTPError as exc:
        fail(_format_http_error(exc, path))
    except urllib.error.URLError as exc:
        fail(f"Request failed on GET {path}: {exc.reason}")
    except Exception as exc:  # noqa: BLE001
        fail(f"Unexpected error on GET {path}: {exc}")
    raise AssertionError("unreachable")


def fetch_all_pages(
    api_url: str,
    token: str,
    path: str,
    base_params: dict[str, str] | None = None,
) -> list[dict[str, Any]]:
    items: list[dict[str, Any]] = []
    cursor: str | None = None
    seen_cursors: set[str] = set()
    while True:
        params = dict(base_params or {})
        params["limit"] = "100"
        if cursor:
            params["cursor"] = cursor
        page = http_get_json(api_url, token, path, params)
        page_items = page.get("items") or []
        if isinstance(page_items, list):
            items.extend(page_items)
        next_cursor = page.get("next_cursor")
        if not next_cursor or next_cursor in seen_cursors:
            break
        seen_cursors.add(next_cursor)
        cursor = str(next_cursor)
    return items


def _is_uuid(value: str) -> bool:
    try:
        parsed = uuid.UUID(value)
    except ValueError:
        return False
    return str(parsed) == value.lower()


def _version_sort_key(item: dict[str, Any]) -> tuple[datetime, str]:
    raw = str(item.get("created_at") or "").strip()
    ts = datetime.min.replace(tzinfo=timezone.utc)
    if raw:
        try:
            parsed = datetime.fromisoformat(raw.replace("Z", "+00:00"))
            ts = parsed if parsed.tzinfo is not None else parsed.replace(tzinfo=timezone.utc)
        except ValueError:
            pass
    return (ts, str(item.get("id") or ""))


def _resolve_dest_dir(dest_arg: str) -> tuple[Path, str]:
    raw = dest_arg.strip().replace("\\", "/")
    if not raw or raw.startswith("/"):
        fail(f"Destination path must be a relative path inside the workspace: {dest_arg!r}")
    normalized = posixpath.normpath(raw)
    parts = PurePosixPath(normalized).parts
    if not parts or normalized in (".", "..") or ".." in parts or ":" in normalized:
        fail(f"Invalid workspace destination path: {dest_arg!r}")
    workspace_root = Path.cwd().resolve()
    target = (workspace_root / Path(*parts)).resolve()
    try:
        target.relative_to(workspace_root)
    except ValueError:
        fail(f"Destination path escapes workspace: {dest_arg!r}")
    if target == workspace_root:
        fail("Destination path must point to a subdirectory, not the workspace root")
    return target, normalized


def _extract_skill_zip(raw_zip: bytes, dest_dir: Path, force: bool) -> tuple[list[str], list[str]]:
    if dest_dir.exists():
        if not dest_dir.is_dir():
            fail(f"Destination exists and is not a directory: {dest_dir}")
        if any(dest_dir.iterdir()):
            if not force:
                fail(
                    f"Destination directory already exists and is not empty: {dest_dir.relative_to(Path.cwd().resolve())}. "
                    "Pass --force to replace it."
                )
            shutil.rmtree(dest_dir)
    dest_dir.mkdir(parents=True, exist_ok=True)
    dest_root = dest_dir.resolve()

    files: list[str] = []
    directories: list[str] = []
    try:
        with zipfile.ZipFile(io.BytesIO(raw_zip), "r") as zf:
            for info in zf.infolist():
                name = info.filename
                if not name:
                    continue
                if "\\" in name or name.startswith("/") or "\x00" in name:
                    fail(f"Unsafe entry path in Skill package: {name!r}")
                mode = (info.external_attr >> 16) & 0o170000
                if mode == stat.S_IFLNK:
                    fail(f"Symlink entry not allowed in Skill package: {name!r}")
                is_dir = info.is_dir() or name.endswith("/")
                cleaned = name.rstrip("/")
                if not cleaned:
                    continue
                parts = PurePosixPath(cleaned).parts
                if not parts or any(p in ("", ".", "..") for p in parts) or ":" in cleaned:
                    fail(f"Unsafe entry path in Skill package: {name!r}")
                if parts[0].lower() == "bundle.json":
                    continue
                rel_posix = "/".join(parts)
                target = (dest_root / Path(*parts)).resolve()
                try:
                    target.relative_to(dest_root)
                except ValueError:
                    fail(f"Zip entry escapes destination directory: {name!r}")
                if is_dir:
                    target.mkdir(parents=True, exist_ok=True)
                    directories.append(rel_posix)
                else:
                    target.parent.mkdir(parents=True, exist_ok=True)
                    with zf.open(info, "r") as src, open(target, "wb") as dst:
                        shutil.copyfileobj(src, dst)
                    files.append(rel_posix)
    except zipfile.BadZipFile as exc:
        fail(f"Downloaded Skill package is not a valid ZIP archive: {exc}")

    files.sort()
    directories.sort()
    return files, directories


def cmd_skills(args: argparse.Namespace) -> dict[str, Any]:
    api_url, space_id, token = get_config()
    params: dict[str, str] = {}
    if not args.no_description:
        params["include_description"] = "true"
    items = fetch_all_pages(api_url, token, f"/api/v1/spaces/{urllib.parse.quote(space_id, safe='')}/skills", params)
    if not args.include_archived:
        items = [item for item in items if not item.get("archived")]
    if args.only_published:
        items = [item for item in items if not item.get("archived") and bool(item.get("latest_version"))]
    return {"space_id": space_id, "count": len(items), "items": items}


def cmd_skill_versions(args: argparse.Namespace) -> dict[str, Any]:
    api_url, space_id, token = get_config()
    skill_id = args.skill_id.strip()
    if not skill_id:
        fail("skill_id is required")
    path = f"/api/v1/spaces/{urllib.parse.quote(space_id, safe='')}/skills/{urllib.parse.quote(skill_id, safe='')}/versions"
    items = fetch_all_pages(api_url, token, path)
    if not args.include_archived:
        items = [item for item in items if not item.get("archived") and not item.get("debug")]
    items.sort(key=_version_sort_key, reverse=True)
    if not args.full:
        compact: list[dict[str, Any]] = []
        for item in items:
            bundle = item.get("bundle") or {}
            doc = bundle.get("document") or {}
            assets = [asset.get("path") for asset in (doc.get("assets") or []) if isinstance(asset, dict) and asset.get("path")]
            compact.append(
                {
                    "id": item.get("id"),
                    "definition_id": item.get("definition_id"),
                    "label": item.get("label"),
                    "archived": bool(item.get("archived")),
                    "debug": bool(item.get("debug")),
                    "created_at": item.get("created_at"),
                    "assets": assets,
                }
            )
        items = compact
    return {"space_id": space_id, "skill_id": skill_id, "count": len(items), "items": items}


def cmd_download_skill(args: argparse.Namespace) -> dict[str, Any]:
    api_url, space_id, token = get_config()
    skill_id = args.skill_id.strip()
    if not skill_id:
        fail("skill_id is required")

    version_ref = (args.version_id or "").strip()
    resolved_label = ""
    if not version_ref or not _is_uuid(version_ref):
        versions_path = (
            f"/api/v1/spaces/{urllib.parse.quote(space_id, safe='')}"
            f"/skills/{urllib.parse.quote(skill_id, safe='')}/versions"
        )
        versions = fetch_all_pages(api_url, token, versions_path)
        formal = [item for item in versions if not item.get("debug")]
        formal.sort(key=_version_sort_key, reverse=True)
        selected: dict[str, Any] | None = None
        if not version_ref:
            active = [item for item in formal if not item.get("archived")]
            if not active:
                fail(f"No active published version found for skill {skill_id}")
            selected = active[0]
        else:
            for item in formal:
                if not item.get("archived") and str(item.get("label") or "") == version_ref:
                    selected = item
                    break
            if selected is None:
                for item in formal:
                    if str(item.get("label") or "") == version_ref:
                        selected = item
                        break
            if selected is None:
                fail(f"Skill version {version_ref!r} not found for skill {skill_id}")
        version_id = str(selected.get("id") or "")
        resolved_label = str(selected.get("label") or "")
    else:
        version_id = version_ref

    package_path = (
        f"/api/v1/spaces/{urllib.parse.quote(space_id, safe='')}"
        f"/skills/{urllib.parse.quote(skill_id, safe='')}"
        f"/versions/{urllib.parse.quote(version_id, safe='')}/package"
    )
    raw_zip, headers = http_get_bytes(api_url, token, package_path)
    skill_name = headers.get("x-mass-skill-name", "").strip()
    header_version_id = headers.get("x-mass-skill-version-id", "").strip() or version_id
    version_label = headers.get("x-mass-skill-version", "").strip() or resolved_label

    if args.dest:
        dest_arg = args.dest
    else:
        if not skill_name:
            fail("Server response missing X-Mass-Skill-Name; pass --dest explicitly")
        dest_arg = f"skills/{skill_name}"

    dest_dir, rel_path = _resolve_dest_dir(dest_arg)
    files, directories = _extract_skill_zip(raw_zip, dest_dir, args.force)

    result: dict[str, Any] = {
        "space_id": space_id,
        "skill_id": skill_id,
        "name": skill_name,
        "version_id": header_version_id,
        "version": version_label,
        "path": rel_path,
        "files": files,
        "directories": directories,
        "proj_binding": {
            "skill_id": skill_id,
            "version_id": header_version_id,
            "path": rel_path,
        },
        "agent_skill_ref": {
            "id": skill_id,
            "version": version_label,
        },
    }
    return result


def cmd_agents(args: argparse.Namespace) -> dict[str, Any]:
    api_url, space_id, token = get_config()
    items = fetch_all_pages(api_url, token, f"/api/v1/spaces/{urllib.parse.quote(space_id, safe='')}/agents")
    if not args.include_archived:
        items = [item for item in items if not item.get("archived")]
    return {"space_id": space_id, "count": len(items), "items": items}


def cmd_models(args: argparse.Namespace) -> dict[str, Any]:
    api_url, space_id, token = get_config()
    params = {} if args.all else {"available": "true"}
    items = fetch_all_pages(api_url, token, f"/api/v1/spaces/{urllib.parse.quote(space_id, safe='')}/models", params)
    return {"space_id": space_id, "count": len(items), "items": items}


def cmd_tools(_args: argparse.Namespace) -> dict[str, Any]:
    api_url, space_id, token = get_config()
    data = http_get_json(api_url, token, f"/api/v1/spaces/{urllib.parse.quote(space_id, safe='')}/tools")
    items = data.get("items") or []
    return {"space_id": space_id, "count": len(items), "items": items}


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="mass_space_query.py",
        description="Query read-only MASS platform resources and download published Skill versions.",
    )
    sub = parser.add_subparsers(dest="command", required=True)

    p_skills = sub.add_parser("skills", help="List skills in the current space")
    p_skills.add_argument("--no-description", action="store_true", help="Do not request include_description=true")
    p_skills.add_argument("--only-published", action="store_true", help="Only return non-archived published skills")
    p_skills.add_argument("--include-archived", action="store_true", help="Include archived skills")
    p_skills.set_defaults(func=cmd_skills)

    p_vers = sub.add_parser("skill-versions", help="List published versions of a skill")
    p_vers.add_argument("skill_id", help="Skill UUID")
    p_vers.add_argument("--include-archived", action="store_true", help="Include archived versions")
    p_vers.add_argument("--full", action="store_true", help="Include full bundle markdown and assets metadata")
    p_vers.set_defaults(func=cmd_skill_versions)

    p_dl = sub.add_parser("download-skill", help="Download and extract a published skill version into the workspace")
    p_dl.add_argument("skill_id", help="Skill UUID")
    p_dl.add_argument("version_id", nargs="?", default="", help="Skill version UUID or label (defaults to latest active version)")
    p_dl.add_argument("--dest", default="", help="Target workspace-relative directory (defaults to skills/<name>)")
    p_dl.add_argument("--force", action="store_true", help="Overwrite target directory if it already exists and is non-empty")
    p_dl.set_defaults(func=cmd_download_skill)

    p_agents = sub.add_parser("agents", help="List agents in the current space")
    p_agents.add_argument("--include-archived", action="store_true", help="Include archived agents")
    p_agents.set_defaults(func=cmd_agents)

    p_models = sub.add_parser("models", help="List models in the current space")
    p_models.add_argument("--all", action="store_true", help="Include disabled models (default: available=true only)")
    p_models.set_defaults(func=cmd_models)

    p_tools = sub.add_parser("tools", help="List supported built-in platform tools")
    p_tools.set_defaults(func=cmd_tools)

    return parser


def main() -> None:
    parser = build_parser()
    args = parser.parse_args()
    result = args.func(args)
    sys.stdout.write(json.dumps(result, ensure_ascii=False, indent=2) + "\n")


if __name__ == "__main__":
    main()
