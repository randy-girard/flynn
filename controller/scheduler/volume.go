package main

import (
	"sync"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/volume"
)

type Volume struct {
	ct.Volume

	// stateMtx protects the State field from concurrent access by both
	// the main scheduler loop and the StartJob goroutine which is
	// potentially creating the volume on the host
	stateMtx sync.RWMutex

	// lastUsedAt is the most recent time a job was seen holding the
	// volume, rebuilt from host job events when the scheduler starts
	lastUsedAt time.Time

	// seenAt is when this scheduler first knew of the volume. Unlike
	// CreatedAt it does not depend on the clock of the host.
	seenAt time.Time

	// storedJobID is the job that the volume had when it was last sent to
	// the controller. A placement sets JobID without sending it.
	storedJobID string

	// leftOver is whether DecommissionedAt is one that the controller can
	// take back (ct.VolumeMetaLeftOver)
	leftOver bool
}

// store returns what to send to the controller, and remembers the job.
func (v *Volume) store() *ct.Volume {
	vol := v.ControllerVolume()
	v.stateMtx.Lock()
	defer v.stateMtx.Unlock()
	v.storedJobID = jobIDOf(vol)
	return vol
}

// jobStored is whether the controller has the job that the volume has now.
func (v *Volume) jobStored() bool {
	v.stateMtx.RLock()
	defer v.stateMtx.RUnlock()
	return v.storedJobID == jobIDOf(&v.Volume)
}

func jobIDOf(vol *ct.Volume) string {
	if vol.JobID == nil {
		return ""
	}
	return *vol.JobID
}

// noteUsed records that a job held the volume at t.
func (v *Volume) noteUsed(t time.Time) {
	if t.After(v.lastUsedAt) {
		v.lastUsedAt = t
	}
}

// usedAt returns when the volume last held data written by a job, falling
// back to its creation time if no job has been seen using it.
func (v *Volume) usedAt() time.Time {
	if !v.lastUsedAt.IsZero() {
		return v.lastUsedAt
	}
	if v.CreatedAt != nil {
		return *v.CreatedAt
	}
	return time.Time{}
}

func (v *Volume) GetState() ct.VolumeState {
	v.stateMtx.RLock()
	defer v.stateMtx.RUnlock()
	return v.State
}

func (v *Volume) SetState(state ct.VolumeState) {
	v.stateMtx.Lock()
	defer v.stateMtx.Unlock()
	v.State = state
}

func (v *Volume) Info() *volume.Info {
	return &volume.Info{
		ID:   v.ID,
		Type: v.Type,
		Meta: v.Meta,
		Size: v.Size,
	}
}

func (v *Volume) ControllerVolume() *ct.Volume {
	v.stateMtx.Lock()
	defer v.stateMtx.Unlock()
	vol := v.Volume
	return &vol
}

func NewVolume(info *volume.Info, state ct.VolumeState, hostID string) *Volume {
	return &Volume{
		seenAt: time.Now(),
		Volume: ct.Volume{
			VolumeReq: ct.VolumeReq{
				Path:         info.Meta["flynn-controller.path"],
				DeleteOnStop: info.Meta["flynn-controller.delete_on_stop"] == "true",
				Size:         info.Size,
			},
			ID:        info.ID,
			HostID:    hostID,
			Type:      info.Type,
			State:     state,
			AppID:     info.Meta["flynn-controller.app"],
			ReleaseID: info.Meta["flynn-controller.release"],
			JobType:   info.Meta["flynn-controller.type"],
			Meta:      info.Meta,
			CreatedAt: &info.CreatedAt,
		},
	}
}

type VolumeEvent struct {
	Type   VolumeEventType
	Volume *Volume
}

type VolumeEventType string

const (
	VolumeEventTypeCreate     VolumeEventType = "create"
	VolumeEventTypeDestroy    VolumeEventType = "destroy"
	VolumeEventTypeController VolumeEventType = "controller"
)
