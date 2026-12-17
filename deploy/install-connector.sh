#!/usr/bin/env bash
# Install the Waystation Connector on a machine you want to control.
#
# Supported: Linux and macOS. Windows users: use deploy/install-connector.ps1.
#
# Usage:
#   sudo ./deploy/install-connector.sh --server http://127.0.0.1:8080 --pair-code ABC123
#   ./deploy/install-connector.sh --binary ./bin/waystation-connector --server ... --pair-code ...
#   ./deploy/install-connector.sh --download --server https://aw.example.com --pair-code ...
#
# The script installs the binary, pairs this machine with the server, and
# installs a service (systemd user/system unit on Linux, launchd agent on macOS).
# Without --system it uses a user-level service; --system (Linux root) uses a
# system unit and /var/lib/waystation-connector.
set -euo pipefail

SERVER=""
PAIR_CODE=""
BINARY=""
SYSTEM=0
NO_PAIR=0
NO_SERVICE=0
DOWNLOAD=0
VERSION="${WAYSTATION_VERSION:-latest}"
REPO="${WAYSTATION_REPO:-wkcaeser/agents-waystation}"
while [ $# -gt 0 ]; do
  case "$1" in
    --server) SERVER="$2"; shift 2 ;;
    --pair-code) PAIR_CODE="$2"; shift 2 ;;
    --binary) BINARY="$2"; shift 2 ;;
    --system) SYSTEM=1; shift ;;
    --no-pair) NO_PAIR=1; shift ;;
    --no-service) NO_SERVICE=1; shift ;;
    --download) DOWNLOAD=1; shift ;;
    --version) VERSION="$2"; shift 2 ;;
    -h|--help) sed -n '2,16p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
[ -n "$SERVER" ] || { echo "--server is required" >&2; exit 2; }
if [ "$NO_PAIR" -eq 0 ] && [ -z "$PAIR_CODE" ]; then
  echo "--pair-code is required unless --no-pair is used" >&2
  exit 2
fi

OS="$(uname -s)"
case "$OS" in
  Linux) PLATFORM=linux ;;
  Darwin) PLATFORM=darwin ;;
  *) echo "unsupported OS: $OS (use deploy/install-connector.ps1 on Windows)" >&2; exit 2 ;;
esac
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  arm64|aarch64) ARCH=arm64 ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 2 ;;
esac
if [ "$SYSTEM" -eq 1 ] && [ "$PLATFORM" != "linux" ]; then
  echo "--system is only supported on Linux" >&2
  exit 2
fi
root=0
[ "$(id -u)" -eq 0 ] && root=1
if [ "$SYSTEM" -eq 1 ] && [ "$root" -ne 1 ]; then
  echo "--system requires root" >&2
  exit 2
fi

ROOT="$(cd "$(dirname "$0")/.." && pwd)"

# 1. Resolve a connector binary: --binary, checkout build, or release download.
if [ -z "$BINARY" ]; then
  for candidate in "$ROOT/bin/waystation-connector" "./bin/waystation-connector"; do
    if [ -x "$candidate" ]; then BINARY="$candidate"; break; fi
  done
fi
if [ -z "$BINARY" ] && [ "$DOWNLOAD" -eq 0 ] && command -v go >/dev/null 2>&1 && \
   [ -f "$ROOT/src/services/connector/cmd/waystation-connector/main.go" ]; then
  echo "[install] building connector from source"
  mkdir -p /tmp/waystation-install
  ( cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -o /tmp/waystation-install/waystation-connector ./src/services/connector/cmd/waystation-connector )
  BINARY=/tmp/waystation-install/waystation-connector
fi
if [ -z "$BINARY" ] || [ ! -f "$BINARY" ]; then
  asset="${PLATFORM}-${ARCH}_waystation-connector"
  if [ "$VERSION" = "latest" ]; then
    url="https://github.com/${REPO}/releases/latest/download/${asset}"
  else
    url="https://github.com/${REPO}/releases/download/v${VERSION#v}/${asset}"
  fi
  echo "[install] downloading $url"
  mkdir -p /tmp/waystation-install
  curl -fL --retry 3 -o /tmp/waystation-install/waystation-connector "$url"
  BINARY=/tmp/waystation-install/waystation-connector
fi
if [ ! -x "$BINARY" ]; then
  chmod +x "$BINARY" 2>/dev/null || true
fi

# 2. Install into PATH.
if [ "$root" -eq 1 ]; then
  install_dir=/usr/local/bin
else
  install_dir="$HOME/.local/bin"
fi
mkdir -p "$install_dir"
install -m 0755 "$BINARY" "$install_dir/waystation-connector"
CONNECTOR="$install_dir/waystation-connector"
echo "[install] connector: $CONNECTOR"

# 3. Pair and persist the server URL in the state directory.
if [ "$PLATFORM" = "linux" ] && [ "$SYSTEM" -eq 1 ]; then
  state_dir=/var/lib/waystation-connector
else
  state_dir="$HOME/.waystation/connector"
fi
mkdir -p "$state_dir"
chmod 700 "$state_dir"
if [ "$NO_PAIR" -eq 0 ]; then
  echo "[install] pairing with $SERVER"
  "$CONNECTOR" pair --server "$SERVER" --pair-code "$PAIR_CODE" --state-dir "$state_dir"
else
  echo "[install] skipping pairing (--no-pair); state dir: $state_dir"
fi

# 4. Install and start the service.
if [ "$NO_SERVICE" -eq 1 ]; then
  echo "[install] skipping service (--no-service); run manually:"
  echo "  $CONNECTOR run --state-dir $state_dir"
elif [ "$PLATFORM" = "linux" ]; then
  if command -v systemctl >/dev/null 2>&1; then
    service_args=(service install --state-dir "$state_dir" --now)
    [ "$SYSTEM" -eq 1 ] && service_args+=(--system)
    "$CONNECTOR" "${service_args[@]}"
  else
    echo "[install] systemctl not found; run manually: $CONNECTOR run --state-dir $state_dir"
  fi
else
  # macOS: a user LaunchAgent. Pairing already persisted the server URL.
  agent_name="com.wkcaeser.waystation.connector"
  plist="$HOME/Library/LaunchAgents/${agent_name}.plist"
  log_dir="$HOME/Library/Logs/Waystation"
  mkdir -p "$HOME/Library/LaunchAgents" "$log_dir"
  cat > "$plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>${agent_name}</string>
  <key>ProgramArguments</key>
  <array>
    <string>${CONNECTOR}</string>
    <string>run</string>
    <string>--state-dir</string>
    <string>${state_dir}</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>${log_dir}/connector.log</string>
  <key>StandardErrorPath</key><string>${log_dir}/connector.err.log</string>
</dict>
</plist>
PLIST
  launchctl bootout "gui/$(id -u)/${agent_name}" >/dev/null 2>&1 || true
  launchctl bootstrap "gui/$(id -u)" "$plist"
  launchctl kickstart -k "gui/$(id -u)/${agent_name}" >/dev/null 2>&1 || true
  echo "[install] launchd agent: $plist"
fi

echo "[install] done. Check with: $CONNECTOR status --state-dir $state_dir --online"
