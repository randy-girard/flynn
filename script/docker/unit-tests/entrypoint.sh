#!/bin/bash
# Runs inside the flynn-unit-tests container. Starts local services and
# executes the unit test suite against the mounted source tree.
set -eo pipefail

export PATH="/usr/local/go/bin:${PATH}"
export GOFLAGS="${GOFLAGS:--mod=vendor -buildvcs=false}"
case " ${GOFLAGS} " in
  *" -buildvcs="*) ;;
  *) export GOFLAGS="${GOFLAGS} -buildvcs=false" ;;
esac
export PGHOST="${PGHOST:-/var/run/postgresql}"
export PGSSLMODE="${PGSSLMODE:-disable}"
export FLYNN_TEST_IN_CONTAINER=1
export FLYNN_SKIP_UPDATE_CHECK="${FLYNN_SKIP_UPDATE_CHECK:-1}"

cd /src
# shellcheck source=/dev/null
source /src/script/lib/git-safe-dir.sh
flynn_git_safe_directory /src

echo "==> Go $(go version)"

echo "==> Starting PostgreSQL"
pg_version="$(ls /usr/lib/postgresql | sort -V | tail -n1)"
pg_ctlcluster "${pg_version}" main start || service postgresql start
# Peer auth: create roles matching OS users used by tests.
sudo -u postgres createuser -s root 2>/dev/null || true

echo "==> gofmt check (gofmt -s, same as GitHub Actions)"
util/commit-validator/validate-gofmt

echo "==> go vet check (same as GitHub Actions)"
util/commit-validator/validate-govet

if [[ "${FLYNN_TEST_SKIP_CHECKS:-}" != "1" ]]; then
  echo "==> shellcheck"
  make lint-scripts
  echo "==> bats script tests"
  bats script/test
  echo "==> shell contract tests (script/vagrant/test, script/test-*.sh)"
  make test-scripts
fi

echo "==> Building Flynn binaries (force rebuild for Linux container)"
# Host-mounted build/ may contain macOS Mach-O binaries; always rebuild.
./script/build-flynn -f -x "${FLYNN_VERSION:-dev}"

export GOROOT
GOROOT="$(readlink -f build/_go)"
export PATH="${PWD}/build/bin:${PATH}"

# Lower default parallelism inside Docker Desktop's smaller VM.
# shellcheck disable=SC2206
TEST_FLAGS=(${FLYNN_GO_TEST_FLAGS:--race -cover -p 2})
COVER_DIR="${COVERAGE_DIR:-coverage}"
COVER_ARGS=()
if [[ "${FLYNN_SKIP_COVERAGE:-}" != "1" && "${FLYNN_GO_TEST_FLAGS:-}" != *coverprofile* ]]; then
  mkdir -p "${COVER_DIR}"
  COVER_ARGS=(-covermode=atomic -coverprofile="${COVER_DIR}/coverage.out")
fi

packages=()
if [[ $# -gt 0 ]]; then
  echo "==> Using package args: $*"
  packages=("$@")
elif [[ "${FLYNN_SKIP_VOLUME_TESTS:-}" == "1" ]]; then
  echo "==> Skipping host/volume tests (FLYNN_SKIP_VOLUME_TESTS=1)"
  mapfile -t packages < <(go list ./... | grep -v '/host/volume')
elif modprobe zfs 2>/dev/null && [[ -e /dev/zfs ]] && command -v zpool >/dev/null 2>&1; then
  echo "==> ZFS available; including host/volume tests"
  mapfile -t packages < <(go list ./...)
else
  # Docker Desktop's Linux VM usually lacks the ZFS kernel module.
  echo "==> ZFS kernel module unavailable in this Docker VM; skipping host/volume tests"
  echo "    (full volume coverage still runs on Linux CI / Vagrant)"
  mapfile -t packages < <(go list ./... | grep -v '/host/volume')
fi

echo "==> Running unit tests (${#packages[@]} packages)"
set +e
env GOROOT="${GOROOT}" GOFLAGS="${GOFLAGS}" \
  go test -gcflags=all=-d=checkptr=0 "${TEST_FLAGS[@]}" "${COVER_ARGS[@]}" "${packages[@]}"
status=$?
set -e
if [[ "${FLYNN_SKIP_COVERAGE:-}" != "1" && -s "${COVER_DIR}/coverage.out" ]]; then
  echo "==> Writing coverage report under ${COVER_DIR}/"
  /src/script/report-unit-coverage "${COVER_DIR}/coverage.out"
fi
if [[ "${status}" -ne 0 ]]; then
  exit "${status}"
fi

echo "==> Unit tests passed"
