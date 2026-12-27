#!/usr/bin/env bats

ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME}")/../.." && pwd)"

# grep -q ends at its first match. An echo that still writes then dies of SIGPIPE, and
# under pipefail the check fails although the text is there, once in a thousand runs
# (CORE-73).
@test "no script with pipefail pipes a variable into grep -q" {
  local files bad
  # no git: the unit-test container has the tree without its repository
  files="$(cd "${ROOT}" && {
    grep -rlE pipefail --exclude=grep-pipes.bats script test
    grep -rlE pipefail --include='*.sh' --exclude-dir={.git,vendor,node_modules,.worktrees,script,test} .
  })"
  [[ "$(wc -l <<<"${files}")" -gt 100 ]]
  bad="$(cd "${ROOT}" && grep -nE "(echo|printf '%s(\\\\n)?') \"\\$\{?[A-Za-z_0-9]+\}?\" *\| *e?grep -[A-Za-z]*q" ${files} || true)"
  if [[ -n "${bad}" ]]; then
    echo "write grep -q ... <<<\"\${var}\" instead:"
    echo "${bad}"
    return 1
  fi
}
