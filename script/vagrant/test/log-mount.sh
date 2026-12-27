#!/bin/bash
# After a reboot flynn-host opened its log below /var/log/flynn before the synced folder
# was mounted there, and nobody could read it (CORE-25-F1-F3-F4-F1-F1).
set -euo pipefail
guest="$(cd "$(dirname "${BASH_SOURCE[0]}")/../guest" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
fail() { echo "log-mount: $*" >&2; exit 1; }

mkdir "${tmp}/bin"
printf '#!/bin/bash\necho "$*" >>"%s/calls"\n' "${tmp}" >"${tmp}/bin/systemctl"
chmod +x "${tmp}/bin/systemctl"
touch "${tmp}/calls"
run() { PATH="${tmp}/bin:${PATH}" SYSTEMD_DIR="${tmp}/system" bash "${guest}/log-mount.sh"; }

run || fail "it fails"
conf="${tmp}/system/flynn-host.service.d/vagrant-log.conf"
grep -qx '\[Unit\]' "${conf}" || fail "no [Unit] in ${conf}"
grep -qx 'After=var-log-flynn.mount' "${conf}" || fail "flynn-host does not wait for the mount"
grep -qx 'Wants=var-log-flynn.mount' "${conf}" || fail "flynn-host does not ask for the mount"
if grep -q '^Requires' "${conf}"; then fail "a node whose shared folder is broken must still start flynn-host"; fi
[[ "$(cat "${tmp}/calls")" == "daemon-reload" ]] || fail "systemd is not told: $(cat "${tmp}/calls")"
run || fail "a second run fails"
[[ "$(cat "${tmp}/calls")" == "daemon-reload" ]] || fail "a second run changes something: $(cat "${tmp}/calls")"

for s in init-node.sh start-node.sh; do
  at="$(grep -n 'log-mount.sh' "${guest}/${s}" | head -1 | cut -d: -f1)"
  start="$(grep -nE '^systemctl (re)?start flynn-host' "${guest}/${s}" | head -1 | cut -d: -f1)"
  [[ -n "${at}" && -n "${start}" && "${at}" -lt "${start}" ]] || fail "${s} must run log-mount.sh before it starts flynn-host"
done
echo "ok flynn-host starts after its log folder is mounted"
