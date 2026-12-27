#!/bin/bash
# Run on a cluster node as root. /var/log/flynn is a synced folder of the VM: after a
# reboot flynn-host must not open its log there before the folder is mounted, or the log
# is hidden below the mount. Only an order and a wish: a node whose shared folder is
# broken still starts flynn-host.
set -euo pipefail
dir="${SYSTEMD_DIR:-/etc/systemd/system}/flynn-host.service.d"
conf="${dir}/vagrant-log.conf"
want='[Unit]
After=var-log-flynn.mount
Wants=var-log-flynn.mount'
[[ "$(cat "${conf}" 2>/dev/null || true)" == "${want}" ]] && exit 0
mkdir -p "${dir}"
printf '%s\n' "${want}" >"${conf}"
systemctl daemon-reload
