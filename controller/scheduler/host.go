package main

import (
	"fmt"
	"sync"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/controller/testutils"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/stream"
)

type Host struct {
	ID               string            `json:"id"`
	Tags             map[string]string `json:"tags"`
	Healthy          bool              `json:"healthy"`
	Checks           int               `json:"checks"`
	Shutdown         bool              `json:"shutdown"`
	MemoryTotalBytes uint64            `json:"memory_total_bytes,omitempty"`
	CPUMilli         int64             `json:"cpu_milli,omitempty"`

	// awaySince is the first failed check of an outage. silentSince is the
	// first of the last silentChecks, in which not even the machine answered.
	awaySince    time.Time
	silentSince  time.Time
	silentChecks int

	client   utils.HostClient
	stop     chan struct{}
	stopOnce sync.Once
	jobsDone chan struct{}
	volsDone chan struct{}
	logger   log15.Logger

	// jobEpoch and volEpoch increment on the scheduler loop when an event
	// for this host is applied. A list captured at an older epoch is stale.
	jobEpoch uint64
	volEpoch uint64

	// eventsReady is closed after the scheduler loop has applied this
	// host's initial job and volume snapshot. Stream readers hold events
	// until then so a follow running off the loop cannot overtake it.
	eventsReady chan struct{}
	eventsOnce  sync.Once
}

func NewHost(h utils.HostClient, l log15.Logger) *Host {
	return &Host{
		ID:          h.ID(),
		Tags:        h.Tags(),
		Healthy:     true,
		client:      h,
		stop:        make(chan struct{}),
		jobsDone:    make(chan struct{}),
		volsDone:    make(chan struct{}),
		logger:      l,
		eventsReady: make(chan struct{}),
	}
}

func (h *Host) releaseEvents() {
	if h == nil || h.eventsReady == nil {
		return
	}
	h.eventsOnce.Do(func() { close(h.eventsReady) })
}

func (h *Host) waitReleased() bool {
	if h == nil || h.eventsReady == nil {
		return true
	}
	select {
	case <-h.eventsReady:
		return true
	case <-h.stop:
		return false
	}
}

func (h *Host) TagsEqual(tags map[string]string) bool {
	if len(h.Tags) != len(tags) {
		return false
	}
	for k, v := range h.Tags {
		if w, ok := tags[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func isAppVolume(info *volume.Info) bool {
	_, ok := info.Meta["flynn-controller.app"]
	return ok
}

func (h *Host) StreamVolumeEventsTo(ch chan *VolumeEvent) (map[string]*Volume, error) {
	log := h.logger.New("fn", "StreamVolumeEventsTo", "host.id", h.ID)
	var events chan *volume.Event
	var stream stream.Stream
	connect := func() (err error) {
		log.Info("connecting volume event stream")
		events = make(chan *volume.Event)
		stream, err = h.client.StreamVolumes(events)
		if err != nil {
			log.Error("error connecting volume event stream", "err", err)
		}
		return
	}
	if err := connect(); err != nil {
		return nil, err
	}

	log.Info("getting volumes")
	volumes, err := h.client.ListVolumes()
	if err != nil {
		log.Error("error getting volumes", "err", err)
		return nil, err
	}
	vols := make(map[string]*Volume)
	for _, info := range volumes {
		if !isAppVolume(info) {
			continue
		}
		vols[info.ID] = NewVolume(info, ct.VolumeStateCreated, h.ID)
	}
	log.Info(fmt.Sprintf("got %d volumes for host %s", len(vols), h.ID))

	go func() {
		defer stream.Close()
		defer close(h.volsDone)
		for {
		eventLoop:
			for {
				select {
				case event, ok := <-events:
					if !ok {
						break eventLoop
					}
					if !isAppVolume(event.Volume) {
						continue
					}
					var e *VolumeEvent
					switch event.Type {
					case volume.EventTypeCreate:
						e = &VolumeEvent{
							Volume: NewVolume(event.Volume, ct.VolumeStateCreated, h.ID),
							Type:   VolumeEventTypeCreate,
						}
					case volume.EventTypeDestroy:
						e = &VolumeEvent{
							Volume: NewVolume(event.Volume, ct.VolumeStateDestroyed, h.ID),
							Type:   VolumeEventTypeDestroy,
						}
					}
					if e == nil {
						continue
					}
					if !h.waitReleased() {
						return
					}
					select {
					case ch <- e:
					case <-h.stop:
						return
					}
				case <-h.stop:
					return
				}
			}

			log.Warn("volume event stream disconnected", "err", stream.Err())
			// keep trying to reconnect, unless we are told to stop
		retryLoop:
			for {
				select {
				case <-h.stop:
					return
				default:
				}

				if err := connect(); err == nil {
					break retryLoop
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
	}()
	return vols, nil
}

// StreamJobEventsTo streams all job events from the host to the given channel
// in a goroutine, returning the current list of active jobs.
func (h *Host) StreamJobEventsTo(ch chan *host.Event) (map[string]host.ActiveJob, error) {
	log := h.logger.New("fn", "StreamJobEventsTo", "host.id", h.ID)
	var events chan *host.Event
	var stream stream.Stream
	connect := func() (err error) {
		log.Info("connecting job event stream")
		events = make(chan *host.Event)
		stream, err = h.client.StreamEvents("all", events)
		if err != nil {
			log.Error("error connecting job event stream", "err", err)
		}
		return
	}
	if err := connect(); err != nil {
		return nil, err
	}

	log.Info("getting active jobs")
	jobs, err := h.client.ListJobs()
	if err != nil {
		log.Error("error getting active jobs", "err", err)
		return nil, err
	}
	log.Info(fmt.Sprintf("got %d active job(s) for host %s", len(jobs), h.ID))

	go func() {
		defer stream.Close()
		defer close(h.jobsDone)
		for {
		eventLoop:
			for {
				select {
				case event, ok := <-events:
					if !ok {
						break eventLoop
					}
					if !h.waitReleased() {
						return
					}
					select {
					case ch <- event:
					case <-h.stop:
						return
					}

					// if the host is a FakeHostClient with TestEventHook
					// set, send on the channel to synchronize with tests
					if h, ok := h.client.(*testutils.FakeHostClient); ok && h.TestEventHook != nil {
						h.TestEventHook <- struct{}{}
					}
				case <-h.stop:
					return
				}
			}

			log.Warn("job event stream disconnected", "err", stream.Err())
			// keep trying to reconnect, unless we are told to stop
		retryLoop:
			for {
				select {
				case <-h.stop:
					return
				default:
				}

				if err := connect(); err == nil {
					break retryLoop
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
	}()
	return jobs, nil
}

func (h *Host) GetSinks() ([]*ct.Sink, error) {
	return h.client.GetSinks()
}

func (h *Host) AddSink(sink *ct.Sink) error {
	return h.client.AddSink(sink)
}

func (h *Host) RemoveSink(id string) error {
	return h.client.RemoveSink(id)
}

func (h *Host) Close() {
	h.stopOnce.Do(func() {
		close(h.stop)
		<-h.jobsDone
		<-h.volsDone
	})
}
