package testutils

import (
	"errors"
	"fmt"
	"sync"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/stream"
)

func NewFakeHostClient(hostID string, sync bool) *FakeHostClient {
	h := &FakeHostClient{
		hostID:        hostID,
		stopped:       make(map[string]bool),
		waited:        make(map[string]bool),
		attach:        make(map[string]attachFunc),
		volumes:       make(map[string]*volume.Info),
		Jobs:          make(map[string]host.ActiveJob),
		eventChannels: make(map[chan<- *host.Event]struct{}),
		Healthy:       true,
	}
	if sync {
		h.TestEventHook = make(chan struct{})
	}
	return h
}

type FakeHostClient struct {
	hostID           string
	stopped          map[string]bool
	waited           map[string]bool
	attach           map[string]attachFunc
	Jobs             map[string]host.ActiveJob
	volumes          map[string]*volume.Info
	eventChannelsMtx sync.Mutex
	eventChannels    map[chan<- *host.Event]struct{}
	jobsMtx          sync.RWMutex
	Healthy          bool
	// Shutdown is discoverd's shutdown meta. Placement refuses to count it.
	Shutdown      bool
	TestEventHook chan struct{}
	tags          map[string]string

	// Hooks are test seams. They run after a snapshot is copied and
	// without the jobs lock held, so a test can block one host RPC
	// while another host still accepts work.
	OnListActiveJobs func()
	OnListVolumes    func()
	OnGetStatus      func()
	OnAddJob         func(*host.Job)
	OnCreateVolume   func() error
	// OnDestroyVolume, when set, can fail a DestroyVolume.
	OnDestroyVolume func(id string) error
	AddJobErr       error
	// ListActiveJobsErr is the answer of ListActiveJobs when it is set.
	ListActiveJobsErr error
	// GetJobErr, when set, fails GetJob (an unreachable host).
	GetJobErr error

	destroyed []string
}

func (c *FakeHostClient) ID() string { return c.hostID }

// ShuttingDown reports the discoverd shutdown flag.
func (c *FakeHostClient) ShuttingDown() bool {
	if c == nil {
		return false
	}
	return c.Shutdown
}

func (c *FakeHostClient) Tags() map[string]string {
	if len(c.tags) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.tags))
	for k, v := range c.tags {
		out[k] = v
	}
	return out
}

func (c *FakeHostClient) UpdateTags(tags map[string]string) error {
	if c.tags == nil {
		c.tags = map[string]string{}
	}
	for k, v := range tags {
		if v == "" {
			delete(c.tags, k)
		} else {
			c.tags[k] = v
		}
	}
	return nil
}

func (c *FakeHostClient) Addr() string { return "127.0.0.1:1113" }

func (c *FakeHostClient) Attach(req *host.AttachReq, wait bool) (cluster.AttachClient, error) {
	f, ok := c.attach[req.JobID]
	if !ok {
		f = c.attach["*"]
	}
	return f(req, wait)
}

func (c *FakeHostClient) ListJobs() (map[string]host.ActiveJob, error) {
	c.jobsMtx.RLock()
	defer c.jobsMtx.RUnlock()
	jobs := make(map[string]host.ActiveJob)
	for id, j := range c.Jobs {
		jobs[id] = j
	}
	return jobs, nil
}

func (c *FakeHostClient) ListActiveJobs() (map[string]host.ActiveJob, error) {
	c.jobsMtx.RLock()
	jobs := make(map[string]host.ActiveJob)
	for id, j := range c.Jobs {
		if j.Status == host.StatusStarting || j.Status == host.StatusRunning {
			jobs[id] = j
		}
	}
	c.jobsMtx.RUnlock()
	if c.OnListActiveJobs != nil {
		c.OnListActiveJobs()
	}
	if c.ListActiveJobsErr != nil {
		return nil, c.ListActiveJobsErr
	}
	return jobs, nil
}

func (c *FakeHostClient) AddJob(job *host.Job) error {
	if c.OnAddJob != nil {
		c.OnAddJob(job)
	}
	if c.AddJobErr != nil {
		return c.AddJobErr
	}
	c.jobsMtx.Lock()
	defer c.jobsMtx.Unlock()
	if _, ok := c.Jobs[job.ID]; ok {
		return errors.New("job exists")
	}
	j := host.ActiveJob{
		Job:       job,
		HostID:    c.hostID,
		Status:    host.StatusStarting,
		StartedAt: time.Now(),
	}
	c.Jobs[job.ID] = j

	c.eventChannelsMtx.Lock()
	defer c.eventChannelsMtx.Unlock()
	for ch := range c.eventChannels {
		ch <- &host.Event{
			Event: host.JobEventStart,
			JobID: job.ID,
			Job:   &j,
		}
		if c.TestEventHook != nil {
			<-c.TestEventHook
		}
	}
	return nil
}

func (c *FakeHostClient) GetJob(id string) (*host.ActiveJob, error) {
	c.jobsMtx.RLock()
	defer c.jobsMtx.RUnlock()
	if c.GetJobErr != nil {
		return nil, c.GetJobErr
	}
	job, ok := c.Jobs[id]
	if !ok {
		// what a real host answers (host/http.go GetJob)
		return nil, httphelper.JSONError{Code: httphelper.ObjectNotFoundErrorCode, Message: fmt.Sprintf("unable to find job with ID %q", id)}
	}
	return &job, nil
}

func (c *FakeHostClient) StopJob(id string) error {
	c.jobsMtx.Lock()
	defer c.jobsMtx.Unlock()
	c.stopped[id] = true
	job, ok := c.Jobs[id]
	if ok {
		switch job.Status {
		case host.StatusStarting:
			job.Status = host.StatusFailed
		case host.StatusRunning:
			job.Status = host.StatusDone
		default:
			return nil
		}
		c.Jobs[id] = job
		return c.stop(id)
	} else {
		return ct.NotFoundError{Resource: id}
	}
}

func (c *FakeHostClient) StopJobAndWait(id string) error {
	c.jobsMtx.Lock()
	c.waited[id] = true
	c.jobsMtx.Unlock()
	return c.StopJob(id)
}

// WaitedFor is whether StopJobAndWait stopped the job.
func (c *FakeHostClient) WaitedFor(id string) bool {
	c.jobsMtx.RLock()
	defer c.jobsMtx.RUnlock()
	return c.waited[id]
}

func (c *FakeHostClient) DiscoverdDeregisterJob(id string) error {
	return nil
}

func (c *FakeHostClient) stop(id string) error {
	job := c.Jobs[id]
	delete(c.Jobs, id)
	c.eventChannelsMtx.Lock()
	defer c.eventChannelsMtx.Unlock()
	for ch := range c.eventChannels {
		ch <- &host.Event{
			Event: host.JobEventStop,
			JobID: id,
			Job:   &job,
		}
		if c.TestEventHook != nil {
			<-c.TestEventHook
		}
	}
	return nil
}

func (c *FakeHostClient) CrashJob(uuid string) error {
	c.jobsMtx.Lock()
	defer c.jobsMtx.Unlock()
	id := cluster.GenerateJobID(c.hostID, uuid)
	c.stopped[id] = true
	job, ok := c.Jobs[id]
	if ok {
		job.Status = host.StatusCrashed
		c.Jobs[id] = job
		return c.stop(id)
	} else {
		return ct.NotFoundError{Resource: id}
	}
}

func (c *FakeHostClient) IsStopped(id string) bool {
	c.jobsMtx.RLock()
	defer c.jobsMtx.RUnlock()
	return c.stopped[id]
}

func (c *FakeHostClient) SetAttach(id string, ac cluster.AttachClient) {
	c.attach[id] = func(*host.AttachReq, bool) (cluster.AttachClient, error) {
		return ac, nil
	}
}

func (c *FakeHostClient) SetAttachFunc(id string, f attachFunc) {
	c.attach[id] = f
}

func (c *FakeHostClient) CreateVolume(providerID string, info *volume.Info) error {
	if c.OnCreateVolume != nil {
		if err := c.OnCreateVolume(); err != nil {
			return err
		}
	}
	if info.ID == "" {
		info.ID = random.UUID()
	}
	// Like flynn-host, answer with the size the volume got: the request's,
	// or the default refquota.
	info.Size = volume.RefquotaBytes(info)
	c.volumes[info.ID] = info
	return nil
}

func (c *FakeHostClient) PutVolume(info *volume.Info) {
	if info == nil {
		return
	}
	c.volumes[info.ID] = info
}

func (c *FakeHostClient) StreamEvents(id string, ch chan *host.Event) (stream.Stream, error) {
	c.eventChannelsMtx.Lock()
	if _, ok := c.eventChannels[ch]; ok {
		c.eventChannelsMtx.Unlock()
		return nil, errors.New("Already streaming that channel")
	}
	c.eventChannels[ch] = struct{}{}
	c.eventChannelsMtx.Unlock()

	for _, j := range c.Jobs {
		ch <- &host.Event{
			Event: host.JobEventStart,
			JobID: j.Job.ID,
			Job:   &j,
		}
	}

	return &HostStream{host: c, ch: ch}, nil
}

func (c *FakeHostClient) ListVolumes() ([]*volume.Info, error) {
	out := make([]*volume.Info, 0, len(c.volumes))
	for _, v := range c.volumes {
		out = append(out, v)
	}
	if c.OnListVolumes != nil {
		c.OnListVolumes()
	}
	return out, nil
}

// DestroyVolume removes the volume, or returns the host's 404 when it does
// not exist.
func (c *FakeHostClient) DestroyVolume(id string) error {
	if c.OnDestroyVolume != nil {
		if err := c.OnDestroyVolume(id); err != nil {
			return err
		}
	}
	c.jobsMtx.Lock()
	defer c.jobsMtx.Unlock()
	if _, ok := c.volumes[id]; !ok {
		return httphelper.JSONError{Code: httphelper.ObjectNotFoundErrorCode, Message: fmt.Sprintf("no volume with id %q", id)}
	}
	delete(c.volumes, id)
	c.destroyed = append(c.destroyed, id)
	return nil
}

// DestroyedVolumes lists the volumes DestroyVolume removed, in order.
func (c *FakeHostClient) DestroyedVolumes() []string {
	c.jobsMtx.RLock()
	defer c.jobsMtx.RUnlock()
	return append([]string(nil), c.destroyed...)
}

// RemoveVolume drops a volume as if it was destroyed out of band.
func (c *FakeHostClient) RemoveVolume(id string) {
	c.jobsMtx.Lock()
	defer c.jobsMtx.Unlock()
	delete(c.volumes, id)
}

func (c *FakeHostClient) StreamVolumes(ch chan *volume.Event) (stream.Stream, error) {
	return stream.New(), nil
}

func (c *FakeHostClient) GetStatus() (*host.HostStatus, error) {
	if c.OnGetStatus != nil {
		c.OnGetStatus()
	}
	if !c.Healthy {
		return nil, errors.New("unhealthy")
	}
	return &host.HostStatus{ID: c.ID()}, nil
}

func (c *FakeHostClient) GetStats() (*host.HostResourceStats, error) {
	if !c.Healthy {
		return nil, errors.New("unhealthy")
	}
	return &host.HostResourceStats{HostID: c.ID()}, nil
}

func (c *FakeHostClient) GetJobStats(jobID string) (*host.ContainerStats, error) {
	c.jobsMtx.RLock()
	defer c.jobsMtx.RUnlock()
	if _, ok := c.Jobs[jobID]; !ok {
		return nil, fmt.Errorf("job not found: %s", jobID)
	}
	return &host.ContainerStats{JobID: jobID}, nil
}

func (c *FakeHostClient) GetAllJobsStats() (*host.AllJobsStats, error) {
	c.jobsMtx.RLock()
	defer c.jobsMtx.RUnlock()
	stats := make([]*host.ContainerStats, 0, len(c.Jobs))
	for id := range c.Jobs {
		stats = append(stats, &host.ContainerStats{JobID: id})
	}
	return &host.AllJobsStats{Jobs: stats}, nil
}

func (c *FakeHostClient) GetSinks() ([]*ct.Sink, error) {
	return nil, nil
}

func (c *FakeHostClient) AddSink(*ct.Sink) error {
	return nil
}

func (c *FakeHostClient) RemoveSink(string) error {
	return nil
}

type attachFunc func(req *host.AttachReq, wait bool) (cluster.AttachClient, error)

type HostStream struct {
	host *FakeHostClient
	ch   chan *host.Event
}

func (h *HostStream) Close() error {
	go func() {
		for range h.ch {
		}
	}()
	h.host.eventChannelsMtx.Lock()
	delete(h.host.eventChannels, h.ch)
	h.host.eventChannelsMtx.Unlock()
	close(h.ch)
	return nil
}

func (h *HostStream) Err() error {
	return nil
}
