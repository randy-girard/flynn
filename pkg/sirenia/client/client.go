package client

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/appliancehttp"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
)

// ProcessIDKey returns the discoverd Meta key holding appliance-level peer
// identity for a sirenia process type.
func ProcessIDKey(processType string) string {
	if processType == "" {
		return ""
	}
	return strings.ToUpper(processType) + "_ID"
}

// SamePeer reports whether a and b are the same sirenia appliance peer.
// When idKey is set (POSTGRES_ID / MARIADB_ID / MONGODB_ID), identity is the
// appliance meta value so a replacement at a new address still matches. An
// empty idKey or missing meta falls back to discoverd Instance.ID.
func SamePeer(idKey string, a, b *discoverd.Instance) bool {
	if a == nil || b == nil {
		return false
	}
	if idKey != "" && a.Meta != nil && b.Meta != nil && a.Meta[idKey] != "" {
		return a.Meta[idKey] == b.Meta[idKey]
	}
	return a.ID == b.ID
}

type DatabaseInfo struct {
	Config           *state.Config       `json:"config"`
	Running          bool                `json:"running"`
	SyncedDownstream *discoverd.Instance `json:"synced_downstream"`
	XLog             string              `json:"xlog"`
	UserExists       bool                `json:"user_exists"`
	ReadWrite        bool                `json:"read_write"`
	// Basebackup is set while this peer pulls pg_basebackup from its upstream.
	Basebackup *BasebackupProgress `json:"basebackup,omitempty"`
	// StandbyStalled is set on a standby that has neither streamed nor
	// replayed WAL for the stall budget while its upstream was online, until it
	// streams again or has a new copy. Downstream peers must not copy from it.
	StandbyStalled bool `json:"standby_stalled,omitempty"`
}

// BasebackupProgress is the latest pg_basebackup --progress report.
type BasebackupProgress struct {
	DoneBytes  int64     `json:"done_bytes"`
	TotalBytes int64     `json:"total_bytes"`
	Percent    int       `json:"percent"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type Status struct {
	Peer     *state.PeerInfo `json:"peer"`
	Database *DatabaseInfo   `json:"database"`
}

type Client struct {
	c *httpclient.Client
	// keys, when set, are the only credentials sent to the peer, tried in
	// order on a 401 (NewClientWithKeys). Empty means the cluster key.
	keys []string
}

// httpClient is used for sirenia /status polls. WaitFor* already retries
// until its own deadline; a 15-minute Client.Timeout meant one hung /status
// (no ResponseHeaderTimeout on the shared transport) consumed the entire
// WaitForReplSync budget and surfaced as "timeout waiting for expected status".
var httpClient = &http.Client{
	Timeout:   10 * time.Second,
	Transport: httphelper.RetryClient.Transport,
}

// stopHTTPClient uses a longer timeout than status polling because graceful
// database shutdown (mysqld/postgres) can take several minutes.
var stopHTTPClient = &http.Client{
	Timeout:   10 * time.Minute,
	Transport: httphelper.RetryClient.Transport,
}

func NewClient(addr string) *Client {
	return NewClientWithHTTP(addr, httpClient)
}

func NewClientWithHTTP(addr string, httpClient *http.Client) *Client {
	// remove port, if any
	host, p, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(p)

	return &Client{
		c: &httpclient.Client{
			URL:  fmt.Sprintf("http://%s:%d", host, port+1),
			HTTP: httpClient,
			Key:  appliancehttp.Key(),
		},
	}
}

func (c *Client) Status() (*Status, error) {
	res := &Status{}
	return res, c.c.Get("/status", res)
}

// NewClientWithKeys is a client that authenticates with keys instead of the
// cluster key. An isolated database instance accepts only its own
// APPLIANCE_KEY (from its release env); pass that key, or the old and new
// release keys during a deploy that changes it. Each key is tried in order
// and the next one only after a 401. The cluster key is never sent.
func NewClientWithKeys(addr string, keys ...string) *Client {
	var ks []string
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" {
			ks = append(ks, k)
		}
	}
	if len(ks) == 0 {
		return NewClient(addr)
	}
	c := NewClientWithHTTP(addr, keyedHTTPClient(httpClient, ks))
	c.c.Key = ""
	c.keys = ks
	return c
}

// peerClient is a client for another peer of the same cluster, with the same
// credentials.
func (c *Client) peerClient(addr string) *Client {
	if len(c.keys) > 0 {
		return NewClientWithKeys(addr, c.keys...)
	}
	return NewClient(addr)
}

func keyedHTTPClient(base *http.Client, keys []string) *http.Client {
	tr := base.Transport
	if tr == nil {
		tr = http.DefaultTransport
	}
	return &http.Client{Timeout: base.Timeout, Transport: keyedTransport{base: tr, keys: keys}}
}

// keyedTransport sets HTTP basic auth to each key in turn and moves to the
// next key only when the peer answers 401.
type keyedTransport struct {
	base http.RoundTripper
	keys []string
}

func (t keyedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for i, k := range t.keys {
		r := req.Clone(req.Context())
		if i > 0 && req.Body != nil && req.Body != http.NoBody {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			r.Body = body
		}
		r.Header.Del("Authorization")
		r.SetBasicAuth("", k)
		res, err := t.base.RoundTrip(r)
		last := i == len(t.keys)-1
		// A body that cannot be sent again ends the fallback here.
		replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
		if err != nil || res.StatusCode != http.StatusUnauthorized || last || !replayable {
			return res, err
		}
		io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
		res.Body.Close()
	}
	return nil, errors.New("sirenia client: no keys")
}

// IsUnauthorized reports whether err is the peer refusing the credentials
// (401 or 403). It is never transient: retrying with the same key cannot
// succeed, so callers must surface it.
func IsUnauthorized(err error) bool {
	if err == nil {
		return false
	}
	var je httphelper.JSONError
	if errors.As(err, &je) {
		return je.Code == httphelper.UnauthorizedErrorCode || je.Code == httphelper.ForbiddenErrorCode
	}
	msg := err.Error()
	return strings.Contains(msg, "unexpected status 401") || strings.Contains(msg, "unexpected status 403")
}

func (c *Client) Stop() error {
	stopHTTP := stopHTTPClient
	if len(c.keys) > 0 {
		stopHTTP = keyedHTTPClient(stopHTTPClient, c.keys)
	}
	stopClient := &httpclient.Client{
		URL:  c.c.URL,
		Key:  c.c.Key,
		HTTP: stopHTTP,
	}
	return stopClient.Post("/stop", nil, nil)
}

// IsRecoverableStopError reports whether a failed Stop request may still have
// started peer shutdown and the caller should wait for discoverd to report the
// instance as down rather than failing the deploy immediately.
func IsRecoverableStopError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "context deadline exceeded") ||
		strings.Contains(msg, "Client.Timeout exceeded") ||
		strings.Contains(msg, "timeout awaiting headers") ||
		strings.Contains(msg, "timeout awaiting response headers")
}

// IsPeerUnreachableError reports whether a request to a sirenia peer's HTTP API
// failed because the peer could not be contacted at all: its job is down or the
// host is unreachable, so the TCP connection was never established. Such a peer
// is effectively already stopped, so callers should wait for discoverd to
// report it down rather than aborting the deploy.
func IsPeerUnreachableError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	if strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "no route to host") ||
		strings.Contains(msg, "network is unreachable") ||
		strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "connection reset by peer") {
		return true
	}
	// A dial timeout (as opposed to a mid-request read timeout) means the TCP
	// connection could not be established within the dialer's retry budget.
	return strings.Contains(msg, "dial ") && strings.Contains(msg, "i/o timeout")
}

func (c *Client) WaitForReplSync(downstream *discoverd.Instance, idKey string, timeout time.Duration) error {
	if downstream == nil {
		return fmt.Errorf("nil downstream peer")
	}
	dclient := c.peerClient(downstream.Addr)
	return c.WaitUntil(func(up *Status) bool {
		return replSyncCaughtUp(up, dclient, downstream, idKey)
	}, timeout)
}

// WaitUntil polls /status until pred returns true or timeout elapses.
func (c *Client) WaitUntil(pred func(*Status) bool, timeout time.Duration) error {
	return c.waitFor(pred, timeout)
}

// IsTailAsync reports whether peer is the last entry in the cluster's async
// chain. A newly started replacement must land here: if it were inserted at
// the front, the existing first async would re-point its upstream at a peer
// that has not finished its base backup.
func IsTailAsync(s *state.State, peer *discoverd.Instance, idKey string) bool {
	if s == nil || peer == nil || len(s.Async) == 0 {
		return false
	}
	return SamePeer(idKey, s.Async[len(s.Async)-1], peer)
}

// ReplicaOf is true when peer has a running database configured to replicate
// from upstream. Discoverd registration happens before pg_basebackup, so the
// deploy worker waits for this on the new job itself before stopping the peer
// it replaces — that keeps the backup source alive for the duration of the copy.
func ReplicaOf(upstream *discoverd.Instance, idKey string) func(*Status) bool {
	return func(status *Status) bool {
		if status == nil || status.Database == nil || !status.Database.Running || status.Database.Config == nil {
			return false
		}
		// Discoverd + HTTP come up before pg_basebackup finishes. A zero
		// xlog means postgres has not replayed backup WAL yet.
		if status.Database.XLog == "" || status.Database.XLog == "0/00000000" {
			return false
		}
		return SamePeer(idKey, status.Database.Config.Upstream, upstream)
	}
}

func asyncContains(s *state.State, peer *discoverd.Instance, idKey string) bool {
	if s == nil || peer == nil {
		return false
	}
	for _, a := range s.Async {
		if SamePeer(idKey, a, peer) {
			return true
		}
	}
	return false
}

// AsyncReplaceTopologyReady is true when the cluster has absorbed a newly
// started async-replacement as the tail of the chain without dropping the
// async it is replacing. The deploy worker waits for this (and ReplicaOf)
// before stopping the old async so the new job's base backup still has a live
// upstream.
func AsyncReplaceTopologyReady(oldAsync, newPeer *discoverd.Instance, idKey string) func(*Status) bool {
	return func(status *Status) bool {
		if status == nil || status.Peer == nil || status.Peer.State == nil {
			return false
		}
		s := status.Peer.State
		if !asyncContains(s, oldAsync, idKey) {
			return false
		}
		if SamePeer(idKey, oldAsync, newPeer) {
			return false
		}
		return IsTailAsync(s, newPeer, idKey)
	}
}

// SyncReplaceTopologyReady is true when the cluster has absorbed a newly
// started sync-replacement as the tail async without taking over the recorded
// sync or shuffling the first async. The deploy worker waits for this before
// stopping the old sync, so the replica set keeps three live peers while the
// new job completes its base backup.
func SyncReplaceTopologyReady(oldSync, firstAsync, newPeer *discoverd.Instance, idKey string) func(*Status) bool {
	return func(status *Status) bool {
		if status == nil || status.Peer == nil || status.Peer.State == nil {
			return false
		}
		s := status.Peer.State
		if !SamePeer(idKey, s.Sync, oldSync) {
			return false
		}
		if len(s.Async) < 2 {
			return false
		}
		if firstAsync != nil && !SamePeer(idKey, s.Async[0], firstAsync) {
			return false
		}
		return IsTailAsync(s, newPeer, idKey)
	}
}

// maxReplayLag is how far a replica may be behind to count as synced: one WAL
// segment, because a busy upstream writes on while it is asked.
const maxReplayLag = 16 << 20

// CaughtUp is whether down, a standby of up, runs and has replayed what up has. An engine
// without WAL positions has to have the same position.
func CaughtUp(up, down *Status) bool {
	if up == nil || up.Database == nil || !up.Database.Running || down == nil || down.Database == nil || !down.Database.Running || down.Database.StandbyStalled {
		return false
	}
	if lag, ok := LagBytes(up.Database.XLog, down.Database.XLog); ok {
		return lag <= maxReplayLag
	}
	return up.Database.XLog != "" && up.Database.XLog == down.Database.XLog
}

// replSyncCaughtUp reports whether upstream names expected as its synced
// replica and that peer is actually running. An upstream can report
// SyncedDownstream from a stale pg_stat_replication row while the replacement
// job is still waiting for a basebackup; requiring Database.Running on both
// sides prevents the sirenia deploy from stopping the next peer too early.
//
// SyncedDownstream says that the replica has written the WAL. It must have
// replayed it too: the deploy makes the replica the sync next, which restarts
// it, and until it has replayed the rest every commit waits.
func replSyncCaughtUp(up *Status, downstreamClient *Client, expected *discoverd.Instance, idKey string) bool {
	if up == nil || up.Database == nil || !up.Database.Running {
		return false
	}
	if downstreamClient == nil {
		return false
	}
	down, err := downstreamClient.Status()
	return err == nil && ReplSynced(up, down, expected, idKey)
}

// ReplSynced is replSyncCaughtUp for two answers that are there already.
func ReplSynced(up, down *Status, expected *discoverd.Instance, idKey string) bool {
	if up == nil || up.Database == nil || !up.Database.Running || down == nil || down.Database == nil || !down.Database.Running {
		return false
	}
	if !downstreamFollowsUpstream(up, down, idKey) {
		return false
	}
	if up.Database.SyncedDownstream != nil && SamePeer(idKey, expected, up.Database.SyncedDownstream) {
		if _, wal := XLogBytes(up.Database.XLog); !wal {
			return true // The engine has no WAL positions.
		}
		lag, ok := LagBytes(up.Database.XLog, down.Database.XLog)
		return ok && lag <= maxReplayLag
	}
	// The upstream appliance's waitForSync can expire during pg_basebackup
	// (the replica is invisible in pg_stat_replication until streaming
	// starts) and never set SyncedDownstream. If both sides are running,
	// the replica follows this upstream, and WAL positions match, the
	// deploy can proceed.
	if up.Database.XLog != "" && down.Database.XLog != "" &&
		up.Database.XLog == down.Database.XLog &&
		up.Database.XLog != "0/00000000" {
		return true
	}
	return false
}

// downstreamFollowsUpstream reports whether down is configured to replicate
// from up. After an HA rolling deploy stops the old sync, the replacement
// async must re-point at the primary before it is a valid cascading source
// for the next peer; matching only SyncedDownstream allowed a stale primary
// sync name to pass while the async still followed the peer that was just
// stopped.
func downstreamFollowsUpstream(up, down *Status, idKey string) bool {
	if down == nil || down.Database == nil || down.Database.Config == nil || down.Database.Config.Upstream == nil {
		return false
	}
	if up == nil || up.Peer == nil || up.Peer.ID == "" {
		return true
	}
	src := down.Database.Config.Upstream
	if idKey != "" && src.Meta != nil && src.Meta[idKey] != "" {
		return src.Meta[idKey] == up.Peer.ID
	}
	return src.ID == up.Peer.ID
}

// SyncedWith returns a predicate that reports whether replication has caught up
// with expected. When idKey is set, appliance Meta identity is compared instead
// of discoverd Instance.ID so replacements at the same address are detected
// correctly.
func SyncedWith(expected *discoverd.Instance, idKey string) func(*Status) bool {
	return func(status *Status) bool {
		if status == nil || status.Database == nil || !status.Database.Running || status.Database.SyncedDownstream == nil {
			return false
		}
		synced := status.Database.SyncedDownstream
		return SamePeer(idKey, expected, synced)
	}
}

func (c *Client) WaitForReadWrite(timeout time.Duration) error {
	return c.waitFor(func(status *Status) bool {
		return status.Database != nil && status.Database.ReadWrite
	}, timeout)
}

var ErrTimeout = errors.New("timeout waiting for expected status")

func (c *Client) waitFor(expected func(*Status) bool, timeout time.Duration) error {
	start := time.Now()
	for {
		status, err := c.Status()
		if err != nil {
			// A refused key is not a "not ready yet": fail now instead of
			// polling until the timeout.
			if IsUnauthorized(err) || !isNetError(err) {
				return err
			}
		} else if expected(status) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
		if time.Now().Sub(start) > timeout {
			return ErrTimeout
		}
	}
}

func isNetError(err error) bool {
	switch err.(type) {
	case *net.OpError:
		return true
	case *url.Error:
		return true
	}
	if err == io.EOF {
		return true
	}
	return false
}
