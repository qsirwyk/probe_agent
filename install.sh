#!/usr/bin/env bash
# probe-agent 一键安装 / 升级 / 卸载（VPS 探针 agent，https://github.com/qsirwyk/probe_agent）
#
#   安装：curl -fsSL https://raw.githubusercontent.com/qsirwyk/probe_agent/main/install.sh | sudo bash -s -- <注册key>
#   升级：重新执行同一条命令（不带 key 也行，沿用已有配置）
#   卸载：curl -fsSL https://raw.githubusercontent.com/qsirwyk/probe_agent/main/install.sh | sudo bash -s -- uninstall
#
# 参数：<key> 注册 key（pre_ 开头，所有服务器共用，自动登记这台机器）或服务器专用 key（prb_ 开头）
#       --server URL  上报服务端，默认 https://api.vxnote.com
#
# 二进制从 GitHub Release 下载（校验 SHA256SUMS）；装好后 agent 会自己从 GitHub 检查新版本，验签通过才替换。
set -euo pipefail

REPO=qsirwyk/probe_agent
SERVER_URL=https://api.vxnote.com
DIR=/opt/probe-agent
BIN=$DIR/probe-agent
CONF=/etc/probe-agent.yaml
UNIT=/etc/systemd/system/probe-agent.service
RUN_USER=probe-agent

KEY=""
while [ $# -gt 0 ]; do
  case "$1" in
    --server) SERVER_URL="${2%/}"; shift 2 ;;
    --server=*) SERVER_URL="${1#--server=}"; SERVER_URL="${SERVER_URL%/}"; shift ;;
    *) KEY="$1"; shift ;;
  esac
done

if [ "$(id -u)" -ne 0 ]; then
  echo "请用 root 运行（加 sudo）" >&2
  exit 1
fi
if ! command -v systemctl >/dev/null 2>&1; then
  echo "需要 systemd" >&2
  exit 1
fi

if [ "$KEY" = "uninstall" ]; then
  systemctl disable --now probe-agent 2>/dev/null || true
  rm -rf "$DIR" /usr/local/bin/probe-agent "$CONF" "$UNIT"
  systemctl daemon-reload
  userdel "$RUN_USER" 2>/dev/null || true
  echo "已卸载 probe-agent"
  exit 0
fi

# 不带 key 时沿用已有配置（升级）
if [ -z "$KEY" ] && [ -f "$CONF" ]; then
  KEY="$(awk -F': *' '$1=="key"{print $2}' "$CONF" | tr -d '[:space:]')"
  OLD_SERVER="$(awk -F': *' '$1=="server"{print $2}' "$CONF" | tr -d '[:space:]')"
  [ -n "$OLD_SERVER" ] && SERVER_URL="$OLD_SERVER"
fi
if [[ ! "$KEY" =~ ^(pre|prb)_[A-Za-z0-9]{40}$ ]]; then
  echo "用法：bash install.sh <注册key> [--server URL]（注册 key 在 ERP 工具系统 - VPS 探针「安装新服务器」里）" >&2
  exit 1
fi

case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "不支持的架构：$(uname -m)" >&2; exit 1 ;;
esac

# 1. 从 GitHub Release 下载最新版并校验
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
BASE="https://github.com/$REPO/releases/latest/download"
echo "下载 probe-agent ($ARCH)..."
curl -fsSL -o "$TMP/probe-agent-linux-$ARCH" "$BASE/probe-agent-linux-$ARCH"
curl -fsSL -o "$TMP/SHA256SUMS" "$BASE/SHA256SUMS"
(cd "$TMP" && grep " probe-agent-linux-$ARCH\$" SHA256SUMS | sha256sum -c --status) || { echo "SHA256 校验失败" >&2; exit 1; }
echo "版本：$(chmod +x "$TMP/probe-agent-linux-$ARCH" && "$TMP/probe-agent-linux-$ARCH" -v)"

# 2. 注册 key：在服务端登记这台机器，换取它的专用 key（同一台机器重装会认出来，复用原记录）
AGENT_KEY="$KEY"
if [[ "$KEY" == pre_* ]]; then
  MID="$(cat /etc/machine-id 2>/dev/null || cat /var/lib/dbus/machine-id 2>/dev/null || true)"
  IFACE="$(ip route show default 2>/dev/null | awk '{print $5; exit}' || true)"
  MAC="$( [ -n "$IFACE" ] && cat "/sys/class/net/$IFACE/address" 2>/dev/null || true)"
  MACHINE="$(printf '%s-%s' "$MID" "$MAC" | tr -cd 'A-Za-z0-9:-')"
  if [ ${#MACHINE} -lt 8 ]; then
    MACHINE="host-$(hostname | tr -cd 'A-Za-z0-9.-')"
  fi
  HOST="$(hostname | tr -cd 'A-Za-z0-9._-')"
  RESP="$(curl -sS -X POST -H "X-Probe-Enroll-Key: $KEY" -H 'Content-Type: application/json' -H 'Accept: application/json' \
    -d "{\"machine_id\":\"$MACHINE\",\"hostname\":\"$HOST\"}" "$SERVER_URL/api/probe/v1/enroll")"
  AGENT_KEY="$(printf '%s' "$RESP" | grep -o '"key":"prb_[A-Za-z0-9]*"' | cut -d'"' -f4 || true)"
  if [ -z "$AGENT_KEY" ]; then
    echo "登记失败：$(printf '%s' "$RESP" | head -c 300)" >&2
    exit 1
  fi
  SERVER_ID="$(printf '%s' "$RESP" | grep -o '"server_id":[0-9]*' | cut -d: -f2 || true)"
  if printf '%s' "$RESP" | grep -q '"created":true'; then
    echo "已在面板登记新服务器（#$SERVER_ID，名称 $HOST，可在面板上改名、填到期和流量配额）"
  else
    echo "面板里已有这台机器（#$SERVER_ID），已换发新 key"
  fi
fi

# 3. 专用的无登录系统用户；程序目录归它所有，自动更新时才能替换自己
if ! id "$RUN_USER" >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin "$RUN_USER" 2>/dev/null \
    || useradd -r -M -s /sbin/nologin "$RUN_USER"
fi
systemctl stop probe-agent 2>/dev/null || true
rm -f /usr/local/bin/probe-agent  # v0.2.0 及以前装在这里
install -d -m 0755 -o "$RUN_USER" "$DIR"
install -m 0755 -o "$RUN_USER" "$TMP/probe-agent-linux-$ARCH" "$BIN"

umask 077
printf '%s\n' \
  "# probe-agent 配置" \
  "server: $SERVER_URL" \
  "key: $AGENT_KEY" \
  "# 上报间隔（秒），服务端响应里也会下发" \
  "interval: 5" \
  "# 自动更新：从 GitHub Release 下载，验签通过才替换" \
  "auto_update: true" > "$CONF"
chown "$RUN_USER" "$CONF"
chmod 600 "$CONF"

# 采集只需读 /proc，不需要 root；ICMP 延迟测试只额外给 CAP_NET_RAW
umask 022
printf '%s\n' \
  "[Unit]" \
  "Description=VPS probe agent" \
  "After=network-online.target" \
  "Wants=network-online.target" \
  "" \
  "[Service]" \
  "User=$RUN_USER" \
  "ExecStart=$BIN -c $CONF" \
  "Restart=always" \
  "RestartSec=5" \
  "AmbientCapabilities=CAP_NET_RAW" \
  "CapabilityBoundingSet=CAP_NET_RAW" \
  "NoNewPrivileges=yes" \
  "" \
  "[Install]" \
  "WantedBy=multi-user.target" > "$UNIT"

systemctl daemon-reload
systemctl enable probe-agent >/dev/null 2>&1
systemctl restart probe-agent
sleep 2
if systemctl is-active --quiet probe-agent; then
  echo "probe-agent 已运行，几秒后可以在面板上看到这台服务器"
else
  echo "probe-agent 启动失败，查看日志：journalctl -u probe-agent -n 50" >&2
  exit 1
fi
