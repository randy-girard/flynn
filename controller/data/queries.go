package data

import (
	"fmt"
	"time"

	"github.com/flynn/que-go"
	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
)

var preparedStatements = map[string]string{
	"ping":                                     pingQuery,
	"secrets_write_key":                        secretsWriteKeyQuery,
	"app_list":                                 appListQuery,
	"app_list_by_refs":                         appListByRefsQuery,
	"app_list_service_owners":                  appListServiceOwnersQuery,
	"app_list_by_owner":                        appListByOwnerQuery,
	"app_list_plugins":                         appListPluginsQuery,
	"app_list_page":                            appListPageQuery,
	"app_visible_list_page":                    appVisibleListPageQuery,
	"app_select_by_name":                       appSelectByNameQuery,
	"app_select_by_name_for_update":            appSelectByNameForUpdateQuery,
	"app_select_by_name_or_id":                 appSelectByNameOrIDQuery,
	"app_select_by_name_or_id_for_update":      appSelectByNameOrIDForUpdateQuery,
	"app_insert":                               appInsertQuery,
	"app_update_strategy":                      appUpdateStrategyQuery,
	"app_update_name":                          appUpdateNameQuery,
	"app_hold":                                 appHoldQuery,
	"apps_declare_service":                     appsDeclareServiceQuery,
	"http_routes_of_others_to_name":            httpRoutesOfOthersToNameQuery,
	"tcp_routes_of_others_to_name":             tcpRoutesOfOthersToNameQuery,
	"routes_of_others_to_name":                 routesOfOthersToNameQuery,
	"http_route_orphan_ids":                    httpRouteOrphanIDsQuery,
	"tcp_route_orphan_ids":                     tcpRouteOrphanIDsQuery,
	"http_route_app_for_update":                httpRouteAppForUpdateQuery,
	"tcp_route_app_for_update":                 tcpRouteAppForUpdateQuery,
	"other_accounts_use_name":                  otherAccountsUseNameQuery,
	"app_uses_names_of_other_accounts":         appUsesNamesOfOtherAccountsQuery,
	"app_update_meta":                          appUpdateMetaQuery,
	"app_set_deleting":                         appSetDeletingQuery,
	"app_set_deletion_error":                   appSetDeletionErrorQuery,
	"app_update_release":                       appUpdateReleaseQuery,
	"app_update_deploy_timeout":                appUpdateDeployTimeoutQuery,
	"app_delete":                               appDeleteQuery,
	"app_next_name_id":                         appNextNameIDQuery,
	"app_get_release":                          appGetReleaseQuery,
	"release_list":                             releaseListQuery,
	"release_list_page":                        releaseListPageQuery,
	"release_select":                           releaseSelectQuery,
	"release_insert":                           releaseInsertQuery,
	"release_update_processes":                 releaseUpdateProcessesQuery,
	"release_mark_blob_reaped":                 releaseMarkBlobReapedQuery,
	"release_app_list":                         releaseAppListQuery,
	"release_app_list_page":                    releaseAppListPageQuery,
	"release_artifacts_insert":                 releaseArtifactsInsertQuery,
	"release_artifacts_delete":                 releaseArtifactsDeleteQuery,
	"release_images_of":                        releaseImagesOfQuery,
	"release_apps_with_image":                  releaseAppsWithImageQuery,
	"release_delete":                           releaseDeleteQuery,
	"artifact_list":                            artifactListQuery,
	"artifact_list_ids":                        artifactListIDsQuery,
	"artifact_select":                          artifactSelectQuery,
	"artifact_select_by_type_and_uri":          artifactSelectByTypeAndURIQuery,
	"artifact_insert":                          artifactInsertQuery,
	"artifact_delete":                          artifactDeleteQuery,
	"artifact_release_count":                   artifactReleaseCountQuery,
	"artifact_layer_count":                     artifactLayerCountQuery,
	"deployment_list":                          deploymentListQuery,
	"deployment_list_unfinished":               deploymentListUnfinishedQuery,
	"deployment_list_count":                    deploymentListCountQuery,
	"deployment_list_page":                     deploymentListPageQuery,
	"deployment_select":                        deploymentSelectQuery,
	"deployment_select_open":                   deploymentSelectOpenQuery,
	"deployment_que_job":                       deploymentQueJobQuery,
	"deployment_select_expanded":               deploymentSelectExpandedQuery,
	"deployment_insert":                        deploymentInsertQuery,
	"deployment_select_latest_unfinished":      deploymentSelectLatestUnfinishedQuery,
	"deployment_start_next":                    deploymentStartNextQuery,
	"deployment_update_finished_at":            deploymentUpdateFinishedAtQuery,
	"deployment_update_finished_at_now":        deploymentUpdateFinishedAtNowQuery,
	"deployment_finish":                        deploymentFinishQuery,
	"deployment_rollback_started":              deploymentRollbackStartedQuery,
	"deployment_claim":                         deploymentClaimQuery,
	"deployment_keep_claim":                    deploymentKeepClaimQuery,
	"deployment_set_counts":                    deploymentSetCountsQuery,
	"deployment_release_claim":                 deploymentReleaseClaimQuery,
	"deployment_delete":                        deploymentDeleteQuery,
	"event_select":                             eventSelectQuery,
	"event_insert":                             eventInsertQuery,
	"event_insert_op":                          eventInsertOpQuery,
	"event_insert_unique":                      eventInsertUniqueQuery,
	"formation_list_by_app":                    formationListByAppQuery,
	"formation_list_by_release":                formationListByReleaseQuery,
	"formation_list_active":                    formationListActiveQuery,
	"formation_list_since":                     formationListSinceQuery,
	"formation_select":                         formationSelectQuery,
	"formation_select_expanded":                formationSelectExpandedQuery,
	"formation_insert":                         formationInsertQuery,
	"formation_delete":                         formationDeleteQuery,
	"formation_delete_by_app":                  formationDeleteByAppQuery,
	"scale_request_insert":                     scaleRequestInsertQuery,
	"scale_request_cancel":                     scaleRequestCancelQuery,
	"scale_request_update":                     scaleRequestUpdateQuery,
	"scale_request_list":                       scaleRequestListQuery,
	"job_list":                                 jobListQuery,
	"job_list_page":                            jobListPageQuery,
	"job_list_active":                          jobListActiveQuery,
	"job_list_active_page":                     jobListActivePageQuery,
	"job_list_active_app":                      jobListActiveAppQuery,
	"job_select":                               jobSelectQuery,
	"job_insert":                               jobInsertQuery,
	"job_volume_insert":                        jobVolumeInsertQuery,
	"job_output_upsert":                        jobOutputUpsertQuery,
	"job_output_select":                        jobOutputSelectQuery,
	"release_output_upsert":                    releaseOutputUpsertQuery,
	"release_output_select":                    releaseOutputSelectQuery,
	"provider_list":                            providerListQuery,
	"provider_select_by_name":                  providerSelectByNameQuery,
	"provider_select_by_name_or_id":            providerSelectByNameOrIDQuery,
	"provider_insert":                          providerInsertQuery,
	"provider_select_by_name_for_update":       providerSelectByNameQuery + " FOR UPDATE",
	"provider_select_by_name_or_id_for_update": providerSelectByNameOrIDQuery + " FOR UPDATE",
	"provider_hold":                            providerHoldQuery,
	"provider_update":                          providerUpdateQuery,
	"provider_count_resources":                 providerCountResourcesQuery,
	"provider_delete":                          providerDeleteQuery,
	"resource_list":                            resourceListQuery,
	"resource_list_by_provider":                resourceListByProviderQuery,
	"resource_list_by_owners":                  resourceListByOwnersQuery,
	"resource_list_by_provider_and_owners":     resourceListByProviderAndOwnersQuery,
	"resource_list_by_app":                     resourceListByAppQuery,
	"resource_env_list_by_apps":                resourceEnvListByAppsQuery,
	"app_list_engine_names":                    appListEngineNamesQuery,
	"provider_list_attached":                   providerListAttachedQuery,
	"datastore_guard_app_refs":                 datastoreGuardAppRefsQuery,
	"resource_select":                          resourceSelectQuery,
	"resource_hold":                            resourceHoldQuery,
	"resource_insert":                          resourceInsertQuery,
	"resource_update":                          resourceUpdateQuery,
	"resource_delete":                          resourceDeleteQuery,
	"resource_instance_port_list":              resourceInstancePortListQuery,
	"resource_instance_port_for_update":        resourceInstancePortForUpdateQuery,
	"resource_instance_port_handover":          resourceInstancePortHandoverQuery,
	"app_resource_insert_app_by_name":          appResourceInsertAppByNameQuery,
	"app_resource_insert_app_by_name_or_id":    appResourceInsertAppByNameOrIDQuery,
	"app_resource_delete_by_app":               appResourceDeleteByAppQuery,
	"app_resource_delete_by_resource":          appResourceDeleteByResourceQuery,
	"app_resource_delete_by_resource_and_app":  appResourceDeleteByResourceAndAppQuery,
	"resource_set_owner_app":                   resourceSetOwnerAppQuery,
	"domain_migration_insert":                  domainMigrationInsert,
	"backup_insert":                            backupInsert,
	"backup_update":                            backupUpdate,
	"backup_select_latest":                     backupSelectLatest,
	"sink_list":                                sinkListQuery,
	"sink_list_since":                          sinkListSinceQuery,
	"sink_select":                              sinkSelectQuery,
	"sink_insert":                              sinkInsertQuery,
	"sink_delete":                              sinkDeleteQuery,
	"sink_list_app":                            sinkListAppQuery,
	"sink_count_app":                           sinkCountAppQuery,
	"sink_delete_app":                          sinkDeleteAppQuery,
	"app_hold_sinks":                           appHoldSinksQuery,
	"volume_list":                              volumeListQuery,
	"volume_app_list":                          volumeAppListQuery,
	"volume_list_since":                        volumeListSinceQuery,
	"volume_select":                            volumeSelectQuery,
	"volume_insert":                            volumeInsertQuery,
	"volume_decommission":                      volumeDecommissionQuery,
	"volume_decommission_app":                  volumeDecommissionAppQuery,
	"volume_release_left_over":                 volumeReleaseLeftOverQuery,
	"volume_list_orphaned":                     volumeListOrphanedQuery,
	"http_route_list":                          httpRouteListQuery,
	"http_route_list_by_ids":                   httpRouteListByIDsQuery,
	"http_route_list_by_parent_ref":            httpRouteListByParentRefQuery,
	"http_route_insert":                        httpRouteInsertQuery,
	"http_route_select":                        httpRouteSelectQuery,
	"http_route_update":                        httpRouteUpdateQuery,
	"http_route_concurrency_for_parent":        httpRouteConcurrencyForParentQuery,
	"http_route_set_concurrency":               httpRouteSetConcurrencyQuery,
	"http_route_delete":                        httpRouteDeleteQuery,
	"route_list_page":                          routeListPageQuery,
	"route_list_page_user":                     routeListPageUserQuery,
	"route_leads_to_app_name":                  routeLeadsToAppNameQuery,
	"tcp_route_list":                           tcpRouteListQuery,
	"tcp_route_list_by_ids":                    tcpRouteListByIDsQuery,
	"tcp_route_list_by_parent_ref":             tcpRouteListByParentRefQuery,
	"tcp_route_insert":                         tcpRouteInsertQuery,
	"tcp_route_select":                         tcpRouteSelectQuery,
	"tcp_route_update":                         tcpRouteUpdateQuery,
	"tcp_route_delete":                         tcpRouteDeleteQuery,
	"certificate_insert":                       certificateInsertQuery,
	"route_certificate_delete_by_route_id":     routeCertificateDeleteByRouteIDQuery,
	"route_certificate_insert":                 routeCertificateInsertQuery,
	"tcp_route_certificate_delete_by_route_id": tcpRouteCertificateDeleteByRouteIDQuery,
	"tcp_route_certificate_insert":             tcpRouteCertificateInsertQuery,
	"managed_certificate_list":                 managedCertificateListQuery,
	"managed_certificate_list_since":           managedCertificateListSinceQuery,
	"managed_certificate_select":               managedCertificateSelectQuery,
	"managed_certificate_select_by_domain":     managedCertificateSelectByDomainQuery,
	"managed_certificate_select_by_route_id":   managedCertificateSelectByRouteIDQuery,
	"managed_certificate_insert":               managedCertificateInsertQuery,
	"managed_certificate_update":               managedCertificateUpdateQuery,
	"managed_certificate_update_route_id":      managedCertificateUpdateRouteIDQuery,
	"managed_certificate_delete":               managedCertificateDeleteQuery,
	"managed_certificate_list_expiring":        managedCertificateListExpiringQuery,
	"managed_certificate_list_by_status":       managedCertificateListByStatusQuery,
	"acme_config_select":                       acmeConfigSelectQuery,
	"acme_config_update":                       acmeConfigUpdateQuery,
	"runtime_profile_list":                     runtimeProfileListQuery,
	"runtime_profile_select":                   runtimeProfileSelectQuery,
	"runtime_profile_select_by_name":           runtimeProfileSelectByNameQuery,
	"runtime_profile_insert":                   runtimeProfileInsertQuery,
	"runtime_profile_update":                   runtimeProfileUpdateQuery,
	"runtime_profile_delete":                   runtimeProfileDeleteQuery,
	"runtime_settings_select":                  runtimeSettingsSelectQuery,
	"runtime_settings_update":                  runtimeSettingsUpdateQuery,
	"build_pending_list":                       buildPendingListQuery,
	"build_spec_select":                        buildSpecSelectQuery,
	"db_runtime_list":                          dbRuntimeListQuery,
	"db_runtime_insert":                        dbRuntimeInsertQuery,
	"db_runtime_delete_all":                    dbRuntimeDeleteAllQuery,
	"db_runtime_settings_select":               dbRuntimeSettingsSelectQuery,
	"db_runtime_settings_lock":                 dbRuntimeSettingsLockQuery,
	"db_runtime_settings_update":               dbRuntimeSettingsUpdateQuery,
	"app_sync_gc_keep":                         appSyncGCKeepQuery,
	"github_app_config_select":                 githubAppConfigSelectQuery,
	"github_app_config_update":                 githubAppConfigUpdateQuery,
	"github_repo_select_by_app":                githubRepoSelectByAppQuery,
	"github_repo_list_by_repo":                 githubRepoListByRepoQuery,
	"github_repo_list_all":                     githubRepoListAllQuery,
	"github_repo_insert":                       githubRepoInsertQuery,
	"github_repo_update":                       githubRepoUpdateQuery,
	"github_repo_set_pending":                  githubRepoSetPendingQuery,
	"github_repo_set_pending_after":            githubRepoSetPendingQuery + ` AND (pending_sha IS NULL OR pending_sha = $6)`,
	"github_repo_move_pending":                 githubRepoSetPendingQuery + ` AND pending_sha = $6`,
	"github_repo_claim_pending":                githubRepoClaimPendingQuery,
	"github_repo_restore_pending":              githubRepoRestorePendingQuery,
	"github_repo_record_deploy":                githubRepoRecordDeployQuery,
	"github_repo_delete":                       githubRepoDeleteQuery,
	"app_build_lock_acquire":                   appBuildLockAcquireQuery,
	"app_build_lock_select":                    appBuildLockSelectQuery,
	"app_build_lock_release":                   appBuildLockReleaseQuery,
	"build_lock_acquire":                       buildLockAcquireQuery,
	"build_lock_select":                        buildLockSelectQuery,
	"build_lock_release":                       buildLockReleaseQuery,
	"job_run_key_prune":                        jobRunKeyPruneQuery,
	"job_run_key_insert":                       jobRunKeyInsertQuery,
	"job_run_key_select":                       jobRunKeySelectQuery,
	"job_run_key_others":                       jobRunKeyOthersQuery,
	"job_run_key_mark_started":                 jobRunKeyMarkStartedQuery,
	"job_run_key_renew":                        jobRunKeyRenewQuery,
	"job_run_key_release":                      jobRunKeyReleaseQuery,
	"job_run_key_take_over":                    jobRunKeyTakeOverQuery,
}

// PreparedSQL is the SQL text of a prepared statement, "" if the name is
// unknown. pgx logs the text, not the name, so query-count tests use this.
func PreparedSQL(name string) string {
	return preparedStatements[name]
}

// prepareTimeout bounds each statement that a new connection prepares. That
// waits for a lock on every table in it, and nothing else bounds it: the
// AcquireTimeout of the pool counts only the wait for a free connection.
var prepareTimeout = 30 * time.Second

// PrepareStatements sets a new pool connection up. When a table is locked for
// long it fails, the pool drops the connection, and the next query tries again.
func PrepareStatements(conn *pgx.Conn) error {
	if _, err := conn.Exec(fmt.Sprintf("SET statement_timeout = %d", prepareTimeout.Milliseconds())); err != nil {
		return err
	}
	for name, sql := range preparedStatements {
		if _, err := conn.Prepare(name, sql); err != nil {
			return err
		}
	}
	if err := que.PrepareStatements(conn); err != nil {
		return err
	}
	_, err := conn.Exec("RESET statement_timeout")
	return err
}

const (
	// misc
	pingQuery = `SELECT 1`
	// How to write a stored secret, until the transaction ends: see newSealer.
	secretsWriteKeyQuery = `SELECT secrets_write_key()`
	// app build locks (EDGE-09): the insert takes a free or expired lease, or
	// renews the caller's own; it returns no row while another holder's
	// lease is live.
	appBuildLockAcquireQuery = `
INSERT INTO app_build_locks (app_id, holder, description, acquired_at, expires_at)
VALUES ($1, $2, $3, now(), now() + $4::int * interval '1 second')
ON CONFLICT (app_id) DO UPDATE SET
	holder = EXCLUDED.holder,
	description = EXCLUDED.description,
	acquired_at = CASE WHEN app_build_locks.holder = EXCLUDED.holder AND app_build_locks.expires_at > now()
		THEN app_build_locks.acquired_at ELSE now() END,
	expires_at = EXCLUDED.expires_at
WHERE app_build_locks.holder = EXCLUDED.holder OR app_build_locks.expires_at <= now()
RETURNING app_id, holder, description, acquired_at, expires_at`
	appBuildLockSelectQuery = `
SELECT app_id, holder, description, acquired_at, expires_at FROM app_build_locks
WHERE app_id = $1 AND expires_at > now()`
	appBuildLockReleaseQuery = `DELETE FROM app_build_locks WHERE app_id = $1 AND holder = $2`

	// idempotency keys of detached run requests (EDGE-80)
	jobRunKeyPruneQuery = `
DELETE FROM job_run_keys WHERE created_at < now() - $1::int * interval '1 second'`
	jobRunKeyInsertQuery = `
INSERT INTO job_run_keys (app_id, run_key, request_hash, job_id, host_id, job)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (app_id, run_key) DO NOTHING
RETURNING job_id`
	jobRunKeySelectQuery = `
SELECT request_hash, job, started_at IS NOT NULL, extract(epoch FROM now() - created_at)::float8, (extract(epoch FROM created_at) * 1000000)::bigint
FROM job_run_keys WHERE app_id = $1 AND run_key = $2`
	jobRunKeyOthersQuery = `
SELECT run_key FROM job_run_keys
WHERE app_id = $1 AND request_hash = $2 AND starts_with(run_key, $3) AND run_key <> $4
ORDER BY created_at DESC`
	jobRunKeyMarkStartedQuery = `
UPDATE job_run_keys SET started_at = COALESCE(started_at, now())
WHERE app_id = $1 AND run_key = $2 AND job_id = $3
RETURNING job_id`
	// the claim's age restarts: the start grace is measured from the moment
	// the job is sent to its host
	jobRunKeyRenewQuery = `
UPDATE job_run_keys SET created_at = now()
WHERE app_id = $1 AND run_key = $2 AND job_id = $3 AND started_at IS NULL
RETURNING job_id`
	jobRunKeyReleaseQuery = `
DELETE FROM job_run_keys
WHERE app_id = $1 AND run_key = $2 AND job_id = $3 AND started_at IS NULL`
	// only the claim as it was read: a renewal in between (created_at moved)
	// means its request is alive and about to send its job
	jobRunKeyTakeOverQuery = `
UPDATE job_run_keys SET job_id = $4, host_id = $5, job = $6, created_at = now()
WHERE app_id = $1 AND run_key = $2 AND job_id = $3 AND started_at IS NULL AND (extract(epoch FROM created_at) * 1000000)::bigint = $7
RETURNING job_id`
	// keyed build locks (EDGE-40): the same lease for a name that is not an
	// app, such as a pipeline's preview repo cache
	buildLockAcquireQuery = `
INSERT INTO build_locks (lock_key, holder, description, acquired_at, expires_at)
VALUES ($1, $2, $3, now(), now() + $4::int * interval '1 second')
ON CONFLICT (lock_key) DO UPDATE SET
	holder = EXCLUDED.holder,
	description = EXCLUDED.description,
	acquired_at = CASE WHEN build_locks.holder = EXCLUDED.holder AND build_locks.expires_at > now()
		THEN build_locks.acquired_at ELSE now() END,
	expires_at = EXCLUDED.expires_at
WHERE build_locks.holder = EXCLUDED.holder OR build_locks.expires_at <= now()
RETURNING lock_key, holder, description, acquired_at, expires_at`
	buildLockSelectQuery = `
SELECT lock_key, holder, description, acquired_at, expires_at FROM build_locks
WHERE lock_key = $1 AND expires_at > now()`
	buildLockReleaseQuery = `DELETE FROM build_locks WHERE lock_key = $1 AND holder = $2`
	// apps
	appListQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps WHERE deleted_at IS NULL ORDER BY created_at DESC`
	// $1 is app ids (uuid text), $2 names. One read for a batch of app
	// references, the same rows selectApp returns one at a time.
	appListByRefsQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps WHERE deleted_at IS NULL AND (app_id = ANY($1::text[]::uuid[]) OR name = ANY($2::text[]))`
	// The apps with these names, and those of the system that serve one of them for
	// another app: serves is that name then.
	appListServiceOwnersQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by, NULL AS serves
FROM apps WHERE deleted_at IS NULL AND name = ANY($1::text[])
UNION ALL
SELECT a.app_id, a.name, a.meta, a.strategy, a.release_id, a.deploy_timeout, a.created_at, a.updated_at, a.owner_account, a.created_by, s.name
FROM apps a JOIN releases r ON r.release_id = a.release_id, unnest(r.service_aliases) s(name)
WHERE a.deleted_at IS NULL AND a.meta->>'flynn-system-app' = 'true'
AND s.name = ANY($1::text[])
UNION ALL
SELECT a.app_id, a.name, a.meta, a.strategy, a.release_id, a.deploy_timeout, a.created_at, a.updated_at, a.owner_account, a.created_by, f.name
FROM apps a, unnest(a.former_names) f(name)
WHERE a.deleted_at IS NULL AND a.former_names <> '{}' AND a.former_names && $1::text[]
AND a.meta->>'flynn-system-app' = 'true' AND f.name = ANY($1::text[])`
	appListByOwnerQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps WHERE deleted_at IS NULL AND owner_account = $1 ORDER BY created_at DESC`
	appListPluginsQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps WHERE deleted_at IS NULL AND COALESCE(meta->>'flynn-plugin', '') = 'true' ORDER BY created_at DESC`
	appListPageQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps
WHERE
  deleted_at IS NULL
AND
  CASE WHEN array_length($2::text[], 1) > 0 THEN app_id::text = ANY($2::text[]) ELSE true END
AND
  match_label_filters($3, meta)
AND
CASE WHEN $1::timestamptz IS NOT NULL THEN created_at <= $1::timestamptz ELSE true END
ORDER BY created_at DESC
LIMIT $4;
`
	// HTTP pages. Do not use app_list_page here: that cursor is created_at <=
	// with no app_id, so equal timestamps repeat. gRPC StreamApps still uses it.
	// $1 drop internal (system or platform name, unless flynn-plugin)
	// $2 platform names
	// $3 restrict to owner or grants
	// $4 owner_account
	// $5 grant ids
	// $6 before
	// $7 before_id
	// $8 limit, NULL for no limit
	appVisibleListPageQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps
WHERE deleted_at IS NULL
AND (
  NOT $1::bool
  OR COALESCE(meta->>'flynn-plugin', '') = 'true'
  OR (
    COALESCE(meta->>'flynn-system-app', '') <> 'true'
    AND NOT (name = ANY($2::text[]))
  )
)
AND (
  NOT $3::bool
  OR owner_account = $4::text
  OR app_id::text = ANY($5::text[])
)
AND (
  $6::timestamptz IS NULL
  OR created_at < $6::timestamptz
  OR ($7::text <> '' AND created_at = $6::timestamptz AND app_id::text < $7::text)
)
ORDER BY created_at DESC, app_id DESC
LIMIT $8::bigint
`
	appSelectByNameQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps WHERE deleted_at IS NULL AND name = $1`
	// An event of the app, and all else that refers to it, does not wait for this lock. What
	// must wait takes appHoldQuery.
	appSelectByNameForUpdateQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps WHERE deleted_at IS NULL AND name = $1 FOR NO KEY UPDATE`
	appSelectByNameOrIDQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps WHERE deleted_at IS NULL AND (app_id = $1 OR name = $2) ORDER BY (app_id = $1) DESC LIMIT 1`
	appSelectByNameOrIDForUpdateQuery = `
SELECT app_id, name, meta, strategy, release_id, deploy_timeout, created_at, updated_at, owner_account, created_by
FROM apps WHERE deleted_at IS NULL AND (app_id = $1 OR name = $2) ORDER BY (app_id = $1) DESC LIMIT 1 FOR NO KEY UPDATE`
	appInsertQuery = `
INSERT INTO apps (app_id, name, meta, strategy, deploy_timeout, owner_account, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING created_at, updated_at`
	appUpdateStrategyQuery = `
UPDATE apps SET strategy = $2, updated_at = now() WHERE app_id = $1`
	appUpdateNameQuery = `
UPDATE apps SET name = $2, updated_at = now() WHERE app_id = $1`
	// It waits for a rename and for nothing else.
	appHoldQuery = `
SELECT name FROM apps WHERE app_id = $1 FOR SHARE`
	appUpdateMetaQuery = `
UPDATE apps SET meta = $2, updated_at = now() WHERE app_id = $1`
	appSetDeletingQuery = `
UPDATE apps SET meta = COALESCE(meta, '{}'::jsonb) || jsonb_build_object('flynn-controller.deleting', COALESCE(meta->>'flynn-controller.deleting', $2::text)), updated_at = now()
WHERE app_id = $1 AND deleted_at IS NULL`
	appSetDeletionErrorQuery = `
UPDATE apps SET meta = COALESCE(meta, '{}'::jsonb) || jsonb_build_object('flynn-controller.deletion-error', $2::text), updated_at = now()
WHERE app_id = $1 AND deleted_at IS NULL`
	appUpdateReleaseQuery = `
UPDATE apps SET release_id = $2, updated_at = now() WHERE app_id = $1
RETURNING updated_at`
	appUpdateDeployTimeoutQuery = `
UPDATE apps SET deploy_timeout = $2, updated_at = now() WHERE app_id = $1`
	appDeleteQuery = `
UPDATE apps SET deleted_at = now() WHERE app_id = $1 AND deleted_at IS NULL`
	appNextNameIDQuery = `
SELECT nextval('name_ids')`
	appGetReleaseQuery = `
SELECT r.release_id, r.app_id,
  ARRAY(
	SELECT a.artifact_id
	FROM release_artifacts a
	WHERE a.release_id = r.release_id AND a.deleted_at IS NULL
	ORDER BY a.index
  ), r.env, r.processes, r.meta, r.created_at
FROM apps a JOIN releases r USING (release_id) WHERE a.app_id = $1 AND r.deleted_at IS NULL`

	releaseListQuery = `
SELECT r.release_id, r.app_id,
  ARRAY(
	SELECT a.artifact_id
	FROM release_artifacts a
	WHERE a.release_id = r.release_id AND a.deleted_at IS NULL
	ORDER BY a.index
  ), r.env, r.processes, r.meta, r.created_at
FROM releases r WHERE r.deleted_at IS NULL ORDER BY r.created_at DESC`
	releaseListPageQuery = `
SELECT r.release_id, r.app_id,
  ARRAY(
    SELECT a.artifact_id
    FROM release_artifacts a
    WHERE a.release_id = r.release_id AND a.deleted_at IS NULL
    ORDER BY a.index
  ), r.env, r.processes, r.meta, r.created_at
FROM releases r
WHERE
  CASE WHEN array_length($1::text[], 1) > 0 THEN r.app_id::text = ANY($1::text[]) ELSE true END
AND
  CASE WHEN array_length($2::text[], 1) > 0 THEN r.release_id::text = ANY($2::text[]) ELSE true END
AND
  match_label_filters($4, r.meta)
AND
  CASE WHEN $3::timestamptz IS NOT NULL THEN r.created_at <= $3::timestamptz ELSE true END
ORDER BY r.created_at DESC
LIMIT $5
`
	releaseSelectQuery = `
SELECT r.release_id, r.app_id,
  ARRAY(
	SELECT a.artifact_id
	FROM release_artifacts a
	WHERE a.release_id = r.release_id AND a.deleted_at IS NULL
	ORDER BY a.index
  ), r.env, r.processes, r.meta, r.created_at
FROM releases r WHERE r.release_id = $1 AND r.deleted_at IS NULL`
	releaseInsertQuery = `
INSERT INTO releases (release_id, app_id, env, processes, meta, service_aliases)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`
	// A dot is what comes after a dash, so this is every service that starts with "$2-".
	// The LIMIT keeps it one look into the index for each app.
	appsDeclareServiceQuery = `
SELECT EXISTS (
  SELECT 1 FROM apps a, LATERAL (
    SELECT 1 FROM release_services s
    WHERE s.app_id = a.app_id AND s.service >= $2::text || '-' AND s.service < $2::text || '.'
    LIMIT 1
  ) declared
  WHERE a.name = ANY($1::text[]) AND a.deleted_at IS NULL
    AND a.meta->>'flynn-system-app' IS DISTINCT FROM 'true')`
	// $1 the names of the apps that can have such a service, $2 the name, $3 the account
	otherAccountsUseNameQuery = `
SELECT EXISTS (
  SELECT 1 FROM apps a
  WHERE a.name = ANY($1::text[]) AND a.deleted_at IS NULL
    AND a.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
    AND lower(COALESCE(a.owner_account, '')) <> lower($3::text)
    AND (a.name || '-web' = $2::text OR EXISTS (
      SELECT 1 FROM release_services s
      WHERE s.app_id = a.app_id AND s.service >= $2::text || '-' AND s.service < $2::text || '.')))`
	// $1 the app, $2 the account that it goes to
	appUsesNamesOfOtherAccountsQuery = `
SELECT EXISTS (
  SELECT 1 FROM apps a JOIN apps o ON left(o.name, length(a.name) + 1) = a.name || '-'
  WHERE a.app_id = $1 AND o.deleted_at IS NULL
    AND o.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
    AND lower(COALESCE(o.owner_account, '')) <> lower($2::text)
    AND (o.name = a.name || '-web' OR EXISTS (
      SELECT 1 FROM release_services s
      WHERE s.app_id = a.app_id AND s.service >= o.name || '-' AND s.service < o.name || '.')))`
	releaseUpdateProcessesQuery = `
UPDATE releases SET processes = $1 WHERE release_id = $2 AND deleted_at IS NULL`
	releaseMarkBlobReapedQuery = `
UPDATE releases SET meta = jsonb_merge(
	CASE WHEN meta = 'null' OR meta IS NULL THEN '{}'::jsonb ELSE meta END,
	jsonb_build_object('gc.blob_reaped', 'true')
) WHERE release_id = $1 AND deleted_at IS NULL`
	releaseAppListQuery = `
SELECT r.release_id, r.app_id,
  ARRAY(
	SELECT a.artifact_id
	FROM release_artifacts a
	WHERE a.release_id = r.release_id AND a.deleted_at IS NULL
	ORDER BY a.index
  ), r.env, r.processes, r.meta, r.created_at
FROM releases r WHERE r.app_id = $1 AND r.deleted_at IS NULL ORDER BY r.created_at DESC`
	releaseAppListPageQuery = `
SELECT r.release_id, r.app_id,
  ARRAY(
	SELECT a.artifact_id
	FROM release_artifacts a
	WHERE a.release_id = r.release_id AND a.deleted_at IS NULL
	ORDER BY a.index
  ), r.env, r.processes, r.meta, r.created_at
FROM releases r
WHERE r.app_id = $1 AND r.deleted_at IS NULL
AND (
  $2::timestamptz IS NULL
  OR r.created_at < $2::timestamptz
  OR ($3::text <> '' AND r.created_at = $2::timestamptz AND r.release_id::text < $3::text)
)
ORDER BY r.created_at DESC, r.release_id DESC
LIMIT $4`
	releaseArtifactsInsertQuery = `
INSERT INTO release_artifacts (release_id, artifact_id, index) VALUES ($1, $2, $3)`
	releaseArtifactsDeleteQuery = `
UPDATE release_artifacts SET deleted_at = now() WHERE release_id = $1 AND artifact_id = $2 AND deleted_at IS NULL`
	// releaseImagesOfQuery is which of the images $3 a release of the apps $1, or the
	// release $2, has.
	releaseImagesOfQuery = `
SELECT DISTINCT a.artifact_id FROM releases r JOIN release_artifacts a USING (release_id)
WHERE (r.app_id = ANY($1::uuid[]) OR r.release_id = $2::uuid) AND r.deleted_at IS NULL
AND a.artifact_id = ANY($3::uuid[]) AND a.deleted_at IS NULL`
	// releaseAppsWithImageQuery is which of the apps $1 have a release with the image $2.
	releaseAppsWithImageQuery = `
SELECT DISTINCT r.app_id FROM releases r JOIN release_artifacts a USING (release_id)
WHERE r.app_id = ANY($1::uuid[]) AND r.deleted_at IS NULL
AND a.artifact_id = $2::uuid AND a.deleted_at IS NULL`
	releaseDeleteQuery = `
UPDATE releases SET deleted_at = now() WHERE release_id = $1 AND deleted_at IS NULL`
	artifactListQuery = `
SELECT artifact_id, type, uri, meta, manifest, hashes, size, layer_url_template, created_at FROM artifacts
WHERE deleted_at IS NULL ORDER BY created_at DESC`
	artifactListIDsQuery = `
SELECT artifact_id, type, uri, meta, manifest, hashes, size, layer_url_template, created_at FROM artifacts
WHERE deleted_at IS NULL AND artifact_id = ANY($1)`
	artifactSelectQuery = `
SELECT artifact_id, type, uri, meta, manifest, hashes, size, layer_url_template, created_at FROM artifacts
WHERE artifact_id = $1 AND deleted_at IS NULL`
	artifactSelectByTypeAndURIQuery = `
SELECT artifact_id, meta, manifest, hashes, size, layer_url_template, created_at FROM artifacts WHERE type = $1 AND uri = $2 AND deleted_at IS NULL`
	artifactInsertQuery = `
INSERT INTO artifacts (artifact_id, type, uri, meta, manifest, hashes, size, layer_url_template) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING created_at`
	artifactDeleteQuery = `
UPDATE artifacts SET deleted_at = now() WHERE artifact_id = $1 AND deleted_at IS NULL`
	artifactReleaseCountQuery = `
SELECT COUNT(*) FROM release_artifacts WHERE artifact_id = $1 AND deleted_at IS NULL`
	// artifactLayerCountQuery counts the live artifacts that name layer id
	// $1 under layer template $2, i.e. the same stored object (EDGE-35: two
	// apps can hold the same layer id under their own prefixes).
	artifactLayerCountQuery = `
SELECT COUNT(*) FROM (
  SELECT jsonb_array_elements(jsonb_array_elements(manifest->'rootfs')->'layers')->'id' AS layer_id
  FROM artifacts
  WHERE deleted_at IS NULL AND COALESCE(layer_url_template, '') = $2
) AS l WHERE l.layer_id = $1`
	deploymentInsertQuery = `
INSERT INTO deployments (deployment_id, app_id, old_release_id, new_release_id, type, strategy, processes, tags, deploy_timeout, deploy_batch_size, started_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, CASE WHEN $11::boolean THEN now() END) RETURNING created_at`
	deploymentListUnfinishedQuery = `
SELECT deployment_id, app_id, old_release_id, new_release_id, strategy, deployment_status(deployment_id),
  processes, tags, deploy_timeout, deploy_batch_size, created_at, finished_at, type
FROM deployments
WHERE app_id = $1 AND finished_at IS NULL
ORDER BY created_at DESC`
	deploymentSelectLatestUnfinishedQuery = deploymentListUnfinishedQuery + `
LIMIT 1`
	deploymentStartNextQuery = `
WITH next AS (
  SELECT deployment_id FROM deployments
  WHERE app_id = $1 AND finished_at IS NULL AND started_at IS NULL
  ORDER BY created_at ASC
  FOR UPDATE SKIP LOCKED
  LIMIT 1
)
UPDATE deployments d SET started_at = now()
FROM next
WHERE d.deployment_id = next.deployment_id
AND NOT EXISTS (
  SELECT 1 FROM deployments r
  WHERE r.app_id = $1 AND r.finished_at IS NULL AND r.started_at IS NOT NULL
)
RETURNING d.deployment_id`
	deploymentUpdateFinishedAtQuery = `
UPDATE deployments SET finished_at = $2 WHERE deployment_id = $1`
	deploymentUpdateFinishedAtNowQuery = `
UPDATE deployments SET finished_at = now() WHERE deployment_id = $1`
	deploymentFinishQuery = `
UPDATE deployments SET finished_at = now()
WHERE deployment_id = $1 AND finished_at IS NULL
RETURNING app_id, new_release_id`
	deploymentClaimQuery = `
UPDATE deployments SET claimed_by = $2, claimed_at = now()
WHERE deployment_id = $1 AND finished_at IS NULL
  AND (claimed_by IS NULL OR claimed_by = $2 OR claimed_at < now() - $3::float8 * interval '1 second')
RETURNING counted, COALESCE(started_at, created_at)`
	deploymentSetCountsQuery = `
UPDATE deployments SET processes = $3, tags = $4, counted = true
WHERE deployment_id = $1 AND claimed_by = $2 AND finished_at IS NULL
RETURNING deployment_id::text`
	deploymentKeepClaimQuery = `
UPDATE deployments SET claimed_at = now() WHERE deployment_id = $1 AND claimed_by = $2
RETURNING deployment_id::text`
	deploymentReleaseClaimQuery = `
UPDATE deployments SET claimed_by = NULL, claimed_at = NULL WHERE deployment_id = $1 AND claimed_by = $2`
	deploymentRollbackStartedQuery = `
SELECT created_at, COALESCE(data->>'progress', '') FROM events
WHERE object_type = 'deployment' AND object_id = $1 AND data->>'rolling_back' = 'true'
ORDER BY created_at DESC LIMIT 1`
	deploymentDeleteQuery = `
DELETE FROM deployments WHERE deployment_id = $1`
	deploymentSelectQuery = `
SELECT deployment_id, app_id, old_release_id, new_release_id, strategy, deployment_status(deployment_id),
  processes, tags, deploy_timeout, deploy_batch_size, created_at, finished_at, type
FROM deployments
WHERE deployment_id = $1`
	deploymentSelectOpenQuery = `
SELECT deployment_id, app_id, old_release_id, new_release_id, strategy, deployment_status(deployment_id),
  processes, tags, deploy_timeout, deploy_batch_size, created_at, finished_at, type
FROM deployments
WHERE app_id = $1 AND finished_at IS NULL AND started_at IS NOT NULL
LIMIT 1`
	deploymentQueJobQuery = `
SELECT locked_until, EXISTS (
  SELECT 1 FROM deployments
  WHERE deployment_id = $1::text::uuid AND claimed_at >= now() - $2::float8 * interval '1 second')
FROM que_jobs
WHERE job_class = 'deployment' AND args->>'ID' = $1::text
LIMIT 1`
	deploymentSelectExpandedQuery = `
SELECT d.deployment_id, d.app_id, d.old_release_id, d.new_release_id, d.strategy, deployment_status(d.deployment_id),
  d.processes, d.tags, d.deploy_timeout, d.deploy_batch_size, d.created_at, d.finished_at,
  ARRAY(
    SELECT a.artifact_id
    FROM release_artifacts a
    WHERE a.release_id = old_r.release_id AND a.deleted_at IS NULL
    ORDER BY a.index
  ) AS old_artifact_ids, old_r.env, old_r.processes, old_r.meta, old_r.created_at,
  ARRAY(
    SELECT a.artifact_id
    FROM release_artifacts a
    WHERE a.release_id = new_r.release_id AND a.deleted_at IS NULL
    ORDER BY a.index
  ) AS new_artifact_ids, new_r.env, new_r.processes, new_r.meta, new_r.created_at,
  type
FROM deployments d
LEFT OUTER JOIN releases old_r
  ON d.old_release_id = old_r.release_id
LEFT OUTER JOIN releases new_r
  ON d.new_release_id = new_r.release_id
WHERE d.deployment_id = $1
LIMIT 1
`
	deploymentListQuery = `
SELECT deployment_id, app_id, old_release_id, new_release_id, strategy, deployment_status(deployment_id),
  processes, tags, deploy_timeout, deploy_batch_size, created_at, finished_at, type
FROM deployments
WHERE app_id = $1 ORDER BY created_at DESC`
	deploymentListCountQuery = `
SELECT deployment_id, app_id, old_release_id, new_release_id, strategy, deployment_status(deployment_id),
  processes, tags, deploy_timeout, deploy_batch_size, created_at, finished_at, type
FROM deployments
WHERE app_id = $1
AND (
  $2::timestamptz IS NULL
  OR created_at < $2::timestamptz
  OR ($3::text <> '' AND created_at = $2::timestamptz AND deployment_id::text < $3::text)
)
ORDER BY created_at DESC, deployment_id DESC
LIMIT $4`
	deploymentListPageQuery = `
SELECT d.deployment_id, d.app_id, d.old_release_id, d.new_release_id, d.strategy, deployment_status(d.deployment_id),
  d.processes, d.tags, d.deploy_timeout, d.deploy_batch_size, d.created_at, d.finished_at,
  ARRAY(
    SELECT a.artifact_id
    FROM release_artifacts a
    WHERE a.release_id = old_r.release_id AND a.deleted_at IS NULL
    ORDER BY a.index
  ) AS old_artifact_ids, old_r.env, old_r.processes, old_r.meta, old_r.created_at,
  ARRAY(
    SELECT a.artifact_id
    FROM release_artifacts a
    WHERE a.release_id = new_r.release_id AND a.deleted_at IS NULL
    ORDER BY a.index
  ) AS new_artifact_ids, new_r.env, new_r.processes, new_r.meta, new_r.created_at,
  type
FROM deployments d
LEFT OUTER JOIN releases old_r
  ON d.old_release_id = old_r.release_id
LEFT OUTER JOIN releases new_r
  ON d.new_release_id = new_r.release_id
WHERE
  CASE WHEN array_length($1::text[], 1) > 0 THEN d.app_id::text = ANY($1::text[]) ELSE true END
AND
  CASE WHEN array_length($2::text[], 1) > 0 THEN d.deployment_id::text = ANY($2::text[]) ELSE true END
AND
  CASE WHEN array_length($3::text[], 1) > 0 THEN deployment_status(d.deployment_id) = ANY($3::text[]) ELSE true END
AND
  CASE WHEN array_length($4::text[], 1) > 0 THEN d.type::text = ANY($4::text[]) ELSE true END
AND
  CASE WHEN $5::timestamptz IS NOT NULL THEN d.created_at <= $5::timestamptz ELSE true END
ORDER BY d.created_at DESC
LIMIT $6
`
	eventSelectQuery = `
SELECT event_id, app_id, object_id, object_type, data, op, created_at
FROM events WHERE event_id = $1`
	eventInsertQuery = `
INSERT INTO events (app_id, object_id, object_type, data)
VALUES ($1, $2, $3, $4)`
	eventInsertOpQuery = `
INSERT INTO events (app_id, object_id, object_type, data, op)
VALUES ($1, $2, $3, $4, $5)`
	eventInsertUniqueQuery = `
INSERT INTO events (app_id, object_id, unique_id, object_type, data)
VALUES ($1, $2, $3, $4, $5) ON CONFLICT (unique_id) DO NOTHING`
	formationListByAppQuery = `
SELECT app_id, release_id, processes, tags, created_at, updated_at
FROM formations WHERE app_id = $1 AND deleted_at IS NULL ORDER BY created_at DESC`
	formationListByReleaseQuery = `
SELECT app_id, release_id, processes, tags, created_at, updated_at
FROM formations WHERE release_id = $1 AND deleted_at IS NULL ORDER BY created_at DESC`
	formationListActiveQuery = `
SELECT
  apps.app_id, apps.name, apps.meta, apps.strategy, apps.release_id,
  apps.deploy_timeout, apps.created_at, apps.updated_at,
  releases.release_id,
  ARRAY(
	SELECT r.artifact_id
	FROM release_artifacts r
	WHERE r.release_id = releases.release_id AND r.deleted_at IS NULL
	ORDER BY r.index
  ),
  releases.meta, releases.env, releases.processes, releases.created_at,
  scale_requests.scale_request_id, scale_requests.old_processes, scale_requests.new_processes,
  scale_requests.old_tags, scale_requests.new_tags, scale_requests.created_at,
  formations.processes, formations.tags, formations.updated_at, formations.deleted_at IS NOT NULL
FROM formations
JOIN apps USING (app_id)
JOIN releases ON releases.release_id = formations.release_id
LEFT OUTER JOIN scale_requests
  ON scale_requests.app_id = formations.app_id
  AND scale_requests.release_id = formations.release_id
  AND scale_requests.state = 'pending'
WHERE (formations.app_id, formations.release_id) IN (
  SELECT app_id, release_id
  FROM formations, json_each_text(formations.processes::json)
  WHERE processes != 'null'
  GROUP BY app_id, release_id
  HAVING SUM(value::int) > 0
)
AND formations.deleted_at IS NULL
ORDER BY formations.updated_at DESC`
	formationListSinceQuery = `
SELECT
  apps.app_id, apps.name, apps.meta, apps.strategy, apps.release_id,
  apps.deploy_timeout, apps.created_at, apps.updated_at,
  releases.release_id,
  ARRAY(
	SELECT r.artifact_id
	FROM release_artifacts r
	WHERE r.release_id = releases.release_id AND r.deleted_at IS NULL
	ORDER BY r.index
  ),
  releases.meta, releases.env, releases.processes, releases.created_at,
  scale_requests.scale_request_id, scale_requests.old_processes, scale_requests.new_processes,
  scale_requests.old_tags, scale_requests.new_tags, scale_requests.created_at,
  formations.processes, formations.tags, formations.updated_at, formations.deleted_at IS NOT NULL
FROM formations
JOIN apps USING (app_id)
JOIN releases ON releases.release_id = formations.release_id
LEFT OUTER JOIN scale_requests
  ON scale_requests.app_id = formations.app_id
  AND scale_requests.release_id = formations.release_id
  AND scale_requests.state = 'pending'
WHERE formations.updated_at >= $1 AND formations.deleted_at IS NULL
ORDER BY formations.updated_at DESC`
	formationSelectQuery = `
SELECT app_id, release_id, processes, tags, created_at, updated_at
FROM formations WHERE app_id = $1 AND release_id = $2 AND deleted_at IS NULL`
	formationSelectExpandedQuery = `
SELECT
  apps.app_id, apps.name, apps.meta, apps.strategy, apps.release_id,
  apps.deploy_timeout, apps.created_at, apps.updated_at,
  releases.release_id,
  ARRAY(
	SELECT a.artifact_id
	FROM release_artifacts a
	WHERE a.release_id = releases.release_id AND a.deleted_at IS NULL
	ORDER BY a.index
  ),
  releases.meta, releases.env, releases.processes, releases.created_at,
  scale_requests.scale_request_id, scale_requests.old_processes, scale_requests.new_processes,
  scale_requests.old_tags, scale_requests.new_tags, scale_requests.created_at,
  formations.processes, formations.tags, formations.updated_at, formations.deleted_at IS NOT NULL
FROM formations
JOIN apps USING (app_id)
JOIN releases ON releases.release_id = formations.release_id
LEFT OUTER JOIN scale_requests
  ON scale_requests.app_id = formations.app_id
  AND scale_requests.release_id = formations.release_id
  AND scale_requests.state = 'pending'
WHERE formations.app_id = $1 AND formations.release_id = $2`
	formationInsertQuery = `
INSERT INTO formations (app_id, release_id, processes, tags)
VALUES ($1, $2, $3, $4)
ON CONFLICT ON CONSTRAINT formations_pkey DO UPDATE
SET processes = $3, tags = $4, updated_at = now(), deleted_at = NULL
RETURNING created_at, updated_at`
	formationDeleteQuery = `
UPDATE formations SET deleted_at = now(), processes = NULL, updated_at = now()
WHERE app_id = $1 AND release_id = $2 AND deleted_at IS NULL`
	formationDeleteByAppQuery = `
UPDATE formations SET deleted_at = now(), processes = NULL, updated_at = now()
WHERE app_id = $1 AND deleted_at IS NULL`
	scaleRequestInsertQuery = `
INSERT INTO scale_requests (scale_request_id, app_id, release_id, state, old_processes, new_processes, old_tags, new_tags)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING created_at, updated_at`
	scaleRequestCancelQuery = `
WITH updated AS (
	UPDATE scale_requests SET state = 'cancelled', updated_at = now() WHERE app_id = $1 AND release_id = $2 AND state != 'cancelled'
	RETURNING *
)
SELECT scale_request_id, app_id, release_id, state, old_processes, new_processes, old_tags, new_tags, created_at, updated_at
FROM updated
ORDER BY created_at DESC`
	scaleRequestUpdateQuery = `
UPDATE scale_requests SET state = $2, updated_at = now() WHERE scale_request_id = $1
RETURNING updated_at`
	scaleRequestListQuery = `
SELECT s.scale_request_id, s.app_id, s.release_id, s.state, s.old_processes, s.new_processes, s.old_tags, s.new_tags, s.created_at, s.updated_at
FROM scale_requests s
WHERE
  CASE WHEN array_length($1::text[], 1) > 0 THEN s.app_id::text = ANY($1::text[]) ELSE true END
AND
  CASE WHEN array_length($2::text[], 1) > 0 THEN s.release_id::text = ANY($2::text[]) ELSE true END
AND
  CASE WHEN array_length($3::text[], 1) > 0 THEN s.scale_request_id::text = ANY($3::text[]) ELSE true END
AND
  CASE WHEN array_length($4::text[], 1) > 0 THEN s.state = ANY($4::text[]) ELSE true END
AND
  CASE WHEN $5::timestamptz IS NOT NULL THEN s.created_at <= $5::timestamptz ELSE true END
ORDER BY s.created_at DESC
LIMIT $6
`
	jobListQuery = `
SELECT
  cluster_id, job_id, host_id, app_id, release_id, process_type, state, meta,
  exit_status, host_error, run_at, restarts, created_at, updated_at, args, layers_at,
  ARRAY(
    SELECT job_volumes.volume_id
    FROM job_volumes
    WHERE job_volumes.job_id = job_cache.job_id
    ORDER BY job_volumes.index
  )
FROM job_cache WHERE app_id = $1 ORDER BY created_at DESC`
	jobListPageQuery = `
SELECT
  cluster_id, job_id, host_id, app_id, release_id, process_type, state, meta,
  exit_status, host_error, run_at, restarts, created_at, updated_at, args, layers_at,
  ARRAY(
    SELECT job_volumes.volume_id
    FROM job_volumes
    WHERE job_volumes.job_id = job_cache.job_id
    ORDER BY job_volumes.index
  )
FROM job_cache
WHERE app_id = $1
AND (
  $2::timestamptz IS NULL
  OR created_at < $2::timestamptz
  OR ($3::text <> '' AND created_at = $2::timestamptz AND job_id::text < $3::text)
)
AND (
  NOT $5::bool
  OR (
    process_type IS NULL
    OR (
      process_type <> 'slugbuilder' AND process_type NOT LIKE 'slugbuilder-%'
      AND process_type <> 'dockerbuilder' AND process_type NOT LIKE 'dockerbuilder-%'
      AND process_type <> 'slugrunner' AND process_type NOT LIKE 'slugrunner-%'
    )
  )
)
ORDER BY created_at DESC, job_id DESC
LIMIT $4`
	jobListActiveAppQuery = `
SELECT
  cluster_id, job_id, host_id, app_id, release_id, process_type, state, meta,
  exit_status, host_error, run_at, restarts, created_at, updated_at, args, layers_at,
  ARRAY(
    SELECT job_volumes.volume_id
    FROM job_volumes
    WHERE job_volumes.job_id = job_cache.job_id
    ORDER BY job_volumes.index
  )
FROM job_cache
WHERE app_id = $1 AND state IN ('pending', 'blocked', 'starting', 'up', 'stopping')
ORDER BY created_at DESC, job_id DESC`
	jobListActiveQuery = `
SELECT
  cluster_id, job_id, host_id, app_id, release_id, process_type, state, meta,
  exit_status, host_error, run_at, restarts, created_at, updated_at, args, layers_at,
  ARRAY(
    SELECT job_volumes.volume_id
    FROM job_volumes
    WHERE job_volumes.job_id = job_cache.job_id
    ORDER BY job_volumes.index
  )
FROM job_cache WHERE state IN ('pending', 'blocked', 'starting', 'up', 'stopping') ORDER BY updated_at DESC`
	// Paged active jobs. created_at is the cursor: updated_at moves on every
	// persist, so a keyset on it skips jobs that are still up.
	// $1 before, $2 before_id, $3 limit, $4 hide slugrunner (not builders).
	jobListActivePageQuery = `
SELECT
  cluster_id, job_id, host_id, app_id, release_id, process_type, state, meta,
  exit_status, host_error, run_at, restarts, created_at, updated_at, args, layers_at,
  ARRAY(
    SELECT job_volumes.volume_id
    FROM job_volumes
    WHERE job_volumes.job_id = job_cache.job_id
    ORDER BY job_volumes.index
  )
FROM job_cache
WHERE state IN ('pending', 'blocked', 'starting', 'up', 'stopping')
AND (
  NOT $4::bool
  OR process_type IS NULL
  OR (
    lower(btrim(process_type)) <> 'slugrunner'
    AND lower(btrim(process_type)) NOT LIKE 'slugrunner-%'
  )
)
AND (
  $1::timestamptz IS NULL
  OR created_at < $1::timestamptz
  OR ($2::text <> '' AND created_at = $1::timestamptz AND job_id::text < $2::text)
)
ORDER BY created_at DESC, job_id DESC
LIMIT $3`
	jobSelectQuery = `
SELECT
  cluster_id, job_id, host_id, app_id, release_id, process_type, state, meta,
  exit_status, host_error, run_at, restarts, created_at, updated_at, args, layers_at,
  ARRAY(
    SELECT job_volumes.volume_id
    FROM job_volumes
    WHERE job_volumes.job_id = job_cache.job_id
    ORDER BY job_volumes.index
  )
FROM job_cache WHERE job_id = $1`
	// A job's exit status is final. A later write without one (the scheduler
	// marking a job it no longer knows as stopped, from a job list read
	// before the job exited) does not erase it (EDGE-80).
	jobInsertQuery = `
INSERT INTO job_cache (cluster_id, job_id, host_id, app_id, release_id, process_type, state, meta, exit_status, host_error, run_at, restarts, args, layers_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) ON CONFLICT (job_id) DO UPDATE
SET cluster_id = $1, host_id = $3, state = $7, exit_status = COALESCE($9, job_cache.exit_status), host_error = $10, run_at = $11, restarts = $12, args = $13, layers_at = GREATEST(job_cache.layers_at, $14), updated_at = now()
WHERE job_cache.app_id = EXCLUDED.app_id
RETURNING created_at, updated_at`
	jobVolumeInsertQuery = `
INSERT INTO job_volumes (job_id, volume_id, index) VALUES ($1, $2, $3)
ON CONFLICT ON CONSTRAINT job_volumes_pkey DO UPDATE SET index = $3
	`
	// A later capture replaces the row only when it has more plain text, so
	// an empty or partial read cannot wipe a longer one.
	jobOutputUpsertQuery = `
INSERT INTO job_output (job_id, body, plain_bytes)
VALUES ($1, $2, $3)
ON CONFLICT (job_id) DO UPDATE
SET body = EXCLUDED.body, plain_bytes = EXCLUDED.plain_bytes, created_at = now()
WHERE job_output.plain_bytes < EXCLUDED.plain_bytes`
	jobOutputSelectQuery = `
SELECT body FROM job_output WHERE job_id = $1`
	releaseOutputUpsertQuery = `
INSERT INTO release_output (release_id, body, plain_bytes)
VALUES ($1, $2, $3)
ON CONFLICT (release_id) DO UPDATE
SET body = EXCLUDED.body, plain_bytes = EXCLUDED.plain_bytes, created_at = now()
WHERE release_output.plain_bytes < EXCLUDED.plain_bytes`
	releaseOutputSelectQuery = `
SELECT body FROM release_output WHERE release_id = $1`
	providerListQuery = `
SELECT provider_id, name, url, tenant_safe, created_at, updated_at
FROM providers WHERE deleted_at IS NULL ORDER BY created_at DESC`
	providerSelectByNameQuery = `
SELECT provider_id, name, url, tenant_safe, created_at, updated_at
FROM providers WHERE deleted_at IS NULL AND name = $1`
	providerSelectByNameOrIDQuery = `
SELECT provider_id, name, url, tenant_safe, created_at, updated_at
FROM providers WHERE deleted_at IS NULL AND (provider_id = $1 OR name = $2) LIMIT 1`
	providerInsertQuery = `
INSERT INTO providers (name, url, tenant_safe) VALUES ($1, $2, $3)
RETURNING provider_id, created_at, updated_at`
	providerUpdateQuery = `
UPDATE providers SET tenant_safe = COALESCE($2, tenant_safe), url = COALESCE($3, url), updated_at = now()
WHERE provider_id = $1 AND deleted_at IS NULL
RETURNING provider_id, name, url, tenant_safe, created_at, updated_at`
	providerHoldQuery = `
SELECT name FROM providers WHERE provider_id = $1 AND deleted_at IS NULL FOR KEY SHARE`
	providerCountResourcesQuery = `
SELECT count(*)::int FROM resources r
WHERE r.provider_id = $1 AND (r.deleted_at IS NULL OR EXISTS (
  SELECT 1 FROM app_resources a WHERE a.resource_id = r.resource_id AND a.deleted_at IS NULL))`
	providerDeleteQuery = `
UPDATE providers SET deleted_at = now(), updated_at = now() WHERE provider_id = $1`
	resourceListQuery = `
SELECT resource_id, provider_id, external_id, env,
  ARRAY(
	SELECT a.app_id
    FROM app_resources a
	WHERE a.resource_id = r.resource_id AND a.deleted_at IS NULL
	ORDER BY a.created_at DESC
  ), created_at, owner_account, owner_app
FROM resources r
WHERE deleted_at IS NULL
ORDER BY created_at DESC`
	resourceListByProviderQuery = `
SELECT resource_id, provider_id, external_id, env,
  ARRAY(
	SELECT a.app_id
    FROM app_resources a
	WHERE a.resource_id = r.resource_id AND a.deleted_at IS NULL
	ORDER BY a.created_at DESC
  ), created_at, owner_account, owner_app
FROM resources r
WHERE provider_id = $1 AND deleted_at IS NULL
ORDER BY created_at DESC`
	// The owner filters keep a tenant list to the accounts the caller
	// administers, so no row outside them is read.
	resourceListByOwnersQuery = `
SELECT resource_id, provider_id, external_id, env,
  ARRAY(
	SELECT a.app_id
    FROM app_resources a
	WHERE a.resource_id = r.resource_id AND a.deleted_at IS NULL
	ORDER BY a.created_at DESC
  ), created_at, owner_account, owner_app
FROM resources r
WHERE owner_account = ANY($1::text[]) AND deleted_at IS NULL
ORDER BY created_at DESC`
	resourceListByProviderAndOwnersQuery = `
SELECT resource_id, provider_id, external_id, env,
  ARRAY(
	SELECT a.app_id
    FROM app_resources a
	WHERE a.resource_id = r.resource_id AND a.deleted_at IS NULL
	ORDER BY a.created_at DESC
  ), created_at, owner_account, owner_app
FROM resources r
WHERE provider_id = $1 AND owner_account = ANY($2::text[]) AND deleted_at IS NULL
ORDER BY created_at DESC`
	// One row per live app: owner, current release env, and the env of each
	// attached resource. The app-deletion datastore guard reads this once
	// per delete instead of one release per app.
	datastoreGuardAppRefsQuery = `
SELECT a.app_id, a.name, COALESCE(a.owner_account, ''), a.meta, r.release_id, r.env,
  (SELECT jsonb_agg(jsonb_build_object('id', res.resource_id, 'env', res.env))
   FROM app_resources ar
   JOIN resources res USING (resource_id)
   WHERE ar.app_id = a.app_id AND ar.deleted_at IS NULL
     AND res.deleted_at IS NULL AND res.env IS NOT NULL)
FROM apps a
LEFT JOIN releases r ON r.release_id = a.release_id AND r.deleted_at IS NULL
WHERE a.deleted_at IS NULL`
	resourceEnvListByAppsQuery = `
SELECT a.app_id, r.resource_id, r.env, COALESCE(p.name, ''), COALESCE(p.url, '')
FROM app_resources a
JOIN resources r USING (resource_id)
LEFT JOIN providers p USING (provider_id)
WHERE a.app_id = ANY($1) AND a.deleted_at IS NULL AND r.deleted_at IS NULL`
	providerListAttachedQuery = `
SELECT DISTINCT r.provider_id
FROM app_resources a
JOIN apps USING (app_id)
JOIN resources r USING (resource_id)
WHERE a.app_id = ANY($1) AND r.provider_id = ANY($2)
  AND a.deleted_at IS NULL AND r.deleted_at IS NULL AND apps.deleted_at IS NULL`
	appListEngineNamesQuery = `
SELECT name FROM apps
WHERE name = ANY($1) AND deleted_at IS NULL
  AND meta->>'flynn-datastore' = 'true' AND meta->>'flynn-system-app' = 'true'`
	resourceListByAppQuery = `
SELECT DISTINCT(r.resource_id), r.provider_id, r.external_id, r.env,
  ARRAY(
    SELECT a.app_id
	FROM app_resources a
	WHERE a.resource_id = r.resource_id AND a.deleted_at IS NULL
	ORDER BY a.created_at DESC
  ), r.created_at, r.owner_account, r.owner_app
FROM resources r
JOIN app_resources a USING (resource_id)
WHERE a.app_id = $1 AND r.deleted_at IS NULL AND a.deleted_at IS NULL
ORDER BY r.created_at DESC`
	resourceSelectQuery = `
SELECT resource_id, provider_id, external_id, env,
  ARRAY(
    SELECT app_id
	FROM app_resources a
	WHERE a.resource_id = r.resource_id AND a.deleted_at IS NULL
	ORDER BY a.created_at DESC
  ), created_at, owner_account, owner_app
FROM resources r
WHERE resource_id = $1 AND deleted_at IS NULL`
	resourceInsertQuery = `
INSERT INTO resources (resource_id, provider_id, external_id, env, owner_account, owner_app, instance_port, env_instance_port)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING created_at`
	resourceUpdateQuery = `
UPDATE resources SET env = $2, external_id = $3, instance_port = $4, env_instance_port = $5
WHERE resource_id = $1 AND deleted_at IS NULL
RETURNING created_at`
	// The instance ports live resources hold, with the external id of the
	// holder. Only the allocated ports are read, not every resource env.
	resourceInstancePortListQuery = `
SELECT instance_port, external_id FROM resources
WHERE instance_port IS NOT NULL AND deleted_at IS NULL`
	resourceHoldQuery = `
SELECT 1 FROM resources WHERE resource_id = $1 FOR UPDATE`
	resourceInstancePortForUpdateQuery = `
SELECT env_instance_port, instance_port FROM resources
WHERE resource_id = $1 AND deleted_at IS NULL FOR UPDATE`
	// When the holder of a port is deleted, the oldest live resource whose
	// env still names that port (one that shared it before allocation was
	// atomic, CORE-39) takes the allocation, so the port is not handed out
	// again while an instance still uses it.
	resourceInstancePortHandoverQuery = `
UPDATE resources SET instance_port = $1
WHERE resource_id = (
  SELECT resource_id FROM resources
  WHERE deleted_at IS NULL AND instance_port IS NULL
    AND env_instance_port = $1
  ORDER BY created_at, resource_id LIMIT 1
)`
	resourceSetOwnerAppQuery = `
UPDATE resources SET owner_app=$2 WHERE resource_id=$1 AND deleted_at IS NULL AND (owner_app IS NULL OR owner_app='')`
	resourceDeleteQuery = `
UPDATE resources SET deleted_at = now() WHERE resource_id = $1 AND deleted_at IS NULL
RETURNING instance_port`
	appResourceInsertAppByNameQuery = `
INSERT INTO app_resources (app_id, resource_id)
VALUES ((SELECT app_id FROM apps WHERE name = $1 AND deleted_at IS NULL), $2)
RETURNING app_id`
	appResourceInsertAppByNameOrIDQuery = `
INSERT INTO app_resources (app_id, resource_id)
VALUES ((SELECT app_id FROM apps WHERE (app_id = $1 OR name = $2) AND deleted_at IS NULL), $3)
RETURNING app_id`
	appResourceDeleteByAppQuery = `
DELETE FROM app_resources WHERE app_id = $1`
	appResourceDeleteByResourceQuery = `
DELETE FROM app_resources WHERE resource_id = $1`
	appResourceDeleteByResourceAndAppQuery = `
DELETE FROM app_resources WHERE resource_id = $1 AND app_id = (
	SELECT app_id FROM apps WHERE (app_id = $2 OR name = $3) AND deleted_at IS NULL
)`
	domainMigrationInsert = `
INSERT INTO domain_migrations (migration_id, old_domain, domain, old_tls_cert, tls_cert) VALUES ($1, $2, $3, $4, $5) RETURNING created_at`
	backupInsert = `
INSERT INTO backups (status, sha512, size, error, completed_at) VALUES ($1, $2, $3, $4, $5) RETURNING backup_id, created_at, updated_at`
	backupUpdate = `
UPDATE backups SET status = $2, sha512 = $3, size = $4, error = $5, completed_at = $6, updated_at = now() WHERE backup_id = $1 RETURNING updated_at`
	backupSelectLatest = `
SELECT backup_id, status, sha512, size, error, created_at, updated_at, completed_at FROM backups WHERE deleted_at IS NULL ORDER BY updated_at DESC LIMIT 1`
	sinkListQuery = `
SELECT sink_id, kind, config, app_id, created_at, updated_at FROM sinks WHERE deleted_at IS NULL ORDER BY updated_at DESC`
	sinkListSinceQuery = `
SELECT sink_id, kind, config, app_id, created_at, updated_at FROM sinks WHERE updated_at >= $1 AND deleted_at IS NULL ORDER BY updated_at DESC`
	sinkSelectQuery = `
SELECT sink_id, kind, config, app_id, created_at, updated_at FROM sinks WHERE sink_id = $1`
	sinkInsertQuery = `
INSERT INTO sinks (sink_id, kind, config, app_id) VALUES ($1, $2, $3, $4) RETURNING created_at, updated_at`
	sinkListAppQuery = `
SELECT sink_id, kind, config, app_id, created_at, updated_at FROM sinks WHERE app_id = $1 AND deleted_at IS NULL ORDER BY updated_at DESC`
	sinkCountAppQuery = `
SELECT count(*) FROM sinks WHERE app_id = $1 AND kind = $2 AND deleted_at IS NULL`
	// The config has a secret, and nobody needs it any more. now() is the time of the deletion
	// for the stream: see deleteSinks.
	sinkDeleteQuery = `
UPDATE sinks SET deleted_at = now(), config = NULL WHERE sink_id = $1 AND deleted_at IS NULL RETURNING sink_id, kind, app_id, created_at, now()`
	sinkDeleteAppQuery = `
UPDATE sinks SET deleted_at = now(), config = NULL WHERE app_id = $1 AND deleted_at IS NULL RETURNING sink_id, kind, app_id, created_at, now()`
	// The sinks of an app are added one after the other, and none while the app is deleted.
	appHoldSinksQuery = `
SELECT 1 FROM apps WHERE app_id = $1 AND deleted_at IS NULL FOR NO KEY UPDATE`
	volumeListQuery = `
SELECT volume_id, host_id, type, state, app_id, release_id, job_id, job_type, path, delete_on_stop, meta, size, created_at, updated_at, decommissioned_at FROM volumes ORDER BY updated_at DESC`
	volumeAppListQuery = `
SELECT volume_id, host_id, type, state, app_id, release_id, job_id, job_type, path, delete_on_stop, meta, size, created_at, updated_at, decommissioned_at FROM volumes WHERE app_id = $1 ORDER BY updated_at DESC`
	volumeListSinceQuery = `
SELECT volume_id, host_id, type, state, app_id, release_id, job_id, job_type, path, delete_on_stop, meta, size, created_at, updated_at, decommissioned_at FROM volumes WHERE updated_at >= $1 ORDER BY updated_at DESC`
	volumeSelectQuery = `
SELECT volume_id, host_id, type, state, app_id, release_id, job_id, job_type, path, delete_on_stop, meta, size, created_at, updated_at, decommissioned_at FROM volumes WHERE app_id = $1 AND volume_id = $2`
	// The scheduler persists state through this upsert. destroyed is final,
	// so a late "created" from a stale scheduler view cannot bring a
	// destroyed row back. A size of 0 (unknown) never clears a stored one,
	// and a known size backfills rows from before migration 103. A job that has
	// got a volume keeps it when it was released as left over at the same time.
	volumeInsertQuery = `
INSERT INTO volumes (volume_id, host_id, type, state, app_id, release_id, job_id, job_type, path, delete_on_stop, meta, size) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (volume_id) DO UPDATE SET job_id = $7,
  state = CASE WHEN volumes.state = 'destroyed' THEN volumes.state ELSE EXCLUDED.state END,
  size = CASE WHEN EXCLUDED.size > 0 THEN EXCLUDED.size ELSE volumes.size END,
  decommissioned_at = CASE WHEN ` + volumeTakenBack + ` THEN NULL ELSE volumes.decommissioned_at END,
  meta = CASE WHEN ` + volumeTakenBack + ` THEN volumes.meta - '` + ct.VolumeMetaLeftOver + `' ELSE volumes.meta END,
  updated_at = now()
RETURNING created_at, updated_at`
	volumeTakenBack            = `volumes.meta->>'` + ct.VolumeMetaLeftOver + `' = 'true' AND EXCLUDED.job_id IS NOT NULL AND EXCLUDED.job_id IS DISTINCT FROM volumes.job_id`
	volumeReleaseLeftOverQuery = `
UPDATE volumes SET updated_at = now(), decommissioned_at = now(), meta = COALESCE(NULLIF(meta, 'null'), '{}') || '{"` + ct.VolumeMetaLeftOver + `": "true"}'
WHERE app_id = $1 AND volume_id = $2 AND job_id IS NOT DISTINCT FROM $3::uuid AND decommissioned_at IS NULL AND state = 'created'
RETURNING volume_id, host_id, type, state, app_id, release_id, job_id, job_type, path, delete_on_stop, meta, size, created_at, updated_at, decommissioned_at`
	volumeDecommissionAppQuery = `
UPDATE volumes SET updated_at = now(), decommissioned_at = now()
WHERE app_id = $1 AND decommissioned_at IS NULL AND state <> 'destroyed'
RETURNING volume_id, host_id, type, state, app_id, release_id, job_id, job_type, path, delete_on_stop, meta, size, created_at, updated_at, decommissioned_at`
	// Volumes of apps deleted more than $1 seconds ago that were never
	// decommissioned (apps deleted before NEW-35, or kept volumes once the
	// keep-volumes meta is gone). Apps with keep-volumes stay out.
	volumeListOrphanedQuery = `
SELECT v.volume_id, v.host_id, v.type, v.state, v.app_id, v.release_id, v.job_id, v.job_type, v.path, v.delete_on_stop, v.meta, v.size, v.created_at, v.updated_at, v.decommissioned_at
FROM volumes v JOIN apps a ON a.app_id = v.app_id
WHERE a.deleted_at IS NOT NULL AND a.deleted_at <= now() - ($1::bigint * interval '1 second')
  AND COALESCE(a.meta->>'flynn-controller.keep-volumes', '') <> 'true'
  AND v.decommissioned_at IS NULL AND v.state <> 'destroyed'
ORDER BY v.created_at`
	volumeDecommissionQuery = `
UPDATE volumes SET updated_at = now(), decommissioned_at = now() WHERE app_id = $1 AND volume_id = $2 RETURNING updated_at, decommissioned_at`
	// Whether a live route of an app that is not of the system leads to a service
	// that an app with this name would own: "<name>" or "<name>-*", if no app with a
	// longer name owns it.
	routeLeadsToAppNameQuery = `
SELECT EXISTS (
  SELECT 1 FROM (
    SELECT parent_ref, service FROM http_routes WHERE deleted_at IS NULL
    UNION ALL
    SELECT parent_ref, service FROM tcp_routes WHERE deleted_at IS NULL
  ) r LEFT JOIN apps p ON r.parent_ref = 'controller/apps/' || p.app_id
  WHERE left(r.service || '-', length($1::text) + 1) = $1 || '-'
    AND p.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
    AND NOT EXISTS (
      SELECT 1 FROM apps o WHERE o.deleted_at IS NULL AND length(o.name) > length($1)
        AND left(r.service || '-', length(o.name) + 1) = o.name || '-'))`
	routeOrphanIDs = `_routes r
WHERE r.deleted_at IS NULL AND NOT EXISTS (
  SELECT 1 FROM apps a WHERE r.parent_ref = 'controller/apps/' || a.app_id AND a.deleted_at IS NULL)`
	httpRouteOrphanIDsQuery = `SELECT COALESCE(array_agg(r.id::text ORDER BY r.domain, r.path), '{}') FROM http` + routeOrphanIDs
	tcpRouteOrphanIDsQuery  = `SELECT COALESCE(array_agg(r.id::text ORDER BY r.port, r.domain), '{}') FROM tcp` + routeOrphanIDs
	// Id and name of the app of a route, empty when it never was, and whether it is there.
	routeAppForUpdate = `_routes r LEFT JOIN apps a ON r.parent_ref = 'controller/apps/' || a.app_id
WHERE r.id = $1 AND r.deleted_at IS NULL FOR UPDATE OF r`
	httpRouteAppForUpdateQuery = `SELECT COALESCE(a.app_id::text, ''), COALESCE(a.name, ''), a.app_id IS NOT NULL AND a.deleted_at IS NULL FROM http` + routeAppForUpdate
	tcpRouteAppForUpdateQuery  = `SELECT COALESCE(a.app_id::text, ''), COALESCE(a.name, ''), a.app_id IS NOT NULL AND a.deleted_at IS NULL FROM tcp` + routeAppForUpdate
	// The routes of other accounts, or of nobody, to a service that an app of the account $2
	// has by its name $1. $3 is true when "$1" itself is the service of a database.
	routesOfOthersToName = `_routes r LEFT JOIN apps p ON r.parent_ref = 'controller/apps/' || p.app_id
  WHERE r.deleted_at IS NULL
    AND (left(r.service, 100) || '-') COLLATE "C" >= $1::text || '-' AND (left(r.service, 100) || '-') COLLATE "C" < $1::text || '.'
    AND NOT ($3::boolean AND r.service = $1::text)
    AND p.meta->>'flynn-system-app' IS DISTINCT FROM 'true'
    AND (p.app_id IS NULL OR lower(COALESCE(p.owner_account, '')) <> lower($2::text))
    AND NOT EXISTS (
      SELECT 1 FROM apps o WHERE o.deleted_at IS NULL AND left(o.name, length($1::text) + 1) = $1::text || '-'
        AND left(r.service || '-', length(o.name) + 1) = o.name || '-')`
	httpRoutesOfOthersToNameQuery = `SELECT r.id, r.service, COALESCE(p.app_id::text, '') FROM http` + routesOfOthersToName + ` ORDER BY r.id FOR UPDATE OF r`
	tcpRoutesOfOthersToNameQuery  = `SELECT r.id, r.service, COALESCE(p.app_id::text, '') FROM tcp` + routesOfOthersToName + ` ORDER BY r.id FOR UPDATE OF r`
	routesOfOthersToNameQuery     = `SELECT EXISTS (SELECT 1 FROM http` + routesOfOthersToName + `) OR EXISTS (SELECT 1 FROM tcp` + routesOfOthersToName + `)`
	httpRouteListQuery            = `
SELECT r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.sticky, r.path, r.disable_keep_alives, r.max_concurrent_requests, r.managed_certificate_domain, r.created_at, r.updated_at, c.id, c.cert, c.key, c.created_at, c.updated_at FROM http_routes as r
LEFT OUTER JOIN route_certificates AS rc on r.id = rc.http_route_id
LEFT OUTER JOIN certificates AS c ON c.id = rc.certificate_id
WHERE r.deleted_at IS NULL
ORDER BY r.domain, r.path`
	httpRouteListByIDsQuery = `
SELECT r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.sticky, r.path, r.disable_keep_alives, r.max_concurrent_requests, r.managed_certificate_domain, r.created_at, r.updated_at, c.id, c.cert, c.key, c.created_at, c.updated_at FROM http_routes as r
LEFT OUTER JOIN route_certificates AS rc on r.id = rc.http_route_id
LEFT OUTER JOIN certificates AS c ON c.id = rc.certificate_id
WHERE r.deleted_at IS NULL AND r.id = ANY($1::text[]::uuid[])`
	httpRouteListByParentRefQuery = `
SELECT r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.sticky, r.path, r.disable_keep_alives, r.max_concurrent_requests, r.managed_certificate_domain, r.created_at, r.updated_at, c.id, c.cert, c.key, c.created_at, c.updated_at FROM http_routes as r
LEFT OUTER JOIN route_certificates AS rc on r.id = rc.http_route_id
LEFT OUTER JOIN certificates AS c ON c.id = rc.certificate_id
WHERE r.parent_ref = $1 AND r.deleted_at IS NULL
ORDER BY r.domain, r.path`
	httpRouteInsertQuery = `
INSERT INTO http_routes (parent_ref, service, port, leader, drain_backends, domain, sticky, path, disable_keep_alives, managed_certificate_domain, max_concurrent_requests)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id, path, created_at, updated_at`
	httpRouteSelectQuery = `
SELECT r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.sticky, r.path, r.disable_keep_alives, r.max_concurrent_requests, r.managed_certificate_domain, r.created_at, r.updated_at, c.id, c.cert, c.key, c.created_at, c.updated_at FROM http_routes as r
LEFT OUTER JOIN route_certificates AS rc on r.id = rc.http_route_id
LEFT OUTER JOIN certificates AS c ON c.id = rc.certificate_id
WHERE r.id = $1 AND r.deleted_at IS NULL`
	httpRouteUpdateQuery = `
UPDATE http_routes as r
SET parent_ref = $1, service = $2, port = $3, leader = $4, sticky = $5, path = $6, disable_keep_alives = $7, managed_certificate_domain = $8, max_concurrent_requests = $9
WHERE id = $10 AND domain = $11 AND deleted_at IS NULL
RETURNING r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.sticky, r.path, r.disable_keep_alives, r.max_concurrent_requests, r.managed_certificate_domain, r.created_at, r.updated_at`
	httpRouteConcurrencyForParentQuery = `
SELECT max_concurrent_requests FROM http_routes
WHERE parent_ref = $1 AND deleted_at IS NULL
LIMIT 1`
	httpRouteSetConcurrencyQuery = `
UPDATE http_routes
SET max_concurrent_requests = $2
WHERE parent_ref = $1 AND deleted_at IS NULL AND max_concurrent_requests <> $2`
	httpRouteDeleteQuery = `
UPDATE http_routes SET deleted_at = now()
WHERE id = $1`
	tcpRouteListQuery = `
SELECT r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.tls_mode, r.managed_certificate_domain, r.created_at, r.updated_at, c.id, c.cert, c.key, c.created_at, c.updated_at FROM tcp_routes as r
LEFT OUTER JOIN tcp_route_certificates AS rc on r.id = rc.tcp_route_id
LEFT OUTER JOIN certificates AS c ON c.id = rc.certificate_id
WHERE r.deleted_at IS NULL`
	tcpRouteListByIDsQuery = `
SELECT r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.tls_mode, r.managed_certificate_domain, r.created_at, r.updated_at, c.id, c.cert, c.key, c.created_at, c.updated_at FROM tcp_routes as r
LEFT OUTER JOIN tcp_route_certificates AS rc on r.id = rc.tcp_route_id
LEFT OUTER JOIN certificates AS c ON c.id = rc.certificate_id
WHERE r.deleted_at IS NULL AND r.id = ANY($1::text[]::uuid[])`
	// Combined route page. Visibility is applied before LIMIT.
	// $1 before, $2 before id, $3 before type, $4 limit, $5 hide the routes of
	// catalog-internal apps, $6 platform names. Cluster-admin, the cluster key,
	// and a nil token leave $5 false and see every route, including system apps.
	routeListPageQuery = `
SELECT route_type, id::text
FROM (
  SELECT 'http'::text AS route_type, id, created_at, parent_ref
  FROM http_routes
  WHERE deleted_at IS NULL
  UNION ALL
  SELECT 'tcp'::text, id, created_at, parent_ref
  FROM tcp_routes
  WHERE deleted_at IS NULL
) r
WHERE (
  NOT $5::bool
  OR EXISTS (
    SELECT 1 FROM apps a
    WHERE r.parent_ref = 'controller/apps/' || a.app_id::text
    AND a.deleted_at IS NULL` + routeAppIsNoInternal + `
  )
)` + routeListPageCursor
	// The same page for a user token, from the apps to the routes: a user has
	// few of the apps. $7 owner, $8 ids of the granted apps.
	routeListPageUserQuery = `
WITH visible AS (
  SELECT 'controller/apps/' || a.app_id::text AS parent_ref
  FROM apps a
  WHERE a.deleted_at IS NULL
  AND (a.owner_account = $7::text OR a.app_id = ANY($8::text[]::uuid[]))
  AND $5::bool` + routeAppIsNoInternal + `
)
SELECT route_type, id::text
FROM (
  SELECT 'http'::text AS route_type, h.id, h.created_at
  FROM visible JOIN http_routes h USING (parent_ref)
  WHERE h.deleted_at IS NULL
  UNION ALL
  SELECT 'tcp'::text, t.id, t.created_at
  FROM visible JOIN tcp_routes t USING (parent_ref)
  WHERE t.deleted_at IS NULL
) r
WHERE true` + routeListPageCursor
	routeAppIsNoInternal = `
    AND (
      COALESCE(a.meta->>'flynn-plugin', '') = 'true'
      OR (
        COALESCE(a.meta->>'flynn-system-app', '') <> 'true'
        AND NOT (a.name = ANY($6::text[]))
      )
    )`
	routeListPageCursor = `
AND (
  $1::timestamptz IS NULL
  OR r.created_at < $1::timestamptz
  OR (
    $2::text <> ''
    AND r.created_at = $1::timestamptz
    AND (
      r.id::text < $2::text
      OR ($3::text <> '' AND r.id::text = $2::text AND r.route_type < $3::text)
    )
  )
)
ORDER BY r.created_at DESC, r.id DESC, r.route_type DESC
LIMIT $4::bigint`
	tcpRouteListByParentRefQuery = `
SELECT r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.tls_mode, r.managed_certificate_domain, r.created_at, r.updated_at, c.id, c.cert, c.key, c.created_at, c.updated_at FROM tcp_routes as r
LEFT OUTER JOIN tcp_route_certificates AS rc on r.id = rc.tcp_route_id
LEFT OUTER JOIN certificates AS c ON c.id = rc.certificate_id
WHERE r.parent_ref = $1 AND r.deleted_at IS NULL`
	tcpRouteInsertQuery = `
INSERT INTO tcp_routes (parent_ref, service, port, leader, drain_backends, domain, tls_mode, managed_certificate_domain)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id, port, created_at, updated_at`
	tcpRouteSelectQuery = `
SELECT r.id, r.parent_ref, r.service, r.port, r.leader, r.drain_backends, r.domain, r.tls_mode, r.managed_certificate_domain, r.created_at, r.updated_at, c.id, c.cert, c.key, c.created_at, c.updated_at FROM tcp_routes as r
LEFT OUTER JOIN tcp_route_certificates AS rc on r.id = rc.tcp_route_id
LEFT OUTER JOIN certificates AS c ON c.id = rc.certificate_id
WHERE r.id = $1 AND r.deleted_at IS NULL`
	tcpRouteUpdateQuery = `
UPDATE tcp_routes SET parent_ref = $1, service = $2, port = $3, leader = $4, domain = $5, tls_mode = $6, managed_certificate_domain = $7
WHERE id = $8 AND deleted_at IS NULL
RETURNING id, parent_ref, service, port, leader, drain_backends, domain, tls_mode, managed_certificate_domain, created_at, updated_at`
	tcpRouteDeleteQuery = `
UPDATE tcp_routes SET deleted_at = now()
WHERE id = $1`
	certificateInsertQuery = `
INSERT INTO certificates (id, cert, key, cert_sha256)
VALUES ($1, $2, $3, $4)
ON CONFLICT (cert_sha256) WHERE deleted_at IS NULL DO UPDATE SET cert_sha256 = $4
RETURNING id, created_at, updated_at`
	routeCertificateDeleteByRouteIDQuery = `
DELETE FROM route_certificates
WHERE http_route_id = $1`
	routeCertificateInsertQuery = `
INSERT INTO route_certificates (http_route_id, certificate_id)
VALUES ($1, $2)`
	tcpRouteCertificateDeleteByRouteIDQuery = `
DELETE FROM tcp_route_certificates
WHERE tcp_route_id = $1`
	tcpRouteCertificateInsertQuery = `
INSERT INTO tcp_route_certificates (tcp_route_id, certificate_id)
VALUES ($1, $2)`

	// managed certificates
	managedCertificateListQuery = `
SELECT id, domain, route_id, status, cert, key, cert_sha256, expires_at, last_error, last_error_at, created_at, updated_at
FROM managed_certificates
WHERE deleted_at IS NULL
ORDER BY created_at DESC`
	managedCertificateListSinceQuery = `
SELECT id, domain, route_id, status, cert, key, cert_sha256, expires_at, last_error, last_error_at, created_at, updated_at
FROM managed_certificates
WHERE deleted_at IS NULL AND updated_at >= $1
ORDER BY updated_at`
	managedCertificateSelectQuery = `
SELECT id, domain, route_id, status, cert, key, cert_sha256, expires_at, last_error, last_error_at, created_at, updated_at
FROM managed_certificates
WHERE id = $1 AND deleted_at IS NULL`
	managedCertificateSelectByDomainQuery = `
SELECT id, domain, route_id, status, cert, key, cert_sha256, expires_at, last_error, last_error_at, created_at, updated_at
FROM managed_certificates
WHERE domain = $1 AND deleted_at IS NULL`
	managedCertificateSelectByRouteIDQuery = `
SELECT id, domain, route_id, status, cert, key, cert_sha256, expires_at, last_error, last_error_at, created_at, updated_at
FROM managed_certificates
WHERE route_id = $1 AND deleted_at IS NULL`
	managedCertificateInsertQuery = `
INSERT INTO managed_certificates (domain, route_id, status)
VALUES ($1, $2, $3)
RETURNING id, created_at, updated_at`
	managedCertificateUpdateQuery = `
UPDATE managed_certificates SET
	status = $2,
	cert = $3,
	key = $4,
	cert_sha256 = $5,
	expires_at = $6,
	last_error = $7,
	last_error_at = $8
WHERE id = $1 AND deleted_at IS NULL
RETURNING updated_at`
	managedCertificateUpdateRouteIDQuery = `
UPDATE managed_certificates SET route_id = $2
WHERE id = $1 AND deleted_at IS NULL
RETURNING updated_at`
	managedCertificateDeleteQuery = `
UPDATE managed_certificates SET deleted_at = now()
WHERE id = $1`
	managedCertificateListExpiringQuery = `
SELECT id, domain, route_id, status, cert, key, cert_sha256, expires_at, last_error, last_error_at, created_at, updated_at
FROM managed_certificates
WHERE deleted_at IS NULL AND status = 'issued' AND expires_at <= $1
ORDER BY expires_at`
	managedCertificateListByStatusQuery = `
SELECT id, domain, route_id, status, cert, key, cert_sha256, expires_at, last_error, last_error_at, created_at, updated_at
FROM managed_certificates
WHERE deleted_at IS NULL AND status = $1
ORDER BY last_error_at NULLS FIRST, updated_at`

	// ACME configuration
	acmeConfigSelectQuery = `
SELECT enabled, contact_email, directory_url, terms_of_service_agreed, account_key, created_at, updated_at
FROM acme_config WHERE id = 1`
	acmeConfigUpdateQuery = `
UPDATE acme_config SET
	enabled = $1,
	contact_email = $2,
	directory_url = $3,
	terms_of_service_agreed = $4,
	account_key = $5
WHERE id = 1
RETURNING updated_at`

	runtimeProfileListQuery = `
SELECT profile_id, name, memory, cpu, builtin, reserve_resources, tags, created_at, updated_at
FROM runtime_profiles WHERE deleted_at IS NULL
ORDER BY builtin DESC, name`
	runtimeProfileSelectQuery = `
SELECT profile_id, name, memory, cpu, builtin, reserve_resources, tags, created_at, updated_at
FROM runtime_profiles WHERE profile_id = $1 AND deleted_at IS NULL`
	runtimeProfileSelectByNameQuery = `
SELECT profile_id, name, memory, cpu, builtin, reserve_resources, tags, created_at, updated_at
FROM runtime_profiles WHERE name = $1 AND deleted_at IS NULL`
	runtimeProfileInsertQuery = `
INSERT INTO runtime_profiles (profile_id, name, memory, cpu, builtin, reserve_resources, tags)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING created_at, updated_at`
	runtimeProfileUpdateQuery = `
UPDATE runtime_profiles SET name = $2, memory = $3, cpu = $4, reserve_resources = $5, tags = $6, updated_at = now()
WHERE profile_id = $1 AND deleted_at IS NULL
RETURNING builtin, created_at, updated_at`
	runtimeProfileDeleteQuery = `
UPDATE runtime_profiles SET deleted_at = now()
WHERE profile_id = $1 AND deleted_at IS NULL AND builtin = false`
	runtimeSettingsSelectQuery = `
SELECT allow_custom_limits, max_processes, reserve_resources, blob_gc_keep, blob_gc_max_age, max_restarts, job_restart_interval, single_instance_restart, allow_user_scale, allow_user_scale_tags, build_cluster_limit, build_account_limit, updated_at FROM runtime_settings WHERE id = 1`
	runtimeSettingsUpdateQuery = `
UPDATE runtime_settings SET allow_custom_limits = $1, max_processes = $2, reserve_resources = $3, blob_gc_keep = $4, blob_gc_max_age = $5, max_restarts = $6, job_restart_interval = $7, single_instance_restart = $8, allow_user_scale = $9, allow_user_scale_tags = $10, build_cluster_limit = $11, build_account_limit = $12, updated_at = now()
WHERE id = 1 RETURNING updated_at`
	buildPendingListQuery = `
SELECT
  cluster_id, job_id, host_id, app_id, release_id, process_type, state, meta,
  exit_status, host_error, run_at, restarts, created_at, updated_at, args, layers_at,
  ARRAY(
    SELECT job_volumes.volume_id
    FROM job_volumes
    WHERE job_volumes.job_id = job_cache.job_id
    ORDER BY job_volumes.index
  )
FROM job_cache
WHERE state IN ('pending', 'blocked', 'starting', 'up')
  AND (
    lower(process_type) = 'slugbuilder' OR lower(process_type) = 'dockerbuilder'
    OR lower(process_type) LIKE 'slugbuilder-%' OR lower(process_type) LIKE 'dockerbuilder-%'
  )
ORDER BY created_at ASC, job_id ASC`
	buildSpecSelectQuery = `
SELECT env, artifact, resources, args, app_name, timeout_seconds FROM build_specs WHERE job_id = $1`
	dbRuntimeListQuery = `
SELECT engine, name, cpu, memory, disk, builtin, dedicated, tags FROM db_runtimes ORDER BY engine, name`
	dbRuntimeInsertQuery = `
INSERT INTO db_runtimes (engine, name, cpu, memory, disk, builtin, dedicated, tags)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`
	dbRuntimeDeleteAllQuery      = `DELETE FROM db_runtimes`
	dbRuntimeSettingsSelectQuery = `
SELECT allow_custom_sizes FROM db_runtime_settings WHERE id = 1`
	dbRuntimeSettingsLockQuery = `
SELECT allow_custom_sizes FROM db_runtime_settings WHERE id = 1 FOR UPDATE`
	dbRuntimeSettingsUpdateQuery = `
UPDATE db_runtime_settings SET allow_custom_sizes = $1, updated_at = now() WHERE id = 1`
	appSyncGCKeepQuery = `
UPDATE apps SET meta = jsonb_merge(
	CASE WHEN meta = 'null' OR meta IS NULL THEN '{}'::jsonb ELSE meta END,
	jsonb_build_object('gc.max_inactive_slug_releases', $1::text)
), updated_at = now()
WHERE deleted_at IS NULL
AND COALESCE(meta->>'gc.max_inactive_slug_releases', '') IS DISTINCT FROM 'false'`

	githubAppConfigSelectQuery = `
SELECT app_id, slug, private_key, webhook_secret, client_id, client_secret, api_url, created_at, updated_at
FROM github_app_config WHERE id = 1`
	githubAppConfigUpdateQuery = `
UPDATE github_app_config SET
	app_id = $1,
	slug = $2,
	private_key = $3,
	webhook_secret = $4,
	client_id = $5,
	client_secret = $6,
	api_url = $7
WHERE id = 1
RETURNING created_at, updated_at`
	githubRepoSelectByAppQuery = `
SELECT connection_id, app_id, installation_id, account_login, owner, repo, branch, auto_deploy, wait_for_checks, pending_sha, last_deploy_sha, last_deploy_at, created_at, updated_at
FROM github_repo_connections WHERE app_id = $1 AND deleted_at IS NULL`
	githubRepoListByRepoQuery = `
SELECT connection_id, app_id, installation_id, account_login, owner, repo, branch, auto_deploy, wait_for_checks, pending_sha, last_deploy_sha, last_deploy_at, created_at, updated_at
FROM github_repo_connections WHERE lower(owner) = lower($1) AND lower(repo) = lower($2) AND deleted_at IS NULL`
	githubRepoListAllQuery = `
SELECT connection_id, app_id, installation_id, account_login, owner, repo, branch, auto_deploy, wait_for_checks, pending_sha, last_deploy_sha, last_deploy_at, created_at, updated_at
FROM github_repo_connections WHERE deleted_at IS NULL ORDER BY created_at`
	githubRepoInsertQuery = `
INSERT INTO github_repo_connections (connection_id, app_id, installation_id, account_login, owner, repo, branch, auto_deploy, wait_for_checks)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING created_at, updated_at`
	// A commit that waits for its checks was pushed to this repo and branch, and
	// nothing waits when the app does not deploy on its own after the checks.
	githubRepoUpdateQuery = `
UPDATE github_repo_connections SET
	installation_id = $2,
	account_login = $3,
	owner = $4,
	repo = $5,
	branch = $6,
	auto_deploy = $7,
	wait_for_checks = $8,
	pending_sha = CASE WHEN $7 AND $8 AND branch = $6 AND lower(owner) = lower($4) AND lower(repo) = lower($5) THEN pending_sha END
WHERE connection_id = $1 AND deleted_at IS NULL
RETURNING pending_sha, last_deploy_sha, last_deploy_at, created_at, updated_at`
	githubRepoSetPendingQuery = `
UPDATE github_repo_connections SET pending_sha = $2
WHERE connection_id = $1 AND deleted_at IS NULL AND auto_deploy AND wait_for_checks
	AND lower(owner) = lower($3) AND lower(repo) = lower($4) AND branch = $5
	AND ($2::text IS NULL OR last_deploy_sha IS DISTINCT FROM $2)`
	githubRepoClaimPendingQuery = `
UPDATE github_repo_connections SET pending_sha = NULL
WHERE connection_id = $1 AND pending_sha = $2 AND deleted_at IS NULL
RETURNING last_deploy_at`
	githubRepoRestorePendingQuery = `
UPDATE github_repo_connections SET pending_sha = $2
WHERE connection_id = $1 AND pending_sha IS NULL AND deleted_at IS NULL AND auto_deploy AND wait_for_checks
	AND lower(owner) = lower($3) AND lower(repo) = lower($4) AND branch = $5
	AND last_deploy_at IS NOT DISTINCT FROM $6`
	githubRepoRecordDeployQuery = `
UPDATE github_repo_connections SET last_deploy_sha = $2, last_deploy_at = $3, pending_sha = NULLIF(pending_sha, $2)
WHERE connection_id = $1 AND deleted_at IS NULL`
	githubRepoDeleteQuery = `
UPDATE github_repo_connections SET deleted_at = now()
WHERE app_id = $1 AND deleted_at IS NULL`
)
