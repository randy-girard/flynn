#!/bin/bash
# run_as_root_on in script/vagrant/vagrant.sh with a stubbed vagrant. Does not
# boot a VM.
#
# Right after `vagrant up` a single `vagrant status` can fail (VirtualBox busy,
# the machine lock), and machine_state then says "unknown". A chaos
# node-reboot round ran the next command on that node and the whole run
# aborted with "dev-node3 is not running (unknown)" although the VM was
# running (EDGE-102). machine_state must ask again a few times before it
# gives up on an unknown state, and run_as_root_on print vagrant's own error when
# it does. A clear answer (poweroff) still fails at once.
#
# The others that ask are the same: a reload said "skipping dev-node3 (unknown)",
# restarted the other nodes and ended with exit 0, and an update leaves out a node
# that it does not see as running.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
script="${ROOT}/script/vagrant/vagrant.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
fail=0

fn="$(sed -n '/^run_as_root_on() {/,/^}/p' "${script}")"
[[ -n "${fn}" ]] || { echo "vagrant-status-retry: ${script} must define run_as_root_on()" >&2; exit 1; }

# run <name> <answers>: answers is a space list, one per `vagrant status`
# call: "fail" (exit 1 with an error), "empty" (no state line), or a state.
run() {
  local name="$1" answers="$2"
  : > "${tmp}/${name}.calls"
  set +e
  ANSWERS="${answers}" CALLS="${tmp}/${name}.calls" bash -c '
set -euo pipefail
source "$1"
eval "$2"
need_vagrant() { :; }
sleep() { echo "sleep $1" >> "${CALLS}"; }
vagrant() {
  case "$1" in
    status)
      local n answer
      n=$(grep -c "^status" "${CALLS}" || true)
      echo "status" >> "${CALLS}"
      read -r -a a <<< "${ANSWERS}"
      answer="${a[$n]:-${a[${#a[@]}-1]}}"
      case "${answer}" in
        fail) echo "The machine index which stores all required information about running Vagrant environments is locked" >&2; return 1 ;;
        empty) return 0 ;;
        *) echo "1700000000,dev-node3,state,${answer}" ;;
      esac
      ;;
    ssh) echo "ssh $2" >> "${CALLS}"; echo "ran on $2" ;;
  esac
}
run_as_root_on dev-node3 "true"
' _ "${ROOT}/script/vagrant/lib/common.sh" "${fn}" > "${tmp}/${name}.out" 2>&1
  echo $? > "${tmp}/${name}.st"
  set -e
}
check() {
  local name="$1" what="$2"
  shift 2
  if ! "$@"; then
    echo "vagrant-status-retry ${name}: ${what}" >&2
    cat "${tmp}/${name}.out" "${tmp}/${name}.calls" >&2
    fail=1
  fi
}

run once "fail running"
check once "one failed vagrant status must not stop run_as_root_on" [ "$(cat "${tmp}/once.st")" -eq 0 ]
check once "the command must run after the retry" grep -q '^ssh dev-node3$' "${tmp}/once.calls"
check once "the retry must wait briefly" grep -q '^sleep ' "${tmp}/once.calls"

run twice "empty fail running"
check twice "two bad answers must still be retried" [ "$(cat "${tmp}/twice.st")" -eq 0 ]

run never "fail"
check never "a status that keeps failing must fail" [ "$(cat "${tmp}/never.st")" -ne 0 ]
check never "it must not run the command" bash -c '! grep -q "^ssh" "$1"' _ "${tmp}/never.calls"
check never "it must ask a bounded number of times (3-6)" bash -c 'n=$(grep -c "^status" "$1"); [ "$n" -ge 3 ] && [ "$n" -le 6 ]' _ "${tmp}/never.calls"
check never "it must say the node is not running" grep -Fq "dev-node3 is not running (unknown)" "${tmp}/never.out"
check never "it must print vagrant's own error" grep -Fq "machine index which stores all required information" "${tmp}/never.out"

run off "poweroff running"
check off "a clear poweroff must fail at once" [ "$(cat "${tmp}/off.st")" -ne 0 ]
check off "poweroff must not be retried" [ "$(grep -c '^status' "${tmp}/off.calls")" -eq 1 ]
check off "poweroff must be reported" grep -Fq "dev-node3 is not running (poweroff)" "${tmp}/off.out"

run up "running"
check up "a running node must run the command with one status call" [ "$(grep -c '^status' "${tmp}/up.calls")" -eq 1 ]

# nodes <name> <answers> <command>: the functions that list or reload nodes 1 to 3.
# The answers are those for dev-node3; the others are always running.
nodes() {
  local name="$1" answers="$2" cmd="$3"
  : > "${tmp}/${name}.calls"
  set +e
  ANSWERS="${answers}" CALLS="${tmp}/${name}.calls" bash -c '
set -euo pipefail
source "$1/common.sh"; source "$1/lifecycle.sh"; source "$1/cluster.sh"
FLYNN_VAGRANT_NODE_PREFIX=dev-node FLYNN_VAGRANT_BUILDER=dev-builder FLYNN_VAGRANT_EMPTY_HINT=setup
NODE_MEMORY=1 NODE_CPUS=1 BUILDER_MEMORY=1 BUILDER_CPUS=1
need_vagrant() { :; }
flynn_vagrant_pin_nodes() { :; }
flynn_vagrant_define_named_nodes() { :; }
flynn_vagrant_get_nodes() { echo 3; }
flynn_vagrant_list_machines() { printf "%s\n" dev-builder dev-node1 dev-node2 dev-node3; }
sleep() { :; }
vagrant() {
  local last="${@: -1}" n answer a
  if [[ "$1" != status ]]; then
    echo "$1 ${last}" >> "${CALLS}"
    return
  fi
  answer=running
  if [[ "${last}" == dev-node3 ]]; then
    n=$(grep -c "^status" "${CALLS}" || true)
    echo "status" >> "${CALLS}"
    read -r -a a <<< "${ANSWERS}"
    answer="${a[$n]:-${a[${#a[@]}-1]}}"
  fi
  [[ "${answer}" != fail ]] || return 1
  echo "1700000000,${last},state,${answer}"
}
eval "$2"
' _ "${ROOT}/script/vagrant/lib" "${cmd}" > "${tmp}/${name}.out" 2>&1
  echo $? > "${tmp}/${name}.st"
  set -e
}

nodes reload "fail running" flynn_vagrant_reload
check reload "one failed vagrant status must not leave out a node" grep -q '^reload dev-node3$' "${tmp}/reload.calls"
check reload "it must succeed" [ "$(cat "${tmp}/reload.st")" -eq 0 ]
nodes lost "fail" flynn_vagrant_reload
check lost "a node whose state stays unknown must fail the reload" [ "$(cat "${tmp}/lost.st")" -ne 0 ]
check lost "it must name the node" grep -Fq "dev-node3" "${tmp}/lost.out"
check lost "it must not restart half of the nodes" bash -c '! grep -q "^reload" "$1"' _ "${tmp}/lost.calls"
nodes gone "not_created" flynn_vagrant_reload
check gone "a node that does not exist is left out" [ "$(cat "${tmp}/gone.st")" -eq 0 ]
check gone "the others are reloaded" [ "$(grep -c '^reload' "${tmp}/gone.calls")" -eq 3 ]
nodes list "fail running" flynn_vagrant_running_cluster_nodes
check list "one failed vagrant status must not hide a running node" grep -qx "dev-node3" "${tmp}/list.out"

if [[ "${fail}" -ne 0 ]]; then
  exit 1
fi
echo "vagrant-status-retry: ok"
