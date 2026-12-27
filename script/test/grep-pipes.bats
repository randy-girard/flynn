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

# The output of a command is the same (EDGE-50): suite.sh took an app for missing when
# grep -q closed the pipe before awk had written it all. A script that suite.sh sends to a
# node is part of it, so this looks at every line but comments, and at the scripts without
# an ending (build-flynn, the installers) too.
@test "no script under script/ pipes a command into grep -q" {
  local bad
  bad="$(cd "${ROOT}" && grep -rnIE --exclude='*.bats' --exclude='*.md' --exclude='*.go' '(^|[^|])\|[[:space:]]*[ef]?grep[[:space:]]+(-[A-Za-z]+[[:space:]]+)*-[A-Za-z]*q' script \
    | grep -vE '^[^:]+:[0-9]+:[[:space:]]*#' || true)"
  if [[ -n "${bad}" ]]; then
    echo "write grep -q ... <<<\"\$(command)\" instead:"
    echo "${bad}"
    return 1
  fi
}
