// Package tenantbackup is the scheduled tenant backup core the datastore
// plugins (postgres, mongodb, kafka, clickhouse) used to copy into their own
// repos (REF-BACKUP), and redis and mysql use too (NEW-106): the daily
// schedule with its per-resource phase and failure backoff, the per-host
// admission cap, the blobstore object keys, RunBackup/RunRestore over the
// controller catalog (/tenant-backups) and retention. What differs between engines is the Policy (which names are
// backup segments) and the DumpClient (how one segment is dumped and
// restored). Plugins pin Flynn and import it; pkg/plugincheck fails a
// plugin's unit tests when a copy comes back.
package tenantbackup

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/randy-girard/flynn/pkg/random"
)

const (
	// Interval is the steady gap between successful dumps of one resource.
	Interval = 24 * time.Hour
	// Grace is how long past Interval a success still counts. A miss is
	// strictly older than Interval+Grace.
	Grace = time.Hour
	// Keep is how many successful timestamps one resource retains.
	Keep = 7
	// HostCap is how many dumps may run at once on one host.
	HostCap = 1
	// Tick is how often the leader looks for due resources. There is no cron.
	Tick = time.Minute
	// RunningStale is how long a running attempt may go without a heartbeat
	// before another attempt may take the lock.
	RunningStale = 2 * time.Minute
	// HeartbeatEvery is how often a live dump refreshes that lock.
	HeartbeatEvery = 30 * time.Second
	// RetryMin and RetryMax bound the wait after a failed attempt.
	RetryMin = 5 * time.Minute
	RetryMax = 6 * time.Hour
)

var (
	ErrBusy      = errors.New("a backup or restore is already running for this database")
	ErrBackend   = errors.New("backups are unavailable while the cluster blobstore is not object storage; an administrator has to configure object storage")
	ErrNotListed = errors.New("that timestamp is not a backup of this database")
	ErrFollower  = errors.New("backups run on the primary")
	ErrLock      = errors.New("backup lock lost")
)

// Policy is what differs between engines: which names a dump may store as
// an object key segment.
type Policy interface {
	// ValidName reports whether name may be an object key segment.
	ValidName(name string) error
	// IgnoreName drops a system name (a catalog, templates, internal topics)
	// without reporting it as skipped.
	IgnoreName(name string) bool
}

// PolicyFuncs adapts two functions to a Policy. A nil Ignore ignores nothing.
type PolicyFuncs struct {
	Valid  func(string) error
	Ignore func(string) bool
}

func (p PolicyFuncs) ValidName(name string) error {
	if p.Valid == nil {
		return fmt.Errorf("backup name policy is not configured")
	}
	return p.Valid(name)
}

func (p PolicyFuncs) IgnoreName(name string) bool {
	return p.Ignore != nil && p.Ignore(name)
}

// ValidCatalogName is the controller's rule for the name of a database in the
// backup catalog. The name is also a segment of the backup's object key. A
// name an engine reserves is for that engine's Policy to refuse.
func ValidCatalogName(name string) error {
	if len(name) > 128 {
		return fmt.Errorf("database name is longer than 128 characters")
	}
	return IdentPolicy{Hyphen: true}.ValidName(name)
}

// IdentPolicy accepts identifiers: ASCII letters, digits and underscores
// (and hyphens when Hyphen is set), not starting with a digit or a hyphen.
// Reserved names (case-insensitive) and names with a reserved prefix are
// system names: they are ignored by FilterNames and refused as segments.
type IdentPolicy struct {
	Hyphen           bool
	Reserved         []string
	ReservedPrefixes []string
}

func (p IdentPolicy) ValidName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("database name is required")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' || p.Hyphen && c == '-' {
			continue
		}
		if p.Hyphen {
			return fmt.Errorf("database name must be letters, digits, underscores, and hyphens")
		}
		return fmt.Errorf("database name must be letters, digits, and underscores")
	}
	if name[0] >= '0' && name[0] <= '9' || name[0] == '-' {
		if p.Hyphen {
			return fmt.Errorf("database name cannot start with a digit or a hyphen")
		}
		return fmt.Errorf("database name cannot start with a digit")
	}
	if p.IgnoreName(name) {
		return fmt.Errorf("%s is a reserved name", name)
	}
	return nil
}

func (p IdentPolicy) IgnoreName(name string) bool {
	name = strings.TrimSpace(name)
	for _, r := range p.Reserved {
		if strings.EqualFold(name, r) {
			return true
		}
	}
	for _, pre := range p.ReservedPrefixes {
		if strings.HasPrefix(name, pre) {
			return true
		}
	}
	return false
}

// Destination is the blobstore the cluster already uses. Secrets are not
// copied onto it.
type Destination struct {
	Backend   string `json:"backend"`
	Bucket    string `json:"bucket,omitempty"`
	Container string `json:"container,omitempty"`
	Region    string `json:"region,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
	Allowed   bool   `json:"allowed"`
}

// Target is one primary. ResourceID is the controller resource id. ConnURL
// is used only inside this process. It is not a job argument.
type Target struct {
	ResourceID   string
	OwnerAccount string
	App          string
	Role         string
	HostID       string
	ConnURL      string
	// Siblings are the IDs of the other resources that the same instance
	// serves (after a promote). A restore locks them too.
	Siblings []string
}

// Status is the latest attempt for one resource. LastSuccessAt stays put
// when a later attempt fails.
type Status struct {
	ResourceID           string    `json:"resource_id"`
	AttemptState         string    `json:"attempt_state,omitempty"`
	AttemptStartedAt     time.Time `json:"attempt_started_at,omitempty"`
	AttemptFinishedAt    time.Time `json:"attempt_finished_at,omitempty"`
	AttemptError         string    `json:"attempt_error,omitempty"`
	AttemptTimestamp     string    `json:"attempt_timestamp,omitempty"`
	HeartbeatAt          time.Time `json:"heartbeat_at,omitempty"`
	LastSuccessAt        time.Time `json:"last_success_at,omitempty"`
	LastSuccessTimestamp string    `json:"last_success_timestamp,omitempty"`
	// RestoreHeartbeatAt is set while a restore holds the lock.
	RestoreHeartbeatAt time.Time `json:"restore_heartbeat_at,omitempty"`
	// Owners are the accounts that backups began under. An attempt that never
	// finished can have objects under their keys, which no catalog row tells.
	// It is not for the app's users.
	Owners []string `json:"-"`
	// Provider, OwnerAccount and ResourceDeletedAt describe the resource.
	// Only the status list has them, and only from a controller that sends
	// them. They are for the Scheduler, not for the app's users.
	Provider          string    `json:"-"`
	OwnerAccount      string    `json:"-"`
	ResourceDeletedAt time.Time `json:"-"`
}

// Dump is one catalogued timestamp, with the segments (databases) in it.
type Dump struct {
	Timestamp string   `json:"timestamp"`
	Databases []string `json:"databases"`
	// Notes say what the backup does not have.
	Notes []string `json:"notes,omitempty"`
	// Owner is the account the objects were stored under. A transfer moves
	// the resource, not its objects. Nil from a controller that does not
	// record it. It is not for the app's users, who get this as JSON.
	Owner *string `json:"-"`
}

// Result is a finished successful dump.
type Result struct {
	Timestamp      string
	Databases      []string
	Skipped        []string
	RetentionError error
}

// BlobStore is the platform blobstore. Keys come from ObjectKey.
type BlobStore interface {
	Put(ctx context.Context, key string, body io.Reader) error
	Head(ctx context.Context, key string) (int64, error)
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	// List returns the keys directly under dir. One that has keys of its
	// own ends in "/".
	List(ctx context.Context, dir string) ([]string, error)
}

// StatusStore is the controller catalog. Dump bytes are not stored here.
type StatusStore interface {
	// Begin takes the lock for a new attempt. owner is the account in the keys
	// of the objects.
	Begin(resourceID, timestamp, owner string, now time.Time) (Status, bool, error)
	Heartbeat(resourceID, timestamp string, now time.Time) error
	// Finish ends the running attempt. owner is the account in the keys of
	// the objects.
	Finish(resourceID, timestamp, state, errMsg string, databases []string, owner string, now time.Time) error
	Fail(resourceID, errMsg string, now time.Time) error
	Get(resourceID string) (Status, error)
	ListDumps(resourceID string) ([]Dump, error)
	DeleteDump(resourceID, timestamp string) error
	// Forget drops the status row of a deleted resource that has no dumps
	// left and that no backup or restore holds.
	Forget(resourceID string) error
	// BeginRestore takes the restore lock for token, unless a running
	// backup or another restore holds the resource. It leaves the record
	// of the last attempt alone, but a backup that stopped answering has
	// failed.
	BeginRestore(resourceID, token string, now time.Time) (bool, error)
	HeartbeatRestore(resourceID, token string, now time.Time) error
	EndRestore(resourceID, token string) error
}

// NoteStore is a StatusStore that keeps Dump.Notes. Succeed is Finish for a backup that
// succeeded.
type NoteStore interface {
	Succeed(resourceID, timestamp string, databases, notes []string, owner string, now time.Time) error
}

// DumpClient dumps and restores one segment. Implementations must not put a
// password on a process argument list.
type DumpClient interface {
	ListDatabases(ctx context.Context, connURL string) ([]string, error)
	DumpDatabase(ctx context.Context, connURL, database string, w io.Writer) error
	RestoreDatabase(ctx context.Context, connURL, database string, r io.Reader) error
}

// DumpChecker is a DumpClient that can say whether a dump is whole. RunRestore gives it
// each dump of the backup before it replaces the first database. It reads every object
// twice then. CheckDump must not keep the dump in memory.
type DumpChecker interface {
	CheckDump(ctx context.Context, database string, r io.Reader) error
}

// Input is one backup or restore, or the refusal to start one.
type Input struct {
	Target      Target
	Now         time.Time
	Destination Destination
	Policy      Policy
	Blobs       BlobStore
	Status      StatusStore
	Dump        DumpClient
	// Prepare, when set, runs after the lock is taken and before anything
	// is listed or dumped (a snapshot, credentials). Its error is recorded
	// as a failed attempt, so the schedule backs off instead of retrying it
	// on every tick.
	Prepare func(ctx context.Context) error
	// Notes, when set, is read after the last dump: what the backup does not
	// have. The catalog keeps it with the backup, for a user who reads the list
	// later (DATA-119).
	Notes func() []string
}

// What the catalog takes. A name in a note can be long, and a resource can have many
// databases.
const (
	MaxNotes     = 100
	MaxNoteBytes = 4 << 10
)

// notes is what of Notes fits into the catalog.
func (in Input) notes() []string {
	var out []string
	all := in.Notes()
	for i, note := range all {
		if i == MaxNotes-1 && len(all) > MaxNotes {
			return append(out, fmt.Sprintf("%d more notes are in the log of the plugin.", len(all)-i))
		}
		note = strings.ToValidUTF8(strings.ReplaceAll(note, "\x00", ""), "")
		if len(note) > MaxNoteBytes {
			note = strings.ToValidUTF8(note[:MaxNoteBytes-len("…")], "") + "…"
		}
		out = append(out, note)
	}
	return out
}

// Candidate is one resource the scheduler may admit.
type Candidate struct {
	ResourceID string
	HostID     string
	Due        bool
	Running    bool
}

// Miss is true when there is no success, or the last success is strictly
// older than 24h plus grace. Tenancy does not change this.
func Miss(lastSuccess, now time.Time) bool {
	if lastSuccess.IsZero() {
		return true
	}
	return now.UTC().Sub(lastSuccess.UTC()) > Interval+Grace
}

// Due is true for a first dump, for the daily phase slot, and for a catch-up
// once the last success is older than 24h plus grace. The slot is the first
// phase boundary at or after last+24h-grace, so a dump that finished up to
// one grace period late still has its next run due on the next day's slot
// and the phase holds instead of sliding into catch-up.
func Due(lastSuccess, now time.Time, resourceID string) bool {
	now = now.UTC()
	if lastSuccess.IsZero() {
		return true
	}
	last := lastSuccess.UTC()
	if now.Sub(last) > Interval+Grace {
		return true
	}
	slot := NextSlot(last.Add(Interval-Grace), resourceID)
	return !now.Before(slot)
}

// Phase is hash(resource id) mod 24h. Resources do not share midnight.
func Phase(resourceID string) time.Duration {
	h := fnv.New64a()
	_, _ = h.Write([]byte(resourceID))
	return time.Duration(h.Sum64() % uint64(Interval))
}

// NextSlot is the next phase boundary at or after earliest.
func NextSlot(earliest time.Time, resourceID string) time.Time {
	earliest = earliest.UTC()
	phase := Phase(resourceID)
	epoch := time.Unix(0, 0).UTC()
	delta := earliest.Sub(epoch) - phase
	var n int64
	if delta > 0 {
		n = int64(delta / Interval)
		if delta%Interval != 0 {
			n++
		}
	}
	slot := epoch.Add(phase + time.Duration(n)*Interval)
	if slot.Before(earliest) {
		slot = slot.Add(Interval)
	}
	return slot
}

// Timestamp is the object path segment for t. It sorts in time order.
func Timestamp(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}
	return t.UTC().Format("20060102T150405Z")
}

// ParseTimestamp accepts only the form Timestamp writes.
func ParseTimestamp(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	t, err := time.Parse("20060102T150405Z", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid backup timestamp")
	}
	if t.UTC().Format("20060102T150405Z") != s {
		return time.Time{}, fmt.Errorf("invalid backup timestamp")
	}
	return t.UTC(), nil
}

// OwnerSegment is the first path segment under backups/. An empty
// owner_account is cluster, the same shared bucket the rest of the
// controller uses for an unset owner.
func OwnerSegment(owner string) (string, error) {
	return segment(owner, "cluster")
}

func segment(raw, emptyLabel string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = emptyLabel
	}
	if s == "" || strings.Contains(s, "/") || strings.Contains(s, "\\") || strings.Contains(s, "..") || s == "." {
		return "", fmt.Errorf("invalid backup path segment")
	}
	return s, nil
}

// ObjectKey is backups/<owner>/<resource UUID>/<timestamp>/<name>. Each
// object is one segment. Two resources do not share one. name must pass the
// policy and is never a path.
func ObjectKey(p Policy, owner, resourceID, timestamp, name string) (string, error) {
	if p == nil {
		return "", fmt.Errorf("backup name policy is not configured")
	}
	ownerSeg, err := OwnerSegment(owner)
	if err != nil {
		return "", err
	}
	resSeg, err := segment(resourceID, "")
	if err != nil {
		return "", err
	}
	if _, err := ParseTimestamp(timestamp); err != nil {
		return "", err
	}
	if err := p.ValidName(name); err != nil {
		return "", err
	}
	if _, err := segment(name, ""); err != nil {
		return "", err
	}
	return "backups/" + ownerSeg + "/" + resSeg + "/" + timestamp + "/" + name, nil
}

// FilterNames drops names the policy ignores. A name the policy does not
// accept is returned in skipped so one odd name does not abort the dump of
// the rest.
func FilterNames(p Policy, names []string) ([]string, []string) {
	seen := map[string]bool{}
	var out, skipped []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if p != nil && p.IgnoreName(n) {
			continue
		}
		if p == nil || p.ValidName(n) != nil || ValidCatalogName(n) != nil {
			if !seen[n] {
				seen[n] = true
				skipped = append(skipped, n)
			}
			continue
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	sort.Strings(skipped)
	return out, skipped
}

// RetryDelay is how long to wait after a failed attempt. It is the time the
// resource has been failing, clamped to [RetryMin, RetryMax], so each retry
// waits about twice as long as the one before. Failing starts when the
// success window opened, or at created when nothing ever succeeded.
func RetryDelay(st Status, created time.Time) time.Duration {
	since := created
	if !st.LastSuccessAt.IsZero() {
		since = st.LastSuccessAt.Add(Interval - Grace)
	}
	if since.IsZero() || st.AttemptFinishedAt.IsZero() {
		return RetryMin
	}
	gap := st.AttemptFinishedAt.Sub(since)
	if gap < RetryMin {
		return RetryMin
	}
	if gap > RetryMax {
		return RetryMax
	}
	return gap
}

// DueFor is Due plus backoff after a failed attempt, measured from
// AttemptFinishedAt. A failure older than the last success, or any attempt
// that did not fail, does not delay the next dump.
func DueFor(st Status, now time.Time, resourceID string, created time.Time) bool {
	if !Due(st.LastSuccessAt, now, resourceID) {
		return false
	}
	if st.AttemptState != "failed" || st.AttemptFinishedAt.IsZero() {
		return true
	}
	if !st.LastSuccessAt.IsZero() && !st.AttemptFinishedAt.After(st.LastSuccessAt) {
		return true
	}
	return !now.UTC().Before(st.AttemptFinishedAt.UTC().Add(RetryDelay(st, created)))
}

// DumpBackendAllowed is false for an empty default, the name postgres, or a
// parsed type that is missing or postgres. Tenancy is not the switch.
func DumpBackendAllowed(defaultName, backendType string) bool {
	name := strings.TrimSpace(defaultName)
	typ := strings.TrimSpace(backendType)
	if name == "" || strings.EqualFold(name, "postgres") {
		return false
	}
	if typ == "" || strings.EqualFold(typ, "postgres") {
		return false
	}
	return true
}

// DestinationFromEnv reads DEFAULT_BACKEND and that backend's non-secret
// fields. A postgres or unset default is not allowed, in either tenancy mode.
func DestinationFromEnv(env map[string]string) Destination {
	name := strings.TrimSpace(env["DEFAULT_BACKEND"])
	if name == "" {
		name = "postgres"
	}
	info := parseBackendTokens(env["BACKEND_"+strings.ToUpper(name)])
	typ := strings.TrimSpace(info["backend"])
	if strings.EqualFold(name, "postgres") {
		typ = "postgres"
	}
	dest := Destination{
		Backend: typ,
		Allowed: DumpBackendAllowed(name, typ),
	}
	if !dest.Allowed {
		if dest.Backend == "" {
			dest.Backend = "postgres"
		}
		return dest
	}
	dest.Bucket = info["bucket"]
	dest.Container = info["container"]
	dest.Region = info["region"]
	dest.Endpoint = publicEndpoint(info["endpoint"])
	return dest
}

func parseBackendTokens(raw string) map[string]string {
	out := map[string]string{}
	for _, token := range strings.Fields(raw) {
		kv := strings.SplitN(token, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		switch k {
		case "secret_access_key", "account_key", "key", "access_key_id":
			continue
		}
		out[k] = kv[1]
	}
	return out
}

func publicEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	u.User = nil
	return u.String()
}

// TimestampsToDelete returns timestamps past the newest keep, plus any
// timestamp that is not in the compact UTC form.
func TimestampsToDelete(stamps []string, keep int) []string {
	if keep < 0 {
		keep = 0
	}
	type item struct {
		raw string
		at  time.Time
	}
	var ok []item
	var drop []string
	seen := map[string]bool{}
	for _, s := range stamps {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		t, err := ParseTimestamp(s)
		if err != nil {
			drop = append(drop, s)
			continue
		}
		ok = append(ok, item{raw: s, at: t})
	}
	sort.Slice(ok, func(i, j int) bool {
		if ok[i].at.Equal(ok[j].at) {
			return ok[i].raw > ok[j].raw
		}
		return ok[i].at.After(ok[j].at)
	})
	if len(ok) > keep {
		for _, it := range ok[keep:] {
			drop = append(drop, it.raw)
		}
	}
	return drop
}

// Admit returns due resource ids, at most cap per host, in resource id
// order. A running attempt on a host uses one of the slots.
func Admit(in []Candidate, cap int) []string {
	if cap < 1 {
		cap = 1
	}
	running := map[string]int{}
	var due []Candidate
	for _, c := range in {
		if c.Running {
			running[c.HostID]++
		}
		if c.Due && !c.Running && c.ResourceID != "" {
			due = append(due, c)
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].ResourceID < due[j].ResourceID })
	admitted := map[string]int{}
	var out []string
	for _, c := range due {
		if running[c.HostID]+admitted[c.HostID] >= cap {
			continue
		}
		admitted[c.HostID]++
		out = append(out, c.ResourceID)
	}
	return out
}

// PrimaryRole reports whether a stored role is a backup source. Followers
// and deposed primaries are not.
func PrimaryRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "follower", "deposed":
		return false
	default:
		return true
	}
}

// RedactSecret removes secret from msg. An empty secret leaves msg as it is.
func RedactSecret(msg, secret string) string {
	if secret == "" || msg == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[redacted]")
}

// ListedTimestamp reports whether timestamp is one of the catalog dumps.
func ListedTimestamp(dumps []Dump, timestamp string) bool {
	timestamp = strings.TrimSpace(timestamp)
	if timestamp == "" {
		return false
	}
	for _, d := range dumps {
		if d.Timestamp == timestamp && len(d.Databases) > 0 {
			return true
		}
	}
	return false
}

// RunningFresh reports whether a running attempt still holds the lock.
func RunningFresh(st Status, now time.Time) bool {
	if st.AttemptState != "running" {
		return false
	}
	if st.HeartbeatAt.IsZero() {
		return false
	}
	return now.UTC().Sub(st.HeartbeatAt.UTC()) <= RunningStale
}

// RestoringFresh reports whether a restore still holds the lock.
func RestoringFresh(st Status, now time.Time) bool {
	return !st.RestoreHeartbeatAt.IsZero() && now.UTC().Sub(st.RestoreHeartbeatAt.UTC()) <= RunningStale
}

func (in Input) now() time.Time {
	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return now
}

// RunBackup dumps every segment of a primary into the blobstore and records
// the timestamp. A postgres blobstore records a failure and does not Put. A
// partial timestamp is deleted and is not catalogued.
func RunBackup(ctx context.Context, in Input) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !PrimaryRole(in.Target.Role) {
		return Result{}, ErrFollower
	}
	if in.Status == nil || in.Dump == nil || in.Policy == nil {
		return Result{}, fmt.Errorf("backup is not configured")
	}
	now := in.now()
	if !in.Destination.Allowed {
		_ = in.Status.Fail(in.Target.ResourceID, ErrBackend.Error(), now)
		return Result{}, ErrBackend
	}
	if in.Blobs == nil {
		return Result{}, fmt.Errorf("backup is not configured")
	}
	ts := Timestamp(now)
	asked := time.Now()
	last, started, err := in.Status.Begin(in.Target.ResourceID, ts, in.Target.OwnerAccount, now)
	if err != nil {
		return Result{}, err
	}
	if !started {
		return Result{}, ErrBusy
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go beatUntil(ctx, heartbeatEvery, lockLease, asked, cancel, in.Status, in.Target.ResourceID, ts)
	if in.Prepare != nil {
		if err := in.Prepare(ctx); err != nil {
			return failBackup(in, ts, nil, err)
		}
	}
	names, err := in.Dump.ListDatabases(ctx, in.Target.ConnURL)
	if err != nil {
		return failBackup(in, ts, nil, err)
	}
	names, skipped := FilterNames(in.Policy, names)
	if len(names) == 0 {
		return failBackup(in, ts, nil, fmt.Errorf("no databases to back up"))
	}
	var written []string
	for _, db := range names {
		if ctx.Err() != nil {
			return failBackup(in, ts, written, context.Cause(ctx))
		}
		key, err := ObjectKey(in.Policy, in.Target.OwnerAccount, in.Target.ResourceID, ts, db)
		if err != nil {
			return failBackup(in, ts, written, err)
		}
		if err := putDatabase(ctx, in, key, db); err != nil {
			if ctx.Err() != nil {
				err = context.Cause(ctx)
			}
			return failBackup(in, ts, append(written, key), err)
		}
		size, err := in.Blobs.Head(ctx, key)
		if err != nil {
			return failBackup(in, ts, append(written, key), err)
		}
		if size <= 0 {
			return failBackup(in, ts, append(written, key), fmt.Errorf("backup object %s is empty", db))
		}
		written = append(written, key)
	}
	// Old backups are deleted before Finish gives the lock up: a restore must
	// not start on one, and what the catalog does not name is of no running
	// attempt. Only the holder of the lock may do it. Its failure does not
	// fail the backup.
	retentionErr := in.Status.Heartbeat(in.Target.ResourceID, ts, time.Now().UTC())
	if errors.Is(retentionErr, ErrLock) {
		return failBackup(in, ts, written, ErrLock)
	}
	if retentionErr == nil {
		retentionErr = deleteOld(ctx, in, ts, last)
	}
	if store, ok := in.Status.(NoteStore); ok && in.Notes != nil {
		err = store.Succeed(in.Target.ResourceID, ts, names, in.notes(), in.Target.OwnerAccount, now)
	} else {
		err = in.Status.Finish(in.Target.ResourceID, ts, "succeeded", "", names, in.Target.OwnerAccount, now)
	}
	if errors.Is(err, ErrLock) {
		return failBackup(in, ts, written, err)
	}
	if err != nil {
		// The controller may have catalogued the backup before the answer was
		// lost, so its objects stay. If it did not, the next backup deletes
		// them.
		return failBackup(in, ts, nil, fmt.Errorf("record the backup: %w", err))
	}
	return Result{Timestamp: ts, Databases: names, Skipped: skipped, RetentionError: retentionErr}, nil
}

// heartbeatEvery is HeartbeatEvery, shorter in tests. lockLease is how long
// a backup goes on after the last heartbeat that worked: another may take
// the lock after RunningStale.
var heartbeatEvery, lockLease = HeartbeatEvery, RunningStale - HeartbeatEvery

// beatUntil keeps the backup lock until ctx ends. It cancels the backup when
// another one has the lock, and before another one may take it: lease after
// the start of the last heartbeat that worked, first that of Begin. Until
// then any other error (a controller that restarts) is tried again at the
// next tick.
func beatUntil(ctx context.Context, every, lease time.Duration, held time.Time, cancel context.CancelCauseFunc, status StatusStore, resourceID, timestamp string) {
	expired := time.AfterFunc(lease-time.Since(held), func() { cancel(ErrLock) })
	defer expired.Stop()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			err := status.Heartbeat(resourceID, timestamp, now.UTC())
			if errors.Is(err, ErrLock) {
				cancel(ErrLock)
				return
			}
			if err == nil {
				expired.Reset(lease - time.Since(now))
			}
		}
	}
}

// beatRestore keeps the restore lock until ctx ends. A failed heartbeat does
// not stop the restore: a half-restored database is worse than a lost lock.
func beatRestore(ctx context.Context, status StatusStore, resource, token string) {
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			_ = status.HeartbeatRestore(resource, token, now.UTC())
		}
	}
}

// lockRestore takes the restore lock of the target and of its siblings, or none
// of them. It is held until unlock, also when ctx ends.
func lockRestore(ctx context.Context, in Input, token string) (unlock func(), err error) {
	resources := append([]string{in.Target.ResourceID}, in.Target.Siblings...)
	// Always in one order, so that of two restores one gets the lock.
	slices.Sort(resources)
	resources = slices.Compact(resources)
	release := func(ids []string) {
		for _, id := range ids {
			_ = in.Status.EndRestore(id, token)
		}
	}
	for i, id := range resources {
		ok, err := in.Status.BeginRestore(id, token, time.Now())
		if err == nil && !ok {
			err = ErrBusy
		}
		if err != nil {
			// This one too: when the answer was lost, it may be locked.
			release(resources[:i+1])
			return nil, err
		}
	}
	beat, stop := context.WithCancel(context.WithoutCancel(ctx))
	var beats sync.WaitGroup
	for _, id := range resources {
		// Each on its own, so that a request that hangs keeps no other back.
		beats.Add(1)
		go func() {
			defer beats.Done()
			beatRestore(beat, in.Status, id, token)
		}()
	}
	return func() {
		stop()
		beats.Wait()
		release(resources)
	}, nil
}

// LockRestore keeps every backup and every other restore of resources away until unlock,
// for a restore that is not RunRestore: one of an uploaded file. resources are all that
// the instance serves (Siblings). It is ErrBusy, and locks none, when a backup or a
// restore of one of them runs. The end of ctx does not end it.
func LockRestore(ctx context.Context, status StatusStore, resources ...string) (unlock func(), err error) {
	if len(resources) == 0 {
		return func() {}, nil
	}
	if status == nil {
		return nil, fmt.Errorf("backup is not configured")
	}
	in := Input{Status: status, Target: Target{ResourceID: resources[0], Siblings: resources[1:]}}
	return lockRestore(ctx, in, random.Hex(8))
}

// LockErrorCode is the status for an error of LockRestore: 409 when a backup or a restore
// runs, else 503, because the controller did not answer.
func LockErrorCode(err error) int {
	if errors.Is(err, ErrBusy) {
		return http.StatusConflict
	}
	return http.StatusServiceUnavailable
}

func putDatabase(ctx context.Context, in Input, key, database string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		err := in.Dump.DumpDatabase(ctx, in.Target.ConnURL, database, pw)
		_ = pw.CloseWithError(err)
		errCh <- err
	}()
	putErr := in.Blobs.Put(ctx, key, pr)
	if putErr != nil {
		// Put may have stopped reading. Unblock the dump's writes and cancel
		// its context, or <-errCh below waits on it forever.
		_ = pr.CloseWithError(putErr)
		cancel()
	}
	dumpErr := <-errCh
	_ = pr.Close()
	if putErr != nil {
		return putErr
	}
	return dumpErr
}

func failBackup(in Input, ts string, keys []string, cause error) (Result, error) {
	for _, key := range keys {
		_ = in.Blobs.Delete(context.Background(), key)
	}
	_ = in.Status.Finish(in.Target.ResourceID, ts, "failed", cause.Error(), nil, in.Target.OwnerAccount, in.now())
	return Result{}, cause
}

// deleteTimestamp deletes the objects of one catalogued timestamp, then its
// catalog row. The row stays when an object delete fails, so the next prune
// (or DeleteAll) retries it instead of orphaning the object.
func deleteTimestamp(ctx context.Context, in Input, d Dump) error {
	var errs []string
	for _, db := range d.Databases {
		key, err := ObjectKey(in.Policy, d.owner(in.Target), in.Target.ResourceID, d.Timestamp, db)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		if err := in.Blobs.Delete(ctx, key); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s: %s", d.Timestamp, strings.Join(errs, "; "))
	}
	if err := in.Status.DeleteDump(in.Target.ResourceID, d.Timestamp); err != nil {
		return fmt.Errorf("%s: %w", d.Timestamp, err)
	}
	return nil
}

// owner is the account d's objects are stored under.
func (d Dump) owner(t Target) string {
	if d.Owner != nil {
		return *d.Owner
	}
	return t.OwnerAccount
}

// deleteOld makes room for the backup of timestamp, which is not catalogued
// yet: it keeps the Keep-1 newest others. It also deletes the objects of
// in.Target that no catalog row names, which an attempt that never finished
// left. A catalog without the last success of st is not believed, because the
// newest is always kept.
func deleteOld(ctx context.Context, in Input, timestamp string, st Status) error {
	dumps, err := in.Status.ListDumps(in.Target.ResourceID)
	if err != nil {
		return err
	}
	keep := map[string]bool{timestamp: true}
	for _, d := range dumps {
		keep[d.Timestamp] = true
	}
	if last := st.LastSuccessTimestamp; last != "" && !keep[last] {
		return fmt.Errorf("the catalog does not list the last backup, %s", last)
	}
	return errors.Join(prune(ctx, in, dumps, timestamp), deleteObjects(ctx, in, st, dumps, func(ts string) bool { return keep[ts] }))
}

// deleteObjects deletes every object of in.Target except those of the
// timestamps that keep holds for. It looks under the current owner, those in st
// and each owner in dumps.
func deleteObjects(ctx context.Context, in Input, st Status, dumps []Dump, keep func(timestamp string) bool) error {
	owners := []string{in.Target.OwnerAccount}
	for _, o := range st.Owners {
		if !slices.Contains(owners, o) {
			owners = append(owners, o)
		}
	}
	for _, d := range dumps {
		if o := d.owner(in.Target); !slices.Contains(owners, o) {
			owners = append(owners, o)
		}
	}
	res, err := segment(in.Target.ResourceID, "")
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range owners {
		owner, err := OwnerSegment(o)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		dir := "backups/" + owner + "/" + res
		stamps, err := in.Blobs.List(ctx, dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, sub := range stamps {
			ts, isDir := strings.CutSuffix(strings.TrimPrefix(sub, dir+"/"), "/")
			if !isDir || keep(ts) {
				continue
			}
			keys, err := in.Blobs.List(ctx, dir+"/"+ts)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			for _, key := range keys {
				if err := in.Blobs.Delete(ctx, key); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

func groupDumps(dumps []Dump) ([]string, map[string]Dump) {
	var stamps []string
	byStamp := map[string]Dump{}
	for _, d := range dumps {
		cur, ok := byStamp[d.Timestamp]
		if !ok {
			stamps = append(stamps, d.Timestamp)
			cur = Dump{Timestamp: d.Timestamp, Owner: d.Owner}
		}
		cur.Databases = append(cur.Databases, d.Databases...)
		byStamp[d.Timestamp] = cur
	}
	return stamps, byStamp
}

func prune(ctx context.Context, in Input, dumps []Dump, keepTimestamp string) error {
	stamps, byStamp := groupDumps(dumps)
	stamps = slices.DeleteFunc(stamps, func(ts string) bool { return ts == keepTimestamp })
	var errs []string
	for _, ts := range TimestampsToDelete(stamps, Keep-1) {
		if err := deleteTimestamp(ctx, in, byStamp[ts]); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("prune backups: %s", strings.Join(errs, "; "))
	}
	return nil
}

// DeleteAll deletes every object of in.Target, catalogued or not, and its
// catalog rows. A timestamp whose object delete fails keeps its row and the
// error is returned. Deprovision calls it through DeleteForDeprovision; the
// Scheduler calls it for a deleted resource that still has a status row.
func DeleteAll(ctx context.Context, in Input) error {
	return deleteUpTo(ctx, in, "")
}

// deleteUpTo is DeleteAll. If last is set it keeps the backups that are made
// after it and the one that runs now.
func deleteUpTo(ctx context.Context, in Input, last string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if in.Status == nil || in.Blobs == nil || in.Policy == nil {
		return fmt.Errorf("backup is not configured")
	}
	// First what runs, then the catalog: a backup that ends in between is in
	// one of them.
	st, err := in.Status.Get(in.Target.ResourceID)
	if err != nil && !errors.Is(err, ErrStatusMissing) {
		return err
	}
	running := ""
	if RunningFresh(st, in.now()) {
		running = st.AttemptTimestamp
	}
	dumps, err := in.Status.ListDumps(in.Target.ResourceID)
	if err != nil {
		return err
	}
	stamps, byStamp := groupDumps(dumps)
	var errs []string
	stays := func(ts string) bool { return last != "" && (ts > last || ts == running) }
	for _, ts := range stamps {
		if stays(ts) {
			continue
		}
		if err := deleteTimestamp(ctx, in, byStamp[ts]); err != nil {
			errs = append(errs, err.Error())
		}
	}
	// Objects of last without a catalog row can be of a backup that began in
	// this second, after the status was read. If they are not, the Scheduler
	// deletes them once the resource is gone.
	if err := deleteObjects(ctx, in, st, dumps, func(ts string) bool {
		return stays(ts) || ts == last && byStamp[ts].Timestamp == ""
	}); err != nil {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return fmt.Errorf("delete backups: %s", strings.Join(errs, "; "))
	}
	return nil
}

// RunRestore copies a catalogued timestamp back into the same primary.
// timestamp must be one ListDumps returned. A raw object id or path is not
// accepted.
func RunRestore(ctx context.Context, in Input, timestamp string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if !PrimaryRole(in.Target.Role) {
		return ErrFollower
	}
	if in.Status == nil || in.Blobs == nil || in.Dump == nil || in.Policy == nil {
		return fmt.Errorf("backup is not configured")
	}
	timestamp = strings.TrimSpace(timestamp)
	if _, err := ParseTimestamp(timestamp); err != nil {
		return ErrNotListed
	}
	// A backup during a restore would catalogue a half-restored database and
	// could prune the dump being read. The dumps are listed under the lock.
	token := random.Hex(8)
	unlock, err := lockRestore(ctx, in, token)
	if err != nil {
		return err
	}
	defer unlock()
	dumps, err := in.Status.ListDumps(in.Target.ResourceID)
	if err != nil {
		return err
	}
	_, byStamp := groupDumps(dumps)
	dump := byStamp[timestamp]
	if len(dump.Databases) == 0 {
		return ErrNotListed
	}
	databases := slices.Sorted(slices.Values(dump.Databases))
	keys := make([]string, len(databases))
	for i, db := range databases {
		if keys[i], err = ObjectKey(in.Policy, dump.owner(in.Target), in.Target.ResourceID, timestamp, db); err == nil {
			err = in.checkObject(ctx, keys[i], db)
		}
		if err != nil {
			return fmt.Errorf("the backup of %s: %w. Nothing was changed", db, err)
		}
	}
	for i, db := range databases {
		body, err := in.Blobs.Get(ctx, keys[i])
		if err != nil {
			return err
		}
		err = in.Dump.RestoreDatabase(ctx, in.Target.ConnURL, db, body)
		_ = body.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// checkObject looks at the dump of db before a restore replaces anything: a dump that is
// missed later leaves some databases old and some new.
func (in Input) checkObject(ctx context.Context, key, db string) error {
	size, err := in.Blobs.Head(ctx, key)
	if err != nil {
		return err
	}
	if size == 0 {
		return errors.New("the object is empty")
	}
	checker, ok := in.Dump.(DumpChecker)
	if !ok {
		return nil
	}
	body, err := in.Blobs.Get(ctx, key)
	if err != nil {
		return err
	}
	defer body.Close()
	return checker.CheckDump(ctx, db, body)
}
