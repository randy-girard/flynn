package data

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/flynn/que-go"
	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	"github.com/randy-girard/flynn/pkg/githubapp"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	tarreceive "github.com/randy-girard/flynn/tarreceive/utils"
)

type ReleaseRepo struct {
	db         *postgres.DB
	artifacts  *ArtifactRepo
	formations *FormationRepo
	que        *que.Client
}

func NewReleaseRepo(db *postgres.DB, artifacts *ArtifactRepo, que *que.Client) *ReleaseRepo {
	return &ReleaseRepo{
		db:        db,
		artifacts: artifacts,
		que:       que,
	}
}

func scanRelease(secrets *Secrets, s postgres.Scanner) (*ct.Release, error) {
	var artifactIDs string
	var env []byte
	release := &ct.Release{}
	err := s.Scan(&release.ID, &release.AppID, &artifactIDs, &env, &release.Processes, &release.Meta, &release.CreatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			err = ErrNotFound
		}
		return nil, err
	}
	if err := secrets.openJSON(secretReleaseEnv, release.ID, env, &release.Env); err != nil {
		return nil, err
	}
	if artifactIDs != "" {
		release.ArtifactIDs = splitPGStringArray(artifactIDs)
	}
	if len(release.ArtifactIDs) > 0 {
		release.LegacyArtifactID = release.ArtifactIDs[0]
	}
	release.StampBlobAvailable()
	return release, err
}

func (r *ReleaseRepo) Add(data interface{}) error {
	release := data.(*ct.Release)

	for typ, proc := range release.Processes {
		// handle deprecated Entrypoint and Cmd
		if len(proc.DeprecatedEntrypoint) > 0 {
			proc.Args = proc.DeprecatedEntrypoint
		}
		if len(proc.DeprecatedCmd) > 0 {
			proc.Args = append(proc.Args, proc.DeprecatedCmd...)
		}
		// handle deprecated Data
		if proc.DeprecatedData && len(proc.Volumes) == 0 {
			proc.Volumes = []ct.VolumeReq{{Path: "/data"}}
			proc.DeprecatedData = false
		}
		if name := resource.ProcessRuntimeProfile(proc.RuntimeProfile, proc.Resources); name != "" {
			p, err := scanRuntimeProfile(r.db.QueryRow("runtime_profile_select_by_name", strings.ToLower(name)))
			if err != nil {
				if err == ErrNotFound {
					return ct.ValidationError{
						Field:   "runtime",
						Message: fmt.Sprintf("unknown runtime %q", name),
					}
				}
				return err
			}
			if proc.Resources == nil {
				proc.Resources = make(resource.Resources)
			}
			resource.ApplyNamedLimitsWithReserve(proc.Resources, p.Memory, p.CPU, p.ReserveResources)
			proc.RuntimeProfile = p.Name
		}
		resource.SetDefaults(&proc.Resources)
		release.Processes[typ] = proc
	}

	// Migration 27 forbids a live release without an app (NEW-60). Say so
	// instead of letting the insert fail with "no rows in result set".
	if release.AppID == "" {
		return ct.ValidationError{
			Field:   "app_id",
			Message: "is required: every release belongs to an app",
		}
	}
	if err := r.refitEngineSettings(release); err != nil {
		return err
	}
	if release.ID == "" {
		release.ID = random.UUID()
	}
	if release.LegacyArtifactID != "" && len(release.ArtifactIDs) == 0 {
		release.ArtifactIDs = []string{release.LegacyArtifactID}
	}

	// Everybody who can read the app sees the meta (PLAT-01).
	if u, ok := release.Meta["clone_url"]; ok {
		release.Meta["clone_url"] = githubapp.StripCredentials(u)
	}

	if _, ok := release.Env[""]; ok {
		// The value may be a secret: it is not in the message.
		return ct.ValidationError{
			Field:   "env",
			Message: "you can't create an env var with an empty key",
		}
	}

	tx, err := r.db.Begin()
	if err != nil {
		return err
	}

	env, err := sealOne(tx, secretReleaseEnv, release.ID, release.Env)
	if err != nil {
		tx.Rollback()
		return err
	}
	err = tx.QueryRow("release_insert", release.ID, release.AppID, env, release.Processes, release.Meta, serviceAliases(release.Env)).Scan(&release.CreatedAt)
	if err != nil {
		tx.Rollback()
		return err
	}

	for i, artifactID := range release.ArtifactIDs {
		if err := tx.Exec("release_artifacts_insert", release.ID, artifactID, i); err != nil {
			tx.Rollback()
			if e, ok := err.(pgx.PgError); ok && e.Code == postgres.CheckViolation {
				return ct.ValidationError{
					Field:   "artifacts",
					Message: e.Message,
				}
			}
			return err
		}
	}

	release.StampBlobAvailable()
	if err := CreateEvent(tx, &ct.Event{
		AppID:      release.AppID,
		ObjectID:   release.ID,
		ObjectType: ct.EventTypeRelease,
	}, release); err != nil {
		tx.Rollback()
		return err
	}

	// The last thing before the commit: see serviceNamesLock.
	if err := lockReleaseServices(tx, release); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// refitEngineSettings gives the release of a datastore the engine settings for
// its memory limit. The plugin put them in the env for the limit of that time
// (dbruntime.EngineMemoryEnv), and whoever changes the limit later changes only
// the process (NEW-153). It needs the final limits of the processes.
func (r *ReleaseRepo) refitEngineSettings(release *ct.Release) error {
	env := release.Env
	if env[dbruntime.EnvMemoryLimit] == "" {
		return nil
	}
	for typ, proc := range release.Processes {
		env = dbruntime.RefitEngineMemoryEnv(env, typ, proc.Resources)
	}
	if maps.Equal(env, release.Env) {
		return nil
	}
	app, err := selectApp(r.db, release.AppID, false)
	if err == ErrNotFound {
		return nil // The insert says so.
	}
	if err != nil {
		return err
	}
	if app.Datastore() {
		release.Env = env
	}
	return nil
}

// UpdateProcesses persists process types on an existing release. Used to
// re-strip privileged fields before attaching a release to a non-system app.
func (r *ReleaseRepo) UpdateProcesses(id string, processes map[string]ct.ProcessType) error {
	return r.db.Exec("release_update_processes", processes, id)
}

func (r *ReleaseRepo) Get(id string) (interface{}, error) {
	return r.TxGet(r.db, id)
}

func (r *ReleaseRepo) TxGet(tx rowQueryer, id string) (*ct.Release, error) {
	row := tx.QueryRow("release_select", id)
	return scanRelease(secretsOf(r.db), row)
}

func releaseList(secrets *Secrets, rows *pgx.Rows) ([]*ct.Release, error) {
	var releases []*ct.Release
	for rows.Next() {
		release, err := scanRelease(secrets, rows)
		if err != nil {
			return nil, err
		}
		releases = append(releases, release)
	}
	return releases, rows.Err()
}

func (r *ReleaseRepo) List() (interface{}, error) {
	rows, err := r.db.Query("release_list")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return releaseList(secretsOf(r.db), rows)
}

type ListReleaseOptions struct {
	PageToken    PageToken
	AppIDs       []string
	ReleaseIDs   []string
	LabelFilters []ct.LabelFilter
}

func (r *ReleaseRepo) ListPage(opts ListReleaseOptions) ([]*ct.Release, *PageToken, error) {
	pageSize := DEFAULT_PAGE_SIZE
	if opts.PageToken.Size > 0 {
		pageSize = opts.PageToken.Size
	}
	cursor, err := opts.PageToken.Cursor()
	if err != nil {
		return nil, nil, err
	}
	rows, err := r.db.Query("release_list_page", opts.AppIDs, opts.ReleaseIDs, cursor, opts.LabelFilters, pageSize+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	releases, err := releaseList(secretsOf(r.db), rows)
	if err != nil {
		return nil, nil, err
	}
	var nextPageToken *PageToken
	if len(releases) == pageSize+1 {
		nextPageToken = &PageToken{
			CursorID: toCursorID(releases[pageSize].CreatedAt),
			Size:     pageSize,
		}
		releases = releases[0:pageSize]
	}
	return releases, nextPageToken, nil
}

// ImagesOf is which of the images have a release of the apps in common, or are in the release
// current ("" is none). All of them are IDs.
func (r *ReleaseRepo) ImagesOf(apps []string, current string, images []string) (map[string]bool, error) {
	has := map[string]bool{}
	if len(images) == 0 || len(apps) == 0 && current == "" {
		return has, nil
	}
	list := func(ids []string) string { return "{" + strings.Join(ids, ",") + "}" }
	var release *string
	if current != "" {
		release = &current
	}
	rows, err := r.db.Query("release_images_of", list(apps), release, list(images))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		has[id] = true
	}
	return has, rows.Err()
}

// AppsWithImage is which of the apps have a release with the image. All of them are IDs.
func (r *ReleaseRepo) AppsWithImage(apps []string, image string) ([]string, error) {
	if len(apps) == 0 {
		return nil, nil
	}
	rows, err := r.db.Query("release_apps_with_image", "{"+strings.Join(apps, ",")+"}", image)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (r *ReleaseRepo) AppList(appID string) ([]*ct.Release, error) {
	rows, err := r.db.Query(`release_app_list`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list, err := releaseList(secretsOf(r.db), rows)
	if err != nil {
		return nil, err
	}
	return ct.WithoutBuildPlaceholders(list), nil
}

func (r *ReleaseRepo) AppListPage(appID string, before *time.Time, beforeID string, count int) ([]*ct.Release, error) {
	var ts interface{}
	if before != nil {
		ts = *before
	}
	rows, err := r.db.Query("release_app_list_page", appID, ts, beforeID, count)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list, err := releaseList(secretsOf(r.db), rows)
	if err != nil {
		return nil, err
	}
	return ct.WithoutBuildPlaceholders(list), nil
}

// Delete deletes any formations for the given app and release, then deletes
// the release and any associated file artifacts if there are no remaining
// formations for the release, enqueueing a worker job to delete any files
// stored in the blobstore
func (r *ReleaseRepo) Delete(app *ct.App, release *ct.Release) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	// Rollback after Commit is a no-op; this covers every early return.
	defer tx.Rollback()

	if err := tx.Exec("formation_delete", app.ID, release.ID); err != nil {
		tx.Rollback()
		return err
	}

	// if the release still has formations for other apps, don't remove it
	// entirely, just save a release deletion event and return (this should
	// be a rare occurrence, but is possible for releases created before
	// migration 19 which associated all releases with a single app).
	rows, err := tx.Query("formation_list_by_release", release.ID)
	if err != nil {
		tx.Rollback()
		return err
	}
	defer rows.Close()
	formations, err := scanFormations(rows)
	if err != nil {
		tx.Rollback()
		return err
	}
	if len(formations) > 0 {
		apps := make([]string, len(formations))
		for i, f := range formations {
			apps[i] = f.AppID
		}
		event := ct.ReleaseDeletionEvent{
			ReleaseDeletion: &ct.ReleaseDeletion{
				RemainingApps: apps,
				ReleaseID:     release.ID,
			},
		}
		if err := CreateEvent(tx, &ct.Event{
			AppID:      app.ID,
			ObjectID:   release.ID,
			ObjectType: ct.EventTypeReleaseDeletion,
		}, event); err != nil {
			tx.Rollback()
			return err
		}
		return tx.Commit()
	}

	artifacts, err := r.artifacts.ListIDs(release.ArtifactIDs...)
	if err != nil {
		return err
	}

	if err := tx.Exec("release_delete", release.ID); err != nil {
		tx.Rollback()
		return err
	}

	fileURIs := make([]string, 0, len(artifacts))
	for _, artifact := range artifacts {
		if err := tx.Exec("release_artifacts_delete", release.ID, artifact.ID); err != nil {
			tx.Rollback()
			return err
		}

		// don't delete system images
		if artifact.Meta["flynn.system-image"] == "true" {
			continue
		}

		// only delete artifacts which aren't still referenced by other releases
		var count int64
		if err := tx.QueryRow("artifact_release_count", artifact.ID).Scan(&count); err != nil {
			tx.Rollback()
			return err
		}
		if count > 0 {
			continue
		}

		// if the artifact is stored in the blobstore, delete both the image
		// manifest and the contained layers
		if artifact.Blobstore() {
			fileURIs = append(fileURIs, artifact.URI)
			for _, rootfs := range artifact.Manifest().Rootfs {
				for _, layer := range rootfs.Layers {
					// ensure the layer is only referenced by this artifact
					// before we delete it
					var count int64
					id, _ := json.Marshal(layer.ID)
					if err := tx.QueryRow("artifact_layer_count", id, artifact.LayerURLTemplate).Scan(&count); err != nil {
						tx.Rollback()
						return err
					}
					if count > 1 {
						continue
					}
					fileURIs = append(fileURIs, artifact.LayerURL(layer))

					// delete the tarreceive layer config
					if _, ok := layer.Meta["tar.layer_id"]; ok {
						fileURIs = append(fileURIs, tarreceive.ConfigURLForLayerURL(artifact.LayerURL(layer)))
					}
				}
			}
		}

		if err := tx.Exec("artifact_delete", artifact.ID); err != nil {
			tx.Rollback()
			return err
		}
	}

	// if there are no files to delete, just save a release deletion event
	// and return
	if len(fileURIs) == 0 {
		event := ct.ReleaseDeletionEvent{
			ReleaseDeletion: &ct.ReleaseDeletion{
				ReleaseID: release.ID,
			},
		}
		if err := CreateEvent(tx, &ct.Event{
			AppID:      app.ID,
			ObjectID:   release.ID,
			ObjectType: ct.EventTypeReleaseDeletion,
		}, event); err != nil {
			tx.Rollback()
			return err
		}
		return tx.Commit()
	}

	// enqueue a job to delete the blobstore files
	args, err := json.Marshal(struct {
		AppID     string
		ReleaseID string
		FileURIs  []string
	}{
		app.ID,
		release.ID,
		fileURIs,
	})
	if err != nil {
		tx.Rollback()
		return err
	}
	job := &que.Job{
		Type: "release_cleanup",
		Args: args,
	}
	if err := r.que.EnqueueInTx(job, tx.Tx); err != nil {
		tx.Rollback()
		return err
	}

	return tx.Commit()
}

// ReapBlobs deletes blobstore files for this release but keeps the release row
// so activity history stays. Deploy this is blocked via gc.blob_reaped meta.
func (r *ReleaseRepo) ReapBlobs(app *ct.App, release *ct.Release) error {
	if app == nil || release == nil {
		return fmt.Errorf("missing app or release")
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}

	artifacts, err := r.artifacts.ListIDs(release.ArtifactIDs...)
	if err != nil {
		tx.Rollback()
		return err
	}

	fileURIs := make([]string, 0, len(artifacts))
	seen := make(map[string]struct{}, len(release.ArtifactIDs))
	for _, artifact := range artifacts {
		seen[artifact.ID] = struct{}{}
		if err := tx.Exec("release_artifacts_delete", release.ID, artifact.ID); err != nil {
			tx.Rollback()
			return err
		}
		if artifact.Meta["flynn.system-image"] == "true" || artifact.IsSlugrunner() {
			continue
		}
		var count int64
		if err := tx.QueryRow("artifact_release_count", artifact.ID).Scan(&count); err != nil {
			tx.Rollback()
			return err
		}
		if count > 0 {
			continue
		}
		if artifact.Blobstore() {
			fileURIs = append(fileURIs, artifact.URI)
			for _, rootfs := range artifact.Manifest().Rootfs {
				for _, layer := range rootfs.Layers {
					var n int64
					id, _ := json.Marshal(layer.ID)
					if err := tx.QueryRow("artifact_layer_count", id, artifact.LayerURLTemplate).Scan(&n); err != nil {
						tx.Rollback()
						return err
					}
					if n > 1 {
						continue
					}
					fileURIs = append(fileURIs, artifact.LayerURL(layer))
					if _, ok := layer.Meta["tar.layer_id"]; ok {
						fileURIs = append(fileURIs, tarreceive.ConfigURLForLayerURL(artifact.LayerURL(layer)))
					}
				}
			}
		}
		if err := tx.Exec("artifact_delete", artifact.ID); err != nil {
			tx.Rollback()
			return err
		}
	}
	for _, id := range release.ArtifactIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		if err := tx.Exec("release_artifacts_delete", release.ID, id); err != nil {
			tx.Rollback()
			return err
		}
	}

	if err := tx.Exec("release_mark_blob_reaped", release.ID); err != nil {
		tx.Rollback()
		return err
	}
	if release.Meta == nil {
		release.Meta = map[string]string{}
	}
	release.Meta[ct.MetaGCBlobReaped] = "true"
	release.ArtifactIDs = nil
	release.StampBlobAvailable()

	if len(fileURIs) == 0 {
		return tx.Commit()
	}
	cleanupArgs, err := json.Marshal(struct {
		AppID     string
		ReleaseID string
		FileURIs  []string
	}{
		app.ID,
		release.ID,
		fileURIs,
	})
	if err != nil {
		tx.Rollback()
		return err
	}
	if err := r.que.EnqueueInTx(&que.Job{Type: "release_cleanup", Args: cleanupArgs}, tx.Tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
