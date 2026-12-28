#!/bin/bash
# Regression: after upgrades, smoke must take a flynn cluster backup, wipe
# Flynn with --clean, bootstrap --from-backup, and prove postgres/mysql/mongodb
# data survived. Redis/Kafka/ClickHouse volumes are not in the cluster backup.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
smoke="${ROOT}/script/vagrant/suite.sh"

need() {
  local needle=$1 msg=$2
  if ! grep -qE -e "${needle}" "${smoke}"; then
    echo "${msg}" >&2
    echo "  missing /${needle}/ in ${smoke}" >&2
    exit 1
  fi
}

need 'SKIP_BACKUP' \
  "smoke must allow skipping cluster backup/restore"
need 'RESUME_AT=backup' \
  "smoke must resume at backup without requiring a fresh deploy"
need 'RESUME_AT}" == "backup"' \
  "RESUME_AT=backup must set skip flags in main, not only in the usage comment"
need 'apply_resume_at_skips' \
  "RESUME_AT=restore must re-apply SKIP_UPGRADE after matrix apply-item"
need 'overlaying' \
  "reinstall must overlay a locally built flynn-host so restore fixes are not stuck on the tarball binary"
need 'overlay_flynn_host_on_node' \
  "upgrade --force must re-overlay flynn-host; tarball update drops the SKIP_BUILD binary"
need 'flynn-host-overlay' \
  "SKIP_BUILD overlay must be a CLI sidecar; replacing the daemon binary deadlocks restore discoverd"
need 'ensure_bootstrap_manifest_starts_worker' \
  "restore bootstrap must start controller-worker with web so plugin apps cannot starve status-check"
if ! grep -q 'procs\["worker"\] = 1' "${smoke}"; then
  echo "SKIP_BUILD tarball manifests must be patched so controller run-app starts worker" >&2
  exit 1
fi
if ! grep -q '"worker": 1' "${ROOT}/bootstrap/manifest_template.json"; then
  echo "bootstrap manifest must start controller-worker with controller web" >&2
  exit 1
fi
if ! grep -q 'web": 1, "worker": 1' "${ROOT}/host/cli/bootstrap.go"; then
  echo "bootstrap --from-backup must start controller-worker with controller web" >&2
  exit 1
fi
if ! grep -q 'RestoreAuthJobSettle' "${ROOT}/bootstrap/restore_auth.go"; then
  echo "bootstrap --from-backup must settle after restore-auth daemon restart before discoverd" >&2
  exit 1
fi
backup_go="${ROOT}/pkg/backup/backup.go"
if ! grep -q 'formationForBackup' "${backup_go}"; then
  echo "flynn-host backup must tolerate a missing formation on the current postgres release" >&2
  exit 1
fi
if ! grep -q 'TestGetAppsFallbackWhenCurrentFormationMissing' "${ROOT}/pkg/backup/backup_test.go"; then
  echo "backup must test GetFormation 404 after updater creates a release" >&2
  exit 1
fi
need 'FLYNN_BACKUP_GZIP_LEVEL=1' \
  "smoke backups must use gzip -1; production stays at gzip -9"
if ! grep -q 'SkipDumpallTemplateDatabases' "${ROOT}/pkg/backup/dumpall_filter.go"; then
  echo "restore must skip template0/template1 so a fresh postgres does not recreate them" >&2
  exit 1
fi
if ! grep -q 'SkipDumpallTemplateDatabases' "${ROOT}/host/cli/bootstrap.go"; then
  echo "bootstrap --from-backup must filter pg_dumpall template databases" >&2
  exit 1
fi
if ! grep -q 'postgresApp.Processes\["web"\] = 0' "${ROOT}/host/cli/bootstrap.go"; then
  echo "bootstrap --from-backup must not start postgres-api during dump restore" >&2
  exit 1
fi
if ! grep -q 'Start blobstore before restoring' "${ROOT}/host/cli/bootstrap.go"; then
  echo "bootstrap --from-backup must start blobstore before plugin dump restore" >&2
  exit 1
fi
if grep -qF 'SKIP_DEPLOY=1' <<<"$(grep -vE '^[[:space:]]*#' "${smoke}" | grep -F 'Cluster backup')"; then
  echo "SKIP_DEPLOY must not skip cluster backup (RESUME_AT=upgrade/backup still need restore)" >&2
  exit 1
fi
if ! grep -Fq "find %s -name '*.go' -exec cp -f {} %s/" "${ROOT}/builder/build.go"; then
  echo "protobuild must copy generated stubs into the package dir before go build" >&2
  exit 1
fi
need 'flynn-host backup --file' \
  "smoke must take a full-cluster backup via flynn-host"
need '/tmp/flynn-smoke-backup.tar' \
  "backup copy must live in /tmp so install --clean cannot delete it"
need 'flynn-host secrets:export-key --file=' \
  "smoke must save the secrets key before install --clean deletes it (CORE-69)"
need 'run_layer1_bootstrap --from-backup .* --secrets-key-file' \
  "restore of an encrypted backup needs the saved secrets key"
need 'the cluster backup is not encrypted' \
  "smoke must fail when a backup with secrets is in clear text"
need 'backup_restore_path' \
  "smoke must keep a helper for the on-node restore path"
need 'step_cluster_backup' \
  "smoke must have a dedicated cluster backup step"
need 'restore_drained_inventory' \
  "restore after drain must reinstall the original VMs (backup still lists them)"
need 'step_bootstrap_from_backup' \
  "smoke must bootstrap with --from-backup after wiping Flynn"
need '--from-backup' \
  "restore must call flynn-host bootstrap --from-backup"
need 'step_verify_after_restore' \
  "smoke must re-verify apps and datastores after restore"
need 'assert_restored_datastores' \
  "restore verify must not reuse assert_databases (redis/kafka/clickhouse data is not in the backup)"
need 'wait_selected_datastores_ready "after restore"' \
  "after restore, wait for the selected SQL appliances plus empty redis/kafka/clickhouse engines"
need 'mysql.sql.gz' \
  "cluster backup must include the MariaDB dump when mysql is selected"
need 'mongodb.archive.gz' \
  "cluster backup must include the MongoDB dump when mongodb is selected"
need 'datastore_wanted mysql' \
  "mysql.sql.gz must be required only when mysql is in SMOKE_DATASTORES"
need 'datastore_wanted mongodb' \
  "mongodb.archive.gz must be required only when mongodb is in SMOKE_DATASTORES"
need 'postgres.sql.gz' \
  "cluster backup must include postgres.sql.gz"
need 'flynn.json' \
  "cluster backup must contain flynn.json"
need 'plugins.json' \
  "cluster backup must contain plugins.json so restore knows which plugins were installed"
need 'keys not in cluster backup' \
  "redis after restore must PING only; keys are not in the cluster backup"
need 'tenant rows not in cluster backup' \
  "tenant postgres after restore must SELECT 1; isolated instance volumes are not in postgres.sql.gz"
need 'wait_for "postgres SELECT 1' \
  "HA restore must wait for tenant pg:psql; platform sirenia read-write is not enough"
need 'tenant_postgres_ping' \
  "restore verify must poll tenant postgres instead of a one-shot smoke_cli_retry"
need 'restored_mysql_probe' \
  "HA restore must wait for mysql dump rows, not a 12s CLI retry"
need 'restored_mongodb_probe' \
  "HA restore must wait for mongodb dump docs, not a 12s CLI retry"
need 'topic data not in cluster backup' \
  "kafka after restore must only require the cluster app to be running"
need 'rows not in cluster backup' \
  "clickhouse after restore must only require SELECT 1"
need 'clickhouse-ping' \
  "restore must not wait on clickhouse_seed_ready (smoke_db is not restored)"
need 'kafka-ping' \
  "restore must not wait on kafka tenant topics (SCRAM users are in the volume, not the backup)"
need 'post-restore' \
  "restore checks must be recorded as a post-restore phase"
need 'Reinstall for restore' \
  "restore must reinstall Flynn (--clean) before bootstrap --from-backup"
need 'umount -l' \
  "smoke must unmount overlay/squashfs under /var/lib/flynn before install --clean"
need 'flynn-host libcontainer-init' \
  "reinstall --clean must kill hung libcontainer-init before umount"
if ! grep -qF '\${mp}' "${smoke}"; then
  echo "smoke overlay unmount must escape mp so the node heredoc runs it" >&2
  exit 1
fi
need 'Init layer-0 for restore' \
  "restore must re-init peer-ips after --clean"
need 'wait_selected_sirenia_ha "after restore"' \
  "HA restore (including discovery 1→3) must wait for postgres sirenia after --from-backup"
if grep -q 'args+=(mariadb)' <<<"$(awk '/^wait_selected_sirenia_ha\(\)/,/^}/' "${smoke}")"; then
  echo "mysql/mongodb plugins ScaleUp singleton; wait_selected_sirenia_ha must not wait for mariadb HA" >&2
  exit 1
fi

if grep -q 'discovery grows a singleton' "${smoke}"; then
  echo "discovery topology must run backup/restore, not skip it" >&2
  exit 1
fi

if grep -q 'Reinstall plugins after restore' "${smoke}"; then
  echo "restore must not flynn-host plugin:install; postgres backup already has plugin apps and artifacts" >&2
  exit 1
fi

if grep -q 'assert_databases post-restore' "${smoke}"; then
  echo "post-restore must not call assert_databases (redis/kafka/clickhouse would FAIL)" >&2
  exit 1
fi

if grep -qE '[|][[:space:]]*grep -q' <<<"$(grep -vE '^[[:space:]]*#' "${smoke}" | grep -F 'backup --check')"; then
  echo "backup member check must not pipe backup --check into grep -q (SIGPIPE exit 141 under pipefail)" >&2
  exit 1
fi
if ! grep -qF 'members="\$(flynn-host backup --check' "${smoke}"; then
  echo "backup members must be listed once, then grepped (avoid SIGPIPE)" >&2
  echo "  missing members=\$(flynn-host backup --check ...) in ${smoke}" >&2
  exit 1
fi

echo "ok smoke takes a cluster backup and restores with --from-backup"
