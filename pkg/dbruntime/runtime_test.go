package dbruntime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCanManageAllowsHostAndClusterAdmin(t *testing.T) {
	if !CanManage(true, false) {
		t.Fatal("flynn-host")
	}
	if !CanManage(false, true) {
		t.Fatal("cluster admin")
	}
	if CanManage(false, false) {
		t.Fatal("tenant")
	}
}

func TestEnsureAndRemoveEngine(t *testing.T) {
	var cat Catalog
	if err := cat.EnsureEngine(EnginePostgres); err != nil {
		t.Fatal(err)
	}
	if len(cat.Runtimes) != 3 {
		t.Fatalf("postgres only: %d", len(cat.Runtimes))
	}
	if _, ok := cat.Find(EngineRedis, "small"); ok {
		t.Fatal("redis must not appear until that plugin is installed")
	}
	small, _ := cat.Find(EnginePostgres, "small")
	if !small.Builtin || small.Disk <= 0 {
		t.Fatalf("postgres small %#v", small)
	}
	cpu := int64(999)
	if _, err := cat.Update(EnginePostgres, "small", UpdateFields{CPU: &cpu}); err != nil {
		t.Fatal(err)
	}
	if err := cat.EnsureEngine(EnginePostgres); err != nil {
		t.Fatal(err)
	}
	again, _ := cat.Find(EnginePostgres, "small")
	if again.CPU != 999 {
		t.Fatalf("ensure must not overwrite edited builtin: %+v", again)
	}
	if err := cat.EnsureEngine(EngineRedis); err != nil {
		t.Fatal(err)
	}
	if err := cat.RemoveEngine(EnginePostgres); err != nil {
		t.Fatal(err)
	}
	if _, ok := cat.Find(EnginePostgres, "small"); ok {
		t.Fatal("postgres still present")
	}
	if _, ok := cat.Find(EngineRedis, "small"); !ok {
		t.Fatal("redis removed with postgres")
	}
}

func TestBuiltinsDifferByEngine(t *testing.T) {
	cat := BuiltinCatalog()
	if len(cat.Runtimes) != len(Engines)*3 {
		t.Fatalf("runtimes = %d", len(cat.Runtimes))
	}
	if cat.AllowCustomSizes {
		t.Fatal("custom sizes default off")
	}
	pg, ok := cat.Find(EnginePostgres, "small")
	if !ok {
		t.Fatal("postgres small")
	}
	rd, ok := cat.Find(EngineRedis, "small")
	if !ok {
		t.Fatal("redis small")
	}
	if rd.Disk >= pg.Disk {
		t.Fatalf("redis small disk %d is not smaller than postgres small disk %d", rd.Disk, pg.Disk)
	}
	seen := map[int64]string{}
	for _, eng := range Engines {
		rt, ok := cat.Find(eng, "small")
		if !ok || !rt.Builtin {
			t.Fatalf("%s small missing", eng)
		}
		if err := Validate(rt); err != nil {
			t.Fatal(err)
		}
		if other, ok := seen[rt.Disk]; ok {
			t.Fatalf("small disk %d shared by %s and %s", rt.Disk, other, eng)
		}
		seen[rt.Disk] = eng
		for _, name := range []string{"medium", "large"} {
			if _, ok := cat.Find(eng, name); !ok {
				t.Fatalf("missing %s %s", eng, name)
			}
		}
	}
}

func TestValidateRejectsBadFields(t *testing.T) {
	ok := Runtime{Name: "cache", Engine: EngineRedis, CPU: 100, Memory: 128, Disk: 256}
	if err := Validate(ok); err != nil {
		t.Fatal(err)
	}
	cases := []Runtime{
		{Name: "", Engine: EngineRedis, CPU: 1, Memory: 1, Disk: 1},
		{Name: "Bad", Engine: EngineRedis, CPU: 1, Memory: 1, Disk: 1},
		{Name: "cache", Engine: "oracle", CPU: 1, Memory: 1, Disk: 1},
		{Name: "cache", Engine: EngineRedis, CPU: 0, Memory: 1, Disk: 1},
		{Name: "cache", Engine: EngineRedis, CPU: 1, Memory: 0, Disk: 1},
		{Name: "cache", Engine: EngineRedis, CPU: 1, Memory: 1, Disk: 0},
	}
	for _, r := range cases {
		if err := Validate(r); err == nil {
			t.Fatalf("expected error for %+v", r)
		}
	}
	if _, err := NormalizeEngine("mysql"); err != nil {
		t.Fatal(err)
	}
	eng, _ := NormalizeEngine("mysql")
	if eng != EngineMySQL {
		t.Fatalf("mysql -> %s", eng)
	}
	eng, _ = NormalizeEngine("mariadb")
	if eng != EngineMySQL {
		t.Fatalf("mariadb -> %s", eng)
	}
}

func TestResolveDefaultAndUnpublished(t *testing.T) {
	cat := BuiltinCatalog()
	got, err := Resolve(EngineRedis, "", cat, false)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := cat.Find(EngineRedis, "small")
	if got != want.Size() {
		t.Fatalf("default %#v want %#v", got, want.Size())
	}
	got, err = Resolve("mysql", "medium", cat, false)
	if err != nil {
		t.Fatal(err)
	}
	med, _ := cat.Find(EngineMySQL, "medium")
	if got != med.Size() {
		t.Fatalf("mysql medium %#v", got)
	}
	_, err = Resolve(EnginePostgres, "xlarge", cat, false)
	var unpublished *UnpublishedError
	if !errors.As(err, &unpublished) || unpublished.AllowCustom {
		t.Fatalf("unpublished: %v", err)
	}
	_, err = Resolve(EnginePostgres, "xlarge", cat, true)
	if !errors.As(err, &unpublished) || !unpublished.AllowCustom {
		t.Fatalf("unpublished with custom allowed: %v", err)
	}
}

func TestResolveProvisionStopsRawSizes(t *testing.T) {
	cat := BuiltinCatalog()
	custom := Size{CPU: 100, Memory: 128, Disk: 256}
	_, _, err := ResolveProvision(EngineRedis, "", custom, cat, false)
	if !errors.Is(err, ErrCustomSizesDisabled) {
		t.Fatalf("raw size: %v", err)
	}
	_, _, err = ResolveProvision(EngineRedis, "small", Size{CPU: 100}, cat, false)
	if !errors.Is(err, ErrCustomSizesDisabled) {
		t.Fatalf("partial raw: %v", err)
	}
	cat.AllowCustomSizes = true
	// Omitted fields come from --runtime (default small), so
	// --cpu and --memory alone are enough (NEW-26).
	small, _ := cat.Find(EngineRedis, "small")
	sz, name, err := ResolveProvision(EngineRedis, "", Size{CPU: 300, Memory: 300 * mib}, cat, true)
	if err != nil || name != "custom" || sz != (Size{CPU: 300, Memory: 300 * mib, Disk: small.Disk}) {
		t.Fatalf("partial custom %#v %s %v", sz, name, err)
	}
	medium, _ := cat.Find(EngineRedis, "medium")
	sz, name, err = ResolveProvision(EngineRedis, "medium", Size{Memory: 300 * mib}, cat, true)
	if err != nil || name != "custom" || sz != (Size{CPU: medium.CPU, Memory: 300 * mib, Disk: medium.Disk}) {
		t.Fatalf("override on medium %#v %s %v", sz, name, err)
	}
	if _, _, err := ResolveProvision(EngineRedis, "", Size{CPU: 300, Memory: 1 * mib}, cat, true); err == nil || !strings.Contains(err.Error(), "at least") {
		t.Fatalf("below the redis memory minimum: %v", err)
	}
	if _, _, err := ResolveProvision(EngineRedis, "gone", Size{CPU: 300}, cat, true); err == nil {
		t.Fatal("unpublished base runtime")
	}
	custom = Size{CPU: 100, Memory: 128 * mib, Disk: 256 * mib}
	sz, name, err = ResolveProvision(EngineRedis, "", custom, cat, true)
	if err != nil || name != "custom" || sz != custom {
		t.Fatalf("custom %#v %s %v", sz, name, err)
	}
	sz, name, err = ResolveProvision(EngineKafka, "", Size{}, cat, false)
	if err != nil || name != "small" {
		t.Fatalf("omit runtime %#v %s %v", sz, name, err)
	}
	k, _ := cat.Find(EngineKafka, "small")
	if sz != k.Size() {
		t.Fatalf("kafka small %#v", sz)
	}
}

func TestDefinitionUpdateLeavesInstanceSize(t *testing.T) {
	cat := BuiltinCatalog()
	provisioned, err := Resolve(EnginePostgres, "small", cat, false)
	if err != nil {
		t.Fatal(err)
	}
	disk := provisioned.Disk * 2
	updated, err := cat.Update(EnginePostgres, "small", UpdateFields{Disk: &disk})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Disk != disk {
		t.Fatalf("definition disk %d", updated.Disk)
	}
	if got := SizeAfterDefinitionUpdate(provisioned, updated); got != provisioned {
		t.Fatalf("instance resized to %#v", got)
	}
	again, _ := cat.Find(EnginePostgres, "small")
	if again.Disk != disk {
		t.Fatalf("catalog disk %d", again.Disk)
	}
	if err := cat.Remove(EnginePostgres, "small"); !errors.Is(err, ErrBuiltinRemove) {
		t.Fatalf("remove builtin: %v", err)
	}
}

func TestCustomRuntimeFileRoundTrip(t *testing.T) {
	if DefaultPath != "/etc/flynn/db-runtimes.json" {
		t.Fatal(DefaultPath)
	}
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	cat, err := Load(missing)
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Runtimes) != 0 || cat.AllowCustomSizes {
		t.Fatalf("missing file must be empty, got %d runtimes custom=%t", len(cat.Runtimes), cat.AllowCustomSizes)
	}
	if err := cat.EnsureEngine(EngineMySQL); err != nil {
		t.Fatal(err)
	}
	if err := cat.EnsureEngine(EngineRedis); err != nil {
		t.Fatal(err)
	}
	if err := cat.Create(Runtime{Name: "cache", Engine: "mysql", CPU: 100, Memory: mib, Disk: gib}); err != nil {
		t.Fatal(err)
	}
	rt, ok := cat.Find(EngineMariaDB, "cache")
	if !ok || rt.Builtin || rt.Engine != EngineMySQL {
		t.Fatalf("create %#v %v", rt, ok)
	}
	cat.AllowCustomSizes = true
	path := filepath.Join(dir, "nested", "db-runtimes.json")
	if err := Save(path, cat); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.AllowCustomSizes {
		t.Fatal("allow custom not saved")
	}
	rt, ok = got.Find("mariadb", "cache")
	if !ok || rt.CPU != 100 || rt.Disk != gib {
		t.Fatalf("reloaded %#v", rt)
	}
	if err := got.Remove(EngineMariaDB, "cache"); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Find(EngineMySQL, "cache"); ok {
		t.Fatal("cache still present")
	}
	if _, err := got.Update(EngineRedis, "small", UpdateFields{Name: strPtr("tiny")}); err == nil {
		t.Fatal("renamed builtin")
	}
}

func TestParseCPUAndBytes(t *testing.T) {
	cpu, err := ParseCPU("500m")
	if err != nil || cpu != 500 {
		t.Fatalf("cpu %d %v", cpu, err)
	}
	n, err := ParseBytes("10GB")
	if err != nil || n != 10*gib {
		t.Fatalf("disk %d %v", n, err)
	}
	if _, err := ParseBytes("0"); err == nil {
		t.Fatal("zero size")
	}
}

func strPtr(s string) *string { return &s }

func TestLoadRewritesLegacyMariaDBEngine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db-runtimes.json")
	body := `{
  "allow_custom_sizes": false,
  "runtimes": [
    {"name": "small", "engine": "mariadb", "cpu": 111, "memory": 222, "disk": 333, "builtin": true},
    {"name": "cache", "engine": "mariadb", "cpu": 10, "memory": 20, "disk": 30, "builtin": false}
  ]
}`
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	cat, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	small, ok := cat.Find("mariadb", "small")
	if !ok || small.CPU != 111 || small.Engine != EngineMySQL {
		t.Fatalf("legacy small %#v %v", small, ok)
	}
	cache, ok := cat.Find("mysql", "cache")
	if !ok || cache.CPU != 10 || cache.Engine != EngineMySQL {
		t.Fatalf("legacy cache %#v %v", cache, ok)
	}
}

func TestMergeLiveAndFile(t *testing.T) {
	file := Catalog{Runtimes: []Runtime{{Engine: EnginePostgres, Name: "small", CPU: 1, Memory: 1, Disk: 1, Builtin: true}}}
	live := &Catalog{Runtimes: []Runtime{{Engine: EngineRedis, Name: "small", CPU: 1, Memory: 1, Disk: 1, Builtin: true}}}
	got, seed := MergeLiveAndFile(live, file)
	if seed {
		t.Fatal("non-empty controller must not seed from file")
	}
	if _, ok := got.Find(EngineRedis, "small"); !ok {
		t.Fatal("live catalog missing redis")
	}
	if _, ok := got.Find(EnginePostgres, "small"); ok {
		t.Fatal("stale file must not replace live catalog")
	}

	empty := &Catalog{}
	got, seed = MergeLiveAndFile(empty, file)
	if !seed {
		t.Fatal("empty controller must seed from host file")
	}
	if _, ok := got.Find(EnginePostgres, "small"); !ok {
		t.Fatal("seed catalog missing postgres")
	}

	got, seed = MergeLiveAndFile(nil, file)
	if seed {
		t.Fatal("unreachable controller must not seed")
	}
	if _, ok := got.Find(EnginePostgres, "small"); !ok {
		t.Fatal("file fallback missing postgres")
	}
}

func TestCreateAndUpdateTags(t *testing.T) {
	var cat Catalog
	if err := cat.Create(Runtime{Name: "db-small", Engine: EnginePostgres, CPU: 500, Memory: 1 << 30, Disk: 20 << 30, Dedicated: true, Tags: map[string]string{"role": "database"}}); err != nil {
		t.Fatal(err)
	}
	if got := PlacementTags(cat, EnginePostgres, "db-small"); got["role"] != "database" {
		t.Fatalf("%v", got)
	}
	next := map[string]string{"role": "database", "disk": "ssd"}
	if _, err := cat.Update(EnginePostgres, "db-small", UpdateFields{Tags: &next}); err != nil {
		t.Fatal(err)
	}
	wrapped := CatalogProcessTags(&cat, EnginePostgres, "db-small", "postgres")
	if wrapped["postgres"]["disk"] != "ssd" {
		t.Fatalf("%v", wrapped)
	}
}

func TestDedicatedIsASettingNotAName(t *testing.T) {
	var cat Catalog
	small := Runtime{Name: "db-small", Engine: EnginePostgres, CPU: 500, Memory: 1 << 30, Disk: 10 << 30, Dedicated: true, Tags: map[string]string{"size": "small"}}
	large := Runtime{Name: "db-large", Engine: EnginePostgres, CPU: 2000, Memory: 8 << 30, Disk: 100 << 30, Dedicated: true, Tags: map[string]string{"size": "large"}}
	if err := cat.Create(small); err != nil {
		t.Fatal(err)
	}
	if err := cat.Create(large); err != nil {
		t.Fatal(err)
	}
	got, ok := cat.Find(EnginePostgres, "db-small")
	if !ok || !got.Dedicated || got.Tags["size"] != "small" {
		t.Fatalf("small %#v %v", got, ok)
	}
	got, ok = cat.Find(EnginePostgres, "db-large")
	if !ok || !got.Dedicated || got.Tags["size"] != "large" {
		t.Fatalf("large %#v %v", got, ok)
	}
	off := false
	got, err := cat.Update(EnginePostgres, "db-small", UpdateFields{Dedicated: &off})
	if err != nil || got.Dedicated {
		t.Fatalf("clear dedicated %#v %v", got, err)
	}
	named := Runtime{Name: "dedicated", Engine: EnginePostgres, CPU: 500, Memory: 1 << 30, Disk: 10 << 30}
	if err := cat.Create(named); err != nil {
		t.Fatal(err)
	}
	got, ok = cat.Find(EnginePostgres, "dedicated")
	if !ok || got.Dedicated {
		t.Fatalf("name dedicated must not imply the flag %#v %v", got, ok)
	}
	res := ProcessResources(&cat, EnginePostgres, "db-large")
	if res == nil || res["memory"].Request == nil || *res["memory"].Request != large.Memory {
		t.Fatalf("dedicated must reserve memory %#v", res)
	}
	shared := ProcessResources(&cat, EnginePostgres, "dedicated")
	if shared == nil || shared["memory"].Request == nil || *shared["memory"].Request != 0 {
		t.Fatalf("non-dedicated must share capacity %#v", shared)
	}
}

func TestWithDisk(t *testing.T) {
	cat := BuiltinCatalog()
	if rt, ok := cat.WithDisk(EngineKafka, 100*gib); !ok || rt.Name != "medium" {
		t.Fatalf("kafka 100 GiB: %+v %v", rt, ok)
	}
	// The same disk belongs to a runtime of another engine too.
	if rt, ok := cat.WithDisk("mariadb", 32*gib); !ok || rt.Name != "medium" || rt.Engine != EngineMySQL {
		t.Fatalf("mysql 32 GiB: %+v %v", rt, ok)
	}
	for _, disk := range []int64{0, -1, 77 * gib} {
		if rt, ok := cat.WithDisk(EngineKafka, disk); ok {
			t.Fatalf("no runtime has disk %d: %+v", disk, rt)
		}
	}
	// Two runtimes with one disk say nothing.
	if err := cat.Create(Runtime{Engine: EngineKafka, Name: "wide", CPU: 8000, Memory: 8 * gib, Disk: 100 * gib}); err != nil {
		t.Fatal(err)
	}
	if rt, ok := cat.WithDisk(EngineKafka, 100*gib); ok {
		t.Fatalf("not one runtime: %+v", rt)
	}
}
