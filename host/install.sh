#!/usr/bin/env bash
# Install (or update) the storage-monitor host collector.
#
#   sudo ./host/install.sh /path/to/collector.env
#
# collector.env sets STORAGE_MONITOR_URL and MOUNTS (see collector.env.example).
# The bearer token is read from stdin the first time, or kept if
# /etc/storage-monitor/token already exists:
#
#   printf '%s' "$TOKEN" | sudo ./host/install.sh collector.env
#
# To rotate the token, delete /etc/storage-monitor/token and run this again.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ENV_FILE="${1:?usage: sudo $0 /path/to/collector.env}"

[ "$(id -u)" -eq 0 ] || { echo "run with sudo" >&2; exit 1; }
[ -f "$ENV_FILE" ] || { echo "$ENV_FILE: not found" >&2; exit 1; }
command -v python3 >/dev/null || { echo "python3 is required" >&2; exit 1; }
[ -x /usr/sbin/smartctl ] || { echo "installing smartmontools"; apt-get install -y smartmontools; }

install -d -m 0755 /etc/storage-monitor /usr/local/lib/storage-monitor
install -m 0644 "$ENV_FILE" /etc/storage-monitor/collector.env
if [ ! -s /etc/storage-monitor/token ]; then
  if [ -t 0 ]; then
    echo "no token: pipe it in (see the header of this script)" >&2; exit 1
  fi
  umask 077
  tr -d '\r\n' > /etc/storage-monitor/token
  [ "$(wc -c < /etc/storage-monitor/token)" -ge 32 ] || { rm -f /etc/storage-monitor/token; echo "token too short" >&2; exit 1; }
fi
chown root:root /etc/storage-monitor/token
chmod 0600 /etc/storage-monitor/token

install -m 0755 "$HERE/storage-monitor-collect.py" /usr/local/lib/storage-monitor/storage-monitor-collect.py
install -m 0644 "$HERE/storage-monitor-collect.service" /etc/systemd/system/storage-monitor-collect.service

systemctl daemon-reload
systemctl enable storage-monitor-collect.service
systemctl restart storage-monitor-collect.service
sleep 2
systemctl --no-pager --lines=5 status storage-monitor-collect.service || true
