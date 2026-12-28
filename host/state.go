package main

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/randy-girard/flynn/host/logmux"
	"github.com/randy-girard/flynn/host/types"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	bolt "go.etcd.io/bbolt"
)

// ErrJobExists is returned when attempting to add a job to the state with an
// ID which already exists
var ErrJobExists = errors.New("job already exists")

// maxDownJobsPerApp is the max number of done/crashed/failed jobs that will be
// stored per app.
var maxDownJobsPerApp = 25

type ErrVolumesInUse struct {
	volIDs []string
}

func (e ErrVolumesInUse) Error() string {
	return fmt.Sprintf("volumes in use: %s", strings.Join(e.volIDs, ", "))
}

type State struct {
	id string

	mtx  sync.RWMutex
	jobs map[string]*host.ActiveJob

	downJobsLRU map[string]*list.List // app ID -> down jobs list, used for garbage collection

	listeners map[string]map[chan host.Event]struct{} // job id -> listener list (ID "all" gets all events)
	listenMtx sync.RWMutex
	attachers map[string]map[chan struct{}]struct{}

	stateFilePath string
	stateDB       *bolt.DB
	dbUsers       int
	dbCond        *sync.Cond
	// dbDraining is set while a host update waits for dbUsers to reach zero
	// (DrainDB). New jobs and job stops are refused meanwhile; see
	// AcquireForRequest. A job of the last boot waits for the update between
	// two attempts to start it (acquireToResurrect).
	dbDraining bool

	backend Backend

	webhookDispatcher *WebhookDispatcher
	logMux            *logmux.Mux

	// lifecycle carries job lifecycle notifications (webhooks + app log
	// lines) to a single worker goroutine so that sendEvent never performs
	// network or log-mux I/O while the caller holds s.mtx. Sends are
	// non-blocking; lifecycleDropped counts events lost to a full queue.
	lifecycle        chan lifecycleEvent
	lifecycleOnce    sync.Once
	lifecycleDropped uint64
}

type lifecycleEvent struct {
	job   *host.ActiveJob
	event host.JobEventType
}

// lifecycleQueueSize bounds the number of lifecycle notifications waiting on
// the worker. Each is a small struct plus a job copy; a stalled log follower
// used to block the state lock outright, so a bounded queue with drops is the
// safe direction.
const lifecycleQueueSize = 1024

func NewState(id string, stateFilePath string) *State {
	return &State{
		id:            id,
		stateFilePath: stateFilePath,
		jobs:          make(map[string]*host.ActiveJob),
		downJobsLRU:   make(map[string]*list.List),
		listeners:     make(map[string]map[chan host.Event]struct{}),
		attachers:     make(map[string]map[chan struct{}]struct{}),
		dbCond:        sync.NewCond(&sync.Mutex{}),
		lifecycle:     make(chan lifecycleEvent, lifecycleQueueSize),
	}
}

/*
Restore prior state from the save location defined at construction time.
If the state save file is empty, nothing is loaded, and no error is returned.
*/
func (s *State) Restore(backend Backend, buffers host.LogBuffers) (func(), error) {
	if err := s.Acquire(); err != nil {
		return nil, err
	}
	defer s.Release()

	s.backend = backend

	var resurrect []*host.Job
	var backendJobsBlobs map[string][]byte
	var backendGlobalBlob []byte
	var persistentJobIDs []string
	if err := s.stateDB.View(func(tx *bolt.Tx) error {
		jobsBucket := tx.Bucket([]byte("jobs"))
		backendJobsBucket := tx.Bucket([]byte("backend-jobs"))
		backendGlobalBucket := tx.Bucket([]byte("backend-global"))
		persistentBucket := tx.Bucket([]byte("persistent-jobs"))

		// restore jobs
		if err := jobsBucket.ForEach(func(k, v []byte) error {
			job := &host.ActiveJob{}
			if err := json.Unmarshal(v, job); err != nil {
				return err
			}
			if job.CreatedAt.IsZero() {
				job.CreatedAt = time.Now().UTC()
			}
			s.jobs[string(k)] = job

			if statusDown(job.Status) {
				if err := s.trackDownJob(job, tx); err != nil {
					return err
				}
			}

			return nil
		}); err != nil {
			return err
		}

		// Copy blobs out of the View. UnmarshalState reconnects to containers
		// and calls SetStatusFailed, which persists via a bolt Update. Doing
		// that while this View is open deadlocks (crash-style reboot: runc
		// state is gone, flynn-host listens on :1113 but never ServeHTTP).
		backendJobsBlobs = make(map[string][]byte)
		if err := backendJobsBucket.ForEach(func(k, v []byte) error {
			backendJobsBlobs[string(k)] = append([]byte(nil), v...)
			return nil
		}); err != nil {
			return err
		}
		if g := backendGlobalBucket.Get([]byte("backend")); len(g) > 0 {
			backendGlobalBlob = append([]byte(nil), g...)
		}
		if err := persistentBucket.ForEach(func(k, v []byte) error {
			persistentJobIDs = append(persistentJobIDs, string(v))
			return nil
		}); err != nil {
			return err
		}

		return nil
	}); err != nil && err != io.EOF {
		return nil, fmt.Errorf("could not restore from host persistence db: %s", err)
	}

	if err := backend.UnmarshalState(s.jobs, backendJobsBlobs, backendGlobalBlob, buffers); err != nil {
		return nil, err
	}
	for _, jobID := range persistentJobIDs {
		for _, job := range s.jobs {
			if job != nil && job.Job != nil && job.Job.ID == jobID && !backend.JobExists(job.Job.ID) {
				resurrect = append(resurrect, job.Job)
			}
		}
	}

	// Jobs persisted as starting/running whose containers did not come back
	// (reboot, corrupt runc state) must be failed so they do not hold
	// volumes. Otherwise persistent resurrection AddJob returns
	// ErrVolumesInUse and Run panics on a missing GetJob.
	for id, job := range s.jobs {
		if job == nil || statusDown(job.Status) {
			continue
		}
		if !backend.JobExists(id) {
			s.SetStatusFailed(id, fmt.Errorf("container missing after host restore"))
		}
	}

	return func() {
		if len(resurrect) == 0 {
			return
		}
		var wg sync.WaitGroup
		wg.Add(len(resurrect))
		for _, job := range resurrect {
			go func(job *host.Job) {
				defer wg.Done()
				// After a crash reboot, squashfs/zvol mounts can still be
				// coming up. The first overlay mount then fails ENOENT; a
				// healthy peer's scheduler may start a replacement, but the
				// second rolling-reboot node has no quorum and stays dead
				// unless we retry locally.
				var lastErr error
				for attempt := 1; attempt <= resurrectAttempts; attempt++ {
					newJob := job.Dup()
					newJob.ID = cluster.GenerateJobID(s.id, "")
					if newJob.Config.Env != nil {
						if _, ok := newJob.Config.Env["FLYNN_JOB_ID"]; ok {
							newJob.Config.Env["FLYNN_JOB_ID"] = newJob.ID
						}
					}
					s.acquireToResurrect()
					log.Printf("resurrecting %s as %s (attempt %d/%d)", job.ID, newJob.ID, attempt, resurrectAttempts)
					err := s.AddJob(newJob)
					if err == nil {
						err = backend.Run(newJob, nil, nil)
					}
					s.Release()
					if err == nil {
						return
					}
					lastErr = err
					log.Printf("error resurrecting %s as %s: %s", job.ID, newJob.ID, err)
					if attempt < resurrectAttempts {
						time.Sleep(resurrectRetryWait)
					}
				}
				if lastErr != nil {
					log.Printf("giving up resurrecting %s: %s", job.ID, lastErr)
				}
			}(job)
		}
		wg.Wait()
	}, nil
}

const resurrectAttempts = 8
const resurrectRetryWait = 500 * time.Millisecond

// acquireToResurrect takes the state DB for one attempt to start a job of the last boot.
// During a host update it waits: an update that goes ahead ends this process, and the
// next one starts the job. One that fails lets this process have the DB again (CORE-70).
func (s *State) acquireToResurrect() {
	for s.AcquireForRequest() != nil {
		time.Sleep(resurrectRetryWait)
	}
}

// OpenDB opens and initialises the persistence DB, if not already open.
func (s *State) OpenDB() error {
	s.dbCond.L.Lock()
	defer s.dbCond.L.Unlock()

	if s.stateDB != nil {
		return nil
	}

	// open/initialize db
	if err := os.MkdirAll(filepath.Dir(s.stateFilePath), 0755); err != nil {
		return fmt.Errorf("could not not mkdir for db: %s", err)
	}
	stateDB, err := bolt.Open(s.stateFilePath, 0600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("could not open db: %s", err)
	}
	s.stateDB = stateDB
	s.dbDraining = false
	if err := s.stateDB.Update(func(tx *bolt.Tx) error {
		// idempotently create buckets.  (errors ignored because they're all compile-time impossible args checks.)
		tx.CreateBucketIfNotExists([]byte("jobs"))
		tx.CreateBucketIfNotExists([]byte("gc-jobs"))
		tx.CreateBucketIfNotExists([]byte("backend-jobs"))
		tx.CreateBucketIfNotExists([]byte("backend-global"))
		tx.CreateBucketIfNotExists([]byte("persistent-jobs"))
		tx.CreateBucketIfNotExists([]byte("webhooks"))
		return nil
	}); err != nil {
		return fmt.Errorf("could not initialize host persistence db: %s", err)
	}
	return nil
}

// CloseDB closes the persistence DB, waiting for the state to be fully
// released first.
func (s *State) CloseDB() error {
	s.dbCond.L.Lock()
	defer s.dbCond.L.Unlock()
	if s.stateDB == nil {
		return nil
	}
	if s.dbUsers > 0 {
		stop := make(chan struct{})
		defer close(stop)
		go s.logCloseDBWait(stop)
	}
	for s.dbUsers > 0 {
		s.dbCond.Wait()
	}
	if err := s.stateDB.Close(); err != nil {
		return err
	}
	s.stateDB = nil
	s.dbDraining = false
	return nil
}

// ErrDBClosing is returned by AcquireForRequest while a host update waits for
// the state DB to be released.
var ErrDBClosing = errors.New("state DB is closing for a host update")

// DrainDB stops job start and stop requests from taking the state DB
// (AcquireForRequest returns ErrDBClosing) and waits up to timeout for every
// current user to release it. It returns nil once there are none, so a CloseDB that follows does not
// wait on a job that is still starting. On timeout it returns an error that
// names the number of users left.
//
// Either way those requests stay refused until ResumeDB, or until the DB is
// closed and opened again. Acquire is not refused: a job that already runs
// must still be able to persist a change of state, and those callers hold
// the reference only for a local write.
//
// A host update calls this before it closes the HTTP listener, so a
// reference that is never released costs a failed update, not a host with no
// API (CORE-24-F1).
func (s *State) DrainDB(timeout time.Duration) error {
	s.dbCond.L.Lock()
	defer s.dbCond.L.Unlock()
	if s.stateDB == nil {
		return nil
	}
	s.dbDraining = true
	if s.dbUsers == 0 {
		return nil
	}
	deadline := time.Now().Add(timeout)
	// sync.Cond has no timed wait, so wake the waiter at the deadline
	wake := time.AfterFunc(timeout, func() {
		s.dbCond.L.Lock()
		s.dbCond.Broadcast()
		s.dbCond.L.Unlock()
	})
	defer wake.Stop()
	for s.dbUsers > 0 {
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out after %s waiting for %d user(s) of the state database", timeout, s.dbUsers)
		}
		s.dbCond.Wait()
	}
	return nil
}

// ResumeDB lets job requests take the state DB again after a DrainDB whose
// update did not go ahead.
func (s *State) ResumeDB() {
	s.dbCond.L.Lock()
	defer s.dbCond.L.Unlock()
	s.dbDraining = false
}

// closeDBWaitLogInterval is how often CloseDB logs while it waits for users.
var closeDBWaitLogInterval = 10 * time.Second

// logCloseDBWait logs the open reference count until stop is closed, so a
// CloseDB that never returns names its cause in the host log.
func (s *State) logCloseDBWait(stop chan struct{}) {
	t := time.NewTicker(closeDBWaitLogInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.dbCond.L.Lock()
			n := s.dbUsers
			s.dbCond.L.Unlock()
			log.Printf("closing state DB: still waiting for %d user(s) to release it", n)
		}
	}
}

var ErrDBClosed = errors.New("state DB closed")

// Acquire acquires the state for use by incrementing s.dbUsers, which prevents
// the state DB being closed until the caller has finished performing actions
// which will lead to changes being persisted to the DB.
//
// For example, running a job starts the job and then persists the change of
// state, but if the DB is closed in that time then the state of the running
// job will be lost.
//
// ErrDBClosed is returned if the DB is already closed so API requests will
// fail before any actions are performed.
func (s *State) Acquire() error {
	s.dbCond.L.Lock()
	defer s.dbCond.L.Unlock()
	if s.stateDB == nil {
		return ErrDBClosed
	}
	s.dbUsers++
	return nil
}

// AcquireForRequest is Acquire for an API request that starts or stops a
// job. Those keep their reference while the backend works (a start until the
// container runs, a stop until the job is gone, which can take the whole
// stop grace period), so they are refused with ErrDBClosing while a host
// update drains the state DB (DrainDB).
func (s *State) AcquireForRequest() error {
	s.dbCond.L.Lock()
	defer s.dbCond.L.Unlock()
	if s.stateDB == nil {
		return ErrDBClosed
	}
	if s.dbDraining {
		return ErrDBClosing
	}
	s.dbUsers++
	return nil
}

// Release releases the state by decrementing s.dbUsers, broadcasting the
// condition variable if no users are left to wake CloseDB.
func (s *State) Release() {
	s.dbCond.L.Lock()
	defer s.dbCond.L.Unlock()
	s.dbUsers--
	if s.dbUsers == 0 {
		s.dbCond.Broadcast()
	}
}

func (s *State) PersistBackendGlobalState(data []byte) error {
	if err := s.Acquire(); err != nil {
		return err
	}
	defer s.Release()
	return s.stateDB.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("backend-global")).Put([]byte("backend"), data)
	})
}

func (s *State) pruneDownJobs(tx *bolt.Tx, downJobs *list.List) error {
	for downJobs.Len() > maxDownJobsPerApp {
		el := downJobs.Back()
		jobID := el.Value.(string)
		job, ok := s.jobs[jobID]
		if ok {
			b, err := json.Marshal(job)
			if err != nil {
				return err
			}
			tx.Bucket([]byte("gc-jobs")).Put([]byte(jobID), b)
		}
		tx.Bucket([]byte("jobs")).Delete([]byte(jobID))
		delete(s.jobs, jobID)
		downJobs.Remove(el)
	}
	return nil
}

func (s *State) trackDownJob(job *host.ActiveJob, tx *bolt.Tx) error {
	app := job.Job.Config.Env["FLYNN_APP_ID"]
	l, ok := s.downJobsLRU[app]
	if !ok {
		l = list.New()
		s.downJobsLRU[app] = l
	}
	l.PushFront(job.Job.ID)
	if l.Len() > maxDownJobsPerApp {
		if err := s.pruneDownJobs(tx, l); err != nil {
			return fmt.Errorf("failed to prune down jobs: %s", err)
		}
	}
	return nil
}

func (s *State) persist(jobID string) {
	// s.mtx.RLock() should already be covered by caller

	if err := s.stateDB.Update(func(tx *bolt.Tx) error {
		jobsBucket := tx.Bucket([]byte("jobs"))
		backendJobsBucket := tx.Bucket([]byte("backend-jobs"))
		backendGlobalBucket := tx.Bucket([]byte("backend-global"))

		// serialize the changed job, and push it into jobs bucket
		if job, exists := s.jobs[jobID]; exists {
			if statusDown(job.Status) {
				if err := s.trackDownJob(job, tx); err != nil {
					return err
				}
			}
			b, err := json.Marshal(s.jobs[jobID])
			if err != nil {
				return fmt.Errorf("failed to serialize job state: %s", err)
			}
			err = jobsBucket.Put([]byte(jobID), b)
			if err != nil {
				return fmt.Errorf("could not persist job to boltdb: %s", err)
			}
		}

		// save the opaque blob the backend provides regarding this job if it is starting/running
		if backend, ok := s.backend.(JobStateSaver); ok {
			if job, exists := s.jobs[jobID]; exists && (job.Status == host.StatusStarting || job.Status == host.StatusRunning) {
				backendState, err := backend.MarshalJobState(jobID)
				if err != nil {
					return fmt.Errorf("backend failed to serialize job state: %s", err)
				}
				if backendState == nil {
					backendJobsBucket.Delete([]byte(jobID))
				} else {
					err = backendJobsBucket.Put([]byte(jobID), backendState)
					if err != nil {
						return fmt.Errorf("could not persist backend job state to boltdb: %s", err)
					}
				}
			} else {
				backendJobsBucket.Delete([]byte(jobID))
			}
		}

		// (re)save any state the backend provides that isn't tied to specific jobs.
		if backend, ok := s.backend.(StateSaver); ok {
			bytes, err := backend.MarshalGlobalState()
			if err != nil {
				return fmt.Errorf("backend failed to serialize global state: %s", err)
			}
			err = backendGlobalBucket.Put([]byte("backend"), bytes)
			if err != nil {
				return fmt.Errorf("could not persist backend global state to boltdb: %s", err)
			}
		}

		return nil
	}); err != nil {
		panic(fmt.Errorf("could not persist to boltdb: %s", err))
	}
}

func (s *State) AddJob(j *host.Job) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if _, ok := s.jobs[j.ID]; ok {
		return ErrJobExists
	}

	// ensure none of the volumes are in use by running jobs
	var volsInUse []string
	for _, vol := range j.Config.Volumes {
		for _, job := range s.jobs {
			if job.Status != host.StatusStarting && job.Status != host.StatusRunning {
				continue
			}
			for _, v := range job.Job.Config.Volumes {
				if v.VolumeID == vol.VolumeID {
					volsInUse = append(volsInUse, vol.VolumeID)
				}
			}
		}
	}
	if len(volsInUse) > 0 {
		return ErrVolumesInUse{volsInUse}
	}

	host.EnsureJobProcessName(j)

	job := &host.ActiveJob{
		Job:       j,
		HostID:    s.id,
		CreatedAt: time.Now().UTC(),
	}
	s.jobs[j.ID] = job
	s.sendEvent(job, host.JobEventCreate)
	s.persist(j.ID)
	return nil
}

func (s *State) GetJob(id string) *host.ActiveJob {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	job := s.jobs[id]
	if job == nil {
		// check if job has been GC'ed
		if s.Acquire() != nil {
			return nil
		}
		defer s.Release()
		s.stateDB.View(func(tx *bolt.Tx) error {
			jobData := tx.Bucket([]byte("gc-jobs")).Get([]byte(id))
			if len(jobData) == 0 {
				return nil
			}
			job = &host.ActiveJob{}
			if err := json.Unmarshal(jobData, job); err != nil {
				log.Printf("error unmarshalling GCed job %s: %s", id, err)
				job = nil
			}
			return nil
		})
		return job
	}
	return job.Dup()
}

func (s *State) Get() map[string]*host.ActiveJob {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	res := make(map[string]*host.ActiveJob, len(s.jobs))
	for k, v := range s.jobs {
		res[k] = v.Dup()
	}
	return res
}

func (s *State) GetActive() map[string]*host.ActiveJob {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	res := make(map[string]*host.ActiveJob)
	for id, job := range s.jobs {
		if job.Status == host.StatusStarting || job.Status == host.StatusRunning {
			res[id] = job.Dup()
		}
	}
	return res
}

// ActiveJobByIP is the starting or running job that holds overlay IP ip, or
// nil. An exited job can keep the IP in its state after the IP is reused.
func (s *State) ActiveJobByIP(ip net.IP) *host.Job {
	if ip == nil {
		return nil
	}
	want := ip.String()
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	for _, job := range s.jobs {
		if job.Status != host.StatusStarting && job.Status != host.StatusRunning {
			continue
		}
		if job.InternalIP == want && job.Job != nil {
			return job.Job.Dup()
		}
	}
	return nil
}

func (s *State) ClusterJobs() []*host.Job {
	s.mtx.RLock()
	defer s.mtx.RUnlock()

	res := make([]*host.Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		res = append(res, j.Job)
	}
	return res
}

func (s *State) SetContainerIP(jobID string, ip net.IP) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.jobs[jobID].InternalIP = ip.String()
	s.persist(jobID)
}

func (s *State) SetContainerPID(jobID string, pid int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.jobs[jobID].PID = &pid
	s.persist(jobID)
}

func (s *State) SetStopReason(jobID, reason string) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	reason = strings.TrimSpace(reason)
	job, ok := s.jobs[jobID]
	if !ok || job == nil || job.Job == nil || reason == "" {
		return
	}
	if job.Job.Metadata == nil {
		job.Job.Metadata = map[string]string{}
	}
	job.Job.Metadata[host.MetaControllerStopReason] = reason
	s.persist(jobID)
}

func (s *State) SetForceStop(jobID string) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	job, ok := s.jobs[jobID]
	if !ok {
		return
	}

	job.ForceStop = true
	s.persist(jobID)
}

// SetLayersAt records and sends that a starting job still waited for image layers at that time.
func (s *State) SetLayersAt(jobID string, at time.Time) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	job, ok := s.jobs[jobID]
	if !ok || job.Status != host.StatusStarting {
		return
	}
	job.LayersAt = &at
	s.sendEvent(job, host.JobEventLayers)
}

func (s *State) SetStatusRunning(jobID string) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	job, ok := s.jobs[jobID]
	if !ok || job.Status != host.StatusStarting {
		return
	}

	job.StartedAt = time.Now().UTC()
	job.Status = host.StatusRunning
	s.sendEvent(job, host.JobEventStart)
	if err := s.Acquire(); err == nil {
		s.persist(jobID)
		s.Release()
	}
}

func (s *State) SetStatusDone(jobID string, exitStatus int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	job, ok := s.jobs[jobID]
	if !ok {
		return
	}
	if job.Status == host.StatusDone || job.Status == host.StatusCrashed || job.Status == host.StatusFailed {
		return
	}
	job.EndedAt = time.Now().UTC()
	job.ExitStatus = &exitStatus
	if exitStatus == 0 {
		job.Status = host.StatusDone
	} else {
		job.Status = host.StatusCrashed
	}
	job.PID = nil
	s.sendEvent(job, host.JobEventStop)
	if err := s.Acquire(); err == nil {
		s.persist(job.Job.ID)
		s.Release()
	}
}

func (s *State) SetStatusFailed(jobID string, err error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	job, ok := s.jobs[jobID]
	if !ok || job.Status == host.StatusDone || job.Status == host.StatusCrashed || job.Status == host.StatusFailed {
		return
	}
	job.Status = host.StatusFailed
	job.EndedAt = time.Now().UTC()
	errStr := err.Error()
	job.Error = &errStr
	job.PID = nil
	s.sendEvent(job, host.JobEventError)
	if err := s.Acquire(); err == nil {
		s.persist(jobID)
		s.Release()
	}
	go s.WaitAttach(jobID)
}

func (s *State) AddAttacher(jobID string, ch chan struct{}) *host.ActiveJob {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if job, ok := s.jobs[jobID]; ok {
		jobCopy := *job
		return &jobCopy
	}
	if _, ok := s.attachers[jobID]; !ok {
		s.attachers[jobID] = make(map[chan struct{}]struct{})
	}
	s.attachers[jobID][ch] = struct{}{}
	return nil
}

func (s *State) RemoveAttacher(jobID string, ch chan struct{}) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if a, ok := s.attachers[jobID]; ok {
		delete(a, ch)
		if len(a) == 0 {
			delete(s.attachers, jobID)
		}
	}
}

// attachWaitTimeout is how long WaitAttach will wait for a log-attach client
// before resuming the container anyway. An unbounded wait left every job on
// a newly joined host in "starting" (add-node pass 2, 2026-09-27): the
// logaggregator attach handshake never finished, containerinit never got
// Resume, StartedAt stayed zero, and controller ScaleRequest never saw a
// running scheduler on node4.
var attachWaitTimeout = 5 * time.Second

func (s *State) WaitAttach(jobID string) {
	s.mtx.Lock()
	a := s.attachers[jobID]
	delete(s.attachers, jobID)
	s.mtx.Unlock()
	for ch := range a {
		select {
		case ch <- struct{}{}:
		case <-time.After(attachWaitTimeout):
			continue
		}
		select {
		case <-ch:
		case <-time.After(attachWaitTimeout):
		}
	}
}

func (s *State) AddListener(jobID string) chan host.Event {
	ch := make(chan host.Event)
	s.listenMtx.Lock()
	if _, ok := s.listeners[jobID]; !ok {
		s.listeners[jobID] = make(map[chan host.Event]struct{})
	}
	s.listeners[jobID][ch] = struct{}{}
	s.listenMtx.Unlock()
	return ch
}

func (s *State) RemoveListener(jobID string, ch chan host.Event) {
	go func() {
		// drain to prevent deadlock while removing the listener
		for range ch {
		}
	}()
	s.listenMtx.Lock()
	delete(s.listeners[jobID], ch)
	if len(s.listeners[jobID]) == 0 {
		delete(s.listeners, jobID)
	}
	s.listenMtx.Unlock()
	close(ch)
}

func (s *State) SendCleanupEvent(jobID string) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if job, ok := s.jobs[jobID]; ok {
		s.sendEvent(job, host.JobEventCleanup)
	}
}

func (s *State) sendEvent(job *host.ActiveJob, event host.JobEventType) {
	j := job.Dup()
	go func() {
		s.listenMtx.RLock()
		defer s.listenMtx.RUnlock()
		e := host.Event{JobID: job.Job.ID, Job: j, Event: event}
		for ch := range s.listeners["all"] {
			ch <- e
		}
		for ch := range s.listeners[job.Job.ID] {
			ch <- e
		}
	}()

	// Dispatch webhook events and app log lines for job lifecycle changes.
	// This must not block: sendEvent runs under s.mtx (write-locked in
	// AddJob/SetStatus*), and both the webhook dispatcher and the log mux
	// can stall on a slow peer. A stalled `flynn log -f` subscriber once
	// pinned s.mtx here, which made every /host/jobs request on the host
	// time out mid-upgrade. Hand the work to the lifecycle worker instead.
	if s.webhookDispatcher != nil || s.logMux != nil {
		s.enqueueLifecycle(j, event)
	}
}

// enqueueLifecycle queues a lifecycle notification for the worker without
// blocking. job must already be a copy (see ActiveJob.Dup) so the worker
// reads a stable snapshot outside s.mtx.
func (s *State) enqueueLifecycle(job *host.ActiveJob, event host.JobEventType) {
	if s.lifecycle == nil {
		return
	}
	s.lifecycleOnce.Do(func() { go s.runLifecycleWorker() })
	select {
	case s.lifecycle <- lifecycleEvent{job: job, event: event}:
	default:
		atomic.AddUint64(&s.lifecycleDropped, 1)
	}
}

// runLifecycleWorker drains s.lifecycle in order so webhook events and app
// log lines for one job keep their create → start → stop sequence.
func (s *State) runLifecycleWorker() {
	for ev := range s.lifecycle {
		s.dispatchLifecycle(ev.job, ev.event)
	}
}

// dispatchLifecycle sends the webhook and writes the app log line for one
// lifecycle event. It runs off the state lock and may block on I/O.
func (s *State) dispatchLifecycle(job *host.ActiveJob, event host.JobEventType) {
	if job == nil || job.Job == nil {
		return
	}
	code, desc, severity := host.JobLifecycleWebhook(event, job)
	if code == "" {
		return
	}
	if s.webhookDispatcher != nil {
		s.webhookDispatcher.Send(code, desc, severity, job.Job.ID, job, host.JobLifecycleMetadata(job))
		if event == host.JobEventError && job.Error != nil && isNoSpaceErr(errors.New(*job.Error)) {
			s.webhookDispatcher.SendDiskFull("Host disk out of space", job.Job.ID, job, map[string]string{
				"reason": "job_start_enospc",
			})
		}
	}
	if line := host.FormatJobLifecycleLog(event, job); line != "" && !host.SuppressBuilderCleanStopLog(event, job) {
		s.writeLifecycleLog(job, line)
	}
}

// LifecycleDropped reports how many lifecycle notifications were discarded
// because the worker queue was full.
func (s *State) LifecycleDropped() uint64 {
	return atomic.LoadUint64(&s.lifecycleDropped)
}

func (s *State) writeLifecycleLog(job *host.ActiveJob, line string) {
	if s.logMux == nil || job == nil || job.Job == nil {
		return
	}
	appID := job.Job.Metadata[host.MetaControllerApp]
	if appID == "" && job.Job.Config.Env != nil {
		appID = job.Job.Config.Env["FLYNN_APP_ID"]
	}
	if appID == "" {
		return
	}
	jobType := job.Job.Metadata[host.MetaControllerType]
	if jobType == "" && job.Job.Config.Env != nil {
		jobType = job.Job.Config.Env["FLYNN_PROCESS_TYPE"]
	}
	s.logMux.Write(logagg.MsgIDSystem, &logmux.Config{
		AppID:   appID,
		HostID:  s.id,
		JobType: jobType,
		JobID:   job.Job.ID,
		JobName: host.JobShortName(job.Job),
	}, line)
}

func (s *State) SetPersistentSlot(slot string, jobID string) error {
	if err := s.Acquire(); err != nil {
		return err
	}
	defer s.Release()
	return s.stateDB.Update(func(tx *bolt.Tx) error {
		persistentBucket := tx.Bucket([]byte("persistent-jobs"))
		return persistentBucket.Put([]byte(slot), []byte(jobID))
	})
}

func statusDown(s host.JobStatus) bool {
	return s == host.StatusDone || s == host.StatusCrashed || s == host.StatusFailed
}

// AddWebhook persists a webhook configuration to the database.
func (s *State) AddWebhook(wh *host.WebhookConfig) error {
	if err := s.Acquire(); err != nil {
		return err
	}
	defer s.Release()
	return s.stateDB.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("webhooks"))
		data, err := json.Marshal(wh)
		if err != nil {
			return err
		}
		return b.Put([]byte(wh.ID), data)
	})
}

// RemoveWebhook removes a webhook by ID.
func (s *State) RemoveWebhook(id string) error {
	if err := s.Acquire(); err != nil {
		return err
	}
	defer s.Release()
	return s.stateDB.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("webhooks")).Delete([]byte(id))
	})
}

// ListWebhooks returns all configured webhooks.
func (s *State) ListWebhooks() []*host.WebhookConfig {
	var webhooks []*host.WebhookConfig
	if s.Acquire() != nil {
		return webhooks
	}
	defer s.Release()
	s.stateDB.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("webhooks"))
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			wh := &host.WebhookConfig{}
			if err := json.Unmarshal(v, wh); err != nil {
				return nil // skip corrupt entries
			}
			webhooks = append(webhooks, wh)
			return nil
		})
	})
	return webhooks
}
