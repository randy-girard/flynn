package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/stream"
)

// Host is a client for a host daemon.
type Host struct {
	id       string
	tags     map[string]string
	shutdown bool
	c        *httpclient.Client
}

// NewHost creates a new Host that uses client to communicate with it.
// addr is used by Attach.
func NewHost(id string, addr string, h *http.Client, tags map[string]string) *Host {
	return NewHostWithKey(id, addr, h, tags, os.Getenv("FLYNN_HOST_AUTH_KEY"))
}

// NewHostWithKey is like NewHost but uses the given auth key instead of the
// environment variable.
func NewHostWithKey(id string, addr string, h *http.Client, tags map[string]string, key string) *Host {
	if h == nil {
		h = http.DefaultClient
	}
	if !strings.HasPrefix(addr, "http") {
		addr = "http://" + addr
	}
	return &Host{
		id:   id,
		tags: tags,
		c: &httpclient.Client{
			ErrNotFound: ErrNotFound,
			URL:         addr,
			HTTP:        h,
			Key:         key,
		},
	}
}

// ID returns the ID of the host this client communicates with.
func (c *Host) ID() string {
	return c.id
}

// Tags returns the hosts tags
func (c *Host) Tags() map[string]string {
	return c.tags
}

// ShuttingDown reports the discoverd shutdown meta. A draining host is still
// listed by Hosts until the down event.
func (c *Host) ShuttingDown() bool {
	return c != nil && c.shutdown
}

// SetShuttingDown marks a host client shutting down. Hosts sets this from
// discoverd. Tests use it when they build a host without a service.
func (c *Host) SetShuttingDown(v bool) {
	if c != nil {
		c.shutdown = v
	}
}

// Addr returns the IP/port that the host API is listening on.
func (c *Host) Addr() string {
	u, err := url.Parse(c.c.URL)
	if err != nil {
		return ""
	}
	return u.Host
}

func (c *Host) GetStatus() (*host.HostStatus, error) {
	var res host.HostStatus
	err := c.c.Get("/host/status", &res)
	return &res, err
}

// GetStats returns resource usage stats for this host.
func (c *Host) GetStats() (*host.HostResourceStats, error) {
	return c.GetStatsContext(context.Background())
}

// GetStatsContext is GetStats with a request context (REL-001).
func (c *Host) GetStatsContext(ctx context.Context) (*host.HostResourceStats, error) {
	var res host.HostResourceStats
	err := c.c.GetWithContext(ctx, "/host/stats", &res)
	return &res, err
}

// GetJobStats returns stats for a specific job on this host.
func (c *Host) GetJobStats(jobID string) (*host.ContainerStats, error) {
	var res host.ContainerStats
	err := c.c.Get(fmt.Sprintf("/host/jobs/%s/stats", jobID), &res)
	return &res, err
}

// GetAllJobsStats returns stats for all jobs on this host.
func (c *Host) GetAllJobsStats() (*host.AllJobsStats, error) {
	return c.GetAllJobsStatsContext(context.Background())
}

// GetAllJobsStatsContext is GetAllJobsStats with a request context (REL-001).
func (c *Host) GetAllJobsStatsContext(ctx context.Context) (*host.AllJobsStats, error) {
	var res host.AllJobsStats
	err := c.c.GetWithContext(ctx, "/host/jobs-stats", &res)
	return &res, err
}

func WaitForHostStatus(hostIP string, desired func(*host.HostStatus) bool) (*host.HostStatus, error) {
	const waitInterval = 500 * time.Millisecond
	const logInterval = time.Minute
	start := time.Now()
	lastLogged := time.Now()
	h := NewHost("", fmt.Sprintf("http://%s:1113", hostIP), nil, nil)
	for {
		status, err := h.GetStatus()
		if err == nil && desired(status) {
			return status, nil
		}
		if time.Since(lastLogged) > logInterval {
			log.Printf("desired host status still not reached after %s", time.Since(start))
			lastLogged = time.Now()
		}
		time.Sleep(waitInterval)
	}
}

// ListJobs lists all jobs on the host.
func (c *Host) ListJobs() (map[string]host.ActiveJob, error) {
	return c.ListJobsContext(context.Background())
}

// ListJobsContext is ListJobs with a request context (REL-001).
func (c *Host) ListJobsContext(ctx context.Context) (map[string]host.ActiveJob, error) {
	var jobs map[string]host.ActiveJob
	err := c.c.GetWithContext(ctx, "/host/jobs", &jobs)
	return jobs, err
}

// ListActiveJobs lists starting or running jobs on the host.
func (c *Host) ListActiveJobs() (map[string]host.ActiveJob, error) {
	var jobs map[string]host.ActiveJob
	err := c.c.Get("/host/jobs?active=true", &jobs)
	return jobs, err
}

// AddJob runs a job on the host.
func (c *Host) AddJob(job *host.Job) error {
	return c.c.Put(fmt.Sprintf("/host/jobs/%s", job.ID), job, nil)
}

// GetJob retrieves job details by ID.
func (c *Host) GetJob(id string) (*host.ActiveJob, error) {
	var res host.ActiveJob
	err := c.c.Get(fmt.Sprintf("/host/jobs/%s", id), &res)
	return &res, err
}

// StopJob stops a running job.
func (c *Host) StopJob(id string) error {
	return c.StopJobWithReason(id, "")
}

// StopJobAndWait stops a running job. Unlike StopJob it does not give up before
// the host has the outcome: it waits for a process that does not end on SIGTERM.
func (c *Host) StopJobAndWait(id string) error {
	res, err := c.c.RawReqWithHTTP("DELETE", fmt.Sprintf("/host/jobs/%s", id), http.Header{"Accept": []string{"application/json"}}, nil, nil, httphelper.ClientForStop(c.c.HTTP))
	if err == nil {
		res.Body.Close()
	}
	return err
}

// StopJobWithReason stops a running job and records why (for example scale-down).
func (c *Host) StopJobWithReason(id, reason string) error {
	path := fmt.Sprintf("/host/jobs/%s", id)
	if strings.TrimSpace(reason) != "" {
		path += "?reason=" + url.QueryEscape(reason)
	}
	return c.c.Delete(path)
}

// ConfigureNetworking tells the host daemon to set up container networking.
func (c *Host) ConfigureNetworking(config *host.NetworkConfig) error {
	return c.c.Post("/host/network", config, nil)
}

// ConfigureDiscoverd tells the host daemon to connect to service discovery.
func (c *Host) ConfigureDiscoverd(config *host.DiscoverdConfig) error {
	return c.c.Post("/host/discoverd", config, nil)
}

// SignalJob sends a signal to a running job.
func (c *Host) SignalJob(id string, sig int) error {
	return c.c.Put(fmt.Sprintf("/host/jobs/%s/signal/%d", id, sig), nil, nil)
}

// DiscoverdDeregisterJob requests a job to deregister from service discovery.
func (c *Host) DiscoverdDeregisterJob(id string) error {
	return c.c.Put(fmt.Sprintf("/host/jobs/%s/discoverd-deregister", id), nil, nil)
}

// StreamEvents about job state changes to ch. id may be "all" or a single
// job ID.
func (c *Host) StreamEvents(id string, ch chan *host.Event) (stream.Stream, error) {
	r := fmt.Sprintf("/host/jobs/%s", id)
	if id == "all" {
		r = "/host/jobs"
	}
	return c.c.ResumingStream("GET", r, ch)
}

// CreateVolume a new volume with the given configuration.
// When in doubt, use a providerId of "default".
func (c *Host) CreateVolume(providerId string, info *volume.Info) error {
	return c.c.Post(fmt.Sprintf("/storage/providers/%s/volumes", providerId), info, info)
}

// GetVolume gets a volume by ID
func (c *Host) GetVolume(volumeID string) (*volume.Info, error) {
	var volume volume.Info
	return &volume, c.c.Get(fmt.Sprintf("/storage/volumes/%s", volumeID), &volume)
}

// ListVolume returns a list of volume IDs
func (c *Host) ListVolumes() ([]*volume.Info, error) {
	var volumes []*volume.Info
	return volumes, c.c.Get("/storage/volumes", &volumes)
}

// ConfigureAuthKey persists an auth key in the target host's config. A
// systemd-managed daemon restarts so the key takes effect; otherwise the
// running daemon applies it in-process (start-flynn-host / vagrant-dev).
func (c *Host) ConfigureAuthKey(key string) error {
	return c.ConfigureHostSecrets(key, nil)
}

// ConfigureHostSecrets persists the host API key plus extra env (for example
// DISCOVERD_AUTH_KEY) in the target host's config. systemd-managed daemons
// restart; otherwise the running daemon applies the secrets in-process.
func (c *Host) ConfigureHostSecrets(key string, env map[string]string) error {
	return c.ConfigureHostSecretsWithJoinToken(key, "", env)
}

// ConfigureHostSecretsWithJoinToken is ConfigureHostSecrets plus the target
// host's one-time join token (FLYNN_HOST_JOIN_TOKEN from flynn-host init).
// A host without a key accepts a remote POST /host/auth-key only with it.
func (c *Host) ConfigureHostSecretsWithJoinToken(key, joinToken string, env map[string]string) error {
	body := map[string]interface{}{"key": key}
	if len(env) > 0 {
		body["env"] = env
	}
	if joinToken != "" {
		body["join_token"] = joinToken
	}
	return c.c.Post("/host/auth-key", body, nil)
}

// GetSecretsKey names the master keys of the stored secrets that the host has.
func (c *Host) GetSecretsKey() (*host.SecretsKeyInfo, error) {
	info := &host.SecretsKeyInfo{}
	return info, c.c.Get("/host/secrets-key", info)
}

// PutSecretsKey gives the master keys of the stored secrets to the host.
func (c *Host) PutSecretsKey(file *host.SecretsKeyFile) (*host.SecretsKeyInfo, error) {
	info := &host.SecretsKeyInfo{}
	return info, c.c.Put("/host/secrets-key", file, info)
}

// CleanupImageData removes orphaned image tmp/mnt dirs and unreferenced
// downloaded layer-cache files on the target host's local filesystem.
func (c *Host) CleanupImageData() error {
	hc := c.c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	} else if hc.Timeout == 0 {
		client := *hc
		client.Timeout = 5 * time.Minute
		hc = &client
	}
	client := *c.c
	client.HTTP = hc
	return client.Post("/host/cleanup-image-data", nil, nil)
}

// ReclaimDisk deletes leftover image material on the target host and waits
// for ZFS TRIM so a file-backed pool can punch holes in its vdev.
func (c *Host) ReclaimDisk() error {
	hc := c.c.HTTP
	const timeout = 15 * time.Minute
	if hc == nil {
		hc = &http.Client{Timeout: timeout}
	} else if hc.Timeout == 0 || hc.Timeout < timeout {
		client := *hc
		client.Timeout = timeout
		hc = &client
	}
	client := *c.c
	client.HTTP = hc
	return client.Post("/host/reclaim-disk", nil, nil)
}

// ApplyOverlay tells the host to exclude network from masquerade and to
// install the flannel.1 link route for it. network is the overlay CIDR.
func (c *Host) ApplyOverlay(network string) error {
	var out struct {
		Network string `json:"network"`
	}
	if err := c.c.Post("/host/overlay", map[string]string{"network": network}, &out); err != nil {
		return err
	}
	if out.Network != "" && out.Network != network {
		return fmt.Errorf("host applied %s, want %s", out.Network, network)
	}
	return nil
}

// CheckOverlay reports whether the host can reach addr over the overlay network.
func (c *Host) CheckOverlay(addr string) error {
	return c.c.Get("/host/overlay-check?addr="+url.QueryEscape(addr), nil)
}

// StreamVolumes streams volume events to the given channel
func (c *Host) StreamVolumes(ch chan *volume.Event) (stream.Stream, error) {
	return c.c.ResumingStream("GET", "/storage/volumes", ch)
}

// DestroyVolume deletes a volume by ID
func (c *Host) DestroyVolume(volumeID string) error {
	return c.c.Delete(fmt.Sprintf("/storage/volumes/%s", volumeID))
}

// Create snapshot creates a snapshot of a volume on a host.
func (c *Host) CreateSnapshot(volumeID string) (*volume.Info, error) {
	var res volume.Info
	err := c.c.Put(fmt.Sprintf("/storage/volumes/%s/snapshot", volumeID), nil, &res)
	return &res, err
}

// PullSnapshot requests the host pull a snapshot from another host onto one of
// its volumes. Returns the info for the new snapshot.
func (c *Host) PullSnapshot(receiveVolID string, sourceHostID string, sourceSnapID string) (*volume.Info, error) {
	var res volume.Info
	pull := volume.PullCoordinate{
		HostID:     sourceHostID,
		SnapshotID: sourceSnapID,
	}
	err := c.c.Post(fmt.Sprintf("/storage/volumes/%s/pull_snapshot", receiveVolID), pull, &res)
	return &res, err
}

// SendSnapshot requests transfer of volume snapshot data (this is used by other
// hosts in service of the PullSnapshot request).
func (c *Host) SendSnapshot(snapID string, assumeHaves []json.RawMessage) (io.ReadCloser, error) {
	header := http.Header{
		"Accept": []string{"application/vnd.zfs.snapshot-stream"},
	}
	res, err := c.c.RawReq("GET", fmt.Sprintf("/storage/volumes/%s/send", snapID), header, assumeHaves, nil)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// PullImages pulls images from a GitHub release or a custom base URL.
// If baseURL is non-empty, images are downloaded from that URL instead of GitHub.
func (c *Host) PullImages(repository, configDir, version, baseURL string, body io.Reader, ch chan *ct.ImagePullInfo) (stream.Stream, error) {
	header := http.Header{"Content-Type": {"application/octet-stream"}}
	query := make(url.Values)
	query.Set("repository", repository)
	query.Set("config-dir", configDir)
	query.Set("version", version)
	if baseURL != "" {
		query.Set("base-url", baseURL)
	}
	path := "/host/pull/images?" + query.Encode()
	return c.c.StreamWithHeader("POST", path, header, body, ch)
}

// PullBinariesAndConfig pulls binaries and config from a GitHub release or
// a custom base URL. If baseURL is non-empty, binaries are downloaded from
// that URL instead of GitHub. checksums is an optional filename→SHA-512 map
// from checksums.sha512; the receiving host verifies each gzipped binary
// before installing it.
func (c *Host) PullBinariesAndConfig(repository, binDir, configDir, version, baseURL string, checksums map[string]string) (map[string]string, error) {
	query := make(url.Values)
	query.Set("repository", repository)
	query.Set("bin-dir", binDir)
	query.Set("config-dir", configDir)
	query.Set("version", version)
	if baseURL != "" {
		query.Set("base-url", baseURL)
	}
	path := "/host/pull/binaries?" + query.Encode()
	var paths map[string]string
	return paths, c.c.Post(path, checksums, &paths)
}

func (c *Host) ResourceCheck(request host.ResourceCheck) error {
	return c.c.Post("/host/resource-check", request, nil)
}

func (c *Host) Update(name string, args ...string) (pid int, err error) {
	return c.update(&host.Command{
		Path: name,
		Args: args,
	})
}

func (c *Host) UpdateWithShutdownDelay(name string, delay time.Duration, args ...string) (pid int, err error) {
	return c.update(&host.Command{
		Path:          name,
		Args:          args,
		ShutdownDelay: &delay,
	})
}

func (c *Host) update(cmd *host.Command) (pid int, err error) {
	return cmd.PID, c.c.Post("/host/update", cmd, cmd)
}

// SystemctlRestart asks the remote daemon to restart itself via
// "systemctl restart flynn-host". The daemon spawns a detached
// subprocess and returns immediately; the actual restart happens
// ~2 seconds later so that the HTTP response reaches the caller.
func (c *Host) SystemctlRestart() error {
	var res map[string]string
	return c.c.Post("/host/systemctl-restart", nil, &res)
}

func (c *Host) UpdateTags(tags map[string]string) error {
	return c.c.Post("/host/tags", tags, nil)
}

func (c *Host) GetSinks() ([]*ct.Sink, error) {
	var sinks []*ct.Sink
	return sinks, c.c.Get("/sinks", &sinks)
}

func (c *Host) AddSink(info *ct.Sink) error {
	if info.ID == "" {
		return errors.New("missing ID")
	}
	return c.c.Put("/sinks/"+info.ID, info, nil)
}

func (c *Host) RemoveSink(id string) error {
	if id == "" {
		return errors.New("missing ID")
	}
	return c.c.Delete("/sinks/" + id)
}

// AddWebhook registers a webhook endpoint on the host.
// If id is empty, the server generates one. Headers, if non-nil, are sent
// on every webhook delivery (e.g. an auth token).
func (c *Host) AddWebhook(id, url string, headers map[string]string) (*host.WebhookConfig, error) {
	input := struct {
		ID      string            `json:"id,omitempty"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers,omitempty"`
	}{ID: id, URL: url, Headers: headers}
	var wh host.WebhookConfig
	return &wh, c.c.Post("/host/webhooks", &input, &wh)
}

// ListWebhooks returns all configured webhooks on the host.
func (c *Host) ListWebhooks() ([]*host.WebhookConfig, error) {
	var webhooks []*host.WebhookConfig
	return webhooks, c.c.Get("/host/webhooks", &webhooks)
}

// RemoveWebhook removes a webhook by ID.
func (c *Host) RemoveWebhook(id string) error {
	return c.c.Delete(fmt.Sprintf("/host/webhooks/%s", id))
}

// GetOverlayIP returns the netpolicy registration the host holds for one of
// its running jobs' overlay IPs, or nil when no starting or running job on
// the host has that IP.
func (c *Host) GetOverlayIP(ctx context.Context, ip string) (*host.OverlayIP, error) {
	var res host.OverlayIP
	err := c.c.GetWithContext(ctx, "/host/netpolicy/ips/"+ip, &res)
	if err == ErrNotFound || httphelper.IsObjectNotFoundError(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return &res, nil
}
