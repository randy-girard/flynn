package pluginkit

import (
	"errors"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/pkg/dbruntime"
)

type sizeClient struct {
	cat            *dbruntime.Catalog
	rel            *ct.Release
	catErr, relErr error
}

func (c *sizeClient) ListDBRuntimes() (*dbruntime.Catalog, error) { return c.cat, c.catErr }
func (c *sizeClient) GetAppRelease(string) (*ct.Release, error)   { return c.rel, c.relErr }
func cpuMem(r resource.Resources) (cpu, memory int64) {
	return limitOf(r, resource.TypeCPU), limitOf(r, resource.TypeMemory)
}
func limitOf(r resource.Resources, typ resource.Type) int64 {
	if spec := r[typ]; spec.Limit != nil {
		return *spec.Limit
	}
	return 0
}

func TestInstanceSize(t *testing.T) {
	const gib = 1 << 30
	cat := &dbruntime.Catalog{AllowCustomSizes: true, Runtimes: []dbruntime.Runtime{
		{Name: "small", Engine: dbruntime.EngineMySQL, CPU: 500, Memory: gib, Disk: 10 * gib},
		{Name: "large", Engine: dbruntime.EngineMySQL, CPU: 2000, Memory: 4 * gib, Disk: 100 * gib},
	}}
	// leader has a volume of the runtime small and the limits cpu and memory.
	leader := func(cpu, memory int64) *ct.Release {
		proc := ct.ProcessType{Volumes: []ct.VolumeReq{{Path: "/data", Size: 10 * gib}}}
		if cpu > 0 || memory > 0 {
			proc.Resources = resource.Resources{}
			if cpu > 0 {
				proc.Resources[resource.TypeCPU] = resource.Spec{Limit: &cpu}
			}
			if memory > 0 {
				proc.Resources[resource.TypeMemory] = resource.Spec{Limit: &memory}
			}
		}
		return &ct.Release{Env: map[string]string{}, Processes: map[string]ct.ProcessType{"mysql": proc}}
	}
	for name, tc := range map[string]struct {
		size        InstanceSize
		leader      *ct.Release
		cpu, memory int64
	}{
		"no leader":                          {InstanceSize{Runtime: "small"}, nil, 500, gib},
		"the runtime of the leader":          {InstanceSize{Runtime: "small", LeaderRuntime: "Small"}, leader(700, 3*gib), 700, 3 * gib},
		"less than the runtime":              {InstanceSize{Runtime: "small", LeaderRuntime: "small", LeaderMemory: true}, leader(200, gib/2), 200, gib / 2},
		"only its memory was changed":        {InstanceSize{Runtime: "small", LeaderRuntime: "small"}, leader(0, 3*gib), 500, 3 * gib},
		"its runtime is not known":           {InstanceSize{Runtime: "small"}, leader(700, 3*gib), 700, 3 * gib},
		"no runtime":                         {InstanceSize{}, leader(700, 3*gib), 700, 3 * gib},
		"not published":                      {InstanceSize{Runtime: "standard-1", LeaderRuntime: "standard-1"}, leader(700, 3*gib), 700, 3 * gib},
		"another runtime":                    {InstanceSize{Runtime: "large", LeaderRuntime: "small"}, leader(700, 3*gib), 2000, 4 * gib},
		"another one, and it is not known":   {InstanceSize{Runtime: "large"}, leader(700, 3*gib), 2000, 4 * gib},
		"the known one counts, not the disk": {InstanceSize{Runtime: "small", LeaderRuntime: "large"}, leader(700, 3*gib), 500, gib},
		"cpu and memory":                     {InstanceSize{Runtime: "small", LeaderRuntime: "small", CPU: 500, Memory: gib}, leader(700, 3*gib), 500, gib},
		"cpu":                                {InstanceSize{Runtime: "small", LeaderRuntime: "small", CPU: 900}, leader(700, 3*gib), 900, gib},
		"never less memory":                  {InstanceSize{Runtime: "small", LeaderRuntime: "large", LeaderMemory: true}, leader(700, 3*gib), 500, 3 * gib},
		"more memory":                        {InstanceSize{Runtime: "large", LeaderRuntime: "small", LeaderMemory: true}, leader(700, 3*gib), 2000, 4 * gib},
		"a leader without limits":            {InstanceSize{Runtime: "small", LeaderRuntime: "small"}, leader(0, 0), 500, gib},
		"and without a runtime":              {InstanceSize{}, leader(0, 0), 1000, gib},
	} {
		tc.size.Engine, tc.size.Process = dbruntime.EngineMySQL, "mysql"
		if tc.leader != nil {
			tc.size.Leader = "mysql-pond-11111"
		}
		got, err := tc.size.Resources(&sizeClient{cat: cat, rel: tc.leader})
		if cpu, memory := cpuMem(got); err != nil || cpu != tc.cpu || memory != tc.memory {
			t.Errorf("%s: cpu %d, memory %d, %v; want %d, %d", name, cpu, memory, err, tc.cpu, tc.memory)
		}
	}
}

func TestInstanceSizeOfAnOldLeaderIsNotStored(t *testing.T) {
	cat := dbruntime.BuiltinCatalog()
	rel := &ct.Release{Processes: map[string]ct.ProcessType{"mysql": {RuntimeProfile: "small"}}}
	got, err := InstanceSize{Engine: dbruntime.EngineMySQL, Process: "mysql", Leader: "a"}.Resources(&sizeClient{cat: &cat, rel: rel})
	if err != nil || got == nil || rel.Processes["mysql"].Resources != nil || rel.Processes["mysql"].RuntimeProfile != "small" || rel.Env != nil {
		t.Errorf("%v %v; the leader has %+v now", got, err, rel)
	}
}

// Another size than the right one would stay on the instance.
func TestInstanceSizeNeedsAnAnswer(t *testing.T) {
	cat := dbruntime.BuiltinCatalog()
	size := InstanceSize{Engine: dbruntime.EngineMySQL, Process: "mysql", Runtime: "small", Leader: "a"}
	down := errors.New("no answer")
	for name, c := range map[string]*sizeClient{"runtimes": {catErr: down}, "leader": {cat: &cat, relErr: down}} {
		if got, err := size.Resources(c); !errors.Is(err, down) || got != nil {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
	if got, err := size.Resources(&sizeClient{cat: &cat, relErr: ct.ErrNotFound}); err != nil || got == nil {
		t.Errorf("the leader is gone: %v, %v", got, err)
	}
	size.Memory = 1
	var refused *SizeError
	if _, err := size.Resources(&sizeClient{cat: &cat}); !errors.As(err, &refused) {
		t.Errorf("a size that is refused: %v", err)
	}
	if got, err := size.Resources(struct{}{}); err == nil {
		t.Errorf("a custom size without the runtimes: %v", got)
	}
}
