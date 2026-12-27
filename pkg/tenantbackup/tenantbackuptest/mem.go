// Package tenantbackuptest holds in-memory tenantbackup stores for plugin
// tests.
package tenantbackuptest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/randy-girard/flynn/pkg/tenantbackup"
)

// Blobs is an in-memory BlobStore.
type Blobs struct {
	mu      sync.Mutex
	Objects map[string][]byte
}

func NewBlobs() *Blobs { return &Blobs{Objects: map[string][]byte{}} }

func (b *Blobs) Put(_ context.Context, key string, body io.Reader) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Objects[key] = raw
	return nil
}

func (b *Blobs) Head(_ context.Context, key string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.Objects[key]
	if !ok {
		return 0, errors.New("blobstore head: 404 Not Found")
	}
	return int64(len(raw)), nil
}

func (b *Blobs) Get(_ context.Context, key string) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.Objects[key]
	if !ok {
		return nil, errors.New("blobstore get: 404 Not Found")
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

func (b *Blobs) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.Objects, key)
	return nil
}

// List returns the keys directly under dir, like the blobstore.
func (b *Blobs) List(_ context.Context, dir string) ([]string, error) {
	var out []string
	for _, k := range b.Keys() {
		rest, ok := strings.CutPrefix(k, dir+"/")
		if !ok {
			continue
		}
		if name, _, sub := strings.Cut(rest, "/"); sub {
			rest = name + "/"
		}
		if key := dir + "/" + rest; !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out, nil
}

// Keys lists the stored keys in order.
func (b *Blobs) Keys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for k := range b.Objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Status is an in-memory StatusStore with the controller's lock rules.
type Status struct {
	mu       sync.Mutex
	rows     map[string]tenantbackup.Status
	dumps    map[string][]tenantbackup.Dump
	restores map[string]string // resource -> token of the restore lock
}

func NewStatus() *Status {
	return &Status{rows: map[string]tenantbackup.Status{}, dumps: map[string][]tenantbackup.Dump{}, restores: map[string]string{}}
}

func (m *Status) Begin(resourceID, timestamp, owner string, now time.Time) (tenantbackup.Status, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.rows[resourceID]
	if tenantbackup.RunningFresh(cur, now) || tenantbackup.RestoringFresh(cur, now) || tenantbackup.ListedTimestamp(m.dumps[resourceID], timestamp) {
		return cur, false, nil
	}
	delete(m.restores, resourceID)
	cur.RestoreHeartbeatAt = time.Time{}
	cur.ResourceID = resourceID
	cur.AttemptState = "running"
	cur.AttemptTimestamp = timestamp
	cur.AttemptStartedAt = now
	cur.HeartbeatAt = now
	cur.AttemptError = ""
	if !slices.Contains(cur.Owners, owner) {
		cur.Owners = append(slices.Clone(cur.Owners), owner)
	}
	m.rows[resourceID] = cur
	return cur, true, nil
}

func (m *Status) BeginRestore(resourceID, token string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.rows[resourceID]
	if tenantbackup.RunningFresh(cur, now) || tenantbackup.RestoringFresh(cur, now) {
		return false, nil
	}
	if cur.AttemptState == "running" {
		cur.AttemptState = "failed"
		cur.AttemptFinishedAt = now
		cur.AttemptError = "the backup stopped answering and a restore took its place"
	}
	cur.ResourceID = resourceID
	cur.RestoreHeartbeatAt = now
	m.rows[resourceID] = cur
	m.restores[resourceID] = token
	return true, nil
}

func (m *Status) HeartbeatRestore(resourceID, token string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.restores[resourceID] != token {
		return tenantbackup.ErrLock
	}
	cur := m.rows[resourceID]
	cur.RestoreHeartbeatAt = now
	m.rows[resourceID] = cur
	return nil
}

func (m *Status) EndRestore(resourceID, token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.restores[resourceID] == token {
		delete(m.restores, resourceID)
		cur := m.rows[resourceID]
		cur.RestoreHeartbeatAt = time.Time{}
		m.rows[resourceID] = cur
	}
	return nil
}

func (m *Status) Heartbeat(resourceID, timestamp string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rows[resourceID]
	if !ok || cur.AttemptState != "running" || cur.AttemptTimestamp != timestamp {
		return tenantbackup.ErrLock
	}
	cur.HeartbeatAt = now
	m.rows[resourceID] = cur
	return nil
}

func (m *Status) Finish(resourceID, timestamp, state, errMsg string, databases []string, owner string, now time.Time) error {
	return m.finish(resourceID, timestamp, state, errMsg, databases, nil, owner, now)
}

func (m *Status) Succeed(resourceID, timestamp string, databases, notes []string, owner string, now time.Time) error {
	return m.finish(resourceID, timestamp, "succeeded", "", databases, notes, owner, now)
}

func (m *Status) finish(resourceID, timestamp, state, errMsg string, databases, notes []string, owner string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rows[resourceID]
	if !ok || cur.AttemptState != "running" || cur.AttemptTimestamp != timestamp {
		return tenantbackup.ErrLock
	}
	if state == "succeeded" {
		if len(databases) == 0 {
			return errors.New("a successful backup names at least one database")
		}
		for _, name := range databases {
			if err := tenantbackup.ValidCatalogName(name); err != nil {
				return err
			}
		}
	}
	cur.AttemptState = state
	cur.AttemptFinishedAt = now
	cur.AttemptError = errMsg
	cur.HeartbeatAt = now
	if state == "succeeded" {
		cur.LastSuccessAt = now
		cur.LastSuccessTimestamp = timestamp
		m.dumps[resourceID] = append(m.dumps[resourceID], tenantbackup.Dump{Timestamp: timestamp, Databases: append([]string(nil), databases...), Notes: slices.Clone(notes), Owner: &owner})
	}
	m.rows[resourceID] = cur
	return nil
}

func (m *Status) Fail(resourceID, errMsg string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.rows[resourceID]
	if tenantbackup.RunningFresh(cur, now) {
		return nil
	}
	cur.ResourceID = resourceID
	cur.AttemptState = "failed"
	cur.AttemptFinishedAt = now
	cur.AttemptError = errMsg
	cur.AttemptTimestamp = ""
	cur.HeartbeatAt = time.Time{}
	m.rows[resourceID] = cur
	return nil
}

func (m *Status) Get(resourceID string) (tenantbackup.Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rows[resourceID]
	if !ok {
		return tenantbackup.Status{}, tenantbackup.ErrStatusMissing
	}
	return cur, nil
}

// StatusMap is every row keyed by resource id, like HTTPStatus.StatusMap.
func (m *Status) StatusMap() (map[string]tenantbackup.Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]tenantbackup.Status{}
	for k, v := range m.rows {
		out[k] = v
	}
	return out, nil
}

func (m *Status) ListDumps(resourceID string) ([]tenantbackup.Dump, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]tenantbackup.Dump(nil), m.dumps[resourceID]...), nil
}

func (m *Status) DeleteDump(resourceID, timestamp string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var left []tenantbackup.Dump
	for _, d := range m.dumps[resourceID] {
		if d.Timestamp != timestamp {
			left = append(left, d)
		}
	}
	m.dumps[resourceID] = left
	return nil
}

// Forget drops the status row of a deleted resource, with the controller's
// conditions.
func (m *Status) Forget(resourceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rows[resourceID]
	if !ok {
		return nil
	}
	if now := time.Now(); cur.ResourceDeletedAt.IsZero() || len(m.dumps[resourceID]) > 0 || tenantbackup.RunningFresh(cur, now) || tenantbackup.RestoringFresh(cur, now) {
		return errors.New("the backups of this resource are still in use")
	}
	delete(m.rows, resourceID)
	return nil
}

// MarkDeleted sets what the status list says about the resource. A zero at
// is a resource that is not deleted.
func (m *Status) MarkDeleted(resourceID, provider, owner string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.rows[resourceID]
	cur.Provider, cur.OwnerAccount, cur.ResourceDeletedAt = provider, owner, at
	m.rows[resourceID] = cur
}

// Dump is a DumpClient over fixed segment names. Each dump writes
// "dump <name>"; restores are recorded in Restored.
type Dump struct {
	mu       sync.Mutex
	Names    []string
	Restored []string
}

func (d *Dump) ListDatabases(context.Context, string) ([]string, error) {
	return append([]string(nil), d.Names...), nil
}

func (d *Dump) DumpDatabase(_ context.Context, _, name string, w io.Writer) error {
	_, err := io.WriteString(w, "dump "+name)
	return err
}

func (d *Dump) RestoreDatabase(_ context.Context, _, name string, r io.Reader) error {
	if _, err := io.ReadAll(r); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Restored = append(d.Restored, name)
	return nil
}

var (
	_ tenantbackup.BlobStore   = (*Blobs)(nil)
	_ tenantbackup.NoteStore   = (*Status)(nil)
	_ tenantbackup.StatusStore = (*Status)(nil)
	_ tenantbackup.DumpClient  = (*Dump)(nil)
)
