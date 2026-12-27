#!/usr/bin/env bats

ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME}")/../.." && pwd)"

# The release scripts run with set -eo pipefail: one status query without an answer must
# not end them (EDGE-50).
@test "sync_cloudfront goes on after a failed status query" {
  grep -oP 'a\w' <<<"ab" >/dev/null 2>&1 || skip "needs GNU grep"
  run bash -c '
    set -eo pipefail
    source "$1/script/lib/aws.sh"
    info() { echo "info: $*"; }
    fail() { echo "fail: $*"; exit 1; }
    sleep() { :; }
    n="$(mktemp)"
    s3cmd() {
      if [[ "$1" == "sync" ]]; then echo "s3cmd cfinvalinfo cf://A/B"; return; fi
      echo x >>"${n}"
      [[ "$(wc -l <"${n}")" -gt 1 ]] || return 1
      echo "Status   Completed"
    }
    sync_cloudfront src/ s3://bucket/
  ' _ "${ROOT}"
  echo "${output}"
  [[ "${status}" -eq 0 ]]
  [[ "${output}" == *"invalidation complete"* ]]
}
