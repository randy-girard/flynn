// Package dbruntime is the catalog of database instance sizes (CPU, memory,
// and disk) per engine. It is separate from app process runtimes
// (host/cli/runtime_profile.go).
//
// Each database plugin install publishes small, medium, and large for that
// engine. Those numbers are independent: Redis small disk is smaller than
// Postgres small disk. The cluster controller stores the catalog in postgres
// (db_runtimes). flynn-host keeps /etc/flynn/db-runtimes.json as a cache and
// seeds an empty controller catalog after an update. Plugin jobs started by
// flynn-host carry the cluster controller key, so they may create runtimes
// too. The dashboard may create them only for a cluster admin. Updating a
// definition does not resize instances already created from it; there is no
// in-place resize.
package dbruntime

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/docker/go-units"
	"github.com/randy-girard/flynn/host/resource"
)

const (
	EnginePostgres   = "postgres"
	EngineRedis      = "redis"
	EngineMySQL      = "mysql"
	EngineMariaDB    = "mariadb" // older db-runtimes.json files
	EngineMongoDB    = "mongodb"
	EngineKafka      = "kafka"
	EngineClickHouse = "clickhouse"

	DefaultRuntime = "small"
)

const (
	kib int64 = 1024
	mib int64 = 1024 * kib
	gib int64 = 1024 * mib
)

// Engines is the stable engine order used by the catalog and CLI.
var Engines = []string{
	EnginePostgres,
	EngineRedis,
	EngineMySQL,
	EngineMongoDB,
	EngineKafka,
	EngineClickHouse,
}

// Size is the CPU, memory, and disk captured when an instance is provisioned.
// CPU is milliCPU. Memory and disk are bytes.
type Size struct {
	CPU    int64 `json:"cpu"`
	Memory int64 `json:"memory"`
	Disk   int64 `json:"disk"`
}

// Runtime is one named size for one engine.
type Runtime struct {
	Name    string `json:"name"`
	Engine  string `json:"engine"`
	CPU     int64  `json:"cpu"`
	Memory  int64  `json:"memory"`
	Disk    int64  `json:"disk"`
	Builtin bool   `json:"builtin"`
	// Dedicated reserves CPU and memory on the host for new instances.
	// Use this for node-sized isolated databases. The runtime name is
	// only a label; mark more than one runtime dedicated when nodes
	// have different sizes.
	Dedicated bool              `json:"dedicated"`
	Tags      map[string]string `json:"tags,omitempty"`
}

// Size returns the provision-time dimensions of r.
func (r Runtime) Size() Size {
	return Size{CPU: r.CPU, Memory: r.Memory, Disk: r.Disk}
}

// Catalog is the published database runtimes plus whether raw sizes are allowed.
type Catalog struct {
	AllowCustomSizes bool      `json:"allow_custom_sizes"`
	Runtimes         []Runtime `json:"runtimes"`
}

// ErrCustomSizesDisabled is returned when a tenant sets raw CPU, memory, or
// disk and an admin has not allowed custom sizes.
var ErrCustomSizesDisabled = errors.New("custom CPU, memory, and disk are disabled; choose a published database runtime with --runtime (default small) or ask a cluster admin to run flynn-host db-runtime:allow-custom")

// CanManage reports whether this caller may create, update, or remove database
// runtimes. flynn-host and plugin jobs that run with the cluster controller
// key are always allowed. A dashboard session is allowed only when it is a
// cluster admin.
func CanManage(clusterKeyOrHost, clusterAdmin bool) bool {
	return clusterKeyOrHost || clusterAdmin
}

// ErrBuiltinRemove is returned when removing small, medium, or large.
var ErrBuiltinRemove = errors.New("builtin database runtimes cannot be removed")

// UnpublishedError means the runtime name is not in the catalog for that engine.
// A tenant cannot provision an unpublished size.
type UnpublishedError struct {
	Engine      string
	Name        string
	AllowCustom bool
}

func (e *UnpublishedError) Error() string {
	if e.AllowCustom {
		return fmt.Sprintf("database runtime %q is not published for %s; pass cpu, memory, and disk to request a custom size", e.Name, e.Engine)
	}
	return fmt.Sprintf("database runtime %q is not published for %s; custom sizes are disabled", e.Name, e.Engine)
}

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

var engineOrder = map[string]int{}

func init() {
	for i, e := range Engines {
		engineOrder[e] = i
	}
}

// EmptyCatalog is the published catalog before any database plugin is installed.
func EmptyCatalog() Catalog {
	return Catalog{}
}

// MergeLiveAndFile prefers the controller catalog. When the controller is
// reachable but empty and the host file still has rows (typical after a
// controller deploy), return the file and seed=true so the caller can PUT.
func MergeLiveAndFile(live *Catalog, file Catalog) (Catalog, bool) {
	if live != nil && len(live.Runtimes) > 0 {
		return *live, false
	}
	if live != nil && len(file.Runtimes) > 0 {
		return file, true
	}
	if live != nil {
		return *live, false
	}
	return file, false
}

// BuiltinCatalog is every engine's small/medium/large presets. Tests use this
// as a complete size table. Clusters start empty and call EnsureEngine when a
// database plugin is installed.
func BuiltinCatalog() Catalog {
	var cat Catalog
	for _, e := range Engines {
		_ = cat.EnsureEngine(e)
	}
	return cat
}

type builtinRow struct {
	engine              string
	cpuS, cpuM, cpuL    int64
	memS, memM, memL    int64
	diskS, diskM, diskL int64
}

func builtinRows() []builtinRow {
	return []builtinRow{
		{EnginePostgres, 500, 1000, 2000, 512 * mib, 1 * gib, 2 * gib, 10 * gib, 50 * gib, 100 * gib},
		{EngineRedis, 250, 500, 1000, 256 * mib, 512 * mib, 1 * gib, 1 * gib, 5 * gib, 10 * gib},
		{EngineMySQL, 500, 1000, 2000, 512 * mib, 1 * gib, 2 * gib, 8 * gib, 32 * gib, 80 * gib},
		{EngineMongoDB, 500, 1000, 2000, 1 * gib, 2 * gib, 4 * gib, 16 * gib, 64 * gib, 200 * gib},
		{EngineKafka, 1000, 2000, 4000, 1 * gib, 2 * gib, 4 * gib, 20 * gib, 100 * gib, 500 * gib},
		{EngineClickHouse, 1000, 2000, 4000, 2 * gib, 4 * gib, 8 * gib, 32 * gib, 128 * gib, 500 * gib},
	}
}

// EngineBuiltins is small, medium, and large for one engine.
func EngineBuiltins(engine string) ([]Runtime, error) {
	eng, err := NormalizeEngine(engine)
	if err != nil {
		return nil, err
	}
	for _, r := range builtinRows() {
		if r.engine != eng {
			continue
		}
		return []Runtime{
			{Name: "small", Engine: eng, CPU: r.cpuS, Memory: r.memS, Disk: r.diskS, Builtin: true},
			{Name: "medium", Engine: eng, CPU: r.cpuM, Memory: r.memM, Disk: r.diskM, Builtin: true},
			{Name: "large", Engine: eng, CPU: r.cpuL, Memory: r.memL, Disk: r.diskL, Builtin: true},
		}, nil
	}
	return nil, fmt.Errorf("no builtin sizes for engine %s", eng)
}

// EnsureEngine publishes small/medium/large for engine if they are missing.
// Existing rows (including admin-edited builtins) are left as-is.
func (c *Catalog) EnsureEngine(engine string) error {
	presets, err := EngineBuiltins(engine)
	if err != nil {
		return err
	}
	for _, preset := range presets {
		if indexOf(c.Runtimes, preset.Engine, preset.Name) >= 0 {
			continue
		}
		c.Runtimes = append(c.Runtimes, preset)
	}
	return nil
}

// RemoveEngine drops every runtime for that engine, including builtins.
// Database plugin uninstall uses this so the dashboard only lists installed engines.
func (c *Catalog) RemoveEngine(engine string) error {
	eng, err := NormalizeEngine(engine)
	if err != nil {
		return err
	}
	kept := make([]Runtime, 0, len(c.Runtimes))
	for _, r := range c.Runtimes {
		if storedEngineMatches(r.Engine, eng) {
			continue
		}
		kept = append(kept, r)
	}
	c.Runtimes = kept
	return nil
}

// storedEngineMatches is true when a catalog row's engine is the canonical
// name or a deprecated alias (mariadb in older db-runtimes.json files).
func storedEngineMatches(stored, canonical string) bool {
	got, err := NormalizeEngine(stored)
	if err != nil {
		return stored == canonical
	}
	return got == canonical
}

// ProviderEngine maps a resource:add provider to a catalog engine.
func ProviderEngine(provider string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "postgres", "postgresql":
		return EnginePostgres, true
	case "mysql", "mariadb":
		return EngineMySQL, true
	case EngineRedis:
		return EngineRedis, true
	case EngineMongoDB:
		return EngineMongoDB, true
	case EngineKafka:
		return EngineKafka, true
	case EngineClickHouse:
		return EngineClickHouse, true
	default:
		return "", false
	}
}

// NormalizeEngine returns the canonical engine name.
func NormalizeEngine(engine string) (string, error) {
	e, ok := ProviderEngine(engine)
	if !ok {
		return "", fmt.Errorf("engine must be one of postgres, redis, mysql, mongodb, kafka, clickhouse")
	}
	return e, nil
}

// ValidateName checks a runtime name.
func ValidateName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("runtime name is required")
	}
	if !nameRE.MatchString(name) {
		return fmt.Errorf("runtime name %q must match %s", name, nameRE.String())
	}
	return nil
}

// Validate checks name, engine, cpu, memory, and disk.
func Validate(r Runtime) error {
	if _, err := NormalizeEngine(r.Engine); err != nil {
		return err
	}
	if err := ValidateName(r.Name); err != nil {
		return err
	}
	if r.CPU <= 0 {
		return fmt.Errorf("cpu must be greater than zero")
	}
	if r.Memory <= 0 {
		return fmt.Errorf("memory must be greater than zero")
	}
	if r.Disk <= 0 {
		return fmt.Errorf("disk must be greater than zero")
	}
	return nil
}

// ParseCPU parses a milliCPU value ("500" or "500m").
func ParseCPU(s string) (int64, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(strings.ToLower(s), "m")
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("cpu must be a positive milliCPU value")
	}
	return n, nil
}

// ParseBytes parses a memory or disk size ("512MB", "10GB", or a byte count).
func ParseBytes(s string) (int64, error) {
	n, err := units.RAMInBytes(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("size must be a positive byte value")
	}
	return n, nil
}

// Find returns the runtime for engine and name.
func (c Catalog) Find(engine, name string) (Runtime, bool) {
	eng, err := NormalizeEngine(engine)
	if err != nil {
		return Runtime{}, false
	}
	name = strings.ToLower(strings.TrimSpace(name))
	for _, r := range c.Runtimes {
		if storedEngineMatches(r.Engine, eng) && r.Name == name {
			return r, true
		}
	}
	return Runtime{}, false
}

// WithDisk returns the runtime of engine with a disk of this size, if there is
// exactly one. An instance's release has the size of its volume, but not the
// name of the runtime that it was made with.
func (c Catalog) WithDisk(engine string, disk int64) (Runtime, bool) {
	eng, err := NormalizeEngine(engine)
	if err != nil || disk <= 0 {
		return Runtime{}, false
	}
	var found []Runtime
	for _, r := range c.Runtimes {
		if storedEngineMatches(r.Engine, eng) && r.Disk == disk {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		return Runtime{}, false
	}
	return found[0], true
}

// List returns runtimes ordered by engine, then small/medium/large, then name.
func (c Catalog) List() []Runtime {
	out := append([]Runtime(nil), c.Runtimes...)
	rank := map[string]int{"small": 0, "medium": 1, "large": 2}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Engine != out[j].Engine {
			return engineOrder[out[i].Engine] < engineOrder[out[j].Engine]
		}
		ri, rj := 10, 10
		if v, ok := rank[out[i].Name]; ok {
			ri = v
		}
		if v, ok := rank[out[j].Name]; ok {
			rj = v
		}
		if ri != rj {
			return ri < rj
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Resolve returns the size to use when provisioning engine.
// An empty name selects small. name must already be published in catalog.
// allowCustom does not invent a size for an unknown name; it only changes
// the error so a caller that also accepts raw numbers can tell the tenant
// those numbers are allowed. Raw numbers go through ResolveProvision.
func Resolve(engine, name string, catalog Catalog, allowCustom bool) (Size, error) {
	eng, err := NormalizeEngine(engine)
	if err != nil {
		return Size{}, err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		name = DefaultRuntime
	}
	if err := ValidateName(name); err != nil {
		return Size{}, err
	}
	rt, ok := catalog.Find(eng, name)
	if !ok {
		return Size{}, &UnpublishedError{Engine: eng, Name: name, AllowCustom: allowCustom}
	}
	if err := Validate(rt); err != nil {
		return Size{}, err
	}
	return rt.Size(), nil
}

// ResolveProvision sizes a new instance. Any non-zero custom field is a raw
// size and is rejected unless allowCustom is set. A field left at zero comes
// from the published runtime name (default small), so --memory alone keeps
// that runtime's CPU and disk; the result is named "custom". Raw CPU and
// memory below the engine minimum (MinCPU, MinMemory) are refused. Without
// raw fields the published runtime is used (default small).
func ResolveProvision(engine, name string, custom Size, catalog Catalog, allowCustom bool) (Size, string, error) {
	if custom.CPU != 0 || custom.Memory != 0 || custom.Disk != 0 {
		if !allowCustom {
			return Size{}, "", ErrCustomSizesDisabled
		}
		if custom.CPU < 0 || custom.Memory < 0 || custom.Disk < 0 {
			return Size{}, "", fmt.Errorf("custom cpu, memory, and disk must be positive values")
		}
		if custom.CPU == 0 || custom.Memory == 0 || custom.Disk == 0 {
			base, err := Resolve(engine, name, catalog, allowCustom)
			if err != nil {
				return Size{}, "", err
			}
			if custom.CPU == 0 {
				custom.CPU = base.CPU
			}
			if custom.Memory == 0 {
				custom.Memory = base.Memory
			}
			if custom.Disk == 0 {
				custom.Disk = base.Disk
			}
		}
		if err := ValidateSize(engine, custom.CPU, custom.Memory); err != nil {
			return Size{}, "", err
		}
		return custom, "custom", nil
	}
	sz, err := Resolve(engine, name, catalog, allowCustom)
	if err != nil {
		return Size{}, "", err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		name = DefaultRuntime
	}
	return sz, name, nil
}

// SizeAfterDefinitionUpdate returns the size stored on an instance at
// provision time. Updating the runtime definition leaves that size unchanged.
// Flynn has no in-place database resize; provision a new resource to get a
// different size.
func SizeAfterDefinitionUpdate(instance Size, _ Runtime) Size {
	return instance
}

// Create adds a custom runtime. Builtin names on that engine stay reserved.
func (c *Catalog) Create(r Runtime) error {
	eng, err := NormalizeEngine(r.Engine)
	if err != nil {
		return err
	}
	r.Engine = eng
	r.Name = strings.ToLower(strings.TrimSpace(r.Name))
	r.Builtin = false
	if err := Validate(r); err != nil {
		return err
	}
	if _, ok := c.Find(r.Engine, r.Name); ok {
		return fmt.Errorf("database runtime %s/%s already exists", r.Engine, r.Name)
	}
	c.Runtimes = append(c.Runtimes, r)
	return nil
}

// UpdateFields are the optional edits for Update. Nil leaves the field as-is.
type UpdateFields struct {
	Name      *string
	CPU       *int64
	Memory    *int64
	Disk      *int64
	Dedicated *bool
	Tags      *map[string]string
}

// Update edits a published runtime. Builtin small/medium/large can change
// CPU, memory, and disk, but not their names. The returned runtime is the
// new definition only; existing instances keep the size from provision time
// (see SizeAfterDefinitionUpdate).
func (c *Catalog) Update(engine, name string, f UpdateFields) (Runtime, error) {
	eng, err := NormalizeEngine(engine)
	if err != nil {
		return Runtime{}, err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	idx := -1
	for i, r := range c.Runtimes {
		if storedEngineMatches(r.Engine, eng) && r.Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return Runtime{}, &UnpublishedError{Engine: eng, Name: name, AllowCustom: c.AllowCustomSizes}
	}
	r := c.Runtimes[idx]
	if f.Name != nil {
		next := strings.ToLower(strings.TrimSpace(*f.Name))
		if next != r.Name {
			if r.Builtin {
				return Runtime{}, fmt.Errorf("builtin database runtime %s/%s cannot be renamed", r.Engine, r.Name)
			}
			if err := ValidateName(next); err != nil {
				return Runtime{}, err
			}
			if _, ok := c.Find(r.Engine, next); ok {
				return Runtime{}, fmt.Errorf("database runtime %s/%s already exists", r.Engine, next)
			}
			r.Name = next
		}
	}
	if f.CPU != nil {
		r.CPU = *f.CPU
	}
	if f.Memory != nil {
		r.Memory = *f.Memory
	}
	if f.Disk != nil {
		r.Disk = *f.Disk
	}
	if f.Dedicated != nil {
		r.Dedicated = *f.Dedicated
	}
	if f.Tags != nil {
		r.Tags = copyTags(*f.Tags)
	}
	if err := Validate(r); err != nil {
		return Runtime{}, err
	}
	c.Runtimes[idx] = r
	return r, nil
}

// Remove deletes a custom runtime. Builtin presets cannot be removed.
func (c *Catalog) Remove(engine, name string) error {
	eng, err := NormalizeEngine(engine)
	if err != nil {
		return err
	}
	name = strings.ToLower(strings.TrimSpace(name))
	idx := -1
	for i, r := range c.Runtimes {
		if storedEngineMatches(r.Engine, eng) && r.Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return &UnpublishedError{Engine: eng, Name: name, AllowCustom: c.AllowCustomSizes}
	}
	if c.Runtimes[idx].Builtin {
		return ErrBuiltinRemove
	}
	c.Runtimes = append(c.Runtimes[:idx], c.Runtimes[idx+1:]...)
	return nil
}

// CatalogProcessTags wraps PlacementTags for one isolated-instance process type.
func CatalogProcessTags(cat *Catalog, engine, name, process string) map[string]map[string]string {
	if cat == nil {
		return nil
	}
	return ProcessPlacementTags(process, PlacementTags(*cat, engine, name))
}

// ProcessResources is CPU and memory for a published runtime. Dedicated
// runtimes reserve that capacity on the host. Nil if the runtime is unpublished.
func ProcessResources(cat *Catalog, engine, name string) resource.Resources {
	if cat == nil {
		return nil
	}
	rt, ok := cat.Find(engine, name)
	if !ok {
		return nil
	}
	r := make(resource.Resources)
	resource.ApplyNamedLimitsWithReserve(r, rt.Memory, rt.CPU, rt.Dedicated)
	return r
}

// PlacementTags returns host-match tags for a published runtime.
func PlacementTags(cat Catalog, engine, name string) map[string]string {
	rt, ok := cat.Find(engine, name)
	if !ok {
		return nil
	}
	return copyTags(rt.Tags)
}

func copyTags(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ProcessPlacementTags wraps tags for one process type's formation.
func ProcessPlacementTags(process string, tags map[string]string) map[string]map[string]string {
	tags = copyTags(tags)
	if process == "" || len(tags) == 0 {
		return nil
	}
	return map[string]map[string]string{process: tags}
}

// MergeProcessTags overlays src onto dst. src wins on key conflict.
func MergeProcessTags(dst, src map[string]map[string]string) map[string]map[string]string {
	if len(dst) == 0 && len(src) == 0 {
		return nil
	}
	out := make(map[string]map[string]string, len(dst)+len(src))
	for typ, tags := range dst {
		if copied := copyTags(tags); copied != nil {
			out[typ] = copied
		}
	}
	for typ, tags := range src {
		if out[typ] == nil {
			out[typ] = copyTags(tags)
			continue
		}
		for k, v := range tags {
			if k == "" {
				continue
			}
			out[typ][k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
