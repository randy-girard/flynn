#!/usr/bin/env bats

load "helper"

@test "install scripts require Ubuntu 24.04 only" {
  for f in \
    "${ROOT}/script/install-flynn" \
    "${ROOT}/script/install-flynn.tmpl" \
    "${ROOT}/script/install-flynn-release"
  do
    grep -q 'Ubuntu 24.04' "${f}"
    if grep -E '16\.04|18\.04|is_ubuntu_xenial|is_ubuntu_bionic' "${f}"; then
      echo "${f} must not accept Ubuntu 16.04 or 18.04" >&2
      return 1
    fi
  done
  if grep -q xenial "${ROOT}/script/configure-docker"; then
    echo "configure-docker must not special-case xenial/upstart" >&2
    return 1
  fi
  grep -q 'systemctl restart docker' "${ROOT}/script/configure-docker"
}

@test "install scripts lock public ingress to 22/80/443 and rotate Flynn logs" {
  for f in \
    "${ROOT}/script/install-flynn" \
    "${ROOT}/script/install-flynn.tmpl" \
    "${ROOT}/script/install-flynn-release"
  do
    grep -q 'ufw allow "${port}/tcp"' "${f}"
    grep -q 'ufw default deny incoming' "${f}"
    grep -q 'copytruncate' "${f}"
    grep -q '/etc/logrotate.d' "${f}"
    grep -q -- '--no-firewall' "${f}"
    grep -q -- '--no-logrotate' "${f}"
  done
}

@test "legacy GitHub installer verifies checksums.sha512 like install-flynn-release" {
  grep -q 'checksums.sha512' "${ROOT}/script/install-flynn.tmpl"
  grep -q 'sha512sum --check' "${ROOT}/script/install-flynn.tmpl"
  grep -q 'github_download_checksums' "${ROOT}/script/install-flynn-release"
  grep -q 'checksums.sha512' "${ROOT}/script/install-flynn-release"
}

@test "install --clean unmounts overlay and squashfs under /var/lib/flynn" {
  for f in \
    "${ROOT}/script/install-flynn" \
    "${ROOT}/script/install-flynn.tmpl" \
    "${ROOT}/script/install-flynn-release"
  do
    grep -q 'unmount_under_flynn' "${f}"
    grep -q '/var/lib/flynn' "${f}"
  done
}

@test "install --clean says that the secrets key of the host goes too" {
  local key="${BATS_TEST_TMPDIR}/secrets-key"
  for f in \
    "${ROOT}/script/install-flynn" \
    "${ROOT}/script/install-flynn.tmpl" \
    "${ROOT}/script/install-flynn-release"
  do
    rm -f "${key}"*
    eval "$(sed -n '/^secrets_key_note() {/,/^}/p' "${f}")"
    warn() { echo "$*"; }

    run secrets_key_note "${key}"
    [ "${status}" -eq 0 ]
    [ -z "${output}" ]

    echo "the key" >"${key}"
    run secrets_key_note "${key}"
    [ "${status}" -eq 0 ]
    [[ "${output}" == *"${key}"* ]]
    [[ "${output}" == *"flynn-host secrets:export-key --file="* ]]
    [[ "${output}" != *"the key" ]]

    # A key of another cluster that the host keeps.
    mv "${key}" "${key}.old-0123"
    run secrets_key_note "${key}"
    [[ "${output}" == *"${key}.old-0123"* ]]

    # Before the question, and so before anything is stopped or deleted.
    run sed -n '/^do_remove() {/,/^}/p' "${f}"
    [[ "${output%%assume_yes; then*}" == *"secrets_key_note /etc/flynn/secrets-key"* ]]
    unset -f secrets_key_note
  done
}

# The daemon keeps the key in memory for the controller's jobs. It stayed there until the next
# reboot, although the installer says that the key is deleted (seen 2026-12-28).
@test "a clean install deletes the secrets key in memory too" {
  for f in \
    "${ROOT}/script/install-flynn" \
    "${ROOT}/script/install-flynn.tmpl" \
    "${ROOT}/script/install-flynn-release"
  do
    run bash -c "sed -n '/^do_remove() {/,/^}/p' '${f}' | sed -n '/^  .*rm -rf /,/flynn-host.service/p'"
    [[ "${output}" == *"/etc/flynn "* ]]
    [[ "${output}" == *"/run/flynn-secrets "* ]]
    # flynn-host mounts it where /run is on a disk, and rm cannot delete a mount point.
    awk_program="$(sed -n '/^unmount_under_flynn() {/,/^}/p' "${f}" | sed -n "s/.*awk '\\(.*\\)' \\/proc\\/mounts.*/\\1/p")"
    run awk "${awk_program}" <<'MOUNTS'
proc /proc proc rw 0 0
overlay /var/lib/flynn/image/x overlay rw 0 0
tmpfs /run/flynn-secrets tmpfs rw 0 0
tmpfs /run/flynn-secrets-of-another tmpfs rw 0 0
tmpfs /var/lib/flynn-other tmpfs rw 0 0
MOUNTS
    [ "${output}" = "$(printf '/var/lib/flynn/image/x\n/run/flynn-secrets')" ]
  done
}
