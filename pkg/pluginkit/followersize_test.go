package pluginkit

import (
	"errors"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/dbruntime"
)

// sizes is a controller with the releases of a leader and its followers.
type sizes struct {
	cat    *dbruntime.Catalog
	catErr error
	rels   map[string]*ct.Release
	errs   map[string]error
}

func (c *sizes) ListDBRuntimes() (*dbruntime.Catalog, error) { return c.cat, c.catErr }
func (c *sizes) GetAppRelease(app string) (*ct.Release, error) {
	if err := c.errs[app]; err != nil {
		return nil, err
	}
	if rel := c.rels[app]; rel != nil {
		return rel, nil
	}
	return nil, ct.ErrNotFound
}

// sizedRelease is the release of an instance. 0 is what its release does not say.
func sizedRelease(cpu, memory, disk int64) *ct.Release {
	proc := ct.ProcessType{Volumes: []ct.VolumeReq{{Path: "/data", Size: disk}}}
	if cpu > 0 || memory > 0 {
		proc.Resources = resource.Resources{resource.TypeMaxFD: {}}
		resource.ApplyNamedLimits(proc.Resources, memory, cpu)
	}
	return &ct.Release{Env: map[string]string{}, Processes: map[string]ct.ProcessType{"mysql": proc}}
}

const gib = 1 << 30

func sizeCatalog() *dbruntime.Catalog {
	return &dbruntime.Catalog{Runtimes: []dbruntime.Runtime{
		{Name: "small", Engine: dbruntime.EngineMySQL, CPU: 500, Memory: gib, Disk: 10 * gib},
		{Name: "large", Engine: dbruntime.EngineMySQL, CPU: 2000, Memory: 4 * gib, Disk: 100 * gib},
	}}
}

// A follower has a size of its own when it is not that of its leader (NEW-215).
func TestFollowerSize(t *testing.T) {
	backfilled, two := sizedRelease(500, gib, 10*gib), sizedRelease(500, gib, 0)
	small := ct.ProcessType{RuntimeProfile: "small", Resources: sizedRelease(1000, gib, 0).Processes["mysql"].Resources, Volumes: []ct.VolumeReq{{Path: "/data", Size: 10 * gib}}}
	backfilled.Env[dbruntime.EnvMemoryLimit] = "1073741824"
	backfilled.Processes["mysql"] = small
	proc := two.Processes["mysql"]
	proc.Volumes = append(proc.Volumes, ct.VolumeReq{Path: "/more", Size: 40 * gib})
	two.Processes["mysql"] = proc
	for name, tc := range map[string]struct {
		follower, leader  *ct.Release
		cpu, memory, disk int64 // 0 is no size of its own
	}{
		"the same":            {follower: sizedRelease(500, gib, 10*gib), leader: sizedRelease(500, gib, 10*gib)},
		"another cpu":         {sizedRelease(700, gib, 10*gib), sizedRelease(500, gib, 10*gib), 700, gib, 10 * gib},
		"another memory":      {sizedRelease(500, 2*gib, 10*gib), sizedRelease(500, gib, 10*gib), 500, 2 * gib, 10 * gib},
		"another volume":      {sizedRelease(500, gib, 40*gib), sizedRelease(500, gib, 10*gib), 500, gib, 40 * gib},
		"smaller limits":      {sizedRelease(500, gib, 10*gib), sizedRelease(700, 3*gib, 10*gib), 500, gib, 10 * gib},
		"both without a size": {follower: sizedRelease(0, 0, 0), leader: sizedRelease(0, 0, 0)},
		// Nobody chose limits for it.
		"no limits":                 {follower: sizedRelease(0, 0, 10*gib), leader: sizedRelease(700, 3*gib, 10*gib)},
		"the limits of an app":      {follower: &ct.Release{Processes: map[string]ct.ProcessType{"mysql": small}}, leader: sizedRelease(700, 3*gib, 10*gib)},
		"limits from the plugin":    {backfilled, sizedRelease(700, 3*gib, 10*gib), 1000, gib, 10 * gib},
		"the volume with a size":    {two, sizedRelease(500, gib, 10*gib), 500, gib, 40 * gib},
		"the size of the runtime":   {follower: sizedRelease(0, 0, 10*gib), leader: sizedRelease(500, gib, 10*gib)},
		"the runtime of its volume": {sizedRelease(0, 0, 100*gib), sizedRelease(500, gib, 10*gib), 2000, 4 * gib, 100 * gib},
		"the default volume":        {follower: sizedRelease(500, gib, 0), leader: sizedRelease(500, gib, volume.DefaultSize)},
		// Nobody chose the volume. It has that size all the same.
		"no volume":                {follower: sizedRelease(500, gib, 0), leader: sizedRelease(500, gib, 30*gib)},
		"limits and no volume":     {sizedRelease(700, gib, 0), sizedRelease(500, gib, 30*gib), 700, gib, volume.DefaultSize},
		"the leader has no volume": {sizedRelease(500, gib, 30*gib), sizedRelease(500, gib, 0), 500, gib, 30 * gib},
		"no leader":                {follower: sizedRelease(500, gib, 10*gib)},
		"no follower":              {leader: sizedRelease(500, gib, 10*gib)},
	} {
		got, err := FollowerSize(&sizes{cat: sizeCatalog(), rels: map[string]*ct.Release{"fol": tc.follower, "lead": tc.leader}}, dbruntime.EngineMySQL, "mysql", "fol", "lead")
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var cpu, memory, disk int64
		if got != nil {
			cpu, memory = cpuMem(got.Limits)
			disk = got.Volume
			if len(got.Limits) != 2 {
				t.Errorf("%s: more than cpu and memory: %v", name, got.Limits)
			}
		}
		if cpu != tc.cpu || memory != tc.memory || disk != tc.disk {
			t.Errorf("%s: cpu %d, memory %d, disk %d, want %d, %d, %d", name, cpu, memory, disk, tc.cpu, tc.memory, tc.disk)
		}
	}
	if got, err := FollowerSize(struct{}{}, dbruntime.EngineMySQL, "mysql", "fol", "lead"); got != nil || err != nil {
		t.Errorf("a client that cannot read releases: %v, %v", got, err)
	}
}

// Without an answer the replacement would get another size, and keep it.
func TestFollowerSizeNeedsAnAnswer(t *testing.T) {
	down := errors.New("no answer")
	for name, c := range map[string]*sizes{
		"runtimes": {catErr: down},
		"follower": {cat: sizeCatalog(), errs: map[string]error{"fol": down}},
		"leader":   {cat: sizeCatalog(), rels: map[string]*ct.Release{"fol": sizedRelease(1, 1, 1)}, errs: map[string]error{"lead": down}},
	} {
		if got, err := FollowerSize(c, dbruntime.EngineMySQL, "mysql", "fol", "lead"); !errors.Is(err, down) || got != nil {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}

// What a replacement keeps does not need the switch for custom sizes: an operator set
// it on the follower before.
func TestInstanceSizeThatAReplacementKeeps(t *testing.T) {
	own := func(cpu, memory int64) *OwnSize {
		return &OwnSize{Limits: cpuAndMemory(sizedRelease(cpu, memory, 0).Processes["mysql"].Resources), Volume: gib}
	}
	for name, tc := range map[string]struct {
		size        InstanceSize
		cpu, memory int64
	}{
		"its own":                       {InstanceSize{Own: own(300, 2*gib), Runtime: "small", LeaderRuntime: "small"}, 300, 2 * gib},
		"not another runtime":           {InstanceSize{Own: own(300, 2*gib), Runtime: "large", LeaderRuntime: "small"}, 300, 2 * gib},
		"less than the leader":          {InstanceSize{Own: own(300, gib/2)}, 300, gib / 2},
		"never less memory than it":     {InstanceSize{Own: own(300, gib/2), LeaderMemory: true}, 300, 3 * gib},
		"more memory than it":           {InstanceSize{Own: own(300, 5*gib), LeaderMemory: true}, 300, 5 * gib},
		"one from before there was one": {InstanceSize{Own: &OwnSize{Volume: gib}}, 700, 3 * gib},
	} {
		tc.size.Engine, tc.size.Process, tc.size.Leader = dbruntime.EngineMySQL, "mysql", "lead"
		var before int64
		if tc.size.Own != nil {
			_, before = cpuMem(tc.size.Own.Limits)
		}
		got, err := tc.size.Resources(&sizes{cat: sizeCatalog(), rels: map[string]*ct.Release{"lead": sizedRelease(700, 3*gib, 10*gib)}})
		if cpu, memory := cpuMem(got); err != nil || cpu != tc.cpu || memory != tc.memory {
			t.Errorf("%s: cpu %d, memory %d, %v; want %d, %d", name, cpu, memory, err, tc.cpu, tc.memory)
		}
		if _, after := cpuMem(tc.size.Own.Limits); after != before {
			t.Errorf("%s: the size it keeps changed to %d", name, after)
		}
	}
}

// A leader without a size in its release has a volume of the host default.
func TestAFollowerHasRoomForItsLeader(t *testing.T) {
	const gib = 1 << 30
	of := func(size int64) *ct.Release {
		return &ct.Release{Processes: map[string]ct.ProcessType{"web": {}, "db": {Volumes: []ct.VolumeReq{{Path: "/data", Size: size}}}}}
	}
	for _, tc := range []struct {
		size   int64
		leader *ct.Release
		want   int64
	}{
		{10 * gib, of(0), volume.DefaultSize},
		{10 * gib, &ct.Release{}, volume.DefaultSize},
		{30 * gib, of(0), 30 * gib},
		{0, of(0), 0}, // the host default too
		{0, of(10 * gib), 10 * gib},
		{10 * gib, of(30 * gib), 30 * gib},
		{30 * gib, of(10 * gib), 30 * gib},
		{10 * gib, of(12 * gib), 12 * gib},
		{10 * gib, nil, 10 * gib},
	} {
		if got := FollowerVolume(tc.size, tc.leader); got != tc.want {
			t.Errorf("%d GiB of a leader with %+v: %d GiB, want %d", tc.size/gib, tc.leader, got/gib, tc.want/gib)
		}
	}
}
