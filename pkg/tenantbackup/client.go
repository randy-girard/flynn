package tenantbackup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/dialer"
)

const (
	// TransferTimeout bounds the wait for the blobstore's response headers
	// on a Put or Get: the blobstore answers a Put only once the whole dump
	// is stored, so this is the longest a single object may take.
	TransferTimeout = 6 * time.Hour
	// statusTimeout bounds one controller catalog call, body included.
	statusTimeout = time.Minute
	// metaTimeout bounds a blobstore Head, Delete or List.
	metaTimeout = 2 * time.Minute
	// maxReply bounds a JSON answer. The status list has a row for each
	// resource that has backups.
	maxReply = 64 << 20
)

// ErrStatusMissing is a resource the catalog has no status row for yet.
var ErrStatusMissing = errors.New("tenant backup status not found")

type statusJSON struct {
	ResourceID           string     `json:"resource_id"`
	AttemptState         string     `json:"attempt_state"`
	AttemptStartedAt     *time.Time `json:"attempt_started_at"`
	AttemptFinishedAt    *time.Time `json:"attempt_finished_at"`
	AttemptError         string     `json:"attempt_error"`
	AttemptTimestamp     string     `json:"attempt_timestamp"`
	HeartbeatAt          *time.Time `json:"heartbeat_at"`
	LastSuccessAt        *time.Time `json:"last_success_at"`
	LastSuccessTimestamp string     `json:"last_success_timestamp"`
	RestoreHeartbeatAt   *time.Time `json:"restore_heartbeat_at"`
	Owners               []string   `json:"owners"`
	Provider             string     `json:"provider"`
	OwnerAccount         string     `json:"owner_account"`
	ResourceDeletedAt    *time.Time `json:"resource_deleted_at"`
}

func (s statusJSON) status() Status {
	out := Status{
		ResourceID:           s.ResourceID,
		AttemptState:         s.AttemptState,
		AttemptError:         s.AttemptError,
		AttemptTimestamp:     s.AttemptTimestamp,
		LastSuccessTimestamp: s.LastSuccessTimestamp,
		Owners:               s.Owners,
	}
	if s.AttemptStartedAt != nil {
		out.AttemptStartedAt = *s.AttemptStartedAt
	}
	if s.AttemptFinishedAt != nil {
		out.AttemptFinishedAt = *s.AttemptFinishedAt
	}
	if s.HeartbeatAt != nil {
		out.HeartbeatAt = *s.HeartbeatAt
	}
	if s.LastSuccessAt != nil {
		out.LastSuccessAt = *s.LastSuccessAt
	}
	if s.RestoreHeartbeatAt != nil {
		out.RestoreHeartbeatAt = *s.RestoreHeartbeatAt
	}
	out.Provider, out.OwnerAccount = s.Provider, s.OwnerAccount
	if s.ResourceDeletedAt != nil {
		out.ResourceDeletedAt = *s.ResourceDeletedAt
	}
	return out
}

// HTTPStatus is the controller catalog (/tenant-backups) as a StatusStore.
// It authenticates with CONTROLLER_KEY. The dump bytes never go here.
type HTTPStatus struct {
	base string
	key  string
	http *http.Client
}

// NewHTTPStatus reads CONTROLLER_URL (default http://controller.discoverd)
// and CONTROLLER_KEY.
func NewHTTPStatus() *HTTPStatus {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("CONTROLLER_URL")), "/")
	if base == "" {
		base = "http://controller.discoverd"
	}
	c := httpClient(base, statusTimeout)
	c.Timeout = statusTimeout
	return &HTTPStatus{base: base, key: strings.TrimSpace(os.Getenv("CONTROLLER_KEY")), http: c}
}

// HTTPBlobs is the cluster blobstore as a BlobStore. It authenticates with
// CONTROLLER_KEY and streams bodies; nothing is buffered in memory.
type HTTPBlobs struct {
	base string
	key  string
	http *http.Client
}

// NewHTTPBlobs reads BLOBSTORE_URL (default http://blobstore.discoverd) and
// CONTROLLER_KEY.
func NewHTTPBlobs() *HTTPBlobs {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("BLOBSTORE_URL")), "/")
	if base == "" {
		base = "http://blobstore.discoverd"
	}
	return &HTTPBlobs{base: base, key: strings.TrimSpace(os.Getenv("CONTROLLER_KEY")), http: httpClient(base, TransferTimeout)}
}

// httpClient dials *.discoverd names through the discoverd-aware retrying
// dialer. Any other URL (tests, an explicit address) gets a plain dialer.
// Either way the response headers are bounded by headerTimeout, so a hung
// server cannot hold a backup lock forever.
func httpClient(rawURL string, headerTimeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ResponseHeaderTimeout: headerTimeout,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
	}
	if u, err := url.Parse(rawURL); err == nil && strings.HasSuffix(u.Hostname(), ".discoverd") {
		tr.Proxy = nil
		tr.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
			return dialer.Retry.Dial(network, addr)
		}
	}
	return &http.Client{Transport: tr}
}

func (s *HTTPStatus) Begin(resourceID, timestamp, owner string, _ time.Time) (Status, bool, error) {
	var out struct {
		Started bool       `json:"started"`
		Status  statusJSON `json:"status"`
	}
	code, err := s.do(http.MethodPost, "/tenant-backups/"+url.PathEscape(resourceID)+"/begin", map[string]string{"timestamp": timestamp, "owner_account": owner}, &out)
	if err != nil {
		return Status{}, false, err
	}
	if code == http.StatusConflict {
		return out.Status.status(), false, nil
	}
	if code != http.StatusOK {
		return Status{}, false, fmt.Errorf("begin backup: status %d", code)
	}
	return out.Status.status(), out.Started, nil
}

func (s *HTTPStatus) Heartbeat(resourceID, timestamp string, _ time.Time) error {
	code, err := s.do(http.MethodPost, "/tenant-backups/"+url.PathEscape(resourceID)+"/heartbeat", map[string]string{"timestamp": timestamp}, nil)
	if err != nil {
		return err
	}
	if code == http.StatusConflict {
		return ErrLock
	}
	if code != http.StatusOK {
		return fmt.Errorf("backup heartbeat: status %d", code)
	}
	return nil
}

func (s *HTTPStatus) Finish(resourceID, timestamp, state, errMsg string, databases []string, owner string, _ time.Time) error {
	return s.finish(resourceID, timestamp, state, errMsg, databases, nil, owner)
}

// Succeed is for a NoteStore. A controller from before the notes ignores them.
func (s *HTTPStatus) Succeed(resourceID, timestamp string, databases, notes []string, owner string, _ time.Time) error {
	return s.finish(resourceID, timestamp, "succeeded", "", databases, notes, owner)
}

func (s *HTTPStatus) finish(resourceID, timestamp, state, errMsg string, databases, notes []string, owner string) error {
	code, err := s.do(http.MethodPost, "/tenant-backups/"+url.PathEscape(resourceID)+"/finish", map[string]any{
		"state": state, "error": errMsg, "timestamp": timestamp, "databases": databases, "notes": notes, "owner_account": owner,
	}, nil)
	if err != nil {
		return err
	}
	if code == http.StatusConflict {
		return ErrLock
	}
	if code != http.StatusOK {
		return fmt.Errorf("finish backup: status %d", code)
	}
	return nil
}

func (s *HTTPStatus) Fail(resourceID, errMsg string, _ time.Time) error {
	code, err := s.do(http.MethodPost, "/tenant-backups/"+url.PathEscape(resourceID)+"/fail", map[string]string{"error": errMsg}, nil)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("record backup failure: status %d", code)
	}
	return nil
}

// BeginRestore takes the restore lock. A controller from before the lock
// answers 404; the restore then runs without one, as it did before.
func (s *HTTPStatus) BeginRestore(resourceID, token string, _ time.Time) (bool, error) {
	code, err := s.restoreLock(resourceID, "begin", token)
	return err == nil && code != http.StatusConflict, err
}

func (s *HTTPStatus) HeartbeatRestore(resourceID, token string, _ time.Time) error {
	code, err := s.restoreLock(resourceID, "heartbeat", token)
	if err == nil && code == http.StatusConflict {
		return ErrLock
	}
	return err
}

func (s *HTTPStatus) EndRestore(resourceID, token string) error {
	_, err := s.restoreLock(resourceID, "end", token)
	return err
}

func (s *HTTPStatus) restoreLock(resourceID, step, token string) (int, error) {
	return s.do(http.MethodPost, "/tenant-backups/"+url.PathEscape(resourceID)+"/restore/"+step, map[string]string{"token": token}, nil)
}

func (s *HTTPStatus) Get(resourceID string) (Status, error) {
	var out statusJSON
	code, err := s.do(http.MethodGet, "/tenant-backups/"+url.PathEscape(resourceID), nil, &out)
	if err != nil {
		return Status{}, err
	}
	if code == http.StatusNotFound {
		return Status{}, ErrStatusMissing
	}
	if code != http.StatusOK {
		return Status{}, fmt.Errorf("get backup: status %d", code)
	}
	return out.status(), nil
}

func (s *HTTPStatus) List() ([]Status, error) {
	var raw []statusJSON
	code, err := s.do(http.MethodGet, "/tenant-backups", nil, &raw)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("list backups: status %d", code)
	}
	out := make([]Status, 0, len(raw))
	for _, row := range raw {
		out = append(out, row.status())
	}
	return out, nil
}

// StatusMap is List keyed by resource id.
func (s *HTTPStatus) StatusMap() (map[string]Status, error) {
	list, err := s.List()
	if err != nil {
		return nil, err
	}
	out := make(map[string]Status, len(list))
	for _, st := range list {
		out[st.ResourceID] = st
	}
	return out, nil
}

func (s *HTTPStatus) ListDumps(resourceID string) ([]Dump, error) {
	var raw []ct.TenantBackupDump
	code, err := s.do(http.MethodGet, "/tenant-backups/"+url.PathEscape(resourceID)+"/dumps", nil, &raw)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return nil, nil
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("list dumps: status %d", code)
	}
	var out []Dump
	for _, d := range raw {
		out = append(out, Dump{Timestamp: d.Timestamp, Databases: d.Databases, Notes: d.Notes, Owner: d.OwnerAccount})
	}
	return out, nil
}

func (s *HTTPStatus) DeleteDump(resourceID, timestamp string) error {
	code, err := s.do(http.MethodDelete, "/tenant-backups/"+url.PathEscape(resourceID)+"/dumps/"+url.PathEscape(timestamp), nil, nil)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound || code == http.StatusOK {
		return nil
	}
	return fmt.Errorf("delete dump: status %d", code)
}

// Forget drops the status row of a deleted resource.
func (s *HTTPStatus) Forget(resourceID string) error {
	code, err := s.do(http.MethodDelete, "/tenant-backups/"+url.PathEscape(resourceID), nil, nil)
	if err != nil {
		return err
	}
	if code == http.StatusConflict {
		return ErrBusy
	}
	return nil
}

func (s *HTTPStatus) do(method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.base+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.SetBasicAuth("", s.key)
	res, err := s.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	raw, err := readReply(res.Body)
	if err != nil {
		return res.StatusCode, err
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 && (res.StatusCode < 300 || res.StatusCode == http.StatusConflict) {
		if err := json.Unmarshal(raw, out); err != nil {
			return res.StatusCode, err
		}
	}
	if res.StatusCode >= 300 && res.StatusCode != http.StatusConflict && res.StatusCode != http.StatusNotFound {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = res.Status
		}
		return res.StatusCode, fmt.Errorf("controller %s: %s", res.Status, msg)
	}
	return res.StatusCode, nil
}

func readReply(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxReply+1))
	if err == nil && len(raw) > maxReply {
		err = fmt.Errorf("the answer is larger than %d MiB", maxReply>>20)
	}
	return raw, err
}

func blobKeyPath(key string) string {
	parts := strings.Split(key, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return "/" + strings.Join(parts, "/")
}

func (b *HTTPBlobs) request(ctx context.Context, method, key string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.base+blobKeyPath(key), body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	return b.do(req)
}

// do sends req. The URL in an error holds the key, and with it the account
// that had the resource when it was backed up. App users read these errors,
// so it is left out.
func (b *HTTPBlobs) do(req *http.Request) (*http.Response, error) {
	req.SetBasicAuth("", b.key)
	res, err := b.http.Do(req)
	var ue *url.Error
	if errors.As(err, &ue) {
		err = fmt.Errorf("blobstore %s: %w", strings.ToLower(req.Method), ue.Err)
	}
	return res, err
}

func (b *HTTPBlobs) Put(ctx context.Context, key string, body io.Reader) error {
	res, err := b.request(ctx, http.MethodPut, key, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("blobstore put: %s %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (b *HTTPBlobs) Head(ctx context.Context, key string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, metaTimeout)
	defer cancel()
	res, err := b.request(ctx, http.MethodHead, key, nil)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("blobstore head: %s", res.Status)
	}
	return res.ContentLength, nil
}

func (b *HTTPBlobs) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	res, err := b.request(ctx, http.MethodGet, key, nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		defer res.Body.Close()
		return nil, fmt.Errorf("blobstore get: %s", res.Status)
	}
	return res.Body, nil
}

func (b *HTTPBlobs) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, metaTimeout)
	defer cancel()
	res, err := b.request(ctx, http.MethodDelete, key, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusNoContent {
		return nil
	}
	return fmt.Errorf("blobstore delete: %s", res.Status)
}

// List returns the keys directly under dir. A key that is not under it is
// dropped: the caller deletes what List returns.
func (b *HTTPBlobs) List(ctx context.Context, dir string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, metaTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.base+"/?"+url.Values{"dir": {"/" + dir}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	res, err := b.do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("blobstore list: %s", res.Status)
	}
	raw, err := readReply(res.Body)
	if err != nil {
		return nil, err
	}
	var paths []string
	if err := json.Unmarshal(raw, &paths); err != nil {
		return nil, fmt.Errorf("blobstore list: %w", err)
	}
	var out []string
	for _, p := range paths {
		if key := strings.TrimPrefix(p, "/"); strings.HasPrefix(key, dir+"/") {
			out = append(out, key)
		}
	}
	return out, nil
}
