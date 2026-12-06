#!/usr/bin/env bash
set -euo pipefail

# One-click Ubuntu build, migrate, and systemd deploy/update script for MASS.
# Reads secrets from Ubuntu system environment variables (e.g. /etc/environment)
# as configured by *_env fields in mass.yaml — the script only needs mass.yaml.
# - First deploy: copies your mass.yaml to /etc/mass/mass.yaml, registers and
#   enables mass.service, runs database migrations, and starts MASS.
# - Subsequent updates: rebuilds the binary, preserves existing /etc/mass/mass.yaml,
#   runs idempotent database migrations, swaps the binary atomically (backing up
#   the previous binary to /usr/local/bin/mass.prev), restarts mass.service, and
#   verifies /health/ready.

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
REPO_ROOT="$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)"

SERVICE_NAME="mass"
SERVICE_USER="mass"
INSTALL_DIR="/usr/local/bin"
CONFIG_DIR="/etc/mass"
DATA_DIR="/var/lib/mass"
ENV_FILE=""
DEFAULT_ENV_FILES=("/etc/environment" "/etc/default/mass")
SOURCE_CONFIG=""
OVERWRITE_CONFIG=0
SKIP_BUILD=0
SKIP_MIGRATE=0
EXTRA_ARGS=""

usage() {
  cat <<EOF
Usage: sudo $0 [options]

Options:
  --config <path>        Path to mass.yaml (required on first deploy if ./mass.yaml does not exist;
                         ignored on updates unless --overwrite-config is also set)
  --overwrite-config     Replace existing /etc/mass/mass.yaml with --config (backs up the old file)
  --env-file <path>      Environment file loaded by systemd and migrate
                         (default: /etc/environment and /etc/default/mass if present)
  --skip-build           Skip frontend/Go build and deploy existing bin/mass
  --skip-migrate         Skip automatic 'mass migrate' before starting the service
  --extra-args "<args>"  Extra flags appended to 'mass serve' in systemd (e.g. "--lan --port 8080")
  --service <name>       systemd service name (default: mass)
  --user <name>          Linux system user/group to run MASS (default: mass)
  --install-dir <dir>    Binary install directory (default: /usr/local/bin)
  --config-dir <dir>     Config directory (default: /etc/mass)
  --data-dir <dir>       Data/state directory (default: /var/lib/mass)
  -h, --help             Show this help message

Examples:
  # First deploy (copies ./mass.yaml -> /etc/mass/mass.yaml):
  sudo $0 --config ./mass.yaml

  # Update after git pull (preserves /etc/mass/mass.yaml, runs DB migrate):
  sudo $0

  # Update without running DB migration:
  sudo $0 --skip-migrate
EOF
}

log() {
  printf '[mass-deploy] %s\n' "$*"
}

warn() {
  printf '[mass-deploy] WARN: %s\n' "$*" >&2
}

die() {
  printf '[mass-deploy] ERROR: %s\n' "$*" >&2
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --config)
      [[ $# -ge 2 ]] || die "--config requires a path"
      SOURCE_CONFIG="$2"
      shift 2
      ;;
    --overwrite-config)
      OVERWRITE_CONFIG=1
      shift
      ;;
    --env-file)
      [[ $# -ge 2 ]] || die "--env-file requires a path"
      ENV_FILE="$2"
      shift 2
      ;;
    --skip-build)
      SKIP_BUILD=1
      shift
      ;;
    --skip-migrate)
      SKIP_MIGRATE=1
      shift
      ;;
    --extra-args)
      [[ $# -ge 2 ]] || die "--extra-args requires a value"
      EXTRA_ARGS="$2"
      shift 2
      ;;
    --service)
      [[ $# -ge 2 ]] || die "--service requires a name"
      SERVICE_NAME="$2"
      shift 2
      ;;
    --user)
      [[ $# -ge 2 ]] || die "--user requires a name"
      SERVICE_USER="$2"
      shift 2
      ;;
    --install-dir)
      [[ $# -ge 2 ]] || die "--install-dir requires a directory"
      INSTALL_DIR="$2"
      shift 2
      ;;
    --config-dir)
      [[ $# -ge 2 ]] || die "--config-dir requires a directory"
      CONFIG_DIR="$2"
      shift 2
      ;;
    --data-dir)
      [[ $# -ge 2 ]] || die "--data-dir requires a directory"
      DATA_DIR="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "Unknown option: $1 (use --help for usage)"
      ;;
  esac
done

[[ "$(uname -s)" == "Linux" ]] || die "This deployment script targets Ubuntu/Linux."
[[ "${EUID:-$(id -u)}" -eq 0 ]] || die "Please run as root (e.g. sudo $0 ...)."
command -v systemctl >/dev/null 2>&1 || die "systemctl is required (systemd-based Ubuntu)."
[[ -d /run/systemd/system ]] || die "systemd does not appear to be running as PID 1."

TARGET_CONFIG="${CONFIG_DIR}/mass.yaml"
TARGET_BIN="${INSTALL_DIR}/${SERVICE_NAME}"
BACKUP_BIN="${INSTALL_DIR}/${SERVICE_NAME}.prev"
UNIT_FILE="/etc/systemd/system/${SERVICE_NAME}.service"

# Build PATH and proxy env for compiling under sudo so user-installed toolchains & GOPROXY are preserved.
BUILD_ENV_ARGS=()
collect_builder_env() {
  local p="$PATH:/usr/local/go/bin:/opt/go/bin:/usr/local/bin"
  if [[ -n "${SUDO_USER:-}" && "${SUDO_USER}" != "root" ]]; then
    local sudo_home user_path
    sudo_home="$(getent passwd "$SUDO_USER" | cut -d: -f6 || true)"
    user_path="$(sudo -u "$SUDO_USER" -H bash -lc 'printf "%s" "$PATH"' 2>/dev/null || true)"
    [[ -n "$user_path" ]] && p="$user_path:$p"
    user_path="$(sudo -u "$SUDO_USER" -H bash -ic 'printf "%s" "$PATH"' 2>/dev/null | tail -n 1 || true)"
    [[ -n "$user_path" ]] && p="$user_path:$p"
    if [[ -n "$sudo_home" ]]; then
      [[ -d "$sudo_home/go/bin" ]] && p="$sudo_home/go/bin:$p"
      [[ -d "$sudo_home/.local/bin" ]] && p="$sudo_home/.local/bin:$p"
      [[ -d "$sudo_home/.g/go/bin" ]] && p="$sudo_home/.g/go/bin:$p"
      [[ -d "$sudo_home/.asdf/shims" ]] && p="$sudo_home/.asdf/shims:$p"
      [[ -d "$sudo_home/.mise/shims" ]] && p="$sudo_home/.mise/shims:$p"
      if [[ -d "$sudo_home/sdk" ]]; then
        local latest_sdk
        latest_sdk="$(find "$sudo_home/sdk" -maxdepth 2 -type d -name bin 2>/dev/null | sort -V | tail -n 1 || true)"
        [[ -n "$latest_sdk" ]] && p="$latest_sdk:$p"
      fi
      if [[ -d "$sudo_home/.nvm/versions/node" ]]; then
        local latest_nvm
        latest_nvm="$(find "$sudo_home/.nvm/versions/node" -maxdepth 2 -type d -name bin 2>/dev/null | sort -V | tail -n 1 || true)"
        [[ -n "$latest_nvm" ]] && p="$latest_nvm:$p"
      fi
    fi
  fi
  BUILD_PATH="$p"
  BUILD_ENV_ARGS=("PATH=$BUILD_PATH")
  local k val
  for k in GOPROXY GOSUMDB GONOPROXY GONOSUMDB GOPRIVATE HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy; do
    val="${!k:-}"
    if [[ -z "$val" && -n "${SUDO_USER:-}" && "${SUDO_USER}" != "root" ]]; then
      val="$(sudo -u "$SUDO_USER" -H bash -ic "printf '%s' \"\${$k:-}\"" 2>/dev/null | tail -n 1 || true)"
    fi
    [[ -n "$val" ]] && BUILD_ENV_ARGS+=("${k}=${val}")
  done
}

collect_builder_env

run_as_builder() {
  if [[ -n "${SUDO_USER:-}" && "${SUDO_USER}" != "root" ]]; then
    sudo -u "$SUDO_USER" -H env "${BUILD_ENV_ARGS[@]}" "$@"
  else
    env "${BUILD_ENV_ARGS[@]}" "$@"
  fi
}

# Minimal YAML value extractor for top-level section -> key (strips quotes & inline comments).
yaml_get() {
  local file="$1"
  local section="$2"
  local key="$3"
  awk -v sec="$section" -v k="$key" '
    /^[[:space:]]*#/ || /^[[:space:]]*$/ { next }
    /^[^[:space:]]/ {
      in_sec = ($0 ~ "^" sec ":[[:space:]]*(#.*)?$")
      next
    }
    in_sec && $0 ~ "^  " k ":[[:space:]]*" {
      sub("^  " k ":[[:space:]]*", "")
      sub(/[[:space:]]+#.*$/, "")
      gsub(/^[[:space:]]+|[[:space:]]+$/, "")
      if ((substr($0, 1, 1) == "\"" && substr($0, length($0), 1) == "\"") ||
          (substr($0, 1, 1) == "'"'"'" && substr($0, length($0), 1) == "'"'"'")) {
        $0 = substr($0, 2, length($0) - 2)
      }
      print
      exit
    }
  ' "$file"
}

# Parse KEY=VALUE entries from a systemd-compatible env file (such as /etc/environment)
# without executing arbitrary shell syntax, returning KEY=VALUE pairs for `env`.
load_env_args() {
  local file="$1"
  [[ -r "$file" ]] || return 0
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%$'\r'}"
    line="${line#"${line%%[![:space:]]*}"}"
    [[ -z "$line" || "${line:0:1}" == "#" ]] && continue
    [[ "$line" == export[[:space:]]* ]] && line="${line#export}" && line="${line#"${line%%[![:space:]]*}"}"
    [[ "$line" == *=* ]] || continue
    local k="${line%%=*}"
    local v="${line#*=}"
    k="${k%"${k##*[![:space:]]}"}"
    v="${v#"${v%%[![:space:]]*}"}"
    v="${v%"${v##*[![:space:]]}"}"
    [[ "$k" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
    # Strip matching surrounding single or double quotes.
    if [[ ( "${v:0:1}" == '"' && "${v: -1}" == '"' ) || ( "${v:0:1}" == "'" && "${v: -1}" == "'" ) ]]; then
      v="${v:1:${#v}-2}"
    fi
    SERVICE_ENV_ARGS+=("${k}=${v}")
  done < "$file"
}

# Run a command as SERVICE_USER with variables loaded from ENV_FILE (or default
# Ubuntu system env files) plus any *_env variables present in the current shell.
run_as_service_user() {
  local -a SERVICE_ENV_ARGS=()
  if [[ -n "$ENV_FILE" ]]; then
    load_env_args "$ENV_FILE"
  else
    local f
    for f in "${DEFAULT_ENV_FILES[@]}"; do
      load_env_args "$f"
    done
  fi
  local var_name
  while IFS= read -r var_name; do
    [[ -n "$var_name" && "$var_name" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
    if [[ -n "${!var_name+x}" ]]; then
      SERVICE_ENV_ARGS+=("${var_name}=${!var_name}")
    fi
  done < <(awk '
    /^[[:space:]]*#/ || /^[[:space:]]*$/ { next }
    /^[[:space:]]+[a-z0-9_]+_env:[[:space:]]*/ {
      sub(/^[[:space:]]+[a-z0-9_]+_env:[[:space:]]*/, "")
      sub(/[[:space:]]+#.*$/, "")
      gsub(/^[[:space:]]+|[[:space:]]+$/, "")
      if ((substr($0, 1, 1) == "\"" && substr($0, length($0), 1) == "\"") ||
          (substr($0, 1, 1) == "'"'"'" && substr($0, length($0), 1) == "'"'"'")) {
        $0 = substr($0, 2, length($0) - 2)
      }
      if ($0 != "") print
    }
  ' "$TARGET_CONFIG")

  if [[ "${#SERVICE_ENV_ARGS[@]}" -gt 0 ]]; then
    sudo -u "$SERVICE_USER" env "${SERVICE_ENV_ARGS[@]}" "$@"
  else
    sudo -u "$SERVICE_USER" "$@"
  fi
}

# 1. Resolve and prepare mass.yaml (preserve existing config on updates).
IS_UPDATE=0
if [[ -f "$TARGET_CONFIG" ]]; then
  IS_UPDATE=1
fi

if [[ "$IS_UPDATE" -eq 0 ]]; then
  if [[ -z "$SOURCE_CONFIG" && -f "$REPO_ROOT/mass.yaml" ]]; then
    SOURCE_CONFIG="$REPO_ROOT/mass.yaml"
  fi
  if [[ -z "$SOURCE_CONFIG" || ! -f "$SOURCE_CONFIG" ]]; then
    die "First deploy requires mass.yaml. Copy configs/mass.example.yaml to ./mass.yaml and run: sudo $0 --config ./mass.yaml"
  fi
  log "First deploy detected. Will install config from: $SOURCE_CONFIG -> $TARGET_CONFIG"
else
  if [[ "$OVERWRITE_CONFIG" -eq 1 ]]; then
    [[ -n "$SOURCE_CONFIG" && -f "$SOURCE_CONFIG" ]] || die "--overwrite-config requires --config <existing_file>"
    log "Update detected with --overwrite-config. Existing $TARGET_CONFIG will be backed up and replaced."
  else
    log "Update detected. Preserving existing configuration at $TARGET_CONFIG"
  fi
fi

# 2. Build frontend + static Go binary.
STAGED_BIN="$REPO_ROOT/bin/mass"
if [[ "$SKIP_BUILD" -eq 0 ]]; then
  log "Checking build toolchain (go, node, npm)..."
  missing_tools=()
  for tool in go node npm; do
    if ! run_as_builder bash -c "command -v $tool >/dev/null 2>&1"; then
      missing_tools+=("$tool")
    fi
  done
  if [[ "${#missing_tools[@]}" -gt 0 ]]; then
    die "Missing required build tool(s): ${missing_tools[*]} (checked PATH: $BUILD_PATH). You can also run: sudo env \"PATH=\$PATH\" $0 ..."
  fi

  cd "$REPO_ROOT"
  LOCK_HASH_FILE="$REPO_ROOT/.cache/deploy-npm-lock.sha256"
  CURRENT_LOCK_HASH="$(sha256sum "$REPO_ROOT/frontend/package-lock.json" | awk '{print $1}')"
  PREV_LOCK_HASH=""
  [[ -f "$LOCK_HASH_FILE" ]] && PREV_LOCK_HASH="$(cat "$LOCK_HASH_FILE" || true)"

  if [[ ! -d "$REPO_ROOT/frontend/node_modules" || "$CURRENT_LOCK_HASH" != "$PREV_LOCK_HASH" ]]; then
    log "Installing frontend dependencies (npm ci --include=dev --engine-strict=false)..."
    run_as_builder mkdir -p "$REPO_ROOT/.cache/npm"
    run_as_builder env NPM_CONFIG_CACHE="$REPO_ROOT/.cache/npm" npm --prefix "$REPO_ROOT/frontend" ci --include=dev --engine-strict=false
    run_as_builder bash -c "printf '%s\n' '$CURRENT_LOCK_HASH' > '$LOCK_HASH_FILE'"
  else
    log "Frontend dependencies up to date; skipping npm ci."
  fi

  log "Building and embedding frontend assets..."
  run_as_builder npm --prefix "$REPO_ROOT/frontend" run build
  run_as_builder node "$REPO_ROOT/scripts/embed.mjs"

  VERSION="$(run_as_builder git -C "$REPO_ROOT" describe --always --dirty 2>/dev/null || echo dev)"
  REVISION="$(run_as_builder git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"
  BUILD_TIME="$(run_as_builder git -C "$REPO_ROOT" log -1 --format=%ct 2>/dev/null || date +%s)"

  log "Compiling static Linux binary (version=$VERSION)..."
  run_as_builder mkdir -p "$REPO_ROOT/bin"
  run_as_builder env CGO_ENABLED=0 sh "$REPO_ROOT/scripts/go.sh" build \
    -mod=readonly -buildvcs=false -trimpath \
    -ldflags "-X main.version=${VERSION} -X main.revision=${REVISION} -X main.buildTime=${BUILD_TIME}" \
    -o "$STAGED_BIN" ./cmd/mass
else
  [[ -x "$STAGED_BIN" ]] || die "--skip-build was set, but $STAGED_BIN does not exist or is not executable."
  log "Skipping build; deploying existing binary: $STAGED_BIN"
fi

# 3. Ensure system user, directories, and config file exist.
if ! id -u "$SERVICE_USER" >/dev/null 2>&1; then
  log "Creating system user '$SERVICE_USER'..."
  useradd --system --user-group --home-dir "$DATA_DIR" --shell /usr/sbin/nologin "$SERVICE_USER"
fi

install -d -m 0750 -o root -g "$SERVICE_USER" "$CONFIG_DIR"
install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$DATA_DIR"

if [[ "$IS_UPDATE" -eq 0 ]]; then
  install -m 0640 -o root -g "$SERVICE_USER" "$SOURCE_CONFIG" "$TARGET_CONFIG"
elif [[ "$OVERWRITE_CONFIG" -eq 1 ]]; then
  BACKUP_CFG="${TARGET_CONFIG}.bak.$(date +%Y%m%d%H%M%S)"
  cp -a "$TARGET_CONFIG" "$BACKUP_CFG"
  log "Backed up previous config to $BACKUP_CFG"
  install -m 0640 -o root -g "$SERVICE_USER" "$SOURCE_CONFIG" "$TARGET_CONFIG"
fi

WORKSPACE_ROOT="$(yaml_get "$TARGET_CONFIG" "runtime" "workspace_temp_root")"
if [[ -n "$WORKSPACE_ROOT" ]]; then
  install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$WORKSPACE_ROOT"
  log "Ensured workspace_temp_root exists: $WORKSPACE_ROOT"
fi

if ! command -v bwrap >/dev/null 2>&1; then
  warn "bubblewrap (bwrap) is not installed; Linux run_command fails closed by default until installed (apt-get install -y bubblewrap) or tools.command.linux_sandbox=none is configured."
fi

# 4. Stage binary under INSTALL_DIR (so service user can execute it even if repo is in a 0700 home dir)
#    and pre-flight validate mass.yaml + system env vars BEFORE stopping the live service.
NEW_BIN="${TARGET_BIN}.new"
trap 'rm -f "$NEW_BIN"' EXIT
install -m 0755 -o root -g root "$STAGED_BIN" "$NEW_BIN"

ENV_DESC="${ENV_FILE:-/etc/environment, /etc/default/mass}"
log "Validating $TARGET_CONFIG with system environment ($ENV_DESC)..."
if ! run_as_service_user "$NEW_BIN" check-config --config "$TARGET_CONFIG"; then
  die "Config validation failed. Ensure all *_env variables referenced by $TARGET_CONFIG are defined as KEY=VALUE (without 'export') in $ENV_DESC, or pass --env-file <path>."
fi

# 5. Stop running service (if active), apply DB migrations, and atomically swap binary.
WAS_ACTIVE=0
if systemctl is-active --quiet "$SERVICE_NAME"; then
  WAS_ACTIVE=1
  log "Stopping active service '$SERVICE_NAME'..."
  systemctl stop "$SERVICE_NAME"
fi

if [[ "$SKIP_MIGRATE" -eq 0 ]]; then
  log "Running automatic database migration..."
  if ! run_as_service_user "$NEW_BIN" migrate --config "$TARGET_CONFIG"; then
    die "Database migration failed! Service was NOT restarted. Check database.migration_dsn_env in $ENV_DESC and database logs."
  fi
else
  log "Skipping database migration (--skip-migrate)."
fi

if [[ -f "$TARGET_BIN" ]]; then
  cp -f "$TARGET_BIN" "$BACKUP_BIN"
  chmod 0755 "$BACKUP_BIN"
  log "Backed up previous binary to $BACKUP_BIN"
fi
mv -f "$NEW_BIN" "$TARGET_BIN"
trap - EXIT
log "Installed binary to $TARGET_BIN"

# 6. Register/update systemd unit and start service.
EXEC_START="$TARGET_BIN serve --config $TARGET_CONFIG"
if [[ -n "$EXTRA_ARGS" ]]; then
  EXEC_START="$EXEC_START $EXTRA_ARGS"
fi

ENV_UNIT_LINES=""
if [[ -n "$ENV_FILE" ]]; then
  ENV_UNIT_LINES="EnvironmentFile=-${ENV_FILE}"
else
  ENV_UNIT_LINES="$(printf 'EnvironmentFile=-%s\nEnvironmentFile=-%s' "/etc/environment" "/etc/default/mass")"
fi

cat > "$UNIT_FILE" <<EOF
[Unit]
Description=MASS Agent Service
After=network-online.target mariadb.service mysql.service
Wants=network-online.target

[Service]
Type=simple
User=${SERVICE_USER}
Group=${SERVICE_USER}
WorkingDirectory=${DATA_DIR}
${ENV_UNIT_LINES}
ExecStart=${EXEC_START}
Restart=on-failure
RestartSec=3
TimeoutStopSec=30
LimitNOFILE=65536
StandardOutput=journal
StandardError=journal
SyslogIdentifier=${SERVICE_NAME}

[Install]
WantedBy=multi-user.target
EOF

chmod 0644 "$UNIT_FILE"
systemctl daemon-reload
systemctl enable "$SERVICE_NAME" >/dev/null
log "Starting service '$SERVICE_NAME'..."
systemctl start "$SERVICE_NAME"

# 7. Verify health endpoint.
LISTEN_ADDR="$(yaml_get "$TARGET_CONFIG" "http" "listen")"
HEALTH_HOST="127.0.0.1"
HEALTH_PORT="8080"
if [[ -n "$LISTEN_ADDR" ]]; then
  if [[ "$LISTEN_ADDR" =~ ^\[([^\]]+)\]:([0-9]+)$ ]]; then
    h="${BASH_REMATCH[1]}"
    HEALTH_PORT="${BASH_REMATCH[2]}"
    [[ "$h" == "::" ]] && HEALTH_HOST="[::1]" || HEALTH_HOST="[$h]"
  elif [[ "$LISTEN_ADDR" =~ ^([^:]*):([0-9]+)$ ]]; then
    h="${BASH_REMATCH[1]}"
    HEALTH_PORT="${BASH_REMATCH[2]}"
    if [[ -z "$h" || "$h" == "0.0.0.0" ]]; then
      HEALTH_HOST="127.0.0.1"
    else
      HEALTH_HOST="$h"
    fi
  fi
fi
if [[ "$EXTRA_ARGS" == *"--lan"* ]]; then
  HEALTH_HOST="127.0.0.1"
  if [[ "$EXTRA_ARGS" =~ --port[[:space:]=]+([0-9]+) ]]; then
    HEALTH_PORT="${BASH_REMATCH[1]}"
  fi
fi
HEALTH_URL="http://${HEALTH_HOST}:${HEALTH_PORT}/health/ready"

log "Waiting for readiness check: $HEALTH_URL"
READY=0
for _ in $(seq 1 20); do
  if ! systemctl is-active --quiet "$SERVICE_NAME"; then
    break
  fi
  if command -v curl >/dev/null 2>&1; then
    if curl -fsS --max-time 2 "$HEALTH_URL" >/dev/null 2>&1; then
      READY=1
      break
    fi
  elif command -v wget >/dev/null 2>&1; then
    if wget -qO- --timeout=2 "$HEALTH_URL" >/dev/null 2>&1; then
      READY=1
      break
    fi
  else
    sleep 1
    READY=1
    break
  fi
  sleep 1
done

if [[ "$READY" -ne 1 ]]; then
  warn "Service did not pass readiness check at $HEALTH_URL."
  systemctl status "$SERVICE_NAME" --no-pager || true
  journalctl -u "$SERVICE_NAME" -n 30 --no-pager || true
  if [[ "$WAS_ACTIVE" -eq 1 && -f "$BACKUP_BIN" ]]; then
    warn "Previous binary is available for rollback at: $BACKUP_BIN"
  fi
  exit 1
fi

INSTALLED_INFO="$("$TARGET_BIN" build-info 2>/dev/null || true)"
log "Deployment succeeded!"
log "  Service  : ${SERVICE_NAME}.service (active & enabled)"
log "  Binary   : ${TARGET_BIN}"
log "  Config   : ${TARGET_CONFIG}"
log "  EnvFile  : ${ENV_DESC}"
log "  Health   : ${HEALTH_URL} (ready)"
[[ -n "$INSTALLED_INFO" ]] && log "  Build    : ${INSTALLED_INFO}"
log "Useful commands:"
log "  Logs     : journalctl -u ${SERVICE_NAME} -f"
log "  Restart  : sudo systemctl restart ${SERVICE_NAME}"
