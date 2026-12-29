#!/usr/bin/env bash
set -Eeuo pipefail

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m'

APP_NAME="xboard-node"
INSTALL_ROOT="/etc/xboard-node"
BACKUP_DIR="${INSTALL_ROOT}/backups"
CONFIG_FILE="${INSTALL_ROOT}/config.yml"
CREDENTIALS_FILE="${INSTALL_ROOT}/credentials.env"
BINARY_PATH="/usr/local/bin/xboard-node"
CLI_PATH="/usr/local/bin/xbctl"
SERVICE_NAME="xboard-node.service"
SERVICE_PATH="/etc/systemd/system/${SERVICE_NAME}"
TEMPLATE_SERVICE_NAME="xboard-node@.service"
DOWNLOAD_BASE="https://github.com/zwhy-cs/Xboard-Node/releases"
CHECKSUMS_ARTIFACT="SHA256SUMS.txt"

ACTION="install"
NO_ARGS=0
MODE=""
PANEL_URL=""
TOKEN=""
NODE_ID=""
NODE_TYPE=""
MACHINE_ID=""
RELEASE_VERSION="latest"
HEALTH_PORT=65530
RUNTIME_GOMEMLIMIT=""
RUNTIME_GOGC=""
BINARY_SOURCE=""
CLI_BINARY_SOURCE=""
FORCE_RECONFIGURE=0
STATUS_LINES=20
YES=0
ARCH=""
TMP_DIR=""
BACKUP_PATH=""
SERVICE_EXISTED=0
INSTALL_MUTATED=0
STAGED_BINARY_DOWNLOADED=0
STAGED_CLI_DOWNLOADED=0
LAST_HTTP_CODE=""

log_info()  { echo -e "${GREEN}[INFO]${NC} $1"; }
log_warn()  { echo -e "${YELLOW}[WARN]${NC} $1"; }
log_error() { echo -e "${RED}[ERROR]${NC} $1"; }
log_step()  { echo -e "${CYAN}[STEP]${NC} ${BOLD}$1${NC}"; }

cleanup_tmp() {
    [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ] && rm -rf "$TMP_DIR" || true
}

rollback_install() {
    log_warn "Rolling back installation"
    if [ "$INSTALL_MUTATED" -eq 0 ]; then
        return 0
    fi
    if [ -n "$BACKUP_PATH" ] && [ -d "$BACKUP_PATH" ]; then
        [ -f "$BACKUP_PATH/xboard-node" ] && install -m 755 "$BACKUP_PATH/xboard-node" "$BINARY_PATH" || rm -f "$BINARY_PATH"
        if [ -f "$BACKUP_PATH/xbctl" ]; then
            install -m 755 "$BACKUP_PATH/xbctl" "$CLI_PATH"
        else
            rm -f "$CLI_PATH"
            if [ -L /usr/bin/xbctl ] && [ "$(readlink /usr/bin/xbctl 2>/dev/null || true)" = "$CLI_PATH" ]; then
                rm -f /usr/bin/xbctl
            fi
        fi
        [ -f "$BACKUP_PATH/config.yml" ] && install -m 600 "$BACKUP_PATH/config.yml" "$CONFIG_FILE" || rm -f "$CONFIG_FILE"
        [ -f "$BACKUP_PATH/credentials.env" ] && install -m 600 "$BACKUP_PATH/credentials.env" "$CREDENTIALS_FILE" || rm -f "$CREDENTIALS_FILE"
        if [ -f "$BACKUP_PATH/${SERVICE_NAME}" ]; then
            install -m 644 "$BACKUP_PATH/${SERVICE_NAME}" "$SERVICE_PATH"
        else
            systemctl disable "$SERVICE_NAME" >/dev/null 2>&1 || true
            rm -f "$SERVICE_PATH"
        fi
    fi
    systemctl daemon-reload >/dev/null 2>&1 || true
    if [ "$SERVICE_EXISTED" -eq 1 ] && [ -f "$SERVICE_PATH" ]; then
        systemctl reset-failed "$SERVICE_NAME" >/dev/null 2>&1 || true
        systemctl restart "$SERVICE_NAME" >/dev/null 2>&1 || true
    fi
}

on_error() {
    local exit_code=$?
    local line_no=${1:-unknown}
    if [ "$exit_code" -ne 0 ]; then
        log_error "Failed at line ${line_no} (exit=${exit_code})"
        [ -n "$BACKUP_PATH" ] && rollback_install || true
    fi
    cleanup_tmp
    exit "$exit_code"
}
trap 'on_error $LINENO' ERR
trap cleanup_tmp EXIT

usage() {
    cat <<'HELP'

  xboard-node Installer & Manager (Debian 12 systemd)

  ACTIONS:
    install      Install Node mode or Machine mode (default when panel args given)
    status       Show Xboard-Node status and latest xray logs (supports -n N)
    uninstall    Completely remove Xboard-Node (service, binaries, configs & data)
    restart      Restart Xboard-Node service and verify health
    help         Show this help

  NODE MODE:
    --panel, -a      Panel URL
    --token, -t      Panel server token
    --node-id, -n    Node ID

  MACHINE MODE:
    --panel, -a      Panel URL
    --token, -t      Machine token
    --machine-id     Machine ID

  OPTIONAL:
    --mode               node | machine (auto-detected from --node-id / --machine-id)
    --node-type, -T      vless | shadowsocks
    --version            Release version or latest (default: latest)
    --binary             Local xboard-node binary path
    --xbctl-binary       Local xbctl binary path
    --health-port        Local health port (default: 65530, 0 to disable)
    --gomemlimit         Runtime GOMEMLIMIT (e.g. 256MiB)
    --gogc               Runtime GOGC (e.g. 50)
    --force-reconfigure  Overwrite existing config.yml instead of merging
    --lines, -n          Log lines for status (default: 20)
    --yes, -y            Skip confirmation prompt for uninstall

HELP
}

require_arg() {
    if [ "$2" -lt 2 ]; then
        log_error "Option $1 requires a value"
        exit 1
    fi
}

parse_args() {
    if [ $# -eq 0 ]; then
        NO_ARGS=1
        return
    fi
    local short_n_val=""
    while [ $# -gt 0 ]; do
        case "$1" in
            install|status|uninstall|restart|help) ACTION="$1"; shift ;;
            --mode)              require_arg "$1" $#; MODE="$2"; shift 2 ;;
            --panel|-a|--api)    require_arg "$1" $#; PANEL_URL="$2"; shift 2 ;;
            --token|-t)          require_arg "$1" $#; TOKEN="$2"; shift 2 ;;
            --node-id)           require_arg "$1" $#; NODE_ID="$2"; short_n_val=""; shift 2 ;;
            -n)                  require_arg "$1" $#; short_n_val="$2"; shift 2 ;;
            --lines)             require_arg "$1" $#; STATUS_LINES="$2"; short_n_val=""; shift 2 ;;
            --lines=*)           STATUS_LINES="${1#--lines=}"; short_n_val=""; shift ;;
            -n=*)                STATUS_LINES="${1#-n=}"; short_n_val=""; shift ;;
            --node-type|-T)      require_arg "$1" $#; NODE_TYPE="$2"; shift 2 ;;
            --machine-id)        require_arg "$1" $#; MACHINE_ID="$2"; shift 2 ;;
            --kernel|-k)
                require_arg "$1" $#
                case "$2" in
                    xray|Xray|XRAY) ;;
                    *) log_error "Only xray kernel is supported"; exit 1 ;;
                esac
                shift 2
                ;;
            --version)           require_arg "$1" $#; RELEASE_VERSION="$2"; shift 2 ;;
            --version=*)         RELEASE_VERSION="${1#--version=}"; shift ;;
            --binary)            require_arg "$1" $#; BINARY_SOURCE="$2"; shift 2 ;;
            --xbctl-binary)      require_arg "$1" $#; CLI_BINARY_SOURCE="$2"; shift 2 ;;
            --health-port)       require_arg "$1" $#; HEALTH_PORT="$2"; shift 2 ;;
            --gomemlimit)        require_arg "$1" $#; RUNTIME_GOMEMLIMIT="$2"; shift 2 ;;
            --gogc)              require_arg "$1" $#; RUNTIME_GOGC="$2"; shift 2 ;;
            --force-reconfigure) FORCE_RECONFIGURE=1; shift ;;
            --purge)             shift ;;
            --yes|-y)            YES=1; shift ;;
            --help|-h)           ACTION="help"; shift ;;
            *)                   log_error "Unknown argument: $1"; usage; exit 1 ;;
        esac
    done

    if [ -n "$short_n_val" ]; then
        if [ "$ACTION" = "status" ]; then
            STATUS_LINES="$short_n_val"
        else
            NODE_ID="$short_n_val"
        fi
    fi

    if [ -z "$MODE" ]; then
        if [ -n "$MACHINE_ID" ]; then MODE="machine"; else MODE="node"; fi
    fi
    if [ "$MODE" != "node" ] && [ "$MODE" != "machine" ]; then
        log_error "Unsupported mode: $MODE (use node or machine)"
        exit 1
    fi
}

check_root() {
    [ "$(id -u)" -eq 0 ] || { log_error "Please run as root or with sudo"; exit 1; }
}

check_debian12_systemd() {
    [ -f /etc/os-release ] || { log_error "/etc/os-release missing; only Debian 12 is supported"; exit 1; }
    # shellcheck disable=SC1091
    . /etc/os-release
    if [ "${ID:-}" != "debian" ] || [ "${VERSION_ID%%.*}" != "12" ]; then
        log_error "Unsupported OS: ${ID:-unknown} ${VERSION_ID:-unknown}. Only Debian 12 (bookworm) is supported."
        exit 1
    fi
    if ! command -v systemctl >/dev/null 2>&1 || [ ! -d /run/systemd/system ]; then
        log_error "systemd is required"
        exit 1
    fi
    case "$(uname -m)" in
        x86_64|amd64)  ARCH="amd64" ;;
        aarch64|arm64) ARCH="arm64" ;;
        *) log_error "Unsupported architecture: $(uname -m)"; exit 1 ;;
    esac
}

install_dependencies() {
    if command -v curl >/dev/null 2>&1 && [ -f /etc/ssl/certs/ca-certificates.crt ]; then
        return 0
    fi
    DEBIAN_FRONTEND=noninteractive apt-get update -qq
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq curl ca-certificates >/dev/null
}

resolve_release_tag() {
    [ "$RELEASE_VERSION" = "latest" ] || return 0
    local info code eff_url tag
    info=$(curl -sSLI -o /dev/null -w '%{http_code} %{url_effective}' "${DOWNLOAD_BASE}/latest" 2>/dev/null || true)
    code="${info%% *}"
    eff_url="${info#* }"
    if [ "$code" = "404" ]; then
        log_warn "Release 'latest' returned 404, falling back to 'dev'"
        RELEASE_VERSION="dev"
        return 0
    fi
    tag=$(printf '%s\n' "$eff_url" | sed -nE 's~.*/releases/(tag|download)/([^/?#]+).*~\2~p' | head -n1)
    [ -n "$tag" ] && [ "$tag" != "latest" ] && RELEASE_VERSION="$tag" || true
}

artifact_url() {
    local name="$1"
    if [ "$RELEASE_VERSION" = "latest" ]; then
        echo "${DOWNLOAD_BASE}/latest/download/${name}"
    else
        echo "${DOWNLOAD_BASE}/download/${RELEASE_VERSION}/${name}"
    fi
}

curl_download() {
    local url="$1" dest="$2" attempt=1 code="" rc=0
    LAST_HTTP_CODE=""
    while [ "$attempt" -le 3 ]; do
        rc=0
        code=$(curl -sSL -w '%{http_code}' "$url" -o "$dest" 2>/dev/null) || rc=$?
        LAST_HTTP_CODE="$code"
        if [ "$rc" -eq 0 ] && [ "$code" = "200" ] && [ -s "$dest" ]; then
            return 0
        fi
        rm -f "$dest"
        [ "$code" = "404" ] && return 22
        [ "$attempt" -lt 3 ] && sleep 2
        attempt=$((attempt + 1))
    done
    return 1
}

download_artifact() {
    local name="$1" dest="$2" url rc=0
    url=$(artifact_url "$name")
    log_step "Downloading ${name}: ${url}"
    curl_download "$url" "$dest" || rc=$?
    if [ "$rc" -eq 0 ]; then return 0; fi
    if [ "$RELEASE_VERSION" = "latest" ] && [ "$LAST_HTTP_CODE" = "404" ]; then
        RELEASE_VERSION="dev"
        url=$(artifact_url "$name")
        log_step "Downloading ${name}: ${url}"
        curl_download "$url" "$dest" && return 0
    fi
    log_error "Failed to download ${name} (http=${LAST_HTTP_CODE:-none})"
    exit 1
}

stage_binaries() {
    resolve_release_tag
    if [ -n "$BINARY_SOURCE" ]; then
        cp "$BINARY_SOURCE" "$TMP_DIR/xboard-node"
    elif [ -f "./xboard-node" ]; then
        cp "./xboard-node" "$TMP_DIR/xboard-node"
    elif [ -f "./xboard-node-linux-${ARCH}" ]; then
        cp "./xboard-node-linux-${ARCH}" "$TMP_DIR/xboard-node"
    else
        download_artifact "xboard-node-linux-${ARCH}" "$TMP_DIR/xboard-node"
        STAGED_BINARY_DOWNLOADED=1
    fi
    chmod +x "$TMP_DIR/xboard-node"
    "$TMP_DIR/xboard-node" -v >/dev/null 2>&1 || { log_error "xboard-node binary check failed"; exit 1; }

    if [ -n "$CLI_BINARY_SOURCE" ]; then
        cp "$CLI_BINARY_SOURCE" "$TMP_DIR/xbctl"
    elif [ -f "./xbctl" ]; then
        cp "./xbctl" "$TMP_DIR/xbctl"
    elif [ -f "./xbctl-linux-${ARCH}" ]; then
        cp "./xbctl-linux-${ARCH}" "$TMP_DIR/xbctl"
    else
        download_artifact "xbctl-linux-${ARCH}" "$TMP_DIR/xbctl"
        STAGED_CLI_DOWNLOADED=1
    fi
    chmod +x "$TMP_DIR/xbctl"
    "$TMP_DIR/xbctl" version >/dev/null 2>&1 || { log_error "xbctl binary check failed"; exit 1; }

    if [ "$STAGED_BINARY_DOWNLOADED" -eq 1 ] || [ "$STAGED_CLI_DOWNLOADED" -eq 1 ]; then
        verify_sha256
    fi
}

verify_sha256() {
    command -v sha256sum >/dev/null 2>&1 || return 0
    local url checksum_file="$TMP_DIR/${CHECKSUMS_ARTIFACT}" rc=0
    url=$(artifact_url "$CHECKSUMS_ARTIFACT")
    curl_download "$url" "$checksum_file" || rc=$?
    if [ "$rc" -ne 0 ]; then
        [ "$LAST_HTTP_CODE" = "404" ] && return 0
        log_error "Failed to download ${CHECKSUMS_ARTIFACT}"
        exit 1
    fi
    local pair artifact file expected actual
    for pair in \
        "xboard-node-linux-${ARCH}:${TMP_DIR}/xboard-node:${STAGED_BINARY_DOWNLOADED}" \
        "xbctl-linux-${ARCH}:${TMP_DIR}/xbctl:${STAGED_CLI_DOWNLOADED}"; do
        IFS=':' read -r artifact file flag <<<"$pair"
        [ "$flag" -eq 1 ] || continue
        expected=$(awk -v t="$artifact" '/^[[:space:]]*#/ || NF < 2 {next} {name=$2; sub(/^\*/, "", name); sub(/^.*\//, "", name); if (name == t) {print tolower($1); exit}}' "$checksum_file")
        actual=$(sha256sum "$file" | awk '{print tolower($1)}')
        if [ -z "$expected" ] || [ "$actual" != "$expected" ]; then
            log_error "SHA256 mismatch for ${artifact}"
            exit 1
        fi
    done
    log_info "SHA256 verification passed"
}

wait_for_health() {
    local port="$1" attempt=0
    systemctl is-active "$SERVICE_NAME" >/dev/null 2>&1 || return 1
    if [ -z "$port" ] || [ "$port" -le 0 ] 2>/dev/null; then
        sleep 2
        systemctl is-active "$SERVICE_NAME" >/dev/null 2>&1
        return $?
    fi
    while [ "$attempt" -lt 30 ]; do
        systemctl is-active "$SERVICE_NAME" >/dev/null 2>&1 || return 1
        curl -fsS "http://127.0.0.1:${port}/healthz" >/dev/null 2>&1 && return 0
        sleep 1
        attempt=$((attempt + 1))
    done
    return 1
}

perform_install() {
    [ -n "$PANEL_URL" ] || { log_error "--panel is required"; exit 1; }
    [ -n "$TOKEN" ] || { log_error "--token is required"; exit 1; }
    if [ "$MODE" = "node" ]; then
        [[ "$NODE_ID" =~ ^[1-9][0-9]*$ ]] || { log_error "--node-id must be a positive integer"; exit 1; }
    else
        [[ "$MACHINE_ID" =~ ^[1-9][0-9]*$ ]] || { log_error "--machine-id must be a positive integer"; exit 1; }
    fi
    [[ "$HEALTH_PORT" =~ ^[0-9]+$ ]] || { log_error "--health-port must be a non-negative integer"; exit 1; }

    TMP_DIR=$(mktemp -d)
    mkdir -p "$INSTALL_ROOT" "$BACKUP_DIR"
    chmod 700 "$INSTALL_ROOT"
    stage_binaries

    local init_args=(
        config init
        --mode "$MODE"
        --panel-url "$PANEL_URL"
        --token "$TOKEN"
        --health-port "$HEALTH_PORT"
        --output "$TMP_DIR/config.yml"
        --credentials-out "$TMP_DIR/credentials.env"
        --install-root "$INSTALL_ROOT"
    )
    if [ "$FORCE_RECONFIGURE" -ne 1 ]; then
        [ -f "$CONFIG_FILE" ] && init_args+=(--config "$CONFIG_FILE")
        [ -f "$CREDENTIALS_FILE" ] && init_args+=(--credentials-in "$CREDENTIALS_FILE")
    fi
    if [ "$MODE" = "machine" ]; then
        init_args+=(--machine-id "$MACHINE_ID")
    else
        init_args+=(--node-id "$NODE_ID")
        [ -n "$NODE_TYPE" ] && init_args+=(--node-type "$NODE_TYPE")
    fi
    [ -n "$RUNTIME_GOMEMLIMIT" ] && init_args+=(--gomemlimit "$RUNTIME_GOMEMLIMIT")
    [ -n "$RUNTIME_GOGC" ] && init_args+=(--gogc "$RUNTIME_GOGC")
    "$TMP_DIR/xbctl" "${init_args[@]}" >/dev/null

    cat >"$TMP_DIR/${SERVICE_NAME}" <<EOF
[Unit]
Description=Xboard Node Backend
Documentation=https://github.com/zwhy-cs/Xboard-Node
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${INSTALL_ROOT}
EnvironmentFile=-${CREDENTIALS_FILE}
ExecStart=${BINARY_PATH} -c ${CONFIG_FILE}
Restart=always
RestartSec=5
TimeoutStopSec=20
LimitNOFILE=1048576
NoNewPrivileges=true
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

    BACKUP_PATH="${BACKUP_DIR}/$(date +%Y%m%d-%H%M%S)"
    mkdir -p "$BACKUP_PATH"
    if [ -x "$BINARY_PATH" ]; then cp "$BINARY_PATH" "$BACKUP_PATH/xboard-node"; fi
    if [ -x "$CLI_PATH" ]; then cp "$CLI_PATH" "$BACKUP_PATH/xbctl"; fi
    if [ -f "$CONFIG_FILE" ]; then cp "$CONFIG_FILE" "$BACKUP_PATH/config.yml"; fi
    if [ -f "$CREDENTIALS_FILE" ]; then cp "$CREDENTIALS_FILE" "$BACKUP_PATH/credentials.env"; fi
    if [ -f "$SERVICE_PATH" ]; then
        cp "$SERVICE_PATH" "$BACKUP_PATH/${SERVICE_NAME}"
        SERVICE_EXISTED=1
    fi

    INSTALL_MUTATED=1
    systemctl stop "$SERVICE_NAME" >/dev/null 2>&1 || true
    install -m 755 "$TMP_DIR/xboard-node" "$BINARY_PATH"
    install -m 755 "$TMP_DIR/xbctl" "$CLI_PATH"
    ln -sf "$CLI_PATH" /usr/bin/xbctl 2>/dev/null || true
    install -m 600 "$TMP_DIR/config.yml" "$CONFIG_FILE"
    install -m 600 "$TMP_DIR/credentials.env" "$CREDENTIALS_FILE"
    install -m 644 "$TMP_DIR/${SERVICE_NAME}" "$SERVICE_PATH"
    systemctl daemon-reload
    systemctl enable "$SERVICE_NAME" >/dev/null 2>&1
    systemctl restart "$SERVICE_NAME"

    local active_port
    active_port=$("$CLI_PATH" config health-port --config "$CONFIG_FILE" 2>/dev/null || echo "$HEALTH_PORT")
    if ! wait_for_health "$active_port"; then
        log_error "Service failed health check"
        journalctl -u "$SERVICE_NAME" -n 30 --no-pager 2>/dev/null || true
        exit 1
    fi

    log_info "Installation succeeded (mode=${MODE})"
    log_info "Service: ${SERVICE_NAME} | Config: ${CONFIG_FILE}"
    log_info "Management CLI: sudo xbctl (status | uninstall | restart)"
}

find_xboard_pids() {
    local d pid comm exe base
    for d in /proc/[0-9]*; do
        [ -d "$d" ] || continue
        pid=$(basename "$d")
        [ "$pid" = "$$" ] && continue
        comm=$(cat "${d}/comm" 2>/dev/null || true)
        exe=$(readlink "${d}/exe" 2>/dev/null || true)
        base=$(basename "${exe% (deleted)}" 2>/dev/null || true)
        case "$comm" in "${APP_NAME}"|"${APP_NAME}"-*) echo "$pid"; continue ;; esac
        case "$base" in "${APP_NAME}"|"${APP_NAME}"-*) echo "$pid" ;; esac
    done
}

terminate_processes() {
    local pids=() p i=0
    while IFS= read -r p; do [ -n "$p" ] && pids+=("$p"); done < <(find_xboard_pids)
    [ "${#pids[@]}" -gt 0 ] || return 0
    kill -TERM "${pids[@]}" 2>/dev/null || true
    while [ "$i" -lt 15 ] && [ -n "$(find_xboard_pids)" ]; do sleep 0.2; i=$((i + 1)); done
    while IFS= read -r p; do [ -n "$p" ] && kill -KILL "$p" 2>/dev/null || true; done < <(find_xboard_pids)
    i=0
    while [ "$i" -lt 20 ] && [ -n "$(find_xboard_pids)" ]; do sleep 0.1; i=$((i + 1)); done
}

systemd_cleanup_targets() {
    local base dir entry
    for base in /etc/systemd/system /run/systemd/system /lib/systemd/system /usr/lib/systemd/system; do
        for dir in "$base" "$base"/*.wants "$base"/*.requires; do
            [ -d "$dir" ] || continue
            for entry in "$dir"/xboard-node*.service{,.d,.bak,.new} "$dir"/.xboard-node*.service.tmp-*; do
                [ -e "$entry" ] || [ -L "$entry" ] || continue
                printf '%s\0' "$entry"
            done
        done
    done
}

perform_uninstall() {
    if [ "$YES" -ne 1 ]; then
        local answer=""
        if [ -t 0 ]; then
            read -r -p "Completely remove Xboard-Node (service, binaries, configs & data)? [y/N]: " answer || true
        elif [ -r /dev/tty ]; then
            read -r -p "Completely remove Xboard-Node (service, binaries, configs & data)? [y/N]: " answer </dev/tty || true
        else
            log_error "Non-interactive shell without TTY; re-run with --yes"
            exit 1
        fi
        [[ "$answer" =~ ^[Yy]$ ]] || { log_warn "Uninstall cancelled"; exit 0; }
    fi

    # 1. Stop and disable all xboard-node systemd units (Node mode, Machine mode, legacy @*).
    if command -v systemctl >/dev/null 2>&1; then
        local u
        while IFS= read -r u; do
            [ -n "$u" ] || continue
            [ "$u" != "$TEMPLATE_SERVICE_NAME" ] && systemctl stop "$u" >/dev/null 2>&1 || true
            systemctl disable "$u" >/dev/null 2>&1 || true
        done < <(
            {
                echo "$SERVICE_NAME"
                systemctl list-units --all --no-legend --plain 'xboard-node*' 2>/dev/null | awk '{print $1}'
                systemctl list-unit-files --no-legend --plain 'xboard-node*' 2>/dev/null | awk '{print $1}'
            } | grep -E '^xboard-node.*\.service$' | sort -u
        )
    fi

    # 2. Terminate lingering xboard-node processes.
    terminate_processes

    # 3. Remove systemd unit files, drop-ins, wants/requires symlinks, and temp files.
    local entry remove_failed=0
    while IFS= read -r -d '' entry; do
        if [[ "$entry" == *.service.d && ! -L "$entry" ]]; then
            rm -rf -- "$entry" || remove_failed=1
        else
            rm -f -- "$entry" || remove_failed=1
        fi
    done < <(systemd_cleanup_targets)

    if command -v systemctl >/dev/null 2>&1; then
        systemctl daemon-reload >/dev/null 2>&1 || true
        systemctl reset-failed >/dev/null 2>&1 || true
    fi

    # 4. Remove binaries, symlinks, and data directories.
    local binary_paths=(
        "$BINARY_PATH" "${BINARY_PATH}.bak" "${BINARY_PATH}.new" "/usr/local/bin/.xboard-node.new" "/usr/bin/xboard-node"
        "$CLI_PATH" "${CLI_PATH}.bak" "${CLI_PATH}.new" "/usr/local/bin/.xbctl.new" "/usr/bin/xbctl"
    )
    local data_dirs=("$INSTALL_ROOT" "/var/log/${APP_NAME}" "/var/lib/${APP_NAME}" "/var/cache/${APP_NAME}" "/run/${APP_NAME}")
    rm -f -- "${binary_paths[@]}" || remove_failed=1

    local p
    for p in "${data_dirs[@]}"; do
        if [ -e "$p" ] || [ -L "$p" ]; then
            if rm -rf -- "$p"; then log_info "Removed ${p}"; else remove_failed=1; fi
        fi
    done

    # 5. Residual verification.
    local residuals=()
    local rem_pids
    rem_pids=$(find_xboard_pids || true)
    if [ -n "$rem_pids" ]; then
        residuals+=("running xboard-node process(es): ${rem_pids//$'\n'/,}")
    fi
    while IFS= read -r -d '' entry; do
        residuals+=("systemd artifact: ${entry}")
    done < <(systemd_cleanup_targets)
    for p in "${binary_paths[@]}" "${data_dirs[@]}"; do
        if [ -e "$p" ] || [ -L "$p" ]; then
            residuals+=("path: ${p}")
        fi
    done

    if [ "$remove_failed" -ne 0 ] || [ "${#residuals[@]}" -gt 0 ]; then
        log_error "Uninstall incomplete; removal errors or residuals detected"
        if [ "${#residuals[@]}" -gt 0 ]; then printf '  - %s\n' "${residuals[@]}"; fi
        exit 1
    fi
    log_info "Uninstall complete (no residuals remaining)"
}

main() {
    parse_args "$@"
    if [ "$NO_ARGS" -eq 1 ]; then
        [ -x "$CLI_PATH" ] && exec "$CLI_PATH"
        usage
        exit 0
    fi
    case "$ACTION" in
        help)
            usage
            ;;
        status)
            if [ -x "$CLI_PATH" ]; then
                exec "$CLI_PATH" status -n "$STATUS_LINES"
            fi
            systemctl status "$SERVICE_NAME" --no-pager || true
            ;;
        uninstall)
            check_root
            perform_uninstall
            ;;
        restart)
            check_root
            if [ -x "$CLI_PATH" ]; then
                exec "$CLI_PATH" restart
            fi
            systemctl restart "$SERVICE_NAME"
            log_info "Restarted ${SERVICE_NAME}"
            ;;
        install)
            check_root
            check_debian12_systemd
            install_dependencies
            perform_install
            ;;
    esac
}

main "$@"
