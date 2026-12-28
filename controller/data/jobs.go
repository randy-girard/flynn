package data

import (
	"strings"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/postgres"
)

/* Job Stuff */
type JobRepo struct {
	db *postgres.DB
}

func NewJobRepo(db *postgres.DB) *JobRepo {
	return &JobRepo{db}
}

func (r *JobRepo) Get(id string) (*ct.Job, error) {
	if !idPattern.MatchString(id) {
		var err error
		id, err = cluster.ExtractUUID(id)
		if err != nil {
			return nil, ErrNotFound
		}
	}
	row := r.db.QueryRow("job_select", id)
	return scanJob(row)
}

// GetInApp resolves a UUID, cluster ID, or short name (web.4821) for one app.
func (r *JobRepo) GetInApp(appID, id string) (*ct.Job, error) {
	if job, err := r.Get(id); err == nil {
		if appID == "" || job.AppID == appID {
			return job, nil
		}
	}
	jobs, err := r.List(appID)
	if err != nil {
		return nil, err
	}
	id = strings.TrimSpace(id)
	var named *ct.Job
	for _, job := range jobs {
		if job.UUID == id || job.ID == id {
			return job, nil
		}
		if JobDisplayOrStored(job) == id {
			if named == nil || !job.IsDown() {
				cp := *job
				named = &cp
				if !job.IsDown() {
					return named, nil
				}
			}
		}
	}
	if named != nil {
		return named, nil
	}
	return nil, ErrNotFound
}

func JobDisplayOrStored(job *ct.Job) string {
	if job == nil {
		return ""
	}
	if job.Name != "" {
		return job.Name
	}
	return ct.JobNameFromMeta(job.Meta)
}

func (r *JobRepo) Add(job *ct.Job) error {
	ct.EnsureJobName(job)
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}

	// TODO: actually validate
	err = tx.QueryRow(
		"job_insert",
		job.ID,
		job.UUID,
		job.HostID,
		job.AppID,
		job.ReleaseID,
		job.Type,
		string(job.State),
		job.Meta,
		job.ExitStatus,
		job.HostError,
		job.RunAt,
		job.Restarts,
		job.Args,
		job.LayersAt,
	).Scan(&job.CreatedAt, &job.UpdatedAt)
	if postgres.IsPostgresCode(err, postgres.CheckViolation) {
		tx.Rollback()
		return ct.ValidationError{Field: "state", Message: err.Error()}
	}
	if err == pgx.ErrNoRows {
		// The upsert's app_id guard matched nothing: the job id belongs to
		// another app. Never let one app rewrite another app's job.
		tx.Rollback()
		return ct.ValidationError{Field: "app", Message: "job belongs to a different app"}
	}
	if err != nil {
		tx.Rollback()
		return err
	}

	for i, volID := range job.VolumeIDs {
		if volID == "" {
			continue
		}
		// A volume can already be destroyed when the scheduler records a later
		// job state. Failing the whole insert (23503) is retried as
		// unknown_error and blocks scale-request completion for that release.
		// Postgres aborts the transaction on the FK error, so roll back to a
		// savepoint and keep the job row.
		if err := tx.Exec("SAVEPOINT job_volume"); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Exec("job_volume_insert", job.UUID, volID, i); err != nil {
			if postgres.IsPostgresCode(err, postgres.ForeignKeyViolation) {
				if rbErr := tx.Exec("ROLLBACK TO SAVEPOINT job_volume"); rbErr != nil {
					tx.Rollback()
					return rbErr
				}
				continue
			}
			tx.Rollback()
			return err
		}
		if err := tx.Exec("RELEASE SAVEPOINT job_volume"); err != nil {
			tx.Rollback()
			return err
		}
	}

	// create a job event, ignoring possible duplications
	uniqueID := strings.Join([]string{job.UUID, string(job.State)}, "|")
	if err := tx.Exec("event_insert_unique", job.AppID, job.UUID, uniqueID, string(ct.EventTypeJob), job); err != nil {
		tx.Rollback()
		return err
	}

	// emit crash_loop once the scheduler has restarted this process N times
	if job.Restarts != nil && *job.Restarts == ct.CrashLoopEventRestarts {
		crashLoopID := strings.Join([]string{"crash_loop", job.UUID}, "|")
		if err := tx.Exec("event_insert_unique", job.AppID, job.UUID, crashLoopID, string(ct.EventTypeCrashLoop), job); err != nil {
			tx.Rollback()
			return err
		}
	}

	return tx.Commit()
}

func scanJob(s postgres.Scanner) (*ct.Job, error) {
	job := &ct.Job{}
	var state string
	var volumeIDs string
	err := s.Scan(
		&job.ID,
		&job.UUID,
		&job.HostID,
		&job.AppID,
		&job.ReleaseID,
		&job.Type,
		&state,
		&job.Meta,
		&job.ExitStatus,
		&job.HostError,
		&job.RunAt,
		&job.Restarts,
		&job.CreatedAt,
		&job.UpdatedAt,
		&job.Args,
		&job.LayersAt,
		&volumeIDs,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			err = ErrNotFound
		}
		return nil, err
	}
	job.State = ct.JobState(state)
	if volumeIDs != "" {
		job.VolumeIDs = split(volumeIDs[1:len(volumeIDs)-1], ",")
	}
	ct.EnsureJobName(job)
	return job, nil
}

func scanJobRows(rows *pgx.Rows) ([]*ct.Job, error) {
	var jobs []*ct.Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (r *JobRepo) List(appID string) ([]*ct.Job, error) {
	rows, err := r.db.Query("job_list", appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobRows(rows)
}

func (r *JobRepo) ListPage(appID string, before *time.Time, beforeID string, count int, excludeInternal bool) ([]*ct.Job, error) {
	var ts interface{}
	if before != nil {
		ts = *before
	}
	rows, err := r.db.Query("job_list_page", appID, ts, beforeID, count, excludeInternal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobRows(rows)
}

func (r *JobRepo) ListActiveForApp(appID string) ([]*ct.Job, error) {
	rows, err := r.db.Query("job_list_active_app", appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobRows(rows)
}

// TenantJobsByHost counts, per host, the placed jobs that are not down yet
// and count toward the host's flynn-max-processes: jobs of tenant apps and
// of datastores (the scheduler's countsTowardHostProcessCap), except those
// of a process type its release marks omni. One-off jobs are counted.
func (r *JobRepo) TenantJobsByHost() (map[string]int, error) {
	rows, err := r.db.Query(`
SELECT j.host_id, count(*)
FROM job_cache j
JOIN apps a ON a.app_id = j.app_id
LEFT JOIN releases rel ON rel.release_id = j.release_id
WHERE j.state IN ('pending', 'starting', 'up', 'stopping')
  AND j.host_id IS NOT NULL AND j.host_id <> ''
  AND (a.meta->>'flynn-datastore' = 'true' OR COALESCE(a.meta->>'flynn-system-app', '') <> 'true')
  AND COALESCE(rel.processes->j.process_type->>'omni', 'false') <> 'true'
GROUP BY j.host_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func (r *JobRepo) ListActive() ([]*ct.Job, error) {
	rows, err := r.db.Query("job_list_active")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobRows(rows)
}

// ListActivePage is the created_at keyset for GET /active-jobs. hideSlugrunner
// drops slugrunner before LIMIT. Builders stay. The cluster key passes false.
func (r *JobRepo) ListActivePage(before *time.Time, beforeID string, count int, hideSlugrunner bool) ([]*ct.Job, error) {
	if count < 1 {
		return []*ct.Job{}, nil
	}
	var ts interface{}
	if before != nil {
		ts = *before
	}
	rows, err := r.db.Query("job_list_active_page", ts, beforeID, count, hideSlugrunner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs, err := scanJobRows(rows)
	if err != nil {
		return nil, err
	}
	if jobs == nil {
		return []*ct.Job{}, nil
	}
	return jobs, nil
}
