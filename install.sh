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
INSTALL_META="${INSTALL_ROOT}/install-meta.json"
CONFIG_FILE="${INSTALL_ROOT}/config.yml"
CREDENTIALS_FILE="${INSTALL_ROOT}/credentials.env"
BINARY_PATH="/usr/local/bin/xboard-node"
SERVICE_NAME="xboard-node.service"
SERVICE_PATH="/etc/systemd/system/${SERVICE_NAME}"
TEMPLATE_SERVICE_NAME="xboard-node@.service"
TEMPLATE_SERVICE_PATH="/etc/systemd/system/${TEMPLATE_SERVICE_NAME}"
CLI_PATH="/usr/local/bin/xbctl"
INSTALLER_COPY_PATH="${INSTALL_ROOT}/install.sh"
DEFAULT_HEALTH_PORT=65530
DEFAULT_KERNEL="xray"
DEFAULT_MODE="node"
DEFAULT_ACTION="install"
DEFAULT_RELEASE_VERSION="latest"
DEFAULT_DOWNLOAD_BASE="https://github.com/zwhy-cs/Xboard-Node/releases"
DEFAULT_INSTALLER_RAW_BASE="https://raw.githubusercontent.com/zwhy-cs/Xboard-Node"
XRAY_LOG_PATTERN='^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}'
LAST_HTTP_CODE=""

ACTION="${DEFAULT_ACTION}"
MODE=""
PANEL_URL=""
TOKEN=""
NODE_ID=""
NODE_TYPE=""
MACHINE_ID=""
KERNEL_TYPE="${DEFAULT_KERNEL}"
RELEASE_VERSION="${DEFAULT_RELEASE_VERSION}"
HEALTH_PORT="${DEFAULT_HEALTH_PORT}"
HEALTH_ENABLED=1
RUNTIME_GOMEMLIMIT=""
RUNTIME_GOGC=""
BINARY_SOURCE=""
CLI_BINARY_SOURCE=""
FORCE_RECONFIGURE=0
YES=0
ARCH=""
OS=""
DOWNLOAD_URL=""
CURRENT_STATE="fresh"
TMP_DIR=""
BACKUP_PATH=""
SERVICE_EXISTED=0
CLEANUP_DONE=0
LEGACY_UPGRADE=0
LEGACY_CONFIGS=()
LEGACY_RESTART_UNITS=()

log_info()  { echo -e "${GREEN}[INFO]${NC} $1"; }
log_warn()  { echo -e "${YELLOW}[WARN]${NC} $1"; }
log_error() { echo -e "${RED}[ERROR]${NC} $1"; }
log_step()  { echo -e "${CYAN}[STEP]${NC} ${BOLD}$1${NC}"; }

cleanup_tmp() {
    if [ "$CLEANUP_DONE" -eq 1 ]; then
        return
    fi
    CLEANUP_DONE=1
    if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
        rm -rf "$TMP_DIR"
    fi
}

read_prompt() {
    local prompt="$1"
    local var_name="$2"
    local reply=""
    if [ -t 0 ]; then
        read -r -p "$prompt" reply || true
    elif [ -r /dev/tty ]; then
        read -r -p "$prompt" reply </dev/tty || true
    else
        log_error "Non-interactive shell without TTY; re-run with --yes"
        exit 1
    fi
    printf -v "$var_name" '%s' "$reply"
}

load_health_port_from_config() {
    local cfg_path="$1"
    if [ ! -f "$cfg_path" ]; then
        return
    fi
    local parsed=""
    local cli_bin=""
    if [ -n "$TMP_DIR" ] && [ -x "$TMP_DIR/xbctl" ]; then
        cli_bin="$TMP_DIR/xbctl"
    elif [ -x "$CLI_PATH" ]; then
        cli_bin="$CLI_PATH"
    fi
    if [ -n "$cli_bin" ]; then
        parsed=$("$cli_bin" config health-port --config "$cfg_path" 2>/dev/null || true)
    else
        parsed=$(grep -m1 'health_port:' "$cfg_path" 2>/dev/null | sed 's/.*health_port:[[:space:]]*//' | tr -cd '0-9' || true)
    fi
    if [ -n "$parsed" ] && [ "$parsed" -gt 0 ] 2>/dev/null; then
        HEALTH_PORT="$parsed"
        HEALTH_ENABLED=1
    else
        HEALTH_PORT=0
        HEALTH_ENABLED=0
    fi
}

rollback_install() {
    log_warn "Rolling back installation"
    rm -f \
        "${BINARY_PATH}.new" \
        "/usr/local/bin/.xboard-node.new" \
        "${CLI_PATH}.new" \
        "/usr/local/bin/.xbctl.new" \
        2>/dev/null || true
    if [ -n "$BACKUP_PATH" ] && [ -d "$BACKUP_PATH" ]; then
        if [ -f "$BACKUP_PATH/xboard-node" ]; then
            install -m 755 "$BACKUP_PATH/xboard-node" "$BINARY_PATH"
        else
            rm -f "$BINARY_PATH"
        fi
        if [ -f "$BACKUP_PATH/xbctl" ]; then
            install -m 755 "$BACKUP_PATH/xbctl" "$CLI_PATH"
        else
            rm -f "$CLI_PATH"
        fi
        if [ -d "$BACKUP_PATH/legacy" ]; then
            local cfg nid
            for cfg in "$BACKUP_PATH"/legacy/*/config.yml; do
                [ -f "$cfg" ] || continue
                nid=$(basename "$(dirname "$cfg")")
                install -m 600 "$cfg" "${INSTALL_ROOT}/${nid}/config.yml"
            done
        fi
        if [ "$LEGACY_UPGRADE" -eq 1 ]; then
            systemctl daemon-reload || true
            local unit
            for unit in ${LEGACY_RESTART_UNITS[@]+"${LEGACY_RESTART_UNITS[@]}"}; do
                [ -n "$unit" ] || continue
                systemctl reset-failed "$unit" >/dev/null 2>&1 || true
                systemctl restart "$unit" >/dev/null 2>&1 || true
            done
            log_warn "Rollback complete"
            return 0
        fi
        if [ -f "$BACKUP_PATH/config.yml" ]; then
            install -m 600 "$BACKUP_PATH/config.yml" "$CONFIG_FILE"
        else
            rm -f "$CONFIG_FILE"
        fi
        if [ -f "$BACKUP_PATH/credentials.env" ]; then
            install -m 600 "$BACKUP_PATH/credentials.env" "$CREDENTIALS_FILE"
        else
            rm -f "$CREDENTIALS_FILE"
        fi
        if [ -f "$BACKUP_PATH/install-meta.json" ]; then
            install -m 644 "$BACKUP_PATH/install-meta.json" "$INSTALL_META"
        else
            rm -f "$INSTALL_META"
        fi
        if [ -f "$BACKUP_PATH/${SERVICE_NAME}" ]; then
            install -m 644 "$BACKUP_PATH/${SERVICE_NAME}" "$SERVICE_PATH"
        else
            rm -f "$SERVICE_PATH"
        fi
    fi
    load_health_port_from_config "$CONFIG_FILE"
    systemctl daemon-reload || true
    local std_rollback_failed=0
    if [ "$SERVICE_EXISTED" -eq 1 ] || [ -f "$SERVICE_PATH" ]; then
        systemctl reset-failed "$SERVICE_NAME" >/dev/null 2>&1 || true
        systemctl restart "$SERVICE_NAME" >/dev/null 2>&1 || true
        if ! wait_for_health; then
            log_error "Rollback completed but restored service did not become healthy"
            show_recent_logs
            std_rollback_failed=1
        fi
    else
        systemctl disable "$SERVICE_NAME" >/dev/null 2>&1 || true
    fi
    local unit
    for unit in ${LEGACY_RESTART_UNITS[@]+"${LEGACY_RESTART_UNITS[@]}"}; do
        [ -n "$unit" ] || continue
        systemctl reset-failed "$unit" >/dev/null 2>&1 || true
        systemctl restart "$unit" >/dev/null 2>&1 || true
    done
    if [ "$std_rollback_failed" -ne 0 ]; then
        return 1
    fi
    log_warn "Rollback complete"
}

on_error() {
    local exit_code=$?
    local line_no=${1:-unknown}
    if [ "$exit_code" -ne 0 ]; then
        log_error "Install failed at line ${line_no} (exit=${exit_code})"
        if [ -n "$BACKUP_PATH" ]; then
            rollback_install || true
        fi
    fi
    cleanup_tmp
    exit "$exit_code"
}
trap 'on_error $LINENO' ERR
trap cleanup_tmp EXIT

usage() {
    cat <<'HELP'

  xboard-node Installer & Manager

  ACTIONS:
    install      Install Node mode or Machine mode deployment (default when panel args given)
    status       Show current Xboard-Node status and latest 20 xray logs
    uninstall    Completely remove Xboard-Node (service, binaries, configs, certs & data)
    upgrade      Upgrade existing Node/Machine installation and restart service
    restart      Restart Xboard-Node service and verify health
    help         Show this help

  MODES (auto-detected from --node-id or --machine-id if omitted):
    --mode node      Panel single-node mode (default)
    --mode machine   Panel machine mode

  REQUIRED FOR NODE MODE:
    --panel, -a      Panel URL
    --token, -t      Panel server token
    --node-id, -n    Node ID

  REQUIRED FOR MACHINE MODE:
    --panel, -a       Panel URL
    --token, -t       Machine token
    --machine-id      Machine ID

  OPTIONAL:
    --node-type, -T     Explicit node type for node mode
    --kernel, -k        xray (default: xray)
    --version           Release version or latest (default: latest)
    --binary            Use a local xboard-node binary path instead of downloading
    --xbctl-binary      Use a local xbctl binary path instead of downloading
    --health-port       Local health port (default: 65530, use 0 to disable)
    --gomemlimit        Runtime GOMEMLIMIT value, e.g. 256MiB
    --gogc              Runtime GOGC value, e.g. 50
    --force-reconfigure Overwrite an existing install even if mode/target changed
    --yes, -y           Non-interactive confirmation for destructive operations

  EXAMPLES:
    sudo bash install.sh --panel https://panel.example.com --token TOKEN --node-id 1
    sudo bash install.sh --panel https://panel.example.com --token TOKEN --machine-id 1
    sudo bash install.sh status
    sudo bash install.sh upgrade
    sudo bash install.sh restart
    sudo bash install.sh uninstall --yes

HELP
}

require_arg() {
    if [ "$2" -lt 2 ]; then
        log_error "Option $1 requires a value"
        exit 1
    fi
}

parse_args() {
    local positional=()
    while [ $# -gt 0 ]; do
        case "$1" in
            install|status|uninstall|upgrade|update|restart|help)
                ACTION="$1"
                if [ "$ACTION" = "update" ]; then
                    ACTION="upgrade"
                fi
                shift
                ;;
            --mode)
                require_arg "$1" $#
                MODE="$2"
                shift 2
                ;;
            --panel|-a|--api)
                require_arg "$1" $#
                PANEL_URL="$2"
                shift 2
                ;;
            --token|-t)
                require_arg "$1" $#
                TOKEN="$2"
                shift 2
                ;;
            --node-id|-n)
                require_arg "$1" $#
                NODE_ID="$2"
                shift 2
                ;;
            --node-type|-T)
                require_arg "$1" $#
                NODE_TYPE="$2"
                shift 2
                ;;
            --machine-id)
                require_arg "$1" $#
                MACHINE_ID="$2"
                shift 2
                ;;
            --kernel|-k)
                require_arg "$1" $#
                KERNEL_TYPE="$2"
                shift 2
                ;;
            --version)
                require_arg "$1" $#
                RELEASE_VERSION="$2"
                shift 2
                ;;
            --binary)
                require_arg "$1" $#
                BINARY_SOURCE="$2"
                shift 2
                ;;
            --xbctl-binary)
                require_arg "$1" $#
                CLI_BINARY_SOURCE="$2"
                shift 2
                ;;
            --health-port)
                require_arg "$1" $#
                HEALTH_PORT="$2"
                shift 2
                ;;
            --gomemlimit)
                require_arg "$1" $#
                RUNTIME_GOMEMLIMIT="$2"
                shift 2
                ;;
            --gogc)
                require_arg "$1" $#
                RUNTIME_GOGC="$2"
                shift 2
                ;;
            --force-reconfigure)
                FORCE_RECONFIGURE=1
                shift
                ;;
            --purge)
                # Always performs complete uninstall; accepted for compatibility.
                shift
                ;;
            --yes|-y)
                YES=1
                shift
                ;;
            --help|-h)
                ACTION="help"
                shift
                ;;
            *)
                positional+=("$1")
                shift
                ;;
        esac
    done

    if [ ${#positional[@]} -gt 0 ] && [ "$ACTION" = "install" ]; then
        ACTION="${positional[0]}"
        if [ "$ACTION" = "update" ]; then
            ACTION="upgrade"
        fi
    fi

    case "$KERNEL_TYPE" in
        xray|Xray|XRAY|xray-core) KERNEL_TYPE="xray" ;;
        *) ;;
    esac

    # Auto-detect mode from arguments when --mode is not specified.
    if [ -z "$MODE" ]; then
        if [ -n "$MACHINE_ID" ]; then
            MODE="machine"
        else
            MODE="node"
        fi
    fi

    case "$MODE" in
        node|machine) ;;
        *)
            log_error "Unsupported mode: $MODE"
            usage
            exit 1
            ;;
    esac
}

check_root() {
    if [ "$(id -u)" -ne 0 ]; then
        log_error "Please run as root or with sudo"
        exit 1
    fi
}

detect_arch() {
    local raw
    raw=$(uname -m)
    case "$raw" in
        x86_64|amd64) ARCH="amd64" ;;
        aarch64|arm64) ARCH="arm64" ;;
        *)
            log_error "Unsupported architecture: $raw"
            exit 1
            ;;
    esac
}

detect_os() {
    if [ -f /etc/os-release ]; then
        . /etc/os-release
        OS="$ID"
    else
        OS="unknown"
    fi
}

ensure_systemd() {
    if ! command -v systemctl >/dev/null 2>&1; then
        log_error "systemd is required for this installer"
        exit 1
    fi
    if [ ! -d /run/systemd/system ]; then
        log_error "This host does not appear to be running systemd"
        exit 1
    fi
}

run_with_retry() {
    local attempts="$1"
    local delay="$2"
    shift 2
    local i=1
    while [ "$i" -le "$attempts" ]; do
        if "$@"; then
            return 0
        fi
        if [ "$i" -lt "$attempts" ]; then
            log_warn "Command failed, retrying in ${delay}s: $*"
            sleep "$delay"
        fi
        i=$((i + 1))
    done
    return 1
}

install_dependencies() {
    if [ "$ACTION" = "upgrade" ] && command -v curl >/dev/null 2>&1; then
        return 0
    fi
    case "$OS" in
        ubuntu|debian)
            DEBIAN_FRONTEND=noninteractive run_with_retry 10 3 apt-get update -qq
            DEBIAN_FRONTEND=noninteractive run_with_retry 10 3 apt-get install -y -qq curl wget ca-certificates >/dev/null 2>&1
            ;;
        centos|rhel|rocky|almalinux|fedora)
            if command -v dnf >/dev/null 2>&1; then
                run_with_retry 5 3 dnf install -y -q curl wget ca-certificates >/dev/null 2>&1
            else
                run_with_retry 5 3 yum install -y -q curl wget ca-certificates >/dev/null 2>&1
            fi
            ;;
        *)
            log_warn "OS ${OS} is not in the official support set; continuing best-effort"
            ;;
    esac
}

ensure_dirs() {
    mkdir -p "$INSTALL_ROOT" "$BACKUP_DIR"
    chmod 700 "$INSTALL_ROOT"
}

validate_positive_int() {
    local label="$1"
    local value="$2"
    if ! [[ "$value" =~ ^[0-9]+$ ]] || [ "$value" -le 0 ]; then
        log_error "${label} must be a positive integer, got: ${value}"
        exit 1
    fi
}

validate_install_request() {
    if [ -z "$PANEL_URL" ]; then
        log_error "Panel URL is required"
        exit 1
    fi
    if [ -z "$TOKEN" ]; then
        log_error "Token is required"
        exit 1
    fi
    if ! [[ "$HEALTH_PORT" =~ ^[0-9]+$ ]]; then
        log_error "health-port must be a non-negative integer"
        exit 1
    fi
    if [ "$HEALTH_PORT" -eq 0 ]; then
        HEALTH_ENABLED=0
    fi
    case "$KERNEL_TYPE" in
        xray) ;;
        *)
            log_error "Kernel must be xray"
            exit 1
            ;;
    esac
    case "$MODE" in
        node)
            validate_positive_int "Node ID" "$NODE_ID"
            ;;
        machine)
            validate_positive_int "Machine ID" "$MACHINE_ID"
            ;;
    esac
}

detect_current_state() {
    local has_binary=0 has_config=0 has_service=0
    [ -x "$BINARY_PATH" ] && has_binary=1
    [ -f "$CONFIG_FILE" ] && has_config=1
    [ -f "$SERVICE_PATH" ] && has_service=1

    if [ "$has_binary" -eq 0 ] && [ "$has_config" -eq 0 ] && [ "$has_service" -eq 0 ]; then
        CURRENT_STATE="fresh"
    elif [ "$has_binary" -eq 1 ] && [ "$has_config" -eq 1 ] && [ "$has_service" -eq 1 ]; then
        CURRENT_STATE="installed"
    else
        CURRENT_STATE="partial"
    fi
}

select_binary_source() {
    if [ -n "$BINARY_SOURCE" ]; then
        if [ ! -f "$BINARY_SOURCE" ]; then
            log_error "Binary source not found: $BINARY_SOURCE"
            exit 1
        fi
        echo "$BINARY_SOURCE"
        return
    fi
    if [ -f "./xboard-node" ]; then
        echo "./xboard-node"
        return
    fi
    if [ -f "./xboard-node-linux-${ARCH}" ]; then
        echo "./xboard-node-linux-${ARCH}"
        return
    fi
    echo ""
}

resolve_download_url() {
    local artifact="$1"
    local ver="${2:-$RELEASE_VERSION}"
    if [ "$ver" = "latest" ]; then
        DOWNLOAD_URL="${DEFAULT_DOWNLOAD_BASE}/latest/download/${artifact}"
    else
        DOWNLOAD_URL="${DEFAULT_DOWNLOAD_BASE}/download/${ver}/${artifact}"
    fi
}

curl_download_with_status() {
    local url="$1"
    local dest="$2"
    local attempt=1
    local max_attempts=3
    LAST_HTTP_CODE=""
    while [ "$attempt" -le "$max_attempts" ]; do
        local code=""
        local rc=0
        code=$(curl -sSL -w '%{http_code}' "$url" -o "$dest" 2>/dev/null) || rc=$?
        LAST_HTTP_CODE="$code"
        if [ "$rc" -eq 0 ] && [ "$code" = "200" ] && [ -s "$dest" ]; then
            return 0
        fi
        rm -f "$dest"
        if [ "$code" = "404" ]; then
            return 22
        fi
        if [ "$attempt" -lt "$max_attempts" ]; then
            log_warn "Download failed (curl_rc=${rc}, http=${code:-none}), retrying (${attempt}/${max_attempts})..."
            sleep 2
        fi
        attempt=$((attempt + 1))
    done
    return 1
}

download_release_artifact() {
    local artifact="$1"
    local dest="$2"
    resolve_download_url "$artifact" "$RELEASE_VERSION"
    log_step "Downloading ${artifact}: ${DOWNLOAD_URL}"
    local rc=0
    curl_download_with_status "$DOWNLOAD_URL" "$dest" || rc=$?
    if [ "$rc" -eq 0 ]; then
        return 0
    fi
    if [ "$RELEASE_VERSION" = "latest" ] && [ "$LAST_HTTP_CODE" = "404" ]; then
        log_warn "Release 'latest' returned HTTP 404 for ${artifact}, falling back to 'dev' release"
        RELEASE_VERSION="dev"
        resolve_download_url "$artifact" "dev"
        log_step "Downloading ${artifact}: ${DOWNLOAD_URL}"
        rc=0
        curl_download_with_status "$DOWNLOAD_URL" "$dest" || rc=$?
        if [ "$rc" -eq 0 ]; then
            return 0
        fi
    fi
    log_error "Failed to download ${artifact} from ${DOWNLOAD_URL} (http=${LAST_HTTP_CODE:-none})"
    return 1
}

refresh_local_install_script() {
    if [ -f "$0" ] && [ "$(realpath "$0" 2>/dev/null || echo "$0")" != "$(realpath "$INSTALLER_COPY_PATH" 2>/dev/null || echo "$INSTALLER_COPY_PATH")" ]; then
        install -m 755 "$0" "$INSTALLER_COPY_PATH"
        return 0
    fi
    if [ ! -d "$INSTALL_ROOT" ]; then
        return 0
    fi
    local ref="$RELEASE_VERSION"
    if [ -z "$ref" ] || [ "$ref" = "latest" ]; then
        ref="dev"
    fi
    local tmp_script="${TMP_DIR:-/tmp}/install.sh.new"
    local url="${DEFAULT_INSTALLER_RAW_BASE}/${ref}/install.sh"
    local rc=0
    curl_download_with_status "$url" "$tmp_script" || rc=$?
    if [ "$rc" -ne 0 ] && [ "$LAST_HTTP_CODE" = "404" ] && [ "$ref" != "dev" ]; then
        url="${DEFAULT_INSTALLER_RAW_BASE}/dev/install.sh"
        rc=0
        curl_download_with_status "$url" "$tmp_script" || rc=$?
    fi
    if [ "$rc" -ne 0 ] || [ ! -s "$tmp_script" ]; then
        rm -f "$tmp_script"
        log_warn "Failed to refresh ${INSTALLER_COPY_PATH} from ${url}; keeping existing copy"
        return 0
    fi
    if [ "$(head -c 2 "$tmp_script" 2>/dev/null || true)" != "#!" ]; then
        rm -f "$tmp_script"
        log_warn "Downloaded install.sh failed validation; keeping existing copy"
        return 0
    fi
    atomic_install_binary "$tmp_script" "$INSTALLER_COPY_PATH"
    rm -f "$tmp_script"
}

stage_binary() {
    local staged="$TMP_DIR/xboard-node"
    local local_src
    local_src=$(select_binary_source)
    if [ -n "$local_src" ]; then
        log_step "Using local binary: ${local_src}"
        cp "$local_src" "$staged"
    else
        if ! download_release_artifact "xboard-node-linux-${ARCH}" "$staged"; then
            exit 1
        fi
    fi
    chmod +x "$staged"
    if ! "$staged" -v >/dev/null 2>&1; then
        log_error "Downloaded binary failed version check"
        exit 1
    fi
}

stage_xbctl() {
    local staged="$TMP_DIR/xbctl"
    local local_src=""
    if [ -n "$CLI_BINARY_SOURCE" ]; then
        if [ ! -f "$CLI_BINARY_SOURCE" ]; then
            log_error "xbctl binary source not found: $CLI_BINARY_SOURCE"
            exit 1
        fi
        local_src="$CLI_BINARY_SOURCE"
    elif [ -f "./xbctl" ]; then
        local_src="./xbctl"
    elif [ -f "./xbctl-linux-${ARCH}" ]; then
        local_src="./xbctl-linux-${ARCH}"
    fi
    if [ -n "$local_src" ]; then
        log_step "Using local xbctl binary: ${local_src}"
        cp "$local_src" "$staged"
    else
        if ! download_release_artifact "xbctl-linux-${ARCH}" "$staged"; then
            exit 1
        fi
    fi
    chmod +x "$staged"
    if ! "$staged" version >/dev/null 2>&1; then
        log_error "Downloaded xbctl failed version check"
        exit 1
    fi
}

render_config() {
    local init_args=(
        config init
        --mode "$MODE"
        --panel-url "$PANEL_URL"
        --kernel "${KERNEL_TYPE:-xray}"
        --health-port "${HEALTH_PORT:-0}"
        --token "$TOKEN"
        --version "$RELEASE_VERSION"
        --output "$TMP_DIR/config.yml"
        --credentials-out "$TMP_DIR/credentials.env"
        --meta "$TMP_DIR/install-meta.json"
        --install-root "$INSTALL_ROOT"
    )
    if [ "$FORCE_RECONFIGURE" -ne 1 ]; then
        if [ -f "$CONFIG_FILE" ]; then
            init_args+=(--config "$CONFIG_FILE")
        fi
        if [ -f "$CREDENTIALS_FILE" ]; then
            init_args+=(--credentials-in "$CREDENTIALS_FILE")
        fi
    fi
    if [ "$MODE" = "machine" ]; then
        init_args+=(--machine-id "$MACHINE_ID")
    else
        init_args+=(--node-id "$NODE_ID")
        if [ -n "$NODE_TYPE" ]; then
            init_args+=(--node-type "$NODE_TYPE")
        fi
    fi
    if [ -n "$RUNTIME_GOMEMLIMIT" ]; then
        init_args+=(--gomemlimit "$RUNTIME_GOMEMLIMIT")
    fi
    if [ -n "$RUNTIME_GOGC" ] && [ "$RUNTIME_GOGC" -gt 0 ] 2>/dev/null; then
        init_args+=(--gogc "$RUNTIME_GOGC")
    fi

    local output
    output=$("$TMP_DIR/xbctl" "${init_args[@]}") || {
        log_error "xbctl config init failed"
        exit 1
    }

    INSTANCE_ID=$(echo "$output" | grep '^INSTANCE_ID=' | cut -d= -f2-)
    chmod 600 "$TMP_DIR/credentials.env"
}

render_service() {
    cat >"$TMP_DIR/${SERVICE_NAME}" <<EOF_UNIT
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
LimitNOFILE=1048576
NoNewPrivileges=true
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF_UNIT
}

backup_existing_state() {
    BACKUP_PATH="${BACKUP_DIR}/$(date +%Y%m%d-%H%M%S)"
    mkdir -p "$BACKUP_PATH"
    if [ -x "$BINARY_PATH" ]; then
        cp "$BINARY_PATH" "$BACKUP_PATH/xboard-node"
    fi
    if [ -x "$CLI_PATH" ]; then
        cp "$CLI_PATH" "$BACKUP_PATH/xbctl"
    fi
    if [ -f "$CONFIG_FILE" ]; then
        cp "$CONFIG_FILE" "$BACKUP_PATH/config.yml"
    fi
    if [ -f "$CREDENTIALS_FILE" ]; then
        cp "$CREDENTIALS_FILE" "$BACKUP_PATH/credentials.env"
    fi
    if [ -f "$INSTALL_META" ]; then
        cp "$INSTALL_META" "$BACKUP_PATH/install-meta.json"
    fi
    if [ -f "$SERVICE_PATH" ]; then
        cp "$SERVICE_PATH" "$BACKUP_PATH/${SERVICE_NAME}"
        SERVICE_EXISTED=1
    else
        SERVICE_EXISTED=0
    fi
}

stop_existing_service() {
    if [ -f "$SERVICE_PATH" ] || systemctl is-active "$SERVICE_NAME" >/dev/null 2>&1; then
        systemctl stop "$SERVICE_NAME" >/dev/null 2>&1 || true
    fi
}

install_staged_files() {
    stop_existing_service
    install -m 755 "$TMP_DIR/xboard-node" "$BINARY_PATH"
    install -m 600 "$TMP_DIR/config.yml" "$CONFIG_FILE"
    install -m 600 "$TMP_DIR/credentials.env" "$CREDENTIALS_FILE"
    install -m 644 "$TMP_DIR/install-meta.json" "$INSTALL_META"
    if [ -f "$0" ] && [ "$(realpath "$0" 2>/dev/null || echo "$0")" != "$(realpath "$INSTALLER_COPY_PATH" 2>/dev/null || echo "$INSTALLER_COPY_PATH")" ]; then
        install -m 755 "$0" "$INSTALLER_COPY_PATH"
    fi
    install -m 755 "$TMP_DIR/xbctl" "$CLI_PATH"
    ln -sf "$CLI_PATH" /usr/bin/xbctl 2>/dev/null || true
    install -m 644 "$TMP_DIR/${SERVICE_NAME}" "$SERVICE_PATH"
    systemctl daemon-reload
    systemctl enable "$SERVICE_NAME" >/dev/null 2>&1
}

wait_for_health() {
    if ! systemctl is-active "$SERVICE_NAME" >/dev/null 2>&1; then
        return 1
    fi
    if [ "$HEALTH_ENABLED" -eq 0 ]; then
        sleep 2
        if ! systemctl is-active "$SERVICE_NAME" >/dev/null 2>&1; then
            return 1
        fi
        return 0
    fi
    local attempt=0
    local max_attempts=30
    while [ "$attempt" -lt "$max_attempts" ]; do
        if ! systemctl is-active "$SERVICE_NAME" >/dev/null 2>&1; then
            return 1
        fi
        if curl -fsS "http://127.0.0.1:${HEALTH_PORT}/healthz" >/dev/null 2>&1; then
            return 0
        fi
        sleep 1
        attempt=$((attempt + 1))
    done
    return 1
}

show_recent_logs() {
    if command -v journalctl >/dev/null 2>&1; then
        journalctl -u "$SERVICE_NAME" -n 30 --no-pager || true
    fi
}

start_service() {
    if systemctl is-enabled "$SERVICE_NAME" >/dev/null 2>&1; then
        systemctl restart "$SERVICE_NAME"
    else
        systemctl start "$SERVICE_NAME"
    fi
    if ! wait_for_health; then
        log_error "Service failed health check"
        show_recent_logs
        return 1
    fi
}

perform_install() {
    validate_install_request
    detect_current_state
    TMP_DIR=$(mktemp -d)
    ensure_dirs
    stage_binary
    stage_xbctl
    render_config
    render_service
    backup_existing_state
    install_staged_files
    start_service

    log_info "Installation succeeded"
    log_info "Service: ${SERVICE_NAME}"
    log_info "Config: ${CONFIG_FILE}"
    log_info "Credentials: ${CREDENTIALS_FILE}"
    if [ "$HEALTH_ENABLED" -eq 1 ]; then
        log_info "Health: http://127.0.0.1:${HEALTH_PORT}/healthz"
    fi
    log_info "Management CLI: xbctl (status | uninstall | upgrade | restart)"
}

discover_legacy_node_configs() {
    LEGACY_CONFIGS=()
    local d name
    for d in "${INSTALL_ROOT}"/*; do
        [ -d "$d" ] || continue
        name=$(basename "$d")
        case "$name" in
            backups|instances|.*) continue ;;
        esac
        if [ -f "${d}/config.yml" ]; then
            LEGACY_CONFIGS+=("${d}/config.yml")
        fi
    done
}

discover_xboard_systemd_units() {
    local units=()
    local line unit f base
    if command -v systemctl >/dev/null 2>&1; then
        while IFS= read -r line; do
            unit=$(printf '%s\n' "$line" | awk '{print $1}')
            case "$unit" in
                xboard-node*.service) units+=("$unit") ;;
            esac
        done < <(
            systemctl list-units --all --no-legend --plain 'xboard-node*' 2>/dev/null || true
            systemctl list-unit-files --no-legend --plain 'xboard-node*' 2>/dev/null || true
        )
    fi
    local scan_dir
    for scan_dir in \
        /etc/systemd/system \
        /etc/systemd/system/multi-user.target.wants \
        /lib/systemd/system \
        /usr/lib/systemd/system; do
        [ -d "$scan_dir" ] || continue
        for f in "${scan_dir}"/xboard-node*.service; do
            [ -e "$f" ] || [ -L "$f" ] || continue
            base=$(basename "$f")
            units+=("$base")
        done
    done
    if [ "${#units[@]}" -gt 0 ]; then
        printf '%s\n' "${units[@]}" | sort -u
    fi
}

is_unit_installed() {
    local unit="$1"
    if [ -f "/etc/systemd/system/${unit}" ] || [ -f "/lib/systemd/system/${unit}" ] || [ -f "/usr/lib/systemd/system/${unit}" ]; then
        return 0
    fi
    if command -v systemctl >/dev/null 2>&1; then
        local listed
        listed=$(systemctl list-unit-files --no-legend --plain "$unit" 2>/dev/null | awk -v u="$unit" '$1 == u {print $1; exit}' || true)
        if [ -n "$listed" ]; then
            return 0
        fi
    fi
    return 1
}

discover_legacy_instance_units() {
    local u
    while IFS= read -r u; do
        [ -n "$u" ] || continue
        if [ "$u" != "$SERVICE_NAME" ] && [ "$u" != "$TEMPLATE_SERVICE_NAME" ]; then
            printf '%s\n' "$u"
        fi
    done < <(discover_xboard_systemd_units)
}

collect_legacy_restart_units() {
    LEGACY_RESTART_UNITS=()
    local candidates=()
    local cfg nid unit st
    for cfg in ${LEGACY_CONFIGS[@]+"${LEGACY_CONFIGS[@]}"}; do
        nid=$(basename "$(dirname "$cfg")")
        [ -n "$nid" ] && candidates+=("xboard-node@${nid}.service")
    done
    while IFS= read -r unit; do
        [ -n "$unit" ] && candidates+=("$unit")
    done < <(discover_legacy_instance_units)

    if [ "${#candidates[@]}" -eq 0 ]; then
        return 0
    fi
    while IFS= read -r unit; do
        [ -n "$unit" ] || continue
        st=$(systemctl is-active "$unit" 2>/dev/null || echo inactive)
        if [ "$st" = "active" ] || [ "$st" = "activating" ] || [ "$st" = "failed" ] || systemctl is-enabled "$unit" >/dev/null 2>&1; then
            LEGACY_RESTART_UNITS+=("$unit")
        fi
    done < <(printf '%s\n' "${candidates[@]}" | sort -u)
}

is_safe_custom_cleanup_path() {
    local p="$1"
    p="${p#"${p%%[![:space:]]*}"}"
    p="${p%"${p##*[![:space:]]}"}"
    case "$p" in
        /*) ;;
        *) return 1 ;;
    esac
    while [ "$p" != "/" ] && [[ "$p" == */ ]]; do
        p="${p%/}"
    done
    if [ "$p" = "$INSTALL_ROOT" ] || [[ "$p" == "${INSTALL_ROOT}/"* ]]; then
        return 1
    fi
    local lower
    lower=$(printf '%s' "$p" | tr '[:upper:]' '[:lower:]')
    case "$lower" in
        *xboard-node*) ;;
        *) return 1 ;;
    esac
    case "$p" in
        /|/etc|/usr|/var|/var/log|/var/lib|/var/cache|/run|/tmp|/home|/root|/opt) return 1 ;;
    esac
    return 0
}

collect_custom_cleanup_paths_from_file() {
    local cfg="$1"
    [ -f "$cfg" ] || return 0
    local found_via_cli=0
    if [ -x "$CLI_PATH" ]; then
        local out
        if out=$("$CLI_PATH" config cleanup-paths --config "$cfg" 2>/dev/null); then
            found_via_cli=1
            if [ -n "$out" ]; then
                printf '%s\n' "$out"
            fi
        fi
    fi
    if [ "$found_via_cli" -eq 0 ]; then
        # Safe fallback when an older xbctl binary lacks `config cleanup-paths`.
        local val
        while IFS= read -r val; do
            val=$(printf '%s' "$val" | sed -E 's/#.*$//; s/^[[:space:]]*["'\'']?//; s/["'\'']?[[:space:]]*$//')
            if is_safe_custom_cleanup_path "$val"; then
                printf '%s\n' "$val"
            fi
        done < <(grep -E '^[[:space:]]*(config_dir|geo_data_dir|cert_dir|output)[[:space:]]*:' "$cfg" 2>/dev/null | sed -E 's/^[^:]+:[[:space:]]*//' || true)
    fi
}

validate_config_with_staged() {
    local cfg="$1"
    if [ ! -f "$cfg" ]; then
        return 0
    fi
    log_step "Validating config with new binary: ${cfg}"
    if ! "$TMP_DIR/xbctl" config validate --binary "$TMP_DIR/xboard-node" --config "$cfg" --credentials "$CREDENTIALS_FILE"; then
        log_error "Config failed validation with the new binary: ${cfg}"
        return 1
    fi
}

migrate_legacy_kernel_in_config() {
    local cfg="${1:-$CONFIG_FILE}"
    if [ ! -f "$cfg" ]; then
        return 0
    fi
    "$TMP_DIR/xbctl" config migrate-kernel --config "$cfg"
}

atomic_install_binary() {
    local src="$1"
    local dst="$2"
    local tmp_dst="${dst}.new"
    install -m 755 "$src" "$tmp_dst"
    mv -f "$tmp_dst" "$dst"
}

prune_old_backups() {
    local keep="${1:-3}"
    [ -d "$BACKUP_DIR" ] || return 0
    local dirs=()
    local d
    while IFS= read -r d; do
        [ -n "$d" ] && dirs+=("$d")
    done < <(find "$BACKUP_DIR" -mindepth 1 -maxdepth 1 -type d 2>/dev/null | sort -r || true)
    local total="${#dirs[@]}"
    if [ "$total" -le "$keep" ]; then
        return 0
    fi
    local i
    for ((i = keep; i < total; i++)); do
        rm -rf "${dirs[$i]}" 2>/dev/null || true
    done
}

wait_for_unit_active() {
    local unit="$1"
    local attempt=0
    local max_attempts=30
    while [ "$attempt" -lt "$max_attempts" ]; do
        local st
        st=$(systemctl is-active "$unit" 2>/dev/null || echo inactive)
        if [ "$st" = "active" ] && [ "$attempt" -ge 4 ]; then
            return 0
        fi
        if [ "$attempt" -ge 4 ] && { [ "$st" = "failed" ] || [ "$st" = "inactive" ]; }; then
            return 1
        fi
        sleep 0.5
        attempt=$((attempt + 1))
    done
    [ "$(systemctl is-active "$unit" 2>/dev/null || echo inactive)" = "active" ]
}

perform_legacy_template_upgrade() {
    local old_ver="$1"
    LEGACY_UPGRADE=1
    LEGACY_RESTART_UNITS=()

    log_step "Detected legacy template deployment (${#LEGACY_CONFIGS[@]} node config(s)); upgrading binaries and restarting xboard-node@* units"
    TMP_DIR=$(mktemp -d)
    ensure_dirs
    stage_binary
    stage_xbctl

    BACKUP_PATH="${BACKUP_DIR}/$(date +%Y%m%d-%H%M%S)"
    mkdir -p "$BACKUP_PATH/legacy"
    if [ -x "$BINARY_PATH" ]; then
        cp "$BINARY_PATH" "$BACKUP_PATH/xboard-node"
    fi
    if [ -x "$CLI_PATH" ]; then
        cp "$CLI_PATH" "$BACKUP_PATH/xbctl"
    fi
    local cfg nid
    for cfg in "${LEGACY_CONFIGS[@]}"; do
        nid=$(basename "$(dirname "$cfg")")
        mkdir -p "$BACKUP_PATH/legacy/${nid}"
        cp "$cfg" "$BACKUP_PATH/legacy/${nid}/config.yml"
    done

    for cfg in "${LEGACY_CONFIGS[@]}"; do
        migrate_legacy_kernel_in_config "$cfg"
        validate_config_with_staged "$cfg"
    done

    atomic_install_binary "$TMP_DIR/xboard-node" "$BINARY_PATH"
    atomic_install_binary "$TMP_DIR/xbctl" "$CLI_PATH"
    ln -sf "$CLI_PATH" /usr/bin/xbctl 2>/dev/null || true

    collect_legacy_restart_units

    local unit
    for unit in ${LEGACY_RESTART_UNITS[@]+"${LEGACY_RESTART_UNITS[@]}"}; do
        log_step "Restarting ${unit}"
        systemctl restart "$unit"
        if ! wait_for_unit_active "$unit"; then
            log_error "Upgrade check failed for ${unit}"
            journalctl -u "$unit" -n 20 --no-pager 2>/dev/null || true
            return 1
        fi
    done

    refresh_local_install_script
    local new_ver
    new_ver=$("$BINARY_PATH" -v 2>/dev/null || echo "unknown")
    prune_old_backups 3
    log_info "Upgrade succeeded (${old_ver} -> ${new_ver})"
}

perform_upgrade() {
    detect_current_state
    discover_legacy_node_configs
    LEGACY_RESTART_UNITS=()

    local old_ver="unknown"
    if [ -x "$BINARY_PATH" ]; then
        old_ver=$("$BINARY_PATH" -v 2>/dev/null || echo "unknown")
    fi

    if [ ! -f "$CONFIG_FILE" ]; then
        if [ "${#LEGACY_CONFIGS[@]}" -gt 0 ]; then
            perform_legacy_template_upgrade "$old_ver"
            return
        fi
        log_error "No existing Xboard-Node configuration found at ${CONFIG_FILE}; please install first"
        exit 1
    fi

    log_info "Upgrading Xboard-Node (current: ${old_ver})"
    if [ "${#LEGACY_CONFIGS[@]}" -gt 0 ]; then
        log_step "Detected mixed deployment (${#LEGACY_CONFIGS[@]} coexisting legacy node config(s)); migrating, validating, and restarting all units"
    fi
    TMP_DIR=$(mktemp -d)
    ensure_dirs
    stage_binary
    stage_xbctl
    render_service
    backup_existing_state
    if [ "${#LEGACY_CONFIGS[@]}" -gt 0 ]; then
        mkdir -p "$BACKUP_PATH/legacy"
        local cfg nid
        for cfg in "${LEGACY_CONFIGS[@]}"; do
            nid=$(basename "$(dirname "$cfg")")
            mkdir -p "$BACKUP_PATH/legacy/${nid}"
            cp "$cfg" "$BACKUP_PATH/legacy/${nid}/config.yml"
        done
    fi

    migrate_legacy_kernel_in_config "$CONFIG_FILE"
    validate_config_with_staged "$CONFIG_FILE"
    if [ "${#LEGACY_CONFIGS[@]}" -gt 0 ]; then
        local cfg
        for cfg in "${LEGACY_CONFIGS[@]}"; do
            migrate_legacy_kernel_in_config "$cfg"
            validate_config_with_staged "$cfg"
        done
        collect_legacy_restart_units
    fi
    load_health_port_from_config "$CONFIG_FILE"

    atomic_install_binary "$TMP_DIR/xboard-node" "$BINARY_PATH"
    atomic_install_binary "$TMP_DIR/xbctl" "$CLI_PATH"
    ln -sf "$CLI_PATH" /usr/bin/xbctl 2>/dev/null || true
    install -m 644 "$TMP_DIR/${SERVICE_NAME}" "$SERVICE_PATH"
    systemctl daemon-reload
    systemctl enable "$SERVICE_NAME" >/dev/null 2>&1 || true
    systemctl restart "$SERVICE_NAME"
    if ! wait_for_health; then
        log_error "Upgrade health check failed"
        show_recent_logs
        return 1
    fi

    local unit
    for unit in ${LEGACY_RESTART_UNITS[@]+"${LEGACY_RESTART_UNITS[@]}"}; do
        log_step "Restarting coexisting legacy unit ${unit}"
        systemctl restart "$unit"
        if ! wait_for_unit_active "$unit"; then
            log_error "Upgrade check failed for ${unit}"
            journalctl -u "$unit" -n 20 --no-pager 2>/dev/null || true
            return 1
        fi
    done

    refresh_local_install_script
    local new_ver
    new_ver=$("$BINARY_PATH" -v 2>/dev/null || echo "unknown")
    "$CLI_PATH" config sync-meta --config "$CONFIG_FILE" --meta "$INSTALL_META" --version "$new_ver" >/dev/null 2>&1 || true
    prune_old_backups 3
    log_info "Upgrade succeeded (${old_ver} -> ${new_ver})"
}

perform_restart() {
    ensure_systemd
    local has_std=0
    if is_unit_installed "$SERVICE_NAME"; then
        has_std=1
    fi
    discover_legacy_node_configs
    collect_legacy_restart_units

    if [ "$has_std" -eq 0 ] && [ "${#LEGACY_RESTART_UNITS[@]}" -eq 0 ]; then
        log_error "No installed Xboard-Node service found (${SERVICE_NAME} or xboard-node@*.service)"
        exit 1
    fi

    if [ "$has_std" -eq 1 ]; then
        load_health_port_from_config "$CONFIG_FILE"
        log_step "Restarting ${SERVICE_NAME}"
        systemctl restart "$SERVICE_NAME"
        if ! wait_for_health; then
            log_error "Restart health check failed"
            show_recent_logs
            exit 1
        fi
    fi

    local unit
    for unit in ${LEGACY_RESTART_UNITS[@]+"${LEGACY_RESTART_UNITS[@]}"}; do
        log_step "Restarting ${unit}"
        systemctl restart "$unit"
        if ! wait_for_unit_active "$unit"; then
            log_error "Restart health check failed for ${unit}"
            journalctl -u "$unit" -n 20 --no-pager 2>/dev/null || true
            exit 1
        fi
    done
    log_info "Restart succeeded"
}

confirm_uninstall() {
    echo
    log_info "Detected xboard-node installation:"
    if command -v systemctl >/dev/null 2>&1; then
        echo "  service: $(systemctl is-active "$SERVICE_NAME" 2>/dev/null || echo inactive)"
        local u
        while IFS= read -r u; do
            [ -n "$u" ] || continue
            if [ "$u" != "$SERVICE_NAME" ] && [ "$u" != "$TEMPLATE_SERVICE_NAME" ]; then
                echo "  legacy:  ${u} ($(systemctl is-active "$u" 2>/dev/null || echo inactive))"
            fi
        done < <(discover_xboard_systemd_units)
    fi
    if [ -f "$CONFIG_FILE" ]; then
        echo "  config:  ${CONFIG_FILE}"
    fi
    discover_legacy_node_configs
    local cfg
    for cfg in ${LEGACY_CONFIGS[@]+"${LEGACY_CONFIGS[@]}"}; do
        echo "  legacy-config: ${cfg}"
    done

    if [ "$YES" -eq 1 ]; then
        return
    fi
    echo
    local answer=""
    read_prompt "Completely remove Xboard-Node (service, binaries, configs, credentials, certs & data)? [y/N]: " answer
    if ! [[ "$answer" =~ ^[Yy]$ ]]; then
        log_warn "Uninstall cancelled"
        exit 0
    fi
}

find_xboard_node_pids() {
    local pid_dir pid comm exe base
    for pid_dir in /proc/[0-9]*; do
        [ -d "$pid_dir" ] || continue
        pid=$(basename "$pid_dir")
        [ "$pid" = "$$" ] && continue
        comm=$(cat "${pid_dir}/comm" 2>/dev/null || true)
        if [ "$comm" = "$APP_NAME" ]; then
            printf '%s\n' "$pid"
            continue
        fi
        exe=$(readlink "${pid_dir}/exe" 2>/dev/null || true)
        exe="${exe% (deleted)}"
        base=$(basename "$exe" 2>/dev/null || true)
        if [ "$base" = "$APP_NAME" ]; then
            printf '%s\n' "$pid"
        fi
    done
}

terminate_lingering_processes() {
    if [ -d /proc ]; then
        local pids=()
        local p
        while IFS= read -r p; do
            [ -n "$p" ] && pids+=("$p")
        done < <(find_xboard_node_pids)
        if [ "${#pids[@]}" -eq 0 ]; then
            return
        fi
        kill -TERM "${pids[@]}" 2>/dev/null || true
        local waited=0
        while [ "$waited" -lt 15 ]; do
            local remaining
            remaining=$(find_xboard_node_pids)
            if [ -z "$remaining" ]; then
                return
            fi
            sleep 0.2
            waited=$((waited + 1))
        done
        while IFS= read -r p; do
            [ -n "$p" ] && kill -KILL "$p" 2>/dev/null || true
        done < <(find_xboard_node_pids)
        return
    fi

    if ! command -v pkill >/dev/null 2>&1; then
        return
    fi
    if ! pkill -TERM -x "$APP_NAME" >/dev/null 2>&1; then
        return
    fi
    local waited=0
    while [ "$waited" -lt 15 ]; do
        if ! pgrep -x "$APP_NAME" >/dev/null 2>&1; then
            return
        fi
        sleep 0.2
        waited=$((waited + 1))
    done
    pkill -KILL -x "$APP_NAME" >/dev/null 2>&1 || true
}

perform_uninstall() {
    confirm_uninstall

    # Collect safe custom cleanup paths before removing /etc/xboard-node and xbctl.
    local custom_paths=()
    local p cfg
    if [ -f "$CONFIG_FILE" ]; then
        while IFS= read -r p; do
            [ -n "$p" ] && custom_paths+=("$p")
        done < <(collect_custom_cleanup_paths_from_file "$CONFIG_FILE")
    fi
    for cfg in ${LEGACY_CONFIGS[@]+"${LEGACY_CONFIGS[@]}"}; do
        while IFS= read -r p; do
            [ -n "$p" ] && custom_paths+=("$p")
        done < <(collect_custom_cleanup_paths_from_file "$cfg")
    done

    # Clean up legacy docker-compose deployment containers if present.
    if [ -f "${INSTALL_ROOT}/docker-compose.yml" ] && command -v docker >/dev/null 2>&1; then
        local nid
        for cfg in ${LEGACY_CONFIGS[@]+"${LEGACY_CONFIGS[@]}"}; do
            nid=$(basename "$(dirname "$cfg")")
            [ -n "$nid" ] && docker rm -f "xboard-node-${nid}" >/dev/null 2>&1 || true
        done
    fi

    # Discover all systemd units (main + legacy template/instantiated units) before removing files.
    local units=()
    local unit
    while IFS= read -r unit; do
        [ -n "$unit" ] && units+=("$unit")
    done < <(discover_xboard_systemd_units)

    if command -v systemctl >/dev/null 2>&1; then
        systemctl stop "$SERVICE_NAME" >/dev/null 2>&1 || true
        systemctl disable "$SERVICE_NAME" >/dev/null 2>&1 || true
        for unit in ${units[@]+"${units[@]}"}; do
            if [ "$unit" != "$TEMPLATE_SERVICE_NAME" ]; then
                systemctl stop "$unit" >/dev/null 2>&1 || true
            fi
            systemctl disable "$unit" >/dev/null 2>&1 || true
        done
    fi

    terminate_lingering_processes

    local scan_dir entry
    for scan_dir in \
        /etc/systemd/system \
        /etc/systemd/system/multi-user.target.wants \
        /lib/systemd/system \
        /usr/lib/systemd/system; do
        [ -d "$scan_dir" ] || continue
        for entry in "${scan_dir}"/xboard-node*.service "${scan_dir}"/xboard-node*.service.bak; do
            [ -e "$entry" ] || [ -L "$entry" ] || continue
            rm -f "$entry" 2>/dev/null || true
        done
        for entry in "${scan_dir}"/xboard-node*.service.d; do
            [ -e "$entry" ] || [ -L "$entry" ] || continue
            rm -rf "$entry" 2>/dev/null || true
        done
    done

    if command -v systemctl >/dev/null 2>&1; then
        systemctl daemon-reload >/dev/null 2>&1 || true
        systemctl reset-failed "$SERVICE_NAME" >/dev/null 2>&1 || true
        for unit in ${units[@]+"${units[@]}"}; do
            if [ "$unit" != "$TEMPLATE_SERVICE_NAME" ]; then
                systemctl reset-failed "$unit" >/dev/null 2>&1 || true
            fi
        done
        systemctl reset-failed >/dev/null 2>&1 || true
    fi

    rm -f \
        "$BINARY_PATH" \
        "${BINARY_PATH}.bak" \
        "${BINARY_PATH}.new" \
        "/usr/local/bin/.xboard-node.new" \
        "/usr/bin/xboard-node" \
        "$CLI_PATH" \
        "${CLI_PATH}.bak" \
        "${CLI_PATH}.new" \
        "/usr/local/bin/.xbctl.new" \
        "/usr/bin/xbctl" \
        2>/dev/null || true

    local dir
    for dir in "$INSTALL_ROOT" "/var/log/${APP_NAME}" "/var/lib/${APP_NAME}" "/var/cache/${APP_NAME}" "/run/${APP_NAME}" ${custom_paths[@]+"${custom_paths[@]}"}; do
        if [ -n "$dir" ] && { [ -e "$dir" ] || [ -L "$dir" ]; }; then
            rm -rf "$dir"
            log_info "Removed ${dir}"
        fi
    done

    log_info "Uninstall complete"
}

perform_status() {
    if [ -x "$CLI_PATH" ]; then
        "$CLI_PATH" status
        return
    fi

    detect_current_state
    local has_std=0
    if is_unit_installed "$SERVICE_NAME"; then
        has_std=1
    fi
    local legacy_units=()
    local u
    while IFS= read -r u; do
        [ -n "$u" ] && legacy_units+=("$u")
    done < <(discover_legacy_instance_units)

    echo
    echo -e "${BOLD}xboard-node status${NC}"
    echo "  state:   ${CURRENT_STATE}"
    if [ "$has_std" -eq 1 ] || [ "${#legacy_units[@]}" -eq 0 ]; then
        echo "  service: $(systemctl is-active "$SERVICE_NAME" 2>/dev/null || echo inactive)"
    fi
    for u in ${legacy_units[@]+"${legacy_units[@]}"}; do
        echo "  legacy:  ${u} ($(systemctl is-active "$u" 2>/dev/null || echo inactive))"
    done
    echo
    echo "Latest 20 xray logs:"
    if command -v journalctl >/dev/null 2>&1; then
        local unit_args=()
        if [ "$has_std" -eq 1 ] || [ "${#legacy_units[@]}" -eq 0 ]; then
            unit_args+=(-u "$SERVICE_NAME")
        fi
        for u in ${legacy_units[@]+"${legacy_units[@]}"}; do
            unit_args+=(-u "$u")
        done
        local raw_logs=""
        local jrc=0
        raw_logs=$(journalctl "${unit_args[@]}" --no-pager -o cat -g "$XRAY_LOG_PATTERN" -n 20 2>/dev/null) || jrc=$?
        if [ "$jrc" -ne 0 ]; then
            raw_logs=$(journalctl "${unit_args[@]}" --no-pager -o cat -n 5000 2>/dev/null || true)
        fi
        local logs
        logs=$(printf '%s\n' "$raw_logs" | grep -E "$XRAY_LOG_PATTERN" | tail -n 20 || true)
        if [ -n "$logs" ]; then
            printf '%s\n' "$logs"
        else
            echo "  (no xray logs yet)"
        fi
    else
        echo "  (journalctl unavailable)"
    fi
}

main() {
    parse_args "$@"
    case "$ACTION" in
        help)
            usage
            exit 0
            ;;
        status)
            ensure_systemd
            perform_status
            exit 0
            ;;
        uninstall)
            check_root
            perform_uninstall
            exit 0
            ;;
        restart)
            check_root
            perform_restart
            exit 0
            ;;
    esac

    check_root
    detect_arch
    detect_os
    ensure_systemd
    install_dependencies

    case "$ACTION" in
        install)
            perform_install
            ;;
        upgrade)
            perform_upgrade
            ;;
        *)
            log_error "Unknown action: $ACTION"
            usage
            exit 1
            ;;
    esac
}

main "$@"
