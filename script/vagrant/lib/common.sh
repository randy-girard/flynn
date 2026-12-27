#!/bin/bash
# shellcheck disable=SC2034 # the scripts that source this file read the variables
# Shared paths and Vagrant helpers for the laptop loop and smoke.
# Runtime state stays isolated; this file is only code.

if [[ -z "${FLYNN_VAGRANT_LIB_DIR:-}" ]]; then
  FLYNN_VAGRANT_LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi
FLYNN_VAGRANT_DIR="$(cd "${FLYNN_VAGRANT_LIB_DIR}/.." && pwd)"
if [[ -z "${FLYNN_ROOT:-}" ]]; then
  FLYNN_ROOT="$(cd "${FLYNN_VAGRANT_DIR}/../.." && pwd)"
fi
ROOT="${FLYNN_ROOT}"
SRC="/root/go/src/github.com/flynn/flynn"
FLYNN_VAGRANT_GUEST="${FLYNN_VAGRANT_DIR}/guest"
FLYNN_VAGRANT_HOST="${FLYNN_VAGRANT_DIR}/host"

need_vagrant() {
  command -v vagrant >/dev/null 2>&1 || {
    echo "vagrant is not installed" >&2
    exit 1
  }
}

# machine_state is running, poweroff, saved, not_created, or unknown.
# Each env has its own VAGRANT_DOTFILE_PATH, so smoke and the laptop loop
# never count each other's machines. One `vagrant status` can fail right after
# `vagrant up` (VirtualBox busy, the machine lock), so an unknown state is asked
# again: VAGRANT_STATUS_TRIES times in all (default 4), 3 s apart.
machine_state() {
  local m="$1"
  local line try tries="${VAGRANT_STATUS_TRIES:-4}"
  for ((try = 1; try <= tries; try++)); do
    [[ "${try}" -eq 1 ]] || sleep 3
    line="$(vagrant status --machine-readable "${m}" 2>/dev/null | awk -F, -v m="${m}" '$2==m && $3=="state" && !seen {print $4; seen=1}')" || true
    if [[ -n "${line}" && "${line}" != unknown ]]; then
      echo "${line}"
      return
    fi
  done
  echo "unknown"
}
