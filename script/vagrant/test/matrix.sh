#!/bin/bash
# Regression: smoke configurations come from a matrix document (example +
# gitignored local), not only environment variables. Env still overrides
# individual fields. --item runs one named configuration.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
smoke="${ROOT}/script/vagrant/suite.sh"
entry="${ROOT}/script/vagrant-smoke.sh"
example="${ROOT}/smoke-matrix.example.yaml"
py="${ROOT}/script/lib/smoke-matrix.py"
docs="${ROOT}/docs/content/development.html.md"
gitignore="${ROOT}/.gitignore"

# suite.sh snapshots matrix-related env (SKIP_BUILD, KEEP_*,
# …) into SMOKE_MATRIX_EXPLICIT before it runs this script. That snapshot is
# for the live smoke run. It must not hide file-driven exports this
# regression asserts (defaults.skip_build → SKIP_BUILD=1, and the same for
# other SKIP_* keys). An empty snapshot still lets the explicit-win check
# below override one key.
export SMOKE_MATRIX_EXPLICIT='{}'
unset SKIP_BUILD

need() {
  local file=$1 needle=$2 msg=$3
  if ! grep -Fq -- "${needle}" "${file}"; then
    echo "${msg}" >&2
    echo "  missing ${needle} in ${file}" >&2
    exit 1
  fi
}

need "${smoke}" 'parse_smoke_cli' \
  "smoke must parse --item / --list / --matrix before applying defaults"
need "${smoke}" 'smoke-matrix.example.yaml' \
  "smoke header must document the committed example matrix"
need "${smoke}" 'smoke-matrix.yaml' \
  "smoke header must document the gitignored local matrix"
need "${smoke}" '--item' \
  "smoke must accept --item to run one matrix configuration"
need "${smoke}" '--item quick' \
  "smoke header must document the contributor quick item"
need "${smoke}" '[[ "${raw}" == "none" ]]' \
  "quick smoke must treat SMOKE_DATASTORES=none as no tenant addons:create"
need "${smoke}" '--item minio' \
  "smoke header must document the MinIO blobstore item"
need "${smoke}" '--item pipeline' \
  "smoke header must document the pipeline promote item"
need "${smoke}" '--item datastores' \
  "smoke header must document the datastore plugin provision item"
need "${smoke}" 'SMOKE_BLOBSTORE_BACKEND' \
  "smoke must honor SMOKE_BLOBSTORE_BACKEND / blobstore_backend"
need "${smoke}" 'start_minio_sidecar' \
  "smoke must run MinIO outside Flynn so --clean restore keeps objects"
need "${smoke}" 'flynn-host blobstore:set' \
  "minio smoke must configure blobstore through flynn-host blobstore:set"
# EDGE-52: only a real client shows what an overwrite, a DELETE and cleanup leave in a bucket.
need "${smoke}" 'guest/blobstore-minio-deletes.sh' \
  "minio smoke must overwrite, delete and clean up objects in the bucket"
minio_step="$(awk '/^step_blobstore_minio\(\)/{p=1} p{print} p&&/^}/{exit}' "${smoke}")"
grep -q 'verify_blobstore_minio_deletes' <<<"${minio_step}" \
  || { echo "the minio step must run verify_blobstore_minio_deletes" >&2; exit 1; }
need "${ROOT}/script/vagrant/guest/blobstore-minio-deletes.sh" 'flynn-blobstore cleanup' \
  "the check of the bucket must run flynn-blobstore cleanup"
need "${smoke}" 'SKIP_BUILDPACK' \
  "smoke must honor SKIP_BUILDPACK / skip_buildpack"
need "${smoke}" 'SMOKE_DATASTORES' \
  "smoke must honor SMOKE_DATASTORES / datastores"
need "${smoke}" 'WAIT_FOR_INTERVAL' \
  "smoke must poll wait_for faster than a fixed 5s sleep"
need "${smoke}" 'datastore_wanted' \
  "smoke must skip unselected datastore engines"
need "${smoke}" 'SMOKE_MATRIX_ITEM' \
  "SMOKE_MATRIX_ITEM must be an env alias for --item"
need "${smoke}" 'run_smoke_topologies' \
  "each matrix item must reuse the topology loop"
need "${smoke}" 'FLYNN_MAX_NODES_FLOOR' \
  "inventory must cover every selected item before the first vagrant up"
need "${entry}" '--item singleton' \
  "vagrant-smoke.sh must document --item"
need "${entry}" '--item datastores' \
  "vagrant-smoke.sh must document the datastore plugin provision item"
need "${entry}" 'vagrant/smoke-env.sh' \
  "vagrant-smoke.sh must dispatch status/ssh/up/reload/stop/destroy to the smoke env helper"
need "${example}" 'id: singleton' \
  "example matrix must include the 1-node configuration"
need "${example}" 'id: ha' \
  "example matrix must include the 3-node HA configuration"
need "${example}" 'id: add-node' \
  "example matrix must include add-node"
need "${example}" 'id: remove-node' \
  "example matrix must include remove-node"
need "${example}" 'id: discovery' \
  "example matrix must include discovery"
need "${example}" 'id: install-only' \
  "example matrix must include a skip-upgrade/skip-backup iterate profile"
need "${example}" 'id: quick' \
  "example matrix must include the contributor quick smoke"
need "${example}" 'id: minio' \
  "example matrix must include the MinIO S3-compatible blobstore profile"
need "${example}" 'id: pipeline' \
  "example matrix must include the pipeline promote profile"
need "${example}" 'id: datastores' \
  "example matrix must include the datastore plugin provision profile"
need "${example}" 'blobstore_backend: minio' \
  "minio profile must set blobstore_backend"
need "${example}" 'enabled: false' \
  "membership/discovery/iterate/quick/minio/pipeline/datastores profiles must be opt-in in the example"
need "${docs}" '--item quick' \
  "development docs must tell contributors to run --item quick"
need "${docs}" '--item datastores' \
  "development docs must document the datastore plugin provision item"
need "${gitignore}" '/smoke-matrix.yaml' \
  ".gitignore must ignore the local smoke-matrix.yaml"
need "${docs}" 'smoke-matrix.example.yaml' \
  "development docs must describe the smoke matrix files"
need "${docs}" '--item' \
  "development docs must show running a single matrix item"
need "${py}" 'snapshot-env' \
  "matrix loader must snapshot explicit env so file values do not clobber overrides"

if grep -qE '^/smoke-matrix.example.yaml' "${gitignore}"; then
  echo "example matrix must not be gitignored" >&2
  exit 1
fi

listed="$(bash "${entry}" --list)"
grep -q 'matrix:' <<<"${listed}" \
  || { echo "--list must print the matrix path" >&2; echo "${listed}" >&2; exit 1; }
grep -q 'singleton' <<<"${listed}" \
  || { echo "--list must include singleton" >&2; echo "${listed}" >&2; exit 1; }
grep -q 'quick' <<<"${listed}" \
  || { echo "--list must include quick" >&2; echo "${listed}" >&2; exit 1; }
grep -q 'minio' <<<"${listed}" \
  || { echo "--list must include minio" >&2; echo "${listed}" >&2; exit 1; }
grep -q 'pipeline' <<<"${listed}" \
  || { echo "--list must include pipeline" >&2; echo "${listed}" >&2; exit 1; }
grep -q 'datastores' <<<"${listed}" \
  || { echo "--list must include datastores" >&2; echo "${listed}" >&2; exit 1; }

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" select)"
if [[ "${out}" != $'singleton\nha' ]]; then
  echo "enabled example items must be singleton then ha, got '${out}'" >&2
  exit 1
fi

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" --item install-only apply-item)"
grep -q 'SMOKE_TOPOLOGIES=1' <<<"${out}" \
  || { echo "install-only must set topologies=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_UPGRADE=1' <<<"${out}" \
  || { echo "install-only must set SKIP_UPGRADE=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_BACKUP=1' <<<"${out}" \
  || { echo "install-only must set SKIP_BACKUP=1" >&2; echo "${out}" >&2; exit 1; }

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" --item quick apply-item)"
grep -q 'SMOKE_TOPOLOGIES=1' <<<"${out}" \
  || { echo "quick must set topologies=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_UPGRADE=1' <<<"${out}" \
  || { echo "quick must set SKIP_UPGRADE=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_BACKUP=1' <<<"${out}" \
  || { echo "quick must set SKIP_BACKUP=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}" \
  || { echo "quick must set SKIP_PLUGIN_INSTALL=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_BUILDPACK=1' <<<"${out}" \
  || { echo "quick must set SKIP_BUILDPACK=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SMOKE_DATASTORES=none' <<<"${out}" \
  || { echo "quick must set SMOKE_DATASTORES=none (no tenant database on the platform appliance)" >&2; echo "${out}" >&2; exit 1; }
if grep -q 'SMOKE_DATASTORES=postgres' <<<"${out}"; then
  echo "quick must not addons:create postgres on the platform appliance" >&2
  echo "${out}" >&2
  exit 1
fi
grep -q "PLUGIN_SMOKE_APPS=''" <<<"${out}" \
  || { echo "quick must clear PLUGIN_SMOKE_APPS" >&2; echo "${out}" >&2; exit 1; }

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" --item minio apply-item)"
grep -q 'SMOKE_TOPOLOGIES=1' <<<"${out}" \
  || { echo "minio must set topologies=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_UPGRADE=1' <<<"${out}" \
  || { echo "minio must set SKIP_UPGRADE=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SMOKE_BLOBSTORE_BACKEND=minio' <<<"${out}" \
  || { echo "minio must set SMOKE_BLOBSTORE_BACKEND=minio" >&2; echo "${out}" >&2; exit 1; }
grep -q "SMOKE_DATASTORES='postgres mysql'" <<<"${out}" \
  || grep -q 'SMOKE_DATASTORES=postgres mysql' <<<"${out}" \
  || { echo "minio must set SMOKE_DATASTORES=postgres mysql" >&2; echo "${out}" >&2; exit 1; }
grep -q "PLUGIN_SMOKE_APPS='mysql'" <<<"${out}" \
  || grep -q 'PLUGIN_SMOKE_APPS=mysql' <<<"${out}" \
  || { echo "minio must install the mysql plugin" >&2; echo "${out}" >&2; exit 1; }
if grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}"; then
  echo "minio must install the mysql plugin" >&2
  echo "${out}" >&2
  exit 1
fi
if grep -q 'SKIP_BACKUP=1' <<<"${out}"; then
  echo "minio must run backup/restore" >&2
  echo "${out}" >&2
  exit 1
fi

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" --item pipeline apply-item)"
grep -q 'SMOKE_TOPOLOGIES=1' <<<"${out}" \
  || { echo "pipeline must set topologies=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_UPGRADE=1' <<<"${out}" \
  || { echo "pipeline must set SKIP_UPGRADE=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_BACKUP=1' <<<"${out}" \
  || { echo "pipeline must set SKIP_BACKUP=1" >&2; echo "${out}" >&2; exit 1; }
grep -q "PLUGIN_SMOKE_APPS='pipeline'" <<<"${out}" \
  || grep -q 'PLUGIN_SMOKE_APPS=pipeline' <<<"${out}" \
  || { echo "pipeline must install the pipeline plugin" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SMOKE_DATASTORES=postgres' <<<"${out}" \
  || { echo "pipeline must set SMOKE_DATASTORES=postgres" >&2; echo "${out}" >&2; exit 1; }
if grep -q 'SKIP_CLI=1' <<<"${out}"; then
  echo "pipeline must run the live CLI step so promote is exercised" >&2
  echo "${out}" >&2
  exit 1
fi
if grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}"; then
  echo "pipeline must install the pipeline plugin" >&2
  echo "${out}" >&2
  exit 1
fi

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" --item datastores apply-item)"
grep -q 'SMOKE_TOPOLOGIES=1,3' <<<"${out}" \
  || grep -q "SMOKE_TOPOLOGIES='1,3'" <<<"${out}" \
  || { echo "datastores must set topologies=1,3" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_UPGRADE=1' <<<"${out}" \
  || { echo "datastores must set SKIP_UPGRADE=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_BACKUP=1' <<<"${out}" \
  || { echo "datastores must set SKIP_BACKUP=1" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_DEPLOY=1' <<<"${out}" \
  || { echo "datastores must skip upgrade-smoke/docker deploys (throwaway app instead)" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_VERIFY_BEFORE=1' <<<"${out}" \
  || { echo "datastores must skip upgrade-smoke verify (no slug app)" >&2; echo "${out}" >&2; exit 1; }
if grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}"; then
  echo "datastores must install datastore plugins" >&2
  echo "${out}" >&2
  exit 1
fi
for engine in postgres redis mysql mongodb kafka clickhouse; do
  grep -q "PLUGIN_SMOKE_APPS=.*${engine}" <<<"${out}" \
    || { echo "datastores must install the ${engine} plugin" >&2; echo "${out}" >&2; exit 1; }
  grep -q "SMOKE_DATASTORES=.*${engine}" <<<"${out}" \
    || { echo "datastores must addons:create ${engine}" >&2; echo "${out}" >&2; exit 1; }
done
if grep -q 'PLUGIN_SMOKE_APPS=.*dashboard' <<<"${out}"; then
  echo "datastores must not install non-datastore plugins" >&2
  echo "${out}" >&2
  exit 1
fi

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" --item quick apply-run)"
grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}" \
  || { echo "quick apply-run must skip plugin image builds" >&2; echo "${out}" >&2; exit 1; }

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" --item singleton apply-item)"
grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}" \
  || { echo "core singleton must skip plugin install" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SMOKE_DATASTORES=none' <<<"${out}" \
  || { echo "core singleton must set SMOKE_DATASTORES=none" >&2; echo "${out}" >&2; exit 1; }
grep -q 'UPGRADE_PASSES=2' <<<"${out}" \
  || { echo "core singleton must run two update passes" >&2; echo "${out}" >&2; exit 1; }

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" apply-run)"
grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}" \
  || { echo "enabled core items must skip plugin image builds" >&2; echo "${out}" >&2; exit 1; }
grep -q "PLUGIN_SMOKE_APPS=''" <<<"${out}" \
  || { echo "enabled core items must not build plugin images" >&2; echo "${out}" >&2; exit 1; }
if grep -qE "PLUGIN_SMOKE_APPS=.*(postgres|redis|mysql|dashboard)" <<<"${out}"; then
  echo "core apply-run must not include plugin names" >&2
  echo "${out}" >&2
  exit 1
fi

out="$(python3 "${py}" --root "${ROOT}" --matrix "${example}" --item datastores apply-run)"
grep -q 'PLUGIN_SMOKE_APPS=.*postgres' <<<"${out}" \
  || { echo "datastores apply-run must build datastore plugin images" >&2; echo "${out}" >&2; exit 1; }
if grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}"; then
  echo "datastores apply-run must not skip plugin image builds" >&2
  echo "${out}" >&2
  exit 1
fi

out="$(SMOKE_MATRIX_EXPLICIT='{"SKIP_UPGRADE":"0"}' python3 "${py}" --root "${ROOT}" --matrix "${example}" --item install-only apply-item)"
if grep -q 'SKIP_UPGRADE=' <<<"${out}"; then
  echo "explicit SKIP_UPGRADE must win over the matrix file, got:" >&2
  echo "${out}" >&2
  exit 1
fi

if python3 "${py}" --root "${ROOT}" --matrix "${example}" --item nope select >/dev/null 2>&1; then
  echo "unknown --item must fail" >&2
  exit 1
fi

if bash "${entry}" --item nope >/dev/null 2>&1; then
  echo "smoke --item nope must fail before Vagrant" >&2
  exit 1
fi

tmp="$(mktemp)"
cat > "${tmp}" <<'EOF'
version: 1
defaults:
  skip_build: true
items:
  - id: only
    topologies: "3"
    skip_cli: true
EOF
out="$(python3 "${py}" --root "${ROOT}" --matrix "${tmp}" apply-run)"
grep -q 'SKIP_BUILD=1' <<<"${out}" \
  || { echo "defaults.skip_build must export SKIP_BUILD=1" >&2; echo "${out}" >&2; exit 1; }
out="$(python3 "${py}" --root "${ROOT}" --matrix "${tmp}" --item only apply-item)"
grep -q 'SMOKE_TOPOLOGIES=3' <<<"${out}" \
  || { echo "item topologies must export SMOKE_TOPOLOGIES=3" >&2; echo "${out}" >&2; exit 1; }
grep -q 'SKIP_CLI=1' <<<"${out}" \
  || { echo "item skip_cli must export SKIP_CLI=1" >&2; echo "${out}" >&2; exit 1; }
inv="$(python3 "${py}" --root "${ROOT}" --matrix "${tmp}" max-inventory)"
if [[ "${inv}" != "3" ]]; then
  echo "max-inventory for topologies 3 must be 3, got ${inv}" >&2
  exit 1
fi
rm -f "${tmp}"

need "${smoke}" '--datastore' \
  "smoke must accept --datastore to run one engine"
need "${entry}" '--datastore postgres' \
  "vagrant-smoke must document a single-engine run"

out="$(SMOKE_MATRIX_EXPLICIT='{"SMOKE_DATASTORES":"postgres"}' python3 "${py}" --root "${ROOT}" --matrix "${example}" --item singleton apply-item)"
grep -q 'PLUGIN_SMOKE_APPS=postgres' <<<"${out}" \
  || { echo "one datastore must build only that plugin" >&2; echo "${out}" >&2; exit 1; }
if grep -q 'SKIP_PLUGIN_INSTALL=1' <<<"${out}"; then
  echo "--datastore postgres on singleton must install that plugin" >&2
  echo "${out}" >&2
  exit 1
fi
if grep -q 'PLUGIN_SMOKE_APPS=.*redis' <<<"${out}"; then
  echo "postgres-only smoke must not build redis" >&2
  echo "${out}" >&2
  exit 1
fi
grep -q 'SMOKE_DATASTORES=' <<<"${out}" && {
  echo "explicit SMOKE_DATASTORES must not be rewritten by the matrix" >&2
  echo "${out}" >&2
  exit 1
} || true

echo "ok smoke matrix is file-driven with env overrides and --item"
