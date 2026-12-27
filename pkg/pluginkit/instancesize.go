package pluginkit

import (
	"errors"
	"fmt"
	"maps"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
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
	own, err := dbruntime.ProcessResourcesFor(fill.Catalog, s.Engine, s.Runtime, s.CPU, s.Memory)
	if err != nil {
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
	chosen := rel.Env[dbruntime.EnvMemoryLimit] != "" || !unsized(proc)
	sized := *rel
	fill.Apply(&sized)
	leader := cpuAndMemory(sized.Processes[s.Process].Resources)
	switch {
	case own == nil:
		return leader, nil
	case chosen && s.likeLeader(fill.Catalog, proc):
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
