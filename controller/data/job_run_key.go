package data

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
)

// jobRunKeyRetention is how long a key is remembered. A deployment's retry
// comes within its deploy timeout; a month is far past that.
const jobRunKeyRetention = 30 * 24 * time.Hour

// JobRunKey is one idempotency key of a detached run request (EDGE-80): the
// job the first request with that key started, or is starting.
type JobRunKey struct {
	AppID string
	Key   string
	// RequestHash identifies the request the key was first used for.
	RequestHash string
	// Job is the answer the first request got, or will get.
	Job *ct.Job
	// Started is set once the host accepted the job.
	Started bool
	// Age is how long ago the claim was made, renewed or taken over, by the
	// database's clock.
	Age time.Duration
	// stamp is the claim's created_at as read, in microseconds. TakeOver
	// replaces the claim only if it is unchanged.
	stamp int64
}

// JobRunKeyRepo stores run-request idempotency keys.
type JobRunKeyRepo struct {
	db *postgres.DB
}

func NewJobRunKeyRepo(db *postgres.DB) *JobRunKeyRepo {
	return &JobRunKeyRepo{db: db}
}

// ErrJobRunKeyBusy means the claim for a key kept changing while it was
// read. The caller retries.
var ErrJobRunKeyBusy = errors.New("job run key is changing, retry")

// Prune deletes the keys that are past their retention.
func (r *JobRunKeyRepo) Prune() error {
	return r.db.Exec("job_run_key_prune", int(jobRunKeyRetention/time.Second))
}

// Claim records job under the app's key, for the request requestHash
// identifies. claimed is true when this call made the claim; otherwise prior
// is the claim that was already there.
func (r *JobRunKeyRepo) Claim(appID, key, requestHash string, job *ct.Job) (prior *JobRunKey, claimed bool, err error) {
	body, err := json.Marshal(job)
	if err != nil {
		return nil, false, err
	}
	// Old keys go first, so a key that has aged out can be claimed again.
	if err := r.Prune(); err != nil {
		return nil, false, err
	}
	// The insert and the read of the other claim are separate statements; a
	// claim released in between is retried.
	for attempt := 0; attempt < 3; attempt++ {
		var id string
		err = r.db.QueryRow("job_run_key_insert", appID, key, requestHash, job.ID, job.HostID, string(body)).Scan(&id)
		if err == nil {
			return nil, true, nil
		}
		if err != pgx.ErrNoRows {
			return nil, false, err
		}
		prior, err = r.Get(appID, key)
		if err == nil {
			return prior, false, nil
		}
		if err != ErrNotFound {
			return nil, false, err
		}
	}
	return nil, false, ErrJobRunKeyBusy
}

// Get returns the app's claim for key, ErrNotFound when there is none.
func (r *JobRunKeyRepo) Get(appID, key string) (*JobRunKey, error) {
	k := &JobRunKey{AppID: appID, Key: key, Job: &ct.Job{}}
	var body string
	var age float64
	if err := r.db.QueryRow("job_run_key_select", appID, key).Scan(&k.RequestHash, &body, &k.Started, &age, &k.stamp); err != nil {
		if err == pgx.ErrNoRows {
			err = ErrNotFound
		}
		return nil, err
	}
	if err := json.Unmarshal([]byte(body), k.Job); err != nil {
		return nil, err
	}
	k.Age = time.Duration(age * float64(time.Second))
	return k, nil
}

// UnstartedKeys lists the app's keys, other than key, that start with prefix and whose
// claim is for the same request and not started. The newest is first.
func (r *JobRunKeyRepo) UnstartedKeys(appID, prefix, key, requestHash string) ([]string, error) {
	rows, err := r.db.Query("job_run_key_unstarted", appID, requestHash, prefix, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// MarkStarted records that the host accepted jobID. False means the claim
// is no longer this job's (another request took it over).
func (r *JobRunKeyRepo) MarkStarted(appID, key, jobID string) (bool, error) {
	return r.changed(r.db.QueryRow("job_run_key_mark_started", appID, key, jobID))
}

// Renew restarts the age of an unstarted claim that is still jobID's. False
// means the claim is no longer this job's, or was started.
func (r *JobRunKeyRepo) Renew(appID, key, jobID string) (bool, error) {
	return r.changed(r.db.QueryRow("job_run_key_renew", appID, key, jobID))
}

// Release drops a claim whose job was never started, so the key can be used
// again. It leaves a started claim and another job's claim alone.
func (r *JobRunKeyRepo) Release(appID, key, jobID string) error {
	return r.db.Exec("job_run_key_release", appID, key, jobID)
}

// TakeOver replaces the unstarted claim prior, as it was read, with job.
// False means the claim changed in the meantime: it was started, released,
// taken over, or renewed by its own request, which is then alive and about
// to send its job.
func (r *JobRunKeyRepo) TakeOver(prior *JobRunKey, job *ct.Job) (bool, error) {
	body, err := json.Marshal(job)
	if err != nil {
		return false, err
	}
	return r.changed(r.db.QueryRow("job_run_key_take_over", prior.AppID, prior.Key, prior.Job.ID, job.ID, job.HostID, string(body), prior.stamp))
}

func (r *JobRunKeyRepo) changed(row postgres.Scanner) (bool, error) {
	var id string
	if err := row.Scan(&id); err != nil {
		if err == pgx.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
