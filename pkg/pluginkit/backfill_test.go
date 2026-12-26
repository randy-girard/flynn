package pluginkit

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/pkg/dbruntime"
)

const mib = int64(1 << 20)

// oldRelease is the release of a kafka instance from before the admin keys and
// the runtime limits, as the controller stored it: without limits of its own a
// process type gets the small runtime of an app.
func oldRelease(disk int64) *ct.Release {
	proc := ct.ProcessType{
		Service:        "kafka-river-12345",
		Args:           []string{"/bin/start-flynn-kafka", "kafka"},
		Volumes:        []ct.VolumeReq{{Path: "/data", Size: disk}},
		RuntimeProfile: "small",
		Resources:      resource.Defaults(),
	}
	resource.ApplyNamedLimits(proc.Resources, 512*mib, 500)
	return &ct.Release{
		ID: "rel-1", ArtifactIDs: []string{"img-1"}, Meta: map[string]string{"m": "1"},
		Env:       map[string]string{"FLYNN_KAFKA": "kafka-river-12345", "CONTROLLER_KEY": "cluster", "AUTH_KEY": "cluster2", "MINE": "1"},
		Processes: map[string]ct.ProcessType{"kafka": proc, "other": {Args: []string{"x"}}},
	}
}

func kafkaBackfill() Backfill {
	cat := dbruntime.BuiltinCatalog()
	return Backfill{Engine: dbruntime.EngineKafka, Process: "kafka", Catalog: &cat}
}

type runtimes struct{ err error }

func (r runtimes) ListDBRuntimes() (*dbruntime.Catalog, error) {
	cat := dbruntime.BuiltinCatalog()
	return &cat, r.err
}

func TestNewBackfillReadsTheRuntimes(t *testing.T) {
	if b, err := NewBackfill(runtimes{}, dbruntime.EngineKafka, "kafka"); err != nil || b.Catalog == nil || b.Engine != "kafka" || b.Process != "kafka" {
		t.Fatalf("%+v %v", b, err)
	}
	if b, err := NewBackfill(struct{}{}, dbruntime.EngineKafka, "kafka"); err != nil || b.Catalog != nil {
		t.Fatalf("a client without runtimes: %+v %v", b, err)
	}
	// To go on without them would mark an instance as done that is not.
	b, err := NewBackfill(runtimes{errors.New("no answer")}, dbruntime.EngineKafka, "kafka")
	if err == nil || err.Error() != "list database runtimes: no answer" {
		t.Fatal(err)
	}
	// It says which instances it does not know enough about.
	sized := oldRelease(0)
	kafkaBackfill().Apply(sized)
	chosen := oldRelease(0)
	proc := chosen.Processes["kafka"]
	proc.RuntimeProfile = ""
	chosen.Processes["kafka"] = proc
	noted := oldRelease(0)
	noted.Env[dbruntime.EnvMemoryLimit] = "536870912"
	if b.Unknown(oldRelease(0)) != err || b.Unknown(noted) != nil || b.Unknown(sized) != nil || b.Unknown(chosen) != nil || b.Unknown(nil) != nil || kafkaBackfill().Unknown(oldRelease(0)) != nil {
		t.Error("unknown")
	}
}

func limit(r resource.Resources, typ resource.Type) int64 {
	if r[typ].Limit == nil {
		return 0
	}
	return *r[typ].Limit
}

func TestBackfillGivesAnOldReleaseWhatANewOneGets(t *testing.T) {
	b, rel := kafkaBackfill(), oldRelease(0)
	before := deepCopy(rel)
	if got := b.Missing(rel); len(got) != 3 {
		t.Fatalf("missing: %q", got)
	}
	if !reflect.DeepEqual(rel, before) {
		t.Fatalf("Missing changed the release: %+v", rel)
	}
	next := *rel
	if got := b.Apply(&next); len(got) != 3 {
		t.Fatalf("added: %q", got)
	}
	if !reflect.DeepEqual(rel, before) {
		t.Fatalf("Apply changed the release that the instance still runs: %+v", rel)
	}
	for _, k := range []string{"CONTROLLER_KEY", "AUTH_KEY"} {
		if _, ok := next.Env[k]; ok {
			t.Errorf("%s is still in the env", k)
		}
	}
	if len(next.Env["APPLIANCE_KEY"]) < 32 {
		t.Error("no APPLIANCE_KEY")
	}
	proc := next.Processes["kafka"]
	if limit(proc.Resources, resource.TypeMemory) != 1024*mib || limit(proc.Resources, resource.TypeCPU) != 1000 {
		t.Errorf("limits %v", proc.Resources)
	}
	// The controller applies a named app runtime again when it stores a release.
	if proc.RuntimeProfile != "" {
		t.Errorf("runtime %q would replace the limits", proc.RuntimeProfile)
	}
	if next.Env[dbruntime.EnvMemoryLimit] != "1073741824" || next.Env[dbruntime.EnvKafkaHeapOpts] != "-Xms512m -Xmx512m" {
		t.Errorf("engine env %v", next.Env)
	}
	// Everything else stays.
	if next.Env["MINE"] != "1" || next.Env["FLYNN_KAFKA"] != "kafka-river-12345" || !reflect.DeepEqual(next.ArtifactIDs, rel.ArtifactIDs) ||
		!reflect.DeepEqual(proc.Volumes, rel.Processes["kafka"].Volumes) || proc.Service != "kafka-river-12345" ||
		limit(proc.Resources, resource.TypeMaxFD) != 10000 || !reflect.DeepEqual(next.Processes["other"], rel.Processes["other"]) {
		t.Errorf("changed too much: %+v", next)
	}
	if got := b.Missing(&next); len(got) != 0 {
		t.Fatalf("a complete release still lacks %q", got)
	}
	key := next.Env["APPLIANCE_KEY"]
	if got := b.Apply(&next); len(got) != 0 || next.Env["APPLIANCE_KEY"] != key {
		t.Fatalf("a second time: added %q", got)
	}
}

// The controller of long ago stored no runtime and no limits.
func TestBackfillSizesAProcessWithoutAnyLimits(t *testing.T) {
	rel := oldRelease(0)
	proc := rel.Processes["kafka"]
	proc.RuntimeProfile, proc.Resources = "", nil
	rel.Processes["kafka"] = proc
	kafkaBackfill().Apply(rel)
	if got := limit(rel.Processes["kafka"].Resources, resource.TypeMemory); got != 1024*mib {
		t.Errorf("memory %d", got)
	}
}

// An old redis has no maxmemory, so it can hold data until the host ends its
// container, at twice its limit. With the 75% of the limit that a new one gets
// it refused every write when it held more than that (review of NEW-75).
func TestBackfillNeverLowersWhatRedisCanHold(t *testing.T) {
	cat := dbruntime.BuiltinCatalog()
	for name, c := range map[string]struct {
		disk, limit   int64 // of the old release, limit 0 is none
		chosen        bool  // with limit:set
		memory, holds int64
	}{
		"the default disk":       {20 * 1024 * mib, 512 * mib, false, 512 * mib, 768 * mib},
		"a small runtime":        {1024 * mib, 512 * mib, false, 512 * mib, 768 * mib},
		"a large runtime":        {10 * 1024 * mib, 512 * mib, false, 1024 * mib, 768 * mib},
		"without any limit":      {20 * 1024 * mib, 0, false, 1024 * mib, 1536 * mib},
		"a limit of an operator": {20 * 1024 * mib, 2048 * mib, true, 2048 * mib, 3072 * mib},
	} {
		proc := ct.ProcessType{RuntimeProfile: "small", Resources: resource.Defaults(), Volumes: []ct.VolumeReq{{Path: "/data", Size: c.disk}}}
		resource.ApplyNamedLimits(proc.Resources, c.limit, 500)
		if c.limit == 0 {
			proc.RuntimeProfile, proc.Resources = "", nil
		}
		if c.chosen {
			proc.RuntimeProfile = ""
		}
		rel := &ct.Release{Processes: map[string]ct.ProcessType{"redis": proc}}
		b := Backfill{Engine: dbruntime.EngineRedis, Process: "redis", Catalog: &cat}
		b.Apply(rel)
		if got := limit(rel.Processes["redis"].Resources, resource.TypeMemory); got != c.memory || rel.Env[dbruntime.EnvRedisMaxMemory] != strconv.FormatInt(c.holds, 10) {
			t.Errorf("%s: limit %d MiB, maxmemory %s; want %d MiB, %d", name, got/mib, rel.Env[dbruntime.EnvRedisMaxMemory], c.memory/mib, c.holds)
		}
		if got := b.Missing(rel); len(got) != 0 {
			t.Errorf("%s: lacks %q", name, got)
		}
	}
	// Nor below what its leader can hold.
	for leader, want := range map[int64]string{4096 * mib: "4294967296", mib: "1610612736"} {
		rel := &ct.Release{Processes: map[string]ct.ProcessType{"redis": {}}}
		Backfill{Engine: dbruntime.EngineRedis, Process: "redis", Catalog: &cat, Holds: leader}.Apply(rel)
		if got := rel.Env[dbruntime.EnvRedisMaxMemory]; got != want {
			t.Errorf("a leader with %d MiB: maxmemory %s, want %s", leader/mib, got, want)
		}
	}
	// What is set stays.
	rel := &ct.Release{Env: map[string]string{dbruntime.EnvRedisMaxMemory: "7"}, Processes: map[string]ct.ProcessType{"redis": {}}}
	Backfill{Engine: dbruntime.EngineRedis, Process: "redis", Catalog: &cat, Holds: 4096 * mib}.Apply(rel)
	if rel.Env[dbruntime.EnvRedisMaxMemory] != "7" {
		t.Errorf("env %v", rel.Env)
	}
}

func TestBackfillFindsTheRuntimeByItsDisk(t *testing.T) {
	const gib = 1024 * mib
	for disk, want := range map[int64]int64{0: 1 * gib, 20 * gib: 1 * gib, 100 * gib: 2 * gib, 500 * gib: 4 * gib, 77 * gib: 1 * gib} {
		rel := oldRelease(disk)
		kafkaBackfill().Apply(rel)
		if got := limit(rel.Processes["kafka"].Resources, resource.TypeMemory); got != want {
			t.Errorf("disk %d GiB: memory %d, want %d", disk/gib, got, want)
		}
	}
}

func TestBackfillKeepsWhatAnOperatorSet(t *testing.T) {
	b := kafkaBackfill()

	// flynn limit:set kafka memory=3GB cpu=700
	rel := oldRelease(0)
	proc := rel.Processes["kafka"]
	proc.RuntimeProfile = ""
	resource.ApplyNamedLimits(proc.Resources, 3072*mib, 700)
	rel.Processes["kafka"] = proc
	b.Apply(rel)
	res := rel.Processes["kafka"].Resources
	if limit(res, resource.TypeMemory) != 3072*mib || limit(res, resource.TypeCPU) != 700 {
		t.Errorf("limits of an operator: %v", res)
	}
	if rel.Env[dbruntime.EnvKafkaHeapOpts] != "-Xms1536m -Xmx1536m" {
		t.Errorf("the heap has to fit those limits: %v", rel.Env)
	}

	// flynn limit:runtime kafka large
	rel = oldRelease(0)
	proc = rel.Processes["kafka"]
	proc.RuntimeProfile = "large"
	resource.ApplyNamedLimits(proc.Resources, 2048*mib, 2000)
	rel.Processes["kafka"] = proc
	b.Apply(rel)
	if p := rel.Processes["kafka"]; p.RuntimeProfile != "large" || limit(p.Resources, resource.TypeMemory) != 2048*mib {
		t.Errorf("runtime of an operator: %+v", p)
	}

	// flynn env:set KAFKA_HEAP_OPTS=...
	rel = oldRelease(0)
	rel.Env[dbruntime.EnvKafkaHeapOpts] = "-Xmx300m"
	b.Apply(rel)
	if rel.Env[dbruntime.EnvKafkaHeapOpts] != "-Xmx300m" || rel.Env[dbruntime.EnvMemoryLimit] == "" {
		t.Errorf("heap of an operator: %v", rel.Env)
	}

	// An instance that got its limits when it was made. Changing them later is
	// the operator's.
	rel = oldRelease(0)
	b.Apply(rel)
	proc = rel.Processes["kafka"]
	proc.RuntimeProfile = "small"
	rel.Processes["kafka"] = proc
	if got := b.Missing(rel); len(got) != 0 {
		t.Errorf("an instance with a size lacks %q", got)
	}
}

func TestBackfillNeverLowersALimit(t *testing.T) {
	rel := oldRelease(0)
	proc := rel.Processes["kafka"]
	resource.ApplyNamedLimits(proc.Resources, 8192*mib, 250) // the small app runtime of this cluster
	rel.Processes["kafka"] = proc
	kafkaBackfill().Apply(rel)
	res := rel.Processes["kafka"].Resources
	if limit(res, resource.TypeMemory) != 8192*mib || limit(res, resource.TypeCPU) != 1000 {
		t.Fatalf("limits %v", res)
	}
	if rel.Env[dbruntime.EnvMemoryLimit] != "8589934592" {
		t.Fatalf("env %v", rel.Env)
	}
}

// Without published runtimes a new instance gets no limits either. The instance
// must not look incomplete for good then.
func TestBackfillWithoutACatalog(t *testing.T) {
	for name, cat := range map[string]*dbruntime.Catalog{"none": nil, "empty": {}} {
		b := kafkaBackfill()
		b.Catalog = cat
		rel := oldRelease(0)
		if got := b.Apply(rel); len(got) != 1 {
			t.Errorf("%s: added %q, want only the key", name, got)
		}
		if rel.Env[dbruntime.EnvMemoryLimit] != "" || rel.Processes["kafka"].RuntimeProfile != "small" {
			t.Errorf("%s: %+v", name, rel)
		}
		if got := b.Missing(rel); len(got) != 0 {
			t.Errorf("%s: still lacks %q", name, got)
		}
	}
}

func TestBackfillOneKeyForAGroup(t *testing.T) {
	leader, follower, other := oldRelease(0), oldRelease(0), oldRelease(0)
	other.Env["APPLIANCE_KEY"] = "theirs"
	if got := GroupKey(leader, nil, other); got != "theirs" {
		t.Fatalf("the key that one of them has: %q", got)
	}
	if a, b := GroupKey(leader, follower), GroupKey(leader, follower); a == "" || a == b {
		t.Fatal("a group without a key gets a new one")
	}
	b := kafkaBackfill()
	b.Key = GroupKey(leader, follower)
	b.Apply(leader)
	b.Apply(follower)
	if leader.Env["APPLIANCE_KEY"] != b.Key || follower.Env["APPLIANCE_KEY"] != b.Key {
		t.Fatal("the group has more than one key")
	}
	b.Apply(other)
	if other.Env["APPLIANCE_KEY"] != b.Key {
		t.Fatal("a member with another key cannot reach the rest")
	}
}

type releasesByApp map[string]*ct.Release

func (r releasesByApp) GetAppRelease(app string) (*ct.Release, error) {
	rel, ok := r[app]
	if !ok {
		return nil, ct.ErrNotFound
	}
	if rel == nil {
		return nil, errors.New("no answer")
	}
	return rel, nil
}

func TestBackfillForAGroupOfApps(t *testing.T) {
	keyed := oldRelease(0)
	keyed.Env["APPLIANCE_KEY"] = "k"
	c := releasesByApp{"leader": oldRelease(0), "follower": keyed, "away": nil}
	b, err := kafkaBackfill().ForGroup(c, "", "leader", "gone", "follower")
	if err != nil || b.Key != "k" || b.Catalog == nil {
		t.Fatalf("%+v %v", b, err)
	}
	if b, err = kafkaBackfill().ForGroup(c, "leader"); err != nil || b.Key == "" || b.Key == "k" {
		t.Fatalf("%+v %v", b, err)
	}
	// The one that does not answer can have the key.
	if _, err = kafkaBackfill().ForGroup(c, "leader", "away"); err == nil {
		t.Fatal("made a second key for a group")
	}
}

// Postgres instances have no admin HTTP, so they need no key.
func TestBackfillPostgresHasNoKey(t *testing.T) {
	cat := dbruntime.BuiltinCatalog()
	rel := &ct.Release{Env: map[string]string{"FLYNN_POSTGRES": "pg"}, Processes: map[string]ct.ProcessType{"postgres": {RuntimeProfile: "small", Resources: resource.Defaults()}}}
	added := Backfill{Engine: dbruntime.EnginePostgres, Process: "postgres", Catalog: &cat}.Apply(rel)
	if _, ok := rel.Env["APPLIANCE_KEY"]; ok || len(added) != 2 || rel.Env[dbruntime.EnvSharedBuffers] == "" {
		t.Fatalf("added %q: %v", added, rel.Env)
	}
}

func deepCopy(rel *ct.Release) *ct.Release {
	raw, _ := json.Marshal(rel)
	out := &ct.Release{}
	_ = json.Unmarshal(raw, out)
	return out
}
