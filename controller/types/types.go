package types

import (
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jtacoma/uritemplates"
	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/tlscert"
	router "github.com/randy-girard/flynn/router/types"
	cjson "github.com/tent/canonical-json-go"
)

const RouteParentRefPrefix = "controller/apps/"

var ErrScalingStopped = errors.New("controller: scaling was stopped")

// ErrNotFound is returned when a resource is not found (HTTP status 404).
var ErrNotFound = errors.New("controller: resource not found")

// UnreadableHeader is set to "true" by a client that keeps what it has of a row whose secret
// cannot be decrypted (CORE-112): the scheduler, the router, the ACME service and the firewall of
// a host. The lists of all formations, routes, sinks and managed certificates then have such a
// row, with the field Unreadable, instead of ending with an error for everybody. A client that
// does not ask gets the error, because it would take the row for one without a secret.
const UnreadableHeader = "X-Flynn-Mark-Unreadable"

type ExpandedFormation struct {
	App                 *App                         `json:"app,omitempty"`
	Release             *Release                     `json:"release,omitempty"`
	Artifacts           []*Artifact                  `json:"artifacts,omitempty"`
	Processes           map[string]int               `json:"processes,omitempty"`
	Tags                map[string]map[string]string `json:"tags,omitempty"`
	UpdatedAt           time.Time                    `json:"updated_at,omitempty"`
	Deleted             bool                         `json:"deleted,omitempty"`
	PendingScaleRequest *ScaleRequest                `json:"pending_scale_request,omitempty"`

	// DiscoverdAllow is the datastore services the app's jobs may resolve
	// through discoverd DNS, from the env of the resources attached to the
	// app. The controller always sends a list (possibly empty); nil means an
	// older controller that did not compute it. Not omitempty, so an empty
	// list survives JSON.
	DiscoverdAllow []string `json:"discoverd_allow"`

	// DiscoverdEngines is like DiscoverdAllow, for the attached engines of
	// plugins whose names Flynn has no form for. The controller lists a name
	// only when the app of this name is an engine. The scheduler stamps it as
	// "flynn-controller.discoverd_engines".
	DiscoverdEngines []string `json:"discoverd_engines,omitempty"`

	// Unreadable is why the env of the release, or of an add-on of the app, cannot be
	// decrypted: see UnreadableHeader. Release.Env and DiscoverdAllow are then not known.
	Unreadable string `json:"unreadable,omitempty"`

	// DeprecatedImageArtifact is for creating backwards compatible cluster
	// backups (the restore process used to require the ImageArtifact field
	// to be set).
	DeprecatedImageArtifact *Artifact `json:"artifact,omitempty"`
}

func (e *ExpandedFormation) Formation() *Formation {
	return &Formation{
		AppID:     e.App.ID,
		ReleaseID: e.Release.ID,
		Processes: e.Processes,
		Tags:      e.Tags,
		UpdatedAt: &e.UpdatedAt,
	}
}

type App struct {
	ID            string            `json:"id,omitempty"`
	Name          string            `json:"name,omitempty"`
	Meta          map[string]string `json:"meta"`
	Strategy      string            `json:"strategy,omitempty"`
	ReleaseID     string            `json:"release,omitempty"`
	DeployTimeout int32             `json:"deploy_timeout,omitempty"`
	// OwnerAccount is user:<id>, org:<id>, or empty for operator/system apps.
	// It changes only through app transfer, not through meta updates.
	OwnerAccount string `json:"owner_account,omitempty"`
	// CreatedBy is the user id that created the app. Transfer keeps it.
	CreatedBy string     `json:"created_by,omitempty"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	// Building is computed on GET: git receive has started (app meta) or a
	// slugbuilder/dockerbuilder job is running. Not stored. Env-only
	// (resource attach) deploys do not set this.
	Building bool `json:"building,omitempty"`
}

// MetaBuildPlaceholder marks a release row created only so a compile job can
// reference release_id. It is not deployed and is not a rollback target.
const MetaBuildPlaceholder = "flynn-controller.build-placeholder"

// WithoutBuildPlaceholders drops compile-only releases from app release history.
func WithoutBuildPlaceholders(in []*Release) []*Release {
	if len(in) == 0 {
		return in
	}
	out := make([]*Release, 0, len(in))
	for _, rel := range in {
		if rel == nil || rel.Meta[MetaBuildPlaceholder] == "true" {
			continue
		}
		out = append(out, rel)
	}
	return out
}

// MetaBuildOwner is the job meta key for the account that owns a compile.
// It is not prefixed with flynn-controller. because job persistence drops
// that prefix. Empty means the shared unowned bucket.
const MetaBuildOwner = "owner_account"

// DefaultBuildClusterLimit is how many compiles may be in flight at once.
const DefaultBuildClusterLimit = 8

// DefaultBuildAccountLimit is how many of those one owner_account may hold.
// It stays below the cluster limit so one account cannot fill every slot.
const DefaultBuildAccountLimit = 3

// CheckBuildLimits reports whether cluster and account are a legal pair.
// Account is at least 1, cluster is at least 2, and account is strictly below cluster.
func CheckBuildLimits(cluster, account int) (int, int, bool) {
	if account >= 1 && cluster >= 2 && account < cluster {
		return cluster, account, true
	}
	return DefaultBuildClusterLimit, DefaultBuildAccountLimit, false
}

// NormalizeBuildLimits returns the stored pair, or the defaults when the
// stored pair is missing or illegal. Illegal values are not treated as unlimited.
func NormalizeBuildLimits(cluster, account int) (int, int) {
	c, a, _ := CheckBuildLimits(cluster, account)
	return c, a
}

// MetaAppBuilding is set on the app at the start of gitreceive and cleared
// when that push finishes (success or fail). Value is RFC3339 start time.
const MetaAppBuilding = "flynn-controller.building"

// MetaJobLaunchedAt is when the controller started a one-off job (RFC3339 with
// nanoseconds). created_at is when the scheduler stored the job, and it does not
// store jobs in the order they were started.
const MetaJobLaunchedAt = "flynn-launched-at"

// AppMetaDeletionError is set by the app deletion worker when an attempt
// fails. The app row stays until a retry succeeds, and `flynn apps:info`
// shows the value. It is a reserved key, so a tenant cannot clear it.
const AppMetaDeletionError = "flynn-controller.deletion-error"

// AppMetaDeleting is set by the app deletion worker before it deletes the app's
// resources: the time of the first attempt. A plugin that keeps a resource because
// an app needs it does not count such an app. It is a reserved key.
const AppMetaDeleting = "flynn-controller.deleting"

// AppMetaKeepVolumes set to "true" keeps the app's data volumes when the app
// is deleted (NEW-35). Without it, deleting an app decommissions its volumes
// and the scheduler destroys them once no job holds them.
const AppMetaKeepVolumes = "flynn-controller.keep-volumes"

// AppBuildingMetaTTL is how long a git-push building mark stays valid if
// gitreceive is killed before it can clear the key.
const AppBuildingMetaTTL = 30 * time.Minute

// AppBuildingStartGrace is how long a building mark counts before a
// slugbuilder or dockerbuilder job is running. After that, a mark with no
// builder job means the push was cancelled or the receiver died.
const AppBuildingStartGrace = 20 * time.Second

func MarkAppBuildingMeta(meta map[string]string) map[string]string {
	if meta == nil {
		meta = make(map[string]string, 1)
	}
	meta[MetaAppBuilding] = time.Now().UTC().Format(time.RFC3339)
	return meta
}

func ClearAppBuildingMeta(meta map[string]string) map[string]string {
	if meta == nil {
		return meta
	}
	delete(meta, MetaAppBuilding)
	return meta
}

func AppMetaIsBuilding(meta map[string]string, now time.Time) bool {
	if meta == nil {
		return false
	}
	raw := strings.TrimSpace(meta[MetaAppBuilding])
	if raw == "" {
		return false
	}
	if raw == "1" || strings.EqualFold(raw, "true") {
		return true
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, raw)
	}
	if err != nil {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	age := now.Sub(t)
	return age >= 0 && age < AppBuildingMetaTTL
}

// AppBuildingShown is the dashboard compiling flag. A running builder job
// wins. A mark with no builder only covers the gap before that job is
// scheduled, so cancelling a push drops the flag once the job is gone.
func AppBuildingShown(meta map[string]string, jobs []*Job, now time.Time) bool {
	if AppIsBuilding(jobs) {
		return true
	}
	if !AppMetaIsBuilding(meta, now) {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	raw := ""
	if meta != nil {
		raw = strings.TrimSpace(meta[MetaAppBuilding])
	}
	if raw == "1" || strings.EqualFold(raw, "true") {
		return true
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, raw)
	}
	if err != nil {
		return false
	}
	age := now.Sub(t)
	return age >= 0 && age < AppBuildingStartGrace
}

func (a *App) System() bool { return SystemAppMeta(a.Meta) }

// SystemAppMeta is whether an app with this metadata is a system app. Its jobs
// run in the system partition, which netpolicy.Classify trusts.
func SystemAppMeta(meta map[string]string) bool { return meta["flynn-system-app"] == "true" }

// Plugin reports whether this app was installed by flynn-host plugin:install.
func (a *App) Plugin() bool {
	v, ok := a.Meta["flynn-plugin"]
	return ok && v == "true"
}

// DatastoreJobExecMessage is returned when Flynn CLI (or any caller without
// the host auth header) tries to run a one-off on a database app. That would
// be a shell in the database image. Native clients stay on the user app
// (`flynn pg psql`, `flynn mysql console`, `flynn redis redis-cli`,
// `flynn mongodb mongo`, …). Inspecting the running job is flynn-host only.
const DatastoreJobExecMessage = "cannot run a job on a database app; use the native client (flynn pg psql, flynn mysql console, flynn redis redis-cli, flynn mongodb mongo, …) or flynn-host"

// DatastoreKinds are Flynn database engines. System and plugin apps with these
// names, a -plugin suffix, or UniqueApp prefixes (mysql-amber-xxxxxx) are
// datastores even on clusters that predate flynn-datastore meta.
var DatastoreKinds = []string{
	"postgres", "mysql", "mariadb", "mongodb", "redis", "kafka", "clickhouse",
}

// Datastore reports whether this app is a database: flynn-datastore meta,
// isolated plugin instances, redis appliances, shared/plugin appliances
// (postgres, mysql, mongodb, redis, kafka, clickhouse), or platform postgres.
func (a *App) Datastore() bool {
	if a == nil {
		return false
	}
	if v, ok := a.Meta["flynn-datastore"]; ok && v == "true" {
		return true
	}
	if !a.System() && !a.Plugin() {
		return false
	}
	return datastoreAppName(a.Name)
}

func datastoreAppName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	if n == "pg" || strings.HasPrefix(n, "pg-") {
		return true
	}
	for _, kind := range DatastoreKinds {
		if n == kind || strings.HasPrefix(n, kind+"-") {
			return true
		}
	}
	return false
}

func (a *App) RedisAppliance() bool {
	return a.System() && strings.HasPrefix(a.Name, "redis-")
}

// RedisApplianceStrategy stops the old singleton redis job before starting the
// replacement. The default all-at-once strategy starts the new job while the
// old one still holds /data, so findVolume allocates a fresh empty volume and
// the RDB is lost (seen 2026-09-09: GET smoke_probe empty after flynn-host update).
const RedisApplianceStrategy = "one-down-one-up"

// NewRedisApplianceApp is the app record used when provisioning a redis
// resource: a system app named redis-<uuid> that deploys one-down-one-up so
// the data volume is reused across updates.
func NewRedisApplianceApp(name string) *App {
	return &App{
		Name: name,
		Meta: map[string]string{
			"flynn-system-app": "true",
			"flynn-datastore":  "true",
		},
		Strategy: RedisApplianceStrategy,
	}
}

// EnsureRedisApplianceStrategy sets Strategy to RedisApplianceStrategy when
// this is a redis appliance still on another strategy. Returns true if the
// in-memory app was changed (caller should persist via UpdateApp).
func (a *App) EnsureRedisApplianceStrategy() bool {
	if a == nil || !a.RedisAppliance() || a.Strategy == RedisApplianceStrategy {
		return false
	}
	a.Strategy = RedisApplianceStrategy
	return true
}

// Router reports whether this is the cluster HTTP/HTTPS/TCP router (host
// network, binds :80/:443, one job per host).
func (a *App) Router() bool {
	return a != nil && a.System() && a.Name == "router"
}

// Controller reports whether this is the cluster controller app (web,
// scheduler, and worker share one image; scheduler is omni).
func (a *App) Controller() bool {
	return a != nil && a.System() && a.Name == "controller"
}

// ControllerStrategy starts the new scheduler before stopping the old one on
// a 1-node cluster. one-by-one / one-down-one-up scale the omni scheduler to
// zero first and then wait on JobList. JobList is only updated by the
// scheduler, so on a 1-node cluster that wait deadlocks after the last
// scheduler exits (seen 2026-09-24: flynn-host update --force singleton timed
// out waiting for old scheduler jobs to stop on [node1] for 600s × 3).
//
// Multi-node clusters keep one-by-one so omni rolling can stop one host at a
// time while other schedulers keep JobList current (HA all-at-once timed out
// waiting for scale after rolling host restarts).
const ControllerStrategy = "all-at-once"

const ControllerHAStrategy = "one-by-one"

// EnsureControllerStrategy sets Strategy for the controller based on cluster
// size. hostCount <= 1 uses all-at-once; hostCount > 1 uses one-by-one.
// Returns true if the in-memory app was changed (caller should persist).
func (a *App) EnsureControllerStrategy(hostCount int) bool {
	if a == nil || !a.Controller() {
		return false
	}
	want := ControllerStrategy
	if hostCount > 1 {
		want = ControllerHAStrategy
	}
	if a.Strategy == want {
		return false
	}
	a.Strategy = want
	return true
}

// RouterStrategy stops the old host-network router before starting the
// replacement. all-at-once starts the new job while the old one still binds
// :80/:443, so the new job stays in "starting" forever (seen 2026-09-20:
// 1-node flynn-host update --force pass 2 timed out after 600s).
//
// The router process is omni (one per host). one-down-one-up therefore rolls
// hosts sequentially: each node drops its old router, starts the new one, then
// the next host moves. Other nodes keep serving. A single-node cluster still
// has a brief HTTP/HTTPS blip.
const RouterStrategy = "one-down-one-up"

// EnsureRouterStrategy sets Strategy to RouterStrategy when this is the
// router still on another strategy. Returns true if the in-memory app was
// changed (caller should persist via UpdateApp).
func (a *App) EnsureRouterStrategy() bool {
	if a == nil || !a.Router() || a.Strategy == RouterStrategy {
		return false
	}
	a.Strategy = RouterStrategy
	return true
}

// Critical apps cannot be completely scaled down by the scheduler
func (a *App) Critical() bool {
	v, ok := a.Meta["flynn-system-critical"]
	return ok && v == "true"
}

// DeployBatchSize returns the batch size to use when deploying using the
// in-batches deployment strategy
func (a *App) DeployBatchSize() *int {
	v, ok := a.Meta["flynn-deploy-batch-size"]
	if !ok {
		return nil
	}
	if i, err := strconv.Atoi(v); err == nil {
		return &i
	}
	return nil
}

// SetDeployBatchSize sets the batch size to use when deploying using the
// in-batches deployment strategy
func (a *App) SetDeployBatchSize(size int) {
	if a.Meta == nil {
		a.Meta = make(map[string]string)
	}
	a.Meta["flynn-deploy-batch-size"] = strconv.Itoa(size)
}

type ReleaseType string

var (
	ReleaseTypeAny    ReleaseType = "any"
	ReleaseTypeCode   ReleaseType = "code"
	ReleaseTypeConfig ReleaseType = "config"
)

type Release struct {
	ID          string                 `json:"id,omitempty"`
	AppID       string                 `json:"app_id,omitempty"`
	ArtifactIDs []string               `json:"artifacts,omitempty"`
	Env         map[string]string      `json:"env,omitempty"`
	Meta        map[string]string      `json:"meta,omitempty"`
	Processes   map[string]ProcessType `json:"processes,omitempty"`
	CreatedAt   *time.Time             `json:"created_at,omitempty"`

	// LegacyArtifactID is to support old clients which expect releases
	// to have a single ArtifactID
	LegacyArtifactID string `json:"artifact,omitempty"`

	// BlobAvailable is false after blob GC reaps this release's image/slug.
	BlobAvailable bool `json:"blob_available"`
}

const (
	MetaGCMaxInactiveSlugReleases = "gc.max_inactive_slug_releases"
	MetaGCBlobReaped              = "gc.blob_reaped"
)

func (r *Release) IsGitDeploy() bool {
	return r != nil && r.Meta["git"] == "true"
}

func (r *Release) IsDockerReceiveDeploy() bool {
	return r != nil && r.Meta["docker-receive"] == "true"
}

// IsSlugDeploy reports whether a git release uses slugrunner (/runner/init).
// Container-stack Dockerfile deploys are git deploys but run the image as-is.
func (r *Release) IsSlugDeploy() bool {
	if !r.IsGitDeploy() {
		return false
	}
	return r.Meta["slugrunner.stack"] != "container"
}

func (r *Release) StampBlobAvailable() {
	if r == nil {
		return
	}
	r.BlobAvailable = r.HasDeployableBlob()
}

// HasDeployableBlob is false when blob GC reaped this release's image/slug.
func (r *Release) HasDeployableBlob() bool {
	if r == nil {
		return false
	}
	if r.Meta[MetaGCBlobReaped] == "true" {
		return false
	}
	if (r.IsGitDeploy() || r.IsDockerReceiveDeploy()) && len(r.ArtifactIDs) == 0 {
		return false
	}
	return true
}

// RunJobArgs prepends /runner/init for slugrunner git deploys. Container-stack
// and docker-receive releases already run the image entrypoint as-is.
func (r *Release) RunJobArgs(args []string) []string {
	if r != nil && r.IsSlugDeploy() && (len(args) == 0 || args[0] != "/runner/init") {
		out := make([]string, 0, len(args)+1)
		out = append(out, "/runner/init")
		return append(out, args...)
	}
	return args
}

// IsInternalProcessType reports git-deploy machinery that is not a user
// process. slugbuilder/dockerbuilder run as one-shot build jobs (and may be
// copied onto a release for build-job limits); slugrunner is the stack image.
func IsInternalProcessType(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	for _, prefix := range []string{"slugbuilder", "dockerbuilder", "slugrunner"} {
		if n == prefix || strings.HasPrefix(n, prefix+"-") {
			return true
		}
	}
	return false
}

// IsHiddenProcessType is slugrunner: its jobs and their lines are not for users. slugbuilder and
// dockerbuilder stay visible: their stdout is the git-push log that the dashboard shows.
func IsHiddenProcessType(name string) bool {
	return IsInternalProcessType(name) && !IsBuilderProcessType(name)
}

// IsBuilderProcessType is a git-push compile job (slugbuilder or dockerbuilder).
func IsBuilderProcessType(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	for _, prefix := range []string{"slugbuilder", "dockerbuilder"} {
		if n == prefix || strings.HasPrefix(n, prefix+"-") {
			return true
		}
	}
	return false
}

// ArchivesJobOutput reports a one-shot deploy job whose stdout should be
// kept in the controller database after the in-memory log moves on.
// slugrunner and long-running app processes are not archived.
func ArchivesJobOutput(name string) bool {
	if IsBuilderProcessType(name) {
		return true
	}
	n := strings.ToLower(strings.TrimSpace(name))
	return n == ProcessTypeRelease || n == ProcessTypePostdeploy
}

func JobIsRunning(j *Job) bool {
	if j == nil {
		return false
	}
	switch j.State {
	case JobStatePending, JobStateBlocked, JobStateStarting, JobStateUp:
		return true
	default:
		return false
	}
}

// AppIsBuilding reports a running git-push compile job. Procfile `release`
// jobs and stopping leftovers must not pin the dashboard banner.
func AppIsBuilding(jobs []*Job) bool {
	for _, j := range jobs {
		if JobIsRunning(j) && IsBuilderProcessType(j.Type) {
			return true
		}
	}
	return false
}

// IsSirenia reports whether the release is for a sirenia-managed database
// (postgres and sirenia plugins) by checking for the SIRENIA_PROCESS env var
// that the sirenia deployment strategy uses to identify the database process
// type.
func (r *Release) IsSirenia() bool {
	return r != nil && r.Env["SIRENIA_PROCESS"] != ""
}

// IsSireniaSingleton reports whether a sirenia-managed database is running as
// a single peer. HA rolling deploys increment the new release formation from
// 0 to 1 while old peers still hold their volumes, so a formation count of 1
// is not sufficient to treat a job as singleton.
func (r *Release) IsSireniaSingleton() bool {
	return r.IsSirenia() && r.Env["SINGLETON"] == "true"
}

type ProcessType struct {
	Args []string `json:"args,omitempty"`
	// Command is the Procfile line (git/buildpack) or the container command
	// (docker push / Dockerfile). Args remain the runtime argv (slugrunner
	// `/runner/init start <type>`, or the image entrypoint+cmd).
	Command string `json:"command,omitempty"`
	// Artifact is the image to start when a release lists more than one.
	// Empty keeps today's behavior: the job rootfs is every artifact on the release.
	Artifact          string             `json:"artifact,omitempty"`
	Env               map[string]string  `json:"env,omitempty"`
	Ports             []Port             `json:"ports,omitempty"`
	Volumes           []VolumeReq        `json:"volumes,omitempty"`
	Omni              bool               `json:"omni,omitempty"` // omnipresent - present on all hosts
	HostNetwork       bool               `json:"host_network,omitempty"`
	HostPIDNamespace  bool               `json:"host_pid_namespace,omitempty"`
	Service           string             `json:"service,omitempty"`
	Resurrect         bool               `json:"resurrect,omitempty"`
	Resources         resource.Resources `json:"resources,omitempty"`
	Mounts            []host.Mount       `json:"mounts,omitempty"`
	Profiles          []host.JobProfile  `json:"profiles,omitempty"`
	LinuxCapabilities []string           `json:"linux_capabilities,omitempty"`
	AllowedDevices    []*host.Device     `json:"allowed_devices,omitempty"`
	WriteableCgroups  bool               `json:"writeable_cgroups,omitempty"`

	// RuntimeProfile is the name of a cluster runtime environment (small,
	// medium, large, or a custom runtime). When set, memory and CPU limits
	// are taken from that runtime at release-create time.
	RuntimeProfile string `json:"runtime,omitempty"`

	// Entrypoint and Cmd are DEPRECATED: use Args instead
	DeprecatedCmd        []string `json:"cmd,omitempty"`
	DeprecatedEntrypoint []string `json:"entrypoint,omitempty"`

	// Data is DEPRECATED: populate Volumes instead
	DeprecatedData bool `json:"data,omitempty"`
}

// UnmarshalJSON accepts both `runtime` and the legacy `runtime_profile` key
// so stored releases created before the rename still load.
func (p *ProcessType) UnmarshalJSON(data []byte) error {
	type alias ProcessType
	aux := struct {
		alias
		Legacy string `json:"runtime_profile"`
	}{}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*p = ProcessType(aux.alias)
	if strings.TrimSpace(p.RuntimeProfile) == "" {
		p.RuntimeProfile = strings.TrimSpace(aux.Legacy)
	}
	return nil
}

type Port struct {
	Port    int           `json:"port"`
	Proto   string        `json:"proto"`
	Service *host.Service `json:"service,omitempty"`
}

type VolumeReq struct {
	Path         string `json:"path,omitempty"`
	DeleteOnStop bool   `json:"delete_on_stop,omitempty"`
	// Size is the volume capacity in bytes (ZFS refquota). Zero uses the
	// host default (20 GiB).
	Size int64 `json:"size,omitempty"`
}

type Volume struct {
	VolumeReq

	ID               string            `json:"id"`
	HostID           string            `json:"host_id"`
	Type             volume.VolumeType `json:"type"`
	State            VolumeState       `json:"state"`
	AppID            string            `json:"app,omitempty"`
	ReleaseID        string            `json:"release,omitempty"`
	JobID            *string           `json:"job,omitempty"`
	JobType          string            `json:"job_type,omitempty"`
	Meta             map[string]string `json:"meta,omitempty"`
	CreatedAt        *time.Time        `json:"created_at,omitempty"`
	UpdatedAt        *time.Time        `json:"updated_at,omitempty"`
	DecommissionedAt *time.Time        `json:"decommissioned_at,omitempty"`
}

// VolumeMetaLeftOver is "true" on a volume that was decommissioned because a deploy left it and no
// job had it. A job that got it at the same moment keeps it: VolumeRepo.Add takes the
// decommission back. Other decommissions are final.
const VolumeMetaLeftOver = "flynn-controller.left-over"

type VolumeState string

const (
	VolumeStatePending   VolumeState = "pending"
	VolumeStateCreated   VolumeState = "created"
	VolumeStateDestroyed VolumeState = "destroyed"
)

type ArtifactType string

const (
	// ArtifactTypeFlynn is the type of artifact which references a Flynn
	// image manifest
	ArtifactTypeFlynn ArtifactType = "flynn"

	// DeprecatedArtifactTypeFile is a deprecated artifact type which was
	// used to reference slugs when they used to be tarballs stored in the
	// blobstore (they are now squashfs based Flynn images)
	DeprecatedArtifactTypeFile ArtifactType = "file"

	// DeprecatedArtifactTypeDocker is a deprecated artifact type which
	// used to reference a pinkerton-compatible Docker URI used to pull
	// Docker images from a Docker registry (they are now converted to
	// squashfs based Flynn images either at build time or at push time by
	// docker-receive)
	DeprecatedArtifactTypeDocker ArtifactType = "docker"
)

type Artifact struct {
	ID               string            `json:"id,omitempty"`
	Type             ArtifactType      `json:"type,omitempty"`
	URI              string            `json:"uri,omitempty"`
	Meta             map[string]string `json:"meta,omitempty"`
	RawManifest      json.RawMessage   `json:"manifest,omitempty"`
	Hashes           map[string]string `json:"hashes,omitempty"`
	Size             int64             `json:"size,omitempty"`
	LayerURLTemplate string            `json:"layer_url_template,omitempty"`
	CreatedAt        *time.Time        `json:"created_at,omitempty"`

	manifest     *ImageManifest
	manifestOnce sync.Once
}

func (a *Artifact) Manifest() *ImageManifest {
	a.manifestOnce.Do(func() {
		a.manifest = &ImageManifest{}
		json.Unmarshal(a.RawManifest, a.manifest)
	})
	return a.manifest
}

func (a *Artifact) LayerURL(layer *ImageLayer) string {
	if layer != nil && layer.ID != "" && a.Meta != nil {
		// layer_url.{id} overrides the template so a plugin artifact can
		// reuse an existing Flynn OS layer URL without a second blobstore PUT.
		if u := strings.TrimSpace(a.Meta["layer_url."+layer.ID]); u != "" {
			return u
		}
	}
	tmpl, err := uritemplates.Parse(a.LayerURLTemplate)
	if err != nil {
		return ""
	}
	values := map[string]interface{}{"id": layer.ID}
	expanded, _ := tmpl.Expand(values)
	return expanded
}

func (a *Artifact) Blobstore() bool {
	return a.Meta["blobstore"] == "true"
}

// IsSlugrunner reports whether the artifact is a slugrunner stack image.
// Builder records flynn.component as the image id (slugrunner-24), while
// some older releases used the alias "slugrunner".
func (a *Artifact) IsSlugrunner() bool {
	if a == nil || a.Meta == nil {
		return false
	}
	c := a.Meta["flynn.component"]
	return c == "slugrunner" || strings.HasPrefix(c, "slugrunner-")
}

type Formation struct {
	AppID     string                       `json:"app,omitempty"`
	ReleaseID string                       `json:"release,omitempty"`
	Processes map[string]int               `json:"processes,omitempty"`
	Tags      map[string]map[string]string `json:"tags,omitempty"`
	CreatedAt *time.Time                   `json:"created_at,omitempty"`
	UpdatedAt *time.Time                   `json:"updated_at,omitempty"`
}

// Kinds of a TenancyLeftover.
const (
	// TenancyAppOfNoAdmin is an app whose creator (Other) does not administer its account.
	TenancyAppOfNoAdmin = "creator"
	// TenancySharedName is an app that has the name of a service (Subject) of the app
	// Other of another account.
	TenancySharedName = "name"
	// TenancyForeignRoute is a route (Subject) of an app that leads to a service of the
	// app Other of another account.
	TenancyForeignRoute = "route"
	// TenancySharedPort is an add-on of the apps App with an instance port (Subject) that
	// the add-on Other holds, also when both are of one account.
	TenancySharedPort = "port"
)

// TenancyLeftover is one row of GET /cluster/tenancy-leftovers: something that crosses
// the border between two accounts and that a current controller refuses. An older one
// allowed it, or a cluster admin made it. Accounts are handles, if they have one.
type TenancyLeftover struct {
	Kind         string `json:"kind"`
	App          string `json:"app"`
	Account      string `json:"account"`
	Subject      string `json:"subject,omitempty"`
	Other        string `json:"other"`
	OtherAccount string `json:"other_account,omitempty"`
}

// CrossAppRelease kinds.
const (
	// CrossAppKindFormation is a formation with running processes whose
	// release was minted for another app.
	CrossAppKindFormation = "formation"
	// CrossAppKindCurrentRelease is an app whose current release
	// (apps.release_id) was minted for another app.
	CrossAppKindCurrentRelease = "current_release"
)

// CrossAppRelease is one row of GET /cluster/cross-app-releases: an app that
// runs (formation) or serves (current release) a release minted for another
// app. Controllers before CORE-18 let a tenant deploy or scale any release id;
// newer ones refuse it, but rows made earlier stay until cleared.
type CrossAppRelease struct {
	Kind           string         `json:"kind"`
	AppID          string         `json:"app"`
	AppName        string         `json:"app_name"`
	ReleaseID      string         `json:"release"`
	ReleaseAppID   string         `json:"release_app,omitempty"`
	ReleaseAppName string         `json:"release_app_name,omitempty"`
	System         bool           `json:"system,omitempty"`
	Processes      map[string]int `json:"processes,omitempty"`
}

type Job struct {
	// ID is the job's full cluster ID (i.e. hostID-UUID) and can be empty
	// if the job is pending
	ID string `json:"id,omitempty"`

	// UUID is the uuid part of the job's full cluster ID and is the
	// primary key field in the database (so it is always set)
	UUID string `json:"uuid"`

	// HostID is the host ID part of the job's full cluster ID and can be
	// empty if the job is pending
	HostID string `json:"host_id,omitempty"`

	AppID     string `json:"app,omitempty"`
	ReleaseID string `json:"release,omitempty"`
	Type      string `json:"type,omitempty"`
	// Name is the short label (web.4821). UUID remains the primary key.
	Name       string            `json:"name,omitempty"`
	State      JobState          `json:"state,omitempty"`
	Args       []string          `json:"args,omitempty"`
	VolumeIDs  []string          `json:"volumes,omitempty"`
	Meta       map[string]string `json:"meta,omitempty"`
	ExitStatus *int32            `json:"exit_status,omitempty"`
	HostError  *string           `json:"host_error,omitempty"`
	RunAt      *time.Time        `json:"run_at,omitempty"`
	Restarts   *int32            `json:"restarts,omitempty"`
	CreatedAt  *time.Time        `json:"created_at,omitempty"`
	UpdatedAt  *time.Time        `json:"updated_at,omitempty"`

	// LayersAt is when the host last said that the job waits for image layers which it
	// still fetches or unpacks. This time does not count as a start that is stuck. It is
	// nil when the job did not wait, and with a host or a controller from before the field.
	LayersAt *time.Time `json:"layers_at,omitempty"`
}

// BuildRequest is a cluster-key request to enqueue one compile.
// Release env is not a field. Config vars are streamed on stdin by gitreceive.
type BuildRequest struct {
	Type           string             `json:"type"`
	ReleaseID      string             `json:"release"`
	Env            map[string]string  `json:"env,omitempty"`
	Artifact       *Artifact          `json:"artifact"`
	Args           []string           `json:"args,omitempty"`
	Resources      resource.Resources `json:"resources,omitempty"`
	TimeoutSeconds int                `json:"timeout_seconds,omitempty"`
}

// BuildSpec is the private compile payload. It is not stored on the job row.
// The cluster key is the only reader. The token is not stored here.
type BuildSpec struct {
	JobID          string             `json:"job_id,omitempty"`
	AppName        string             `json:"app_name,omitempty"`
	Env            map[string]string  `json:"env,omitempty"`
	Artifact       *Artifact          `json:"artifact,omitempty"`
	Args           []string           `json:"args,omitempty"`
	Resources      resource.Resources `json:"resources,omitempty"`
	TimeoutSeconds int                `json:"timeout_seconds,omitempty"`
}

type JobState string

const (
	JobStatePending JobState = "pending"
	// JobStateBlocked is a job that no host can take now, for example because the host
	// with its volume is down. The scheduler tries again when a host changes.
	JobStateBlocked  JobState = "blocked"
	JobStateStarting JobState = "starting"
	JobStateUp       JobState = "up"
	JobStateStopping JobState = "stopping"
	JobStateDown     JobState = "down"

	// JobStateCrashed and JobStateFailed are no longer valid job states,
	// but we still need to handle them in case they are set by old
	// schedulers still using the legacy code.
	JobStateCrashed JobState = "crashed"
	JobStateFailed  JobState = "failed"
)

type DomainMigration struct {
	ID         string        `json:"id"`
	OldTLSCert *tlscert.Cert `json:"old_tls_cert,omitempty"`
	TLSCert    *tlscert.Cert `json:"tls_cert,omitempty"`
	OldDomain  string        `json:"old_domain"`
	Domain     string        `json:"domain"`
	CreatedAt  *time.Time    `json:"created_at,omitempty"`
	FinishedAt *time.Time    `json:"finished_at,omitempty"`
}

func (e *Job) IsDown() bool {
	return e.State == JobStateDown || e.State == JobStateCrashed || e.State == JobStateFailed
}

type JobEvents map[string]map[JobState]int

func (j JobEvents) Count() int {
	var n int
	for _, procs := range j {
		for _, i := range procs {
			n += i
		}
	}
	return n
}

func (j JobEvents) Equals(other JobEvents) bool {
	for typ, events := range j {
		diff, ok := other[typ]
		if !ok {
			return false
		}
		for state, count := range events {
			if diff[state] != count {
				return false
			}
		}
	}
	return true
}

func JobUpEvents(count int) map[JobState]int {
	return map[JobState]int{JobStateUp: count}
}

func JobDownEvents(count int) map[JobState]int {
	return map[JobState]int{JobStateDown: count}
}

type PartitionType string

const (
	PartitionTypeBackground PartitionType = "background"
	PartitionTypeSystem     PartitionType = "system"
	PartitionTypeUser       PartitionType = "user"
)

// Process type names for one-off jobs created with POST /apps/:id/jobs.
const (
	ProcessTypeRunner     = "runner"     // detached one-off (`flynn run -d`, dashboard Run command)
	ProcessTypeConsole    = "console"    // attached TTY (`flynn run`, dashboard Console)
	ProcessTypeRelease    = "release"    // Procfile release phase (migrations); one-shot per deploy
	ProcessTypePostdeploy = "postdeploy" // flynn-app.json postdeploy; one-shot per deploy
)

type NewJob struct {
	ReleaseID   string             `json:"release,omitempty"`
	ArtifactIDs []string           `json:"artifacts,omitempty"`
	ReleaseEnv  bool               `json:"release_env,omitempty"`
	Args        []string           `json:"args,omitempty"`
	Env         map[string]string  `json:"env,omitempty"`
	Meta        map[string]string  `json:"meta,omitempty"`
	TTY         bool               `json:"tty,omitempty"`
	Columns     int                `json:"tty_columns,omitempty"`
	Lines       int                `json:"tty_lines,omitempty"`
	DisableLog  bool               `json:"disable_log,omitempty"`
	Resources   resource.Resources `json:"resources,omitempty"`
	Data        bool               `json:"data,omitempty"`
	Partition   PartitionType      `json:"partition,omitempty"`
	Profiles    []host.JobProfile  `json:"profiles,omitempty"`
	// Type is the process type name. Empty defaults to runner for detached
	// one-offs and console for attached/TTY jobs.
	Type string `json:"type,omitempty"`

	// MountsFrom is a process type to copy mounts from
	MountsFrom string `json:"mounts_from,omitempty"`

	// IdempotencyKey makes a detached run safe to send again (EDGE-80): a
	// second request for the same app with the same key starts nothing and
	// is answered with the first request's job. The caller picks the key
	// (the deployer uses "deployment:<id>" for the release command). Not
	// allowed on an attached job.
	IdempotencyKey string `json:"idempotency_key,omitempty"`

	// Plugin asks the controller to run a plugin CLI job on this app. The
	// controller picks the release (the caller sets none), so a tenant never
	// reads a system app's release (NEW-44).
	Plugin *PluginJobRequest `json:"plugin,omitempty"`

	// Entrypoint and Cmd are DEPRECATED: use Args instead
	DeprecatedCmd        []string `json:"cmd,omitempty"`
	DeprecatedEntrypoint []string `json:"entrypoint,omitempty"`

	// Artifact is DEPRECATED: use Artifacts instead
	DeprecatedArtifact string `json:"artifact,omitempty"`
}

// PluginJobRequest is a plugin CLI job. Plugin is the plugin app (name or
// id, an app with flynn-plugin=true). Resource is a resource app of that
// plugin attached to the job's app: the job runs in its current release
// (redis-cli, psql, dumps). With no Resource the job runs in the plugin
// app's current release. API asks for a per-job plugin token
// (PluginJobTokenEnv) and the plugin API URL (PluginJobURLEnv) for a task
// that calls the plugin's API; the controller proxies those calls and tells
// the plugin which app and job is calling. Another app's release env is
// never merged into the job unless the caller is a cluster admin.
type PluginJobRequest struct {
	Plugin   string `json:"plugin"`
	Resource string `json:"resource,omitempty"`
	API      bool   `json:"api,omitempty"`
	// Action is the name of the manifest's CLI action this job runs
	// (NEW-97). The controller reads that action's min_image_version in the
	// plugin's stored manifest. A CLI built before that sends none, and the
	// controller compares the argv with the manifest instead.
	Action string `json:"action,omitempty"`
	// MinImageVersion is the action's min_image_version (NEW-54): the
	// controller refuses a Resource job with 412 precondition_failed when
	// the resource's current image records an older plugin image_version,
	// or none. The higher of this and the stored manifest's minimum counts.
	// Zero in both runs on any image.
	MinImageVersion int `json:"min_image_version,omitempty"`
}

// PluginJobTokenEnv carries the per-job plugin token in a plugin API job.
const PluginJobTokenEnv = "FLYNN_PLUGIN_TOKEN"

// PluginJobURLEnv is the plugin API base URL a plugin API job calls: the
// controller's proxy for the job's app.
const PluginJobURLEnv = "FLYNN_PLUGIN_URL"

// PluginJobLeaderURLEnv is the same proxy aimed at the discoverd leader of
// the plugin's API (leader.<plugin>.discoverd), for the calls a plugin only
// serves on its leader (kafka, clickhouse and mongodb maintenance and scale).
const PluginJobLeaderURLEnv = "FLYNN_PLUGIN_LEADER_URL"

// PluginCommand is an account command of a plugin that the plugin's API runs
// for the caller (POST /plugin-api/:plugin/cli, NEW-92): `flynn
// pipeline:create shop` sends create and shop.
type PluginCommand struct {
	Args []string `json:"args"`
}

// PluginCommandResult is what the command printed, and why it failed.
type PluginCommandResult struct {
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}

// NewJobProcessType is the process type stored on a one-off job. An explicit
// Type wins; otherwise attached/TTY jobs are "console" and detached jobs are
// "runner".
func NewJobProcessType(j NewJob, attach bool) string {
	if t := strings.TrimSpace(j.Type); t != "" {
		return t
	}
	if attach || j.TTY {
		return ProcessTypeConsole
	}
	return ProcessTypeRunner
}

const DefaultDeployTimeout = 120 // seconds

// DeployInProgressMessage is returned only if two running deploys race the
// isolate_deploys unique index. New deploys otherwise queue and run in order.
const DeployInProgressMessage = "Cannot create deploy, there is already one in progress for this app."

func IsDeployInProgress(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "already one in progress")
}

type Deployment struct {
	ID              string                       `json:"id,omitempty"`
	AppID           string                       `json:"app,omitempty"`
	OldReleaseID    string                       `json:"old_release,omitempty"`
	NewReleaseID    string                       `json:"new_release,omitempty"`
	Type            ReleaseType                  `json:"type,omitempty"`
	Strategy        string                       `json:"strategy,omitempty"`
	Status          string                       `json:"status,omitempty"`
	Processes       map[string]int               `json:"processes,omitempty"`
	Tags            map[string]map[string]string `json:"tags,omitempty"`
	DeployTimeout   int32                        `json:"deploy_timeout,omitempty"`
	DeployBatchSize *int                         `json:"deploy_batch_size,omitempty"`
	CreatedAt       *time.Time                   `json:"created_at,omitempty"`
	FinishedAt      *time.Time                   `json:"finished_at,omitempty"`
}

type ExpandedDeployment struct {
	ID              string                       `json:"id,omitempty"`
	AppID           string                       `json:"app,omitempty"`
	OldRelease      *Release                     `json:"old_release,omitempty"`
	NewRelease      *Release                     `json:"new_release,omitempty"`
	Type            ReleaseType                  `json:"type,omitempty"`
	Strategy        string                       `json:"strategy,omitempty"`
	Status          string                       `json:"status,omitempty"`
	Processes       map[string]int               `json:"processes,omitempty"`
	Tags            map[string]map[string]string `json:"tags,omitempty"`
	DeployTimeout   int32                        `json:"deploy_timeout,omitempty"`
	DeployBatchSize *int                         `json:"deploy_batch_size,omitempty"`
	CreatedAt       *time.Time                   `json:"created_at,omitempty"`
	FinishedAt      *time.Time                   `json:"finished_at,omitempty"`
}

type DeployID struct {
	ID string
}

type DeploymentEvent struct {
	AppID        string   `json:"app,omitempty"`
	DeploymentID string   `json:"deployment,omitempty"`
	ReleaseID    string   `json:"release,omitempty"`
	Status       string   `json:"status,omitempty"`
	JobType      string   `json:"job_type,omitempty"`
	JobState     JobState `json:"job_state,omitempty"`
	Error        string   `json:"error,omitempty"`
	// Progress is a non-fatal status line (pg_basebackup / WAL catch-up)
	// so flynn-host update can log what a long sirenia wait is doing.
	Progress string `json:"progress,omitempty"`
	// RollingBack marks the event the worker writes before it rolls a
	// failed deploy back (status stays running until the rollback is done
	// and the failed event is written with finished_at, EDGE-75).
	RollingBack bool `json:"rolling_back,omitempty"`
}

func (e *DeploymentEvent) Err() error {
	if e.Error == "" {
		return nil
	}
	return errors.New(e.Error)
}

type Provider struct {
	ID         string     `json:"id,omitempty"`
	URL        string     `json:"url,omitempty"`
	Name       string     `json:"name,omitempty"`
	TenantSafe bool       `json:"tenant_safe,omitempty"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	UpdatedAt  *time.Time `json:"updated_at,omitempty"`
}

type Resource struct {
	ID           string            `json:"id,omitempty"`
	ProviderID   string            `json:"provider,omitempty"`
	ExternalID   string            `json:"external_id,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Apps         []string          `json:"apps,omitempty"`
	OwnerAccount string            `json:"owner_account,omitempty"`
	// OwnerApp is the app the resource was provisioned on. Other apps in the
	// same owner_account may attach it; only this app may delete it.
	OwnerApp  string     `json:"owner_app,omitempty"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// OwnedByApp reports whether app may deprovision this resource. owner_app is
// the provisioning app. If it is empty, the oldest attached app (last in Apps,
// which the controller lists newest-first) is treated as owner so an attached
// copy cannot delete the instance.
func (r *Resource) OwnedByApp(app *App) bool {
	if r == nil || app == nil {
		return false
	}
	owner := strings.TrimSpace(r.OwnerApp)
	if owner == "" && len(r.Apps) > 0 {
		owner = strings.TrimSpace(r.Apps[len(r.Apps)-1])
	}
	if owner == "" {
		return true
	}
	if app.ID != "" && strings.EqualFold(owner, app.ID) {
		return true
	}
	return app.Name != "" && strings.EqualFold(owner, app.Name)
}

type ResourceReq struct {
	ProviderID string   `json:"-"`
	Apps       []string `json:"apps,omitempty"`
	// OwnerAccount is used when Apps is empty. It is user:<id> or org:<id>.
	// Pass org:<id> to own the resource as an organization. Empty means the
	// caller's personal account, not the organization they administer.
	OwnerAccount string           `json:"owner_account,omitempty"`
	Config       *json.RawMessage `json:"config"`
}

// PluginAddon is a non-resource add-on owned by an installed plugin
// (scheduler). The plugin keeps the row; the controller only proxies.
type PluginAddon struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type ValidationError struct {
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

func (v ValidationError) Error() string {
	return fmt.Sprintf("validation error: %s %s", v.Field, v.Message)
}

type NotFoundError struct {
	Resource string `json:"field"`
}

func (n NotFoundError) Error() string {
	return fmt.Sprintf("resource not found: %s", n.Resource)
}

// SSELogChunk is used as a data wrapper for the `GET /apps/:apps_id/log` SSE stream
type SSELogChunk struct {
	Event string          `json:"event,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

type EventType string

const (
	EventTypeApp                     EventType = "app"
	EventTypeAppDeletion             EventType = "app_deletion"
	EventTypeAppRelease              EventType = "app_release"
	EventTypeDeployment              EventType = "deployment"
	EventTypeJob                     EventType = "job"
	EventTypeCrashLoop               EventType = "crash_loop"
	EventTypeScaleRequest            EventType = "scale_request"
	EventTypeScaleRequestCancelation EventType = "scale_request_cancelation"
	EventTypeRelease                 EventType = "release"
	EventTypeReleaseDeletion         EventType = "release_deletion"
	EventTypeArtifact                EventType = "artifact"
	EventTypeProvider                EventType = "provider"
	EventTypeProviderDeletion        EventType = "provider_deletion"
	EventTypeResource                EventType = "resource"
	EventTypeResourceDeletion        EventType = "resource_deletion"
	EventTypeResourceAppDeletion     EventType = "resource_app_deletion"
	EventTypeKey                     EventType = "key"
	EventTypeKeyDeletion             EventType = "key_deletion"
	EventTypeRoute                   EventType = "route"
	EventTypeRouteDeletion           EventType = "route_deletion"
	EventTypeDomainMigration         EventType = "domain_migration"
	EventTypeClusterBackup           EventType = "cluster_backup"
	EventTypeAppGarbageCollection    EventType = "app_garbage_collection"
	EventTypeSink                    EventType = "sink"
	EventTypeSinkDeletion            EventType = "sink_deletion"
	EventTypeVolume                  EventType = "volume"
	EventTypeManagedCertificate      EventType = "managed_certificate"
	EventTypeRuntimeProfile          EventType = "runtime"
	EventTypeRuntimeSettings         EventType = "runtime_settings"
	EventTypeScheduler               EventType = "scheduler"
	EventTypeJobRestart              EventType = "job_restart"

	// EventTypeDeprecatedScale is a deprecated event which is emitted for
	// old clients waiting for formations to be scaled (new clients should
	// create and wait for scale requests)
	EventTypeDeprecatedScale EventType = "scale"
)

// CrashLoopEventRestarts is the consecutive scheduler restart count at which a
// crash_loop event is emitted. First crashes and rolling deploys stay below it.
const CrashLoopEventRestarts int32 = 15

type EventOp string

const (
	EventOpCreate EventOp = "op_create"
	EventOpUpdate EventOp = "op_update"
)

type Event struct {
	ID         int64           `json:"id,omitempty"`
	AppID      string          `json:"app,omitempty"`
	ObjectType EventType       `json:"object_type,omitempty"`
	ObjectID   string          `json:"object_id,omitempty"`
	UniqueID   string          `json:"-"`
	Data       json.RawMessage `json:"data,omitempty"`
	Op         EventOp         `json:"-"`
	CreatedAt  *time.Time      `json:"created_at,omitempty"`
}

// JobRestartReasonMaxAge is the reason for a restart triggered by the cluster
// job restart interval.
const JobRestartReasonMaxAge = "max_age"

// JobRestartEvent is posted by the scheduler when it restarts a running job
// because it exceeded the cluster job restart interval.
type JobRestartEvent struct {
	AppID       string    `json:"app_id"`
	AppName     string    `json:"app_name,omitempty"`
	ProcessType string    `json:"process_type"`
	JobID       string    `json:"job_id"`
	JobUUID     string    `json:"job_uuid,omitempty"`
	Age         string    `json:"age"`
	AgeSeconds  int64     `json:"age_seconds"`
	Interval    string    `json:"interval,omitempty"`
	Reason      string    `json:"reason"`
	RestartedAt time.Time `json:"restarted_at"`
}

// SchedulerEvent is posted by the scheduler plugin when a cron/interval job fires.
type SchedulerEvent struct {
	ID          string    `json:"id"`
	AppID       string    `json:"app_id,omitempty"`
	ScheduleID  string    `json:"schedule_id"`
	Name        string    `json:"name,omitempty"`
	Command     string    `json:"command"`
	ProcessType string    `json:"process_type"`
	Schedule    string    `json:"schedule"`
	JobID       string    `json:"job_id,omitempty"`
	JobUUID     string    `json:"job_uuid,omitempty"`
	Error       string    `json:"error,omitempty"`
	FiredAt     time.Time `json:"fired_at,omitempty"`
}

type ScaleRequest struct {
	ID           string                        `json:"id"`
	AppID        string                        `json:"app"`
	ReleaseID    string                        `json:"release"`
	State        ScaleRequestState             `json:"state"`
	OldProcesses map[string]int                `json:"old_processes,omitempty"`
	NewProcesses *map[string]int               `json:"new_processes,omitempty"`
	OldTags      map[string]map[string]string  `json:"old_tags,omitempty"`
	NewTags      *map[string]map[string]string `json:"new_tags,omitempty"`
	CreatedAt    *time.Time                    `json:"created_at"`
	UpdatedAt    *time.Time                    `json:"updated_at"`
}

type ScaleRequestState string

const (
	ScaleRequestStatePending   ScaleRequestState = "pending"
	ScaleRequestStateCancelled ScaleRequestState = "cancelled"
	ScaleRequestStateComplete  ScaleRequestState = "complete"
)

type DeprecatedScale struct {
	PrevProcesses map[string]int `json:"prev_processes,omitempty"`
	Processes     map[string]int `json:"processes"`
	ReleaseID     string         `json:"release"`
}

type ScaleOptions struct {
	Processes            map[string]int
	Tags                 map[string]map[string]string
	Timeout              *time.Duration
	Stop                 chan struct{}
	NoWait               bool
	ScaleRequestCallback func(*ScaleRequest)
	JobEventCallback     func(*Job) error
}

var DefaultScaleTimeout = 30 * time.Second

type AppRelease struct {
	PrevRelease *Release `json:"prev_release,omitempty"`
	Release     *Release `json:"release"`
}

type AppDeletion struct {
	AppID            string          `json:"app"`
	DeletedRoutes    []*router.Route `json:"deleted_routes"`
	DeletedResources []*Resource     `json:"deleted_resources"`
	DeletedReleases  []*Release      `json:"deleted_releases"`
	// DecommissionedVolumes are the app's volumes the deletion handed to
	// the scheduler to destroy. KeptVolumes stayed because the app had
	// AppMetaKeepVolumes set.
	DecommissionedVolumes []*Volume `json:"decommissioned_volumes,omitempty"`
	KeptVolumes           []*Volume `json:"kept_volumes,omitempty"`
	// SummaryUnknown is set by the client when it saw the app disappear but
	// could not read the app_deletion event (no user may, with a controller
	// from before NEW-249), so the lists above are empty rather than known to be empty.
	SummaryUnknown bool `json:"-"`
}

// AppDeletionRetryError is a deletion attempt that failed while the
// controller keeps retrying it (que retries the app_deletion job). The app
// is still there; `flynn apps:info` shows the latest error.
type AppDeletionRetryError struct {
	Reason string
}

func (e *AppDeletionRetryError) Error() string { return e.Reason }

type AppDeletionEvent struct {
	AppDeletion *AppDeletion `json:"app_deletion"`
	Error       string       `json:"error"`
}

type DomainMigrationEvent struct {
	DomainMigration *DomainMigration `json:"domain_migration"`
	Error           string           `json:"error,omitempty"`
}

const (
	ClusterBackupStatusRunning  string = "running"
	ClusterBackupStatusComplete string = "complete"
	ClusterBackupStatusError    string = "error"
)

type ClusterBackup struct {
	ID          string     `json:"id,omitempty"`
	Status      string     `json:"status"`
	SHA512      string     `json:"sha512,omitempty"`
	Size        int64      `json:"size,omitempty"`
	Error       string     `json:"error,omitempty"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

type ReleaseDeletion struct {
	AppID         string   `json:"app"`
	ReleaseID     string   `json:"release"`
	RemainingApps []string `json:"remaining_apps"`
	DeletedFiles  []string `json:"deleted_files"`
	// KeptFiles is how many files of image layers were stored or reused a short
	// time ago. They stay for an hour, and then go unless they are in use.
	KeptFiles int `json:"kept_files,omitempty"`
	// SummaryUnknown is set by the client when it may not read the
	// release_deletion event, so the lists above are not known to be empty.
	SummaryUnknown bool `json:"-"`
}

type ReleaseDeletionEvent struct {
	ReleaseDeletion *ReleaseDeletion `json:"release_deletion"`
	Error           string           `json:"error"`
}

type JobWatcher interface {
	WaitFor(expected JobEvents, timeout time.Duration, callback func(*Job) error) error
	Close() error
}

type ListEventsOptions struct {
	AppID       string
	ObjectTypes []EventType
	ObjectID    string
	BeforeID    *int64
	SinceID     *int64
	Count       int
}

type StreamEventsOptions struct {
	AppID       string
	ObjectTypes []EventType
	ObjectID    string
	Past        bool
	Count       int

	// EndOnDisconnect ends the stream with an error when its connection
	// drops, instead of resuming. Client side only: a caller that keeps
	// state from a list (the router's routes) lists again after any gap.
	EndOnDisconnect bool
}

type AppGarbageCollection struct {
	AppID           string   `json:"app_id"`
	DeletedReleases []string `json:"deleted_releases"`
}

type AppGarbageCollectionEvent struct {
	AppGarbageCollection *AppGarbageCollection `json:"app_garbage_collection"`
	Error                string                `json:"error"`
}

type ImageManifestType string

const ImageManifestTypeV1 ImageManifestType = "application/vnd.flynn.image.manifest.v1+json"

type ImageManifest struct {
	Type        ImageManifestType           `json:"_type"`
	Meta        map[string]string           `json:"meta,omitempty"`
	Entrypoints map[string]*ImageEntrypoint `json:"entrypoints,omitempty"`
	Rootfs      []*ImageRootfs              `json:"rootfs,omitempty"`

	hashes     map[string]string
	hashesOnce sync.Once
}

func (i *ImageManifest) ID() string {
	return i.Hashes()["sha512_256"]
}

// RawManifest is the canonical JSON of the manifest. It takes a pointer:
// ImageManifest holds a sync.Once, so a value receiver copied the lock on
// every call (go vet copylocks). Only the exported fields are encoded.
func (i *ImageManifest) RawManifest() json.RawMessage {
	data, _ := cjson.Marshal(i)
	return data
}

func (i *ImageManifest) Hashes() map[string]string {
	i.hashesOnce.Do(func() {
		digest := sha512.Sum512_256(i.RawManifest())
		i.hashes = map[string]string{"sha512_256": hex.EncodeToString(digest[:])}
	})
	return i.hashes
}

func (m *ImageManifest) DefaultEntrypoint() *ImageEntrypoint {
	return m.Entrypoints["_default"]
}

type ImageEntrypoint struct {
	Env               map[string]string `json:"env,omitempty"`
	WorkingDir        string            `json:"cwd,omitempty"`
	Args              []string          `json:"args,omitempty"`
	LinuxCapabilities []string          `json:"linux_capabilities,omitempty"`
	Uid               *uint32           `json:"uid,omitempty"`
	Gid               *uint32           `json:"gid,omitempty"`
}

type ImageRootfs struct {
	Platform *ImagePlatform `json:"platform,omitempty"`
	Layers   []*ImageLayer  `json:"layers,omitempty"`
}

// ImagePlatformFor is the platform stamped on an image built for arch.
// An empty arch is this process, so an arm64 builder labels arm64 and an
// amd64 builder labels amd64. aarch64 and x86_64 are the uname names.
func ImagePlatformFor(arch string) *ImagePlatform {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "", "local":
		arch = runtime.GOARCH
	case "aarch64":
		arch = "arm64"
	case "x86_64":
		arch = "amd64"
	default:
		arch = strings.ToLower(strings.TrimSpace(arch))
	}
	return &ImagePlatform{Architecture: arch, OS: "linux"}
}

// DefaultImagePlatform is this build's platform. Callers that need a
// different architecture use ImagePlatformFor.
var DefaultImagePlatform = ImagePlatformFor("")

type ImagePlatform struct {
	Architecture string `json:"architecture,omitempty"`
	OS           string `json:"os,omitempty"`
}

type ImageLayerType string

const ImageLayerTypeSquashfs ImageLayerType = "application/vnd.flynn.image.squashfs.v1"

type ImageLayer struct {
	ID     string            `json:"id,omitempty"`
	Type   ImageLayerType    `json:"type,omitempty"`
	Length int64             `json:"length,omitempty"`
	Hashes map[string]string `json:"hashes,omitempty"`
	Meta   map[string]string `json:"meta,omitempty"`
}

type ImagePullInfo struct {
	Name     string        `json:"name"`
	Type     ImagePullType `json:"type"`
	Artifact *Artifact     `json:"artifact"`
	Layer    *ImageLayer   `json:"layer"`
}

type ImagePullType string

const (
	ImagePullTypeImage ImagePullType = "image"
	ImagePullTypeLayer ImagePullType = "layer"
)

type SinkKind string

const (
	SinkKindSyslog        SinkKind = "syslog"
	SinkKindLogaggregator SinkKind = "logaggregator"
	// SinkKindAppSyslog is a syslog sink that a user of the app made, and no cluster admin. A
	// host trusts nothing in it: see logmux.AppSink. It is a kind of its own because a
	// flynn-host from before it refuses a kind that it does not know, and so does not connect
	// without these checks.
	SinkKindAppSyslog SinkKind = "app_syslog"
)

// MaxAppSinks is how many log sinks the users of one app can make for it.
const MaxAppSinks = 5

const (
	SinkScopeAll    = "all"
	SinkScopeSystem = "system"
	SinkScopeApps   = "apps"
)

type Sink struct {
	ID          string           `json:"id"`
	Kind        SinkKind         `json:"kind"`
	AppID       string           `json:"app_id,omitempty"`
	HostManaged bool             `json:"host_managed,omitempty"`
	Config      *json.RawMessage `json:"config,omitempty"`
	CreatedAt   *time.Time       `json:"created_at,omitempty"`
	UpdatedAt   *time.Time       `json:"updated_at,omitempty"`
	// Unreadable is why Config cannot be decrypted: see UnreadableHeader. It is no deleted sink.
	Unreadable string `json:"unreadable,omitempty"`
	// Dropped is how many lines this host did not send, because they came faster than the target
	// took them. Only a host says it, for a SinkKindAppSyslog.
	Dropped uint64 `json:"dropped,omitempty"`
}

// ParseSinkScope normalizes log/metrics sink scope. Empty means all logs.
func ParseSinkScope(s string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "all":
		return SinkScopeAll, nil
	case "system":
		return SinkScopeSystem, nil
	case "apps", "app":
		return SinkScopeApps, nil
	default:
		return "", fmt.Errorf("invalid sink scope %q (want system, apps, or all)", s)
	}
}

// AcceptSinkLog reports whether a log line should be forwarded. filterAppID
// limits to one app; scope system/apps filters Flynn system jobs vs user apps.
func AcceptSinkLog(scope, filterAppID, jobAppID string, system bool) bool {
	if filterAppID != "" && jobAppID != filterAppID {
		return false
	}
	switch scope {
	case SinkScopeSystem:
		return system
	case SinkScopeApps:
		return !system
	default:
		return true
	}
}

type SyslogFormat string

const (
	SyslogFormatRFC6587         SyslogFormat = "rfc6587"
	SyslogFormatNewline         SyslogFormat = "newline"
	SyslogFormatPrefixedNewline SyslogFormat = "prefixed_newline"
)

type SyslogSinkConfig struct {
	URL            string       `json:"url"`
	Prefix         string       `json:"template,omitempty"`
	UseIDs         bool         `json:"use_ids,omitempty"`
	Insecure       bool         `json:"insecure,omitempty"`
	StructuredData bool         `json:"structured_data,omitempty"`
	Format         SyslogFormat `json:"format,omitempty"`
	Scope          string       `json:"scope,omitempty"`
}

type LogAggregatorSinkConfig struct {
	Addr string `json:"addr"`
}

type LabelFilter []*LabelFilterExpression

type LabelFilterExpressionOp int

var (
	LabelFilterExpressionOpIn        LabelFilterExpressionOp = 0
	LabelFilterExpressionOpNotIn     LabelFilterExpressionOp = 1
	LabelFilterExpressionOpExists    LabelFilterExpressionOp = 2
	LabelFilterExpressionOpNotExists LabelFilterExpressionOp = 3
)

type LabelFilterExpression struct {
	Op     LabelFilterExpressionOp `json:"op"`
	Key    string                  `json:"key"`
	Values []string                `json:"values"`
}

// ManagedCertificateStatus represents the status of a managed certificate
type ManagedCertificateStatus string

const (
	// ManagedCertificateStatusPending indicates the certificate is pending issuance
	ManagedCertificateStatusPending ManagedCertificateStatus = "pending"
	// ManagedCertificateStatusIssued indicates the certificate has been issued
	ManagedCertificateStatusIssued ManagedCertificateStatus = "issued"
	// ManagedCertificateStatusFailed indicates the certificate issuance failed
	ManagedCertificateStatusFailed ManagedCertificateStatus = "failed"
	// ManagedCertificateStatusRenewing indicates the certificate is being renewed
	ManagedCertificateStatusRenewing ManagedCertificateStatus = "renewing"
)

// ManagedCertificateError represents an error that occurred during certificate issuance
type ManagedCertificateError struct {
	Type   string `json:"type,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// ManagedCertificate represents an automatically provisioned TLS certificate (Let's Encrypt)
type ManagedCertificate struct {
	// ID is the unique identifier for this managed certificate
	ID string `json:"id,omitempty"`
	// Domain is the domain for this certificate
	Domain string `json:"domain"`
	// RouteID is the ID of the HTTP route this certificate is for
	RouteID string `json:"route_id,omitempty"`
	// Status is the current issuance status
	Status ManagedCertificateStatus `json:"status"`
	// Cert is the PEM-encoded certificate (once issued)
	Cert string `json:"cert,omitempty"`
	// Key is the PEM-encoded private key (once issued)
	Key string `json:"key,omitempty"`
	// ExpiresAt is when the certificate expires
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// LastError is the last error message if any
	LastError *string `json:"last_error,omitempty"`
	// LastErrorAt is when the last error occurred
	LastErrorAt *time.Time `json:"last_error_at,omitempty"`
	// OrderURL is the URL of the ACME order for this certificate
	OrderURL string `json:"order_url,omitempty"`
	// Errors contains any errors encountered during issuance (deprecated, use LastError)
	Errors []*ManagedCertificateError `json:"errors,omitempty"`
	// Certificate is the current certificate (deprecated, use Cert/Key)
	Certificate *router.Certificate `json:"certificate,omitempty"`
	// CreatedAt is when this managed certificate was created
	CreatedAt *time.Time `json:"created_at,omitempty"`
	// UpdatedAt is when this managed certificate was last updated
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	// Unreadable is why Key cannot be decrypted: see UnreadableHeader.
	Unreadable string `json:"unreadable,omitempty"`
}

// AddError records an issuance error on the managed certificate.
func (m *ManagedCertificate) AddError(errType, detail string) {
	now := time.Now().UTC()
	msg := detail
	if errType != "" {
		msg = errType + ": " + detail
	}
	m.LastError = &msg
	m.LastErrorAt = &now
	m.Errors = append(m.Errors, &ManagedCertificateError{
		Type:   errType,
		Detail: detail,
	})
}

// ACMEConfig represents the global ACME/Let's Encrypt configuration for the cluster
type ACMEConfig struct {
	// Enabled indicates whether ACME/Let's Encrypt is enabled for the cluster
	Enabled bool `json:"enabled"`
	// ContactEmail is the contact email for the ACME account (required for Let's Encrypt)
	ContactEmail string `json:"contact_email,omitempty"`
	// DirectoryURL is the ACME directory URL (defaults to Let's Encrypt production)
	DirectoryURL string `json:"directory_url,omitempty"`
	// TermsOfServiceAgreed indicates whether the ToS have been agreed to
	TermsOfServiceAgreed bool `json:"terms_of_service_agreed,omitempty"`
	// AccountKey is the PEM-encoded ACME account private key
	AccountKey string `json:"account_key,omitempty"`
	// HasAccountKey indicates whether an account key is configured (set by server, AccountKey is stripped for security)
	HasAccountKey bool `json:"has_account_key,omitempty"`
	// CreatedAt is when the ACME configuration was created
	CreatedAt *time.Time `json:"created_at,omitempty"`
	// UpdatedAt is when the ACME configuration was last updated
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// ErrACMENotEnabled is returned when ACME is required but not enabled
var ErrACMENotEnabled = &ValidationError{
	Field:   "acme",
	Message: "ACME/Let's Encrypt is not enabled. Run 'flynn-host letsencrypt:configure --email=<email> --agree-tos' to enable it.",
}

// RuntimeProfile is a named CPU/memory preset managed on the cluster.
type RuntimeProfile struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Memory  int64  `json:"memory"` // bytes
	CPU     int64  `json:"cpu"`    // milliCPU
	Builtin bool   `json:"builtin"`
	// ReserveResources, when true, guarantees this runtime's CPU and memory
	// on the host at schedule time. Off by default: the process still has
	// those values as caps (limits) but shares unused host capacity.
	ReserveResources bool `json:"reserve_resources"`
	// Tags are host placement constraints copied onto jobs that use this
	// runtime. The scheduler matches them against host tags (and
	// flynn-host-ids against host.ID).
	Tags      map[string]string `json:"tags,omitempty"`
	CreatedAt *time.Time        `json:"created_at,omitempty"`
	UpdatedAt *time.Time        `json:"updated_at,omitempty"`
}

// DefaultMaxProcesses is the cluster default for how many jobs a process type may run.
const DefaultMaxProcesses = 10

// DefaultBlobGCKeep is how many previous inactive git slugs / images to retain.
const DefaultBlobGCKeep = 10

// RuntimeSettings is the cluster-wide policy for process resource limits.
// ReserveResources on this struct is unused for scheduling; guarantees are
// per runtime profile (RuntimeProfile.ReserveResources).
type RuntimeSettings struct {
	AllowCustomLimits bool `json:"allow_custom_limits"`
	// MaxProcesses is the per-type formation cap. Nil means unlimited.
	// A nil RuntimeSettings value was never loaded and is the default of
	// 10, not unlimited. Use ProcessCap to tell those apart.
	MaxProcesses     *int   `json:"max_processes"`
	ReserveResources bool   `json:"reserve_resources"`
	BlobGCKeep       int    `json:"blob_gc_keep"`
	BlobGCMaxAge     string `json:"blob_gc_max_age"`
	// MaxRestarts is how many consecutive crashes the scheduler restarts
	// before it leaves an app process stopped. 0 means unlimited.
	MaxRestarts int `json:"max_restarts"`
	// JobRestartInterval is how long a job may run before the scheduler
	// restarts it (one at a time) to release leaked memory. A Go duration
	// such as "24h", or "off" to disable. Empty means DefaultJobRestartInterval.
	JobRestartInterval string `json:"job_restart_interval"`
	// SingleInstanceRestart, when true, lets the periodic job restart also
	// replace the only instance of a user app process type. The old job is
	// stopped before its replacement starts, so this causes brief downtime.
	// Off by default; datastores and system apps are never restarted.
	SingleInstanceRestart bool `json:"single_instance_restart"`
	// AllowUserScale, when false, rejects non-admin scale count changes.
	// Cluster key, plugin jobs, and cluster admins are never blocked.
	// Default true.
	AllowUserScale bool `json:"allow_user_scale"`
	// AllowUserScaleTags, when false, rejects non-admin formation tag
	// changes on scale. Default false: tenants pick a tagged runtime
	// instead of writing host constraints themselves.
	AllowUserScaleTags bool `json:"allow_user_scale_tags"`
	// BuildClusterLimit is how many slugbuilder and dockerbuilder jobs may
	// be pending or running at once. The default is 8. There is no unlimited.
	BuildClusterLimit int `json:"build_cluster_limit,omitempty"`
	// BuildAccountLimit is how many of those one owner_account may hold,
	// across that account's apps. Empty owner_account is one shared bucket.
	// It must be at least 1 and strictly below BuildClusterLimit. The default is 3.
	BuildAccountLimit int        `json:"build_account_limit,omitempty"`
	UpdatedAt         *time.Time `json:"updated_at,omitempty"`
}

// BuildLimits returns the compile caps. A nil settings value and a corrupt
// stored pair both return the defaults, not unlimited.
func (s *RuntimeSettings) BuildLimits() (cluster, account int) {
	if s == nil {
		return DefaultBuildClusterLimit, DefaultBuildAccountLimit
	}
	return NormalizeBuildLimits(s.BuildClusterLimit, s.BuildAccountLimit)
}

// DefaultJobRestartInterval is the cluster default age at which running jobs
// are restarted.
const DefaultJobRestartInterval = "24h"

// JobRestartIntervalOff is the canonical stored value for "never restart".
const JobRestartIntervalOff = "off"

// MinJobRestartInterval is the shortest interval accepted, so a typo cannot
// make the scheduler restart the whole cluster in a tight loop.
const MinJobRestartInterval = time.Hour

// ParseJobRestartInterval validates a job restart interval and returns the
// canonical string to store plus its duration. "" selects the default;
// "0", "off", "disabled", "none" and "false" disable restarts (duration 0).
func ParseJobRestartInterval(v string) (string, time.Duration, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "":
		v = DefaultJobRestartInterval
	case "0", "off", "disabled", "disable", "none", "false":
		return JobRestartIntervalOff, 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return "", 0, fmt.Errorf("must be a Go duration such as 24h, or off")
	}
	if d == 0 {
		return JobRestartIntervalOff, 0, nil
	}
	if d < MinJobRestartInterval {
		return "", 0, fmt.Errorf("must be at least %s, or off", MinJobRestartInterval)
	}
	return v, d, nil
}

// JobRestartIntervalDuration is the age after which running jobs are
// restarted. Zero means disabled. Empty or invalid values fall back to the
// default so a bad row can never silently turn restarts off.
func (s *RuntimeSettings) JobRestartIntervalDuration() time.Duration {
	if s == nil {
		return mustJobRestartDefault()
	}
	_, d, err := ParseJobRestartInterval(s.JobRestartInterval)
	if err != nil {
		return mustJobRestartDefault()
	}
	return d
}

func mustJobRestartDefault() time.Duration {
	d, _ := time.ParseDuration(DefaultJobRestartInterval)
	return d
}

// ProcessCap is the per-type formation cap.
// A nil receiver is the default of 10. A loaded value with a nil
// MaxProcesses is unlimited. A stored number below 1 is corrupt and falls
// back to the default; it is not unlimited.
func (s *RuntimeSettings) ProcessCap() (n int, unlimited bool) {
	if s == nil {
		return DefaultMaxProcesses, false
	}
	if s.MaxProcesses == nil {
		return 0, true
	}
	if *s.MaxProcesses < 1 {
		return DefaultMaxProcesses, false
	}
	return *s.MaxProcesses, false
}

// MaxProcessesOrDefault returns the numeric cap. Unlimited is not a number;
// callers that must honor a cleared cap use ProcessCap.
func (s *RuntimeSettings) MaxProcessesOrDefault() int {
	n, unlimited := s.ProcessCap()
	if unlimited {
		return 0
	}
	return n
}

// BlobGCKeepOrDefault is previous blobs to keep; 0 is a valid "keep none".
func (s *RuntimeSettings) BlobGCKeepOrDefault() int {
	if s == nil || s.BlobGCKeep < 0 {
		return DefaultBlobGCKeep
	}
	return s.BlobGCKeep
}

// Copy returns a value copy. A nil receiver yields defaults that match a
// fresh cluster (user scale on, user scale tags off).
func (s *RuntimeSettings) Copy() RuntimeSettings {
	if s == nil {
		n := DefaultMaxProcesses
		return RuntimeSettings{
			MaxProcesses:      &n,
			BlobGCKeep:        DefaultBlobGCKeep,
			AllowUserScale:    true,
			BuildClusterLimit: DefaultBuildClusterLimit,
			BuildAccountLimit: DefaultBuildAccountLimit,
		}
	}
	out := *s
	if s.MaxProcesses != nil {
		n := *s.MaxProcesses
		out.MaxProcesses = &n
	}
	return out
}

// GitHubAppConfig is the cluster-wide GitHub App used for Heroku-style deploys.
type GitHubAppConfig struct {
	AppID            int64      `json:"app_id"`
	Slug             string     `json:"slug,omitempty"`
	PrivateKey       string     `json:"private_key,omitempty"`
	WebhookSecret    string     `json:"webhook_secret,omitempty"`
	ClientID         string     `json:"client_id,omitempty"`
	ClientSecret     string     `json:"client_secret,omitempty"`
	APIURL           string     `json:"api_url,omitempty"`
	HasPrivateKey    bool       `json:"has_private_key,omitempty"`
	HasWebhookSecret bool       `json:"has_webhook_secret,omitempty"`
	Configured       bool       `json:"configured"`
	InstallURL       string     `json:"install_url,omitempty"`
	WebhookURL       string     `json:"webhook_url,omitempty"`
	GitWebhookURL    string     `json:"git_webhook_url,omitempty"`
	CreatedAt        *time.Time `json:"created_at,omitempty"`
	UpdatedAt        *time.Time `json:"updated_at,omitempty"`
	// ClearCredentials, on PUT /github/app, removes the stored private key,
	// webhook secret and client secret that the request leaves blank. Without
	// it a blank field keeps the stored value (so a form can resend the config
	// without the secrets). Never stored or returned.
	ClearCredentials bool `json:"clear_credentials,omitempty"`
}

// GitHubRepoConnection links a Flynn app to a GitHub repository.
type GitHubRepoConnection struct {
	ID             string     `json:"id,omitempty"`
	AppID          string     `json:"app_id,omitempty"`
	InstallationID int64      `json:"installation_id"`
	AccountLogin   string     `json:"account_login,omitempty"`
	Owner          string     `json:"owner"`
	Repo           string     `json:"repo"`
	FullName       string     `json:"full_name,omitempty"`
	Branch         string     `json:"branch"`
	AutoDeploy     bool       `json:"auto_deploy"`
	WaitForChecks  bool       `json:"wait_for_checks"`
	PendingSHA     string     `json:"pending_sha,omitempty"`
	LastDeploySHA  string     `json:"last_deploy_sha,omitempty"`
	LastDeployAt   *time.Time `json:"last_deploy_at,omitempty"`
	CreatedAt      *time.Time `json:"created_at,omitempty"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
}

// GitHubDeployRequest is a manual deploy of the connected GitHub repo.
type GitHubDeployRequest struct {
	Branch        string `json:"branch,omitempty"`
	SHA           string `json:"sha,omitempty"`
	WaitForChecks *bool  `json:"wait_for_checks,omitempty"`
}

// GitHubDeploy is the taffy job Flynn started for a GitHub deploy.
type GitHubDeploy struct {
	AppID    string `json:"app_id"`
	JobID    string `json:"job_id,omitempty"`
	Owner    string `json:"owner"`
	Repo     string `json:"repo"`
	Branch   string `json:"branch"`
	SHA      string `json:"sha"`
	Waiting  bool   `json:"waiting,omitempty"`
	CloneURL string `json:"clone_url,omitempty"`
}

// GitHubInstallation is a GitHub account that installed the cluster app.
type GitHubInstallation struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type,omitempty"`
}

// GitHubRepo is a repository the installation can access.
type GitHubRepo struct {
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch,omitempty"`
	Private       bool   `json:"private,omitempty"`
}
