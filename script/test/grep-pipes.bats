#!/usr/bin/env bats

ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME}")/../.." && pwd)"

# grep -q ends at its first match. An echo that still writes then dies of SIGPIPE, and
# under pipefail the check fails although the text is there, once in a thousand runs
# (CORE-73).
@test "no script with pipefail pipes a variable into grep -q" {
  local files bad
  files="$(cd "${ROOT}" && git grep -lE 'pipefail' -- '*.sh' script test | grep -v 'grep-pipes.bats')"
  bad="$(cd "${ROOT}" && grep -nE "(echo|printf '%s(\\\\n)?') \"\\$\{?[A-Za-z_0-9]+\}?\" *\| *e?grep -[A-Za-z]*q" ${files} || true)"
  if [[ -n "${bad}" ]]; then
    echo "write grep -q ... <<<\"\${var}\" instead:"
    echo "${bad}"
    return 1
  fi
}
