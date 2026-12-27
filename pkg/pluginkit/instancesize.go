package pluginkit

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/dbruntime"
)

// InstanceSize is what decides the CPU and memory limits of a new instance.
type InstanceSize struct {
	Engine  string // the engine in the catalog (dbruntime.Engine...)
	Process string // the process type that runs the engine

	// What the request says. CPU and Memory are 0 when it does not name them.
	Runtime     string
	CPU, Memory int64

	// Leader is the app of the instance that the new one copies: the leader of a
	// follower, or the primary that an upgrade or a failover replaces.
	Leader string
	// LeaderRuntime is the runtime that Leader was made with, "" when the plugin
	// does not know it. A release does not have the name.
	LeaderRuntime string
	// LeaderMemory is whether the instance never gets less memory than Leader.
	LeaderMemory bool

	// Own is the size that the instance keeps from the follower that it replaces
	// (FollowerSize), nil when it keeps none. Then the request does not count.
	Own *OwnSize
}

// OwnSize is the size of a follower that is not the size of its leader.
type OwnSize struct {
	Limits resource.Resources // CPU and memory
	Volume int64              // bytes
}

// FollowerSize is the size of the app follower when leader, the app of its leader
// until now, has another one. The follower that replaces it keeps that size. It is
// nil when both have the same: the replacement then gets what its leader has at that
// time, which an upgrade can have changed (NEW-215).
//
// Only the two releases count. Limits or a volume that the follower's release does not
// have are not its own. Those that it has do not say who chose them: a follower with
// what its leader had before a limit:set keeps that too.
//
// It fails when c does not answer: another size would look right and stay.
func FollowerSize(c any, engine, process, follower, leader string) (*OwnSize, error) {
	g, ok := c.(interface {
		GetAppRelease(app string) (*ct.Release, error)
	})
	if !ok {
		return nil, nil
	}
	fill, err := NewBackfill(c, engine, process)
	if err != nil {
		return nil, err
	}
	var sizes [2]*OwnSize
	var limited, sized bool // what the follower's release has
	for i, app := range []string{follower, leader} {
		rel, err := g.GetAppRelease(app)
		if errors.Is(err, ct.ErrNotFound) || err == nil && rel == nil {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read the size of %s: %w", app, err)
		}
		sizes[i] = fill.size(rel)
		if i == 0 {
			limited = limitsChosen(rel, process)
			sized = volumeOf(rel.Processes[process]) > 0
		}
	}
	own, lead := sizes[0], sizes[1]
	if !(sized && own.Volume != lead.Volume || limited && !sameLimits(own.Limits, lead.Limits)) {
		return nil, nil
	}
	return own, nil
}

// size is the size of the instance that runs from rel. One from before the runtimes
// had limits counts as one with the limits of its runtime.
func (b Backfill) size(rel *ct.Release) *OwnSize {
	sized := *rel
	b.Apply(&sized)
	proc := sized.Processes[b.Process]
	return &OwnSize{Limits: cpuAndMemory(proc.Resources), Volume: cmp.Or(volumeOf(proc), volume.DefaultSize)}
}

// FollowerVolume is the volume size of a new follower that asks for size: never less than
// the volume of its leader, which runs from the release leader. 0 is the host default,
// also in that release.
func FollowerVolume(size int64, leader *ct.Release) int64 {
	if leader == nil {
		return size
	}
	var lead int64
	for _, proc := range leader.Processes {
		lead = max(lead, volumeOf(proc))
	}
	if lead == 0 && size > 0 {
		lead = volume.DefaultSize
	}
	return max(size, lead)
}

// volumeOf is the size of the data volume that proc has, 0 for the host default.
func volumeOf(proc ct.ProcessType) int64 {
	for _, v := range proc.Volumes {
		if v.Size > 0 {
			return v.Size
		}
	}
	return 0
}

// limitsChosen is whether the instance that runs from rel got its limits from a
// plugin or an operator.
func limitsChosen(rel *ct.Release, process string) bool {
	return rel.Env[dbruntime.EnvMemoryLimit] != "" || !unsized(rel.Processes[process])
}

// sameLimits compares what cpuAndMemory gives.
func sameLimits(a, b resource.Resources) bool {
	return maps.EqualFunc(a, b, func(x, y resource.Spec) bool { return *x.Limit == *y.Limit })
}

// SizeError is a CPU or memory limit that the catalog refuses.
type SizeError struct{ Err error }

func (e *SizeError) Error() string { return e.Err.Error() }
func (e *SizeError) Unwrap() error { return e.Err }

// Resources is the limits of the new instance, nil for the controller default.
//
// A size that the request names stays: cpu, memory, or a published runtime that is
// not the one of the leader (dbruntime.ProcessResourcesFor). Else the instance gets
// the limits that the leader has now, which limit:set can have changed since the
// leader got those of its runtime (NEW-163). A leader from before the runtimes had
// limits counts as one with the limits of its runtime (Backfill).
//
// It fails when c does not answer: another size would look right and stay.
func (s InstanceSize) Resources(c any) (resource.Resources, error) {
	fill, err := NewBackfill(c, s.Engine, s.Process)
	if err != nil {
		return nil, err
	}
	var own resource.Resources
	if s.Own != nil {
		own = maps.Clone(s.Own.Limits)
	} else if own, err = dbruntime.ProcessResourcesFor(fill.Catalog, s.Engine, s.Runtime, s.CPU, s.Memory); err != nil {
		return nil, &SizeError{err}
	}
	g, ok := c.(interface {
		GetAppRelease(app string) (*ct.Release, error)
	})
	if !ok || strings.TrimSpace(s.Leader) == "" {
		return own, nil
	}
	rel, err := g.GetAppRelease(s.Leader)
	if errors.Is(err, ct.ErrNotFound) || err == nil && rel == nil {
		return own, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the limits of %s: %w", s.Leader, err)
	}
	proc := rel.Processes[s.Process]
	chosen := limitsChosen(rel, s.Process)
	leader := fill.size(rel).Limits
	switch {
	case own == nil:
		return leader, nil
	case s.Own == nil && chosen && s.likeLeader(fill.Catalog, proc):
		maps.Copy(own, leader)
	case s.LeaderMemory && dbruntime.MemoryLimitOf(leader) > dbruntime.MemoryLimitOf(own):
		own[resource.TypeMemory] = leader[resource.TypeMemory]
	}
	return own, nil
}

// likeLeader is whether the request names no size but the runtime of the leader,
// which runs as proc.
func (s InstanceSize) likeLeader(cat *dbruntime.Catalog, proc ct.ProcessType) bool {
	if s.CPU > 0 || s.Memory > 0 {
		return false
	}
	name := strings.TrimSpace(s.LeaderRuntime)
	for _, v := range proc.Volumes {
		if rt, ok := cat.WithDisk(s.Engine, v.Size); ok && name == "" {
			name = rt.Name
		}
	}
	return strings.EqualFold(strings.TrimSpace(s.Runtime), name)
}

// cpuAndMemory is the CPU and memory limits in r, nil when it has none.
func cpuAndMemory(r resource.Resources) (out resource.Resources) {
	for _, typ := range []resource.Type{resource.TypeCPU, resource.TypeMemory} {
		if spec := r[typ]; spec.Limit != nil {
			if out == nil {
				out = resource.Resources{}
			}
			out[typ] = spec
		}
	}
	return out
}
