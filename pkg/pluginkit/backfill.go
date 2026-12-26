package pluginkit

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/pkg/appliancehttp"
	"github.com/randy-girard/flynn/pkg/dbruntime"
)

// Backfill gives the release of an instance what a new instance gets and an
// older one may lack: an APPLIANCE_KEY in place of the cluster's keys (NEW-102),
// and the CPU and memory limits of its runtime with the engine settings that
// fit them (NEW-75). It only adds what is missing. What an operator set stays:
// limits, a named app runtime, and an engine setting in the env.
type Backfill struct {
	Engine  string // the engine in the catalog (dbruntime.Engine...)
	Process string // the process type that runs the engine
	// Catalog is the published runtimes. Without one no limits are added: a new
	// instance does not get any then either.
	Catalog *dbruntime.Catalog
	// Key is the key of the instance's group (GroupKey). When it is empty the
	// release keeps its own key or gets a new one. That is right when all
	// members of a group run from one release.
	Key string
	// Holds is how much data the leader of a redis follower can hold. The
	// follower gets no maxmemory below it: once it is the primary, redis refuses
	// each write above its maxmemory.
	Holds int64

	unread error // why Catalog is not known
}

// NewBackfill is the Backfill for the process type that runs engine, with the
// runtimes that c publishes. A controller client that has none is fine. With an
// error the Backfill can still say what a release lacks, except for Unknown.
func NewBackfill(c any, engine, process string) (Backfill, error) {
	b := Backfill{Engine: engine, Process: process}
	if g, ok := c.(interface {
		ListDBRuntimes() (*dbruntime.Catalog, error)
	}); ok {
		cat, err := g.ListDBRuntimes()
		if err != nil {
			b.unread = fmt.Errorf("list database runtimes: %w", err)
			return b, b.unread
		}
		b.Catalog = cat
	}
	return b, nil
}

// Missing says what rel lacks, nothing when it is complete.
func (b Backfill) Missing(rel *ct.Release) []string {
	if rel == nil {
		return nil
	}
	next := *rel
	return b.Apply(&next)
}

// Unknown is why Missing cannot tell whether rel lacks its limits: the runtimes
// could not be read. An instance that has them all the same is complete.
func (b Backfill) Unknown(rel *ct.Release) error {
	if b.unread == nil || rel == nil || rel.Env[dbruntime.EnvMemoryLimit] != "" {
		return nil
	}
	if proc, ok := rel.Processes[b.Process]; !ok || !unsized(proc) {
		return nil
	}
	return b.unread
}

// Apply adds to rel what it lacks and says what that was. It changes copies of
// the env and the processes, which rel can share with the release it comes from.
func (b Backfill) Apply(rel *ct.Release) (added []string) {
	env := maps.Clone(rel.Env)
	if env == nil {
		env = map[string]string{}
	}
	// A postgres instance has no admin HTTP.
	if b.Engine != dbruntime.EnginePostgres {
		appliancehttp.IsolateInstanceEnv(env, b.Key)
		if !maps.Equal(env, rel.Env) {
			added = append(added, "its own "+appliancehttp.ApplianceKeyEnv+" instead of the cluster's keys")
		}
	}
	rel.Env = env
	proc, ok := rel.Processes[b.Process]
	if !ok || env[dbruntime.EnvMemoryLimit] != "" {
		return added // Its size was set when it was made, or by this.
	}
	holds := max(RedisHolds(proc), b.Holds)
	if unsized(proc) {
		limits := b.limits(proc)
		if limits == nil {
			return added
		}
		proc.Resources = limits
		// The controller sets the limits of a named app runtime again when it
		// stores a release.
		proc.RuntimeProfile = ""
		rel.Processes = maps.Clone(rel.Processes)
		rel.Processes[b.Process] = proc
		added = append(added, "the cpu and memory limits of its runtime")
	}
	settings := false
	for k, v := range dbruntime.EngineMemoryEnv(b.Engine, dbruntime.MemoryLimitOf(proc.Resources)) {
		if k == dbruntime.EnvRedisMaxMemory {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				v = strconv.FormatInt(max(n, holds), 10)
			}
		}
		if env[k] == "" {
			env[k], settings = v, true
		}
	}
	if settings {
		added = append(added, "the engine settings for its memory limit")
	}
	return added
}

// RedisHolds is how much data a redis without a maxmemory can hold as proc: 75%
// of twice its limit, where the host ends the job. A new instance gets 75% of the
// limit. With that, one from before maxmemory that holds more refuses each write.
func RedisHolds(proc ct.ProcessType) int64 {
	limit := cmp.Or(dbruntime.MemoryLimitOf(proc.Resources), dbruntime.MemoryLimitOf(resource.Defaults()))
	return limit * 2 * 3 / 4
}

// unsized is whether nobody chose the limits of proc. The controller stores a
// process type without limits with the small runtime of an app.
func unsized(proc ct.ProcessType) bool {
	return strings.EqualFold(strings.TrimSpace(proc.RuntimeProfile), resource.ProfileSmall) || !resource.HasMemoryOrCPU(proc.Resources)
}

// limits is the resources of proc with the CPU and memory of its runtime. The
// name of the runtime is not on the release, but the size of its volume is,
// unless the instance is even older. The engine's default runtime is what is
// left then. No limit gets lower.
func (b Backfill) limits(proc ct.ProcessType) resource.Resources {
	if b.Catalog == nil {
		return nil
	}
	name := dbruntime.DefaultRuntime
	for _, v := range proc.Volumes {
		if rt, ok := b.Catalog.WithDisk(b.Engine, v.Size); ok {
			name = rt.Name
		}
	}
	want, err := dbruntime.ProcessResourcesFor(b.Catalog, b.Engine, name, 0, 0)
	if err != nil || want == nil {
		return nil
	}
	out := maps.Clone(proc.Resources)
	if out == nil {
		out = resource.Resources{}
	}
	unset := resource.Defaults() // The host's limits for a job without any.
	for typ, spec := range want {
		if out[typ].Limit == nil {
			out[typ] = unset[typ]
		}
		if have := out[typ].Limit; have == nil || *have < *spec.Limit {
			out[typ] = spec
		}
	}
	return out
}

// GroupKey is the one APPLIANCE_KEY for the members of a group that run from
// these releases: the first that one of them has, or a new one. Members with
// different keys cannot reach each other.
func GroupKey(rels ...*ct.Release) string {
	for _, rel := range rels {
		if rel == nil {
			continue
		}
		if key := strings.TrimSpace(rel.Env[appliancehttp.ApplianceKeyEnv]); key != "" {
			return key
		}
	}
	env := map[string]string{}
	appliancehttp.IsolateInstanceEnv(env, "")
	return env[appliancehttp.ApplianceKeyEnv]
}

// ForGroup is b with the one key of the members of a group that are apps of
// their own: a leader, first, and its followers. An app that is gone counts for
// nothing.
func (b Backfill) ForGroup(c interface {
	GetAppRelease(app string) (*ct.Release, error)
}, apps ...string) (Backfill, error) {
	var rels []*ct.Release
	for _, app := range apps {
		if strings.TrimSpace(app) == "" {
			continue
		}
		rel, err := c.GetAppRelease(app)
		if errors.Is(err, ct.ErrNotFound) {
			continue
		}
		if err != nil {
			return b, fmt.Errorf("read the release of %s: %w", app, err)
		}
		rels = append(rels, rel)
	}
	b.Key = GroupKey(rels...)
	return b, nil
}
