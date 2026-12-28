package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/julienschmidt/httprouter"
	"github.com/randy-girard/flynn/controller/buildadmit"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/cli"
	"github.com/randy-girard/flynn/host/config"
	"github.com/randy-girard/flynn/host/downloader"
	"github.com/randy-girard/flynn/host/logmux"
	"github.com/randy-girard/flynn/host/secretskey"
	host "github.com/randy-girard/flynn/host/types"
	volumeapi "github.com/randy-girard/flynn/host/volume/api"
	volumemanager "github.com/randy-girard/flynn/host/volume/manager"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/keepalive"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/shutdown"
	"github.com/randy-girard/flynn/pkg/sse"
)

type Host struct {
	state   *State
	backend Backend
	vman    *volumemanager.Manager
	sman    *logmux.SinkManager
	discMan *DiscoverdManager
	volAPI  *volumeapi.HTTPAPI
	id      string
	url     string

	statusMtx sync.RWMutex
	status    *host.HostStatus

	discoverdOnce sync.Once
	networkOnce   sync.Once

	listener net.Listener

	// updateMtx admits one POST /host/update at a time.
	updateMtx sync.Mutex

	maxJobConcurrency uint64

	// authMtx guards authKey and joinToken: POST /host/auth-key can set
	// them in-process while other requests read them. authConfigMtx
	// serializes POST /host/auth-key so two claims cannot both win.
	authMtx       sync.RWMutex
	authConfigMtx sync.Mutex
	authKey       string
	// joinToken is the one-time FLYNN_HOST_JOIN_TOKEN from flynn-host init.
	// While authKey is empty, a peer that is not this machine must present it
	// to POST /host/auth-key.
	joinToken string
	// configFile is host.json (config.DefaultPath when empty).
	configFile string

	// secretsKey has the master keys of the stored secrets (CORE-69).
	secretsKey *secretskey.Store

	webhookDispatcher *WebhookDispatcher

	log log15.Logger

	diskWatchStop    chan struct{}
	diskWatchOnce    sync.Once
	lastImageCleanup time.Time
	// imageCleanup, if set, replaces CleanupImageData during disk watch (tests).
	imageCleanup func() error
	zpoolName    string
}

// hostAuthKeyFromRequest returns the credential sent as Auth-Key or Basic password.
func hostAuthKeyFromRequest(r *http.Request) string {
	key := r.Header.Get("Auth-Key")
	if key == "" {
		_, key, _ = r.BasicAuth()
	}
	return key
}

// authKeyValid reports whether key matches the configured host API secret.
func (h *Host) authKeyValid(key string) bool {
	return secretEqual(h.currentAuthKey(), key)
}

// secretEqual compares a configured secret with a presented one in constant
// time. An empty configured secret never matches.
func secretEqual(want, got string) bool {
	if want == "" || got == "" || len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (h *Host) currentAuthKey() string {
	h.authMtx.RLock()
	defer h.authMtx.RUnlock()
	return h.authKey
}

func (h *Host) currentJoinToken() string {
	h.authMtx.RLock()
	defer h.authMtx.RUnlock()
	return h.joinToken
}

func (h *Host) hostConfigFile() string {
	if h.configFile != "" {
		return h.configFile
	}
	return config.DefaultPath
}

func writeHostUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="flynn-host"`)
	httphelper.Error(w, httphelper.JSONError{
		Code:    httphelper.UnauthorizedErrorCode,
		Message: "authentication required",
	})
}

// authMiddleware wraps an http.Handler and requires a valid Auth-Key header
// or Basic auth password matching the host's authKey.
//
// GET /host/status is always unauthenticated (health and bootstrap discovery).
// Once a key is set, GetStatus omits discoverd and flannel topology unless
// the request presents that key. With no key configured the full status is
// returned so bootstrap can still read it.
// When no authKey is configured:
//   - POST /host/auth-key reaches ConfigureAuthKey, which accepts it from
//     this machine, or from a peer that presents the one-time join token
//     written by flynn-host init (CORE-40). Without a join token a remote
//     claim is refused.
//   - every other non-status request fails closed unless it arrived from
//     this machine (TCP loopback, Unix socket, or a local interface IP).
//     discoverd, flannel, and flynn-builder notify --listen-ip, not 127.0.0.1.
//
// X-Forwarded-For is ignored. After a key is set, loopback is not a bypass;
// authKeyValid must succeed.
func (h *Host) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/host/status" && r.Method == "GET" {
			next.ServeHTTP(w, r)
			return
		}

		if h.currentAuthKey() == "" {
			if r.URL.Path == "/host/auth-key" && r.Method == "POST" {
				next.ServeHTTP(w, r)
				return
			}
			if httphelper.RequestFromLocalMachine(r) {
				next.ServeHTTP(w, r)
				return
			}
			writeHostUnauthorized(w)
			return
		}

		if !h.authKeyValid(hostAuthKeyFromRequest(r)) {
			writeHostUnauthorized(w)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// SEC-017: perIPRateLimiter tracks request counts per client IP to prevent
// API abuse and denial-of-service attacks.
type perIPRateLimiter struct {
	mu       sync.Mutex
	requests map[string]int
	limit    int
	window   time.Duration
}

func newPerIPRateLimiter(limit int, window time.Duration) *perIPRateLimiter {
	rl := &perIPRateLimiter{
		requests: make(map[string]int),
		limit:    limit,
		window:   window,
	}
	go func() {
		for range time.Tick(window) {
			rl.mu.Lock()
			rl.requests = make(map[string]int)
			rl.mu.Unlock()
		}
	}()
	return rl
}

func (rl *perIPRateLimiter) Allow(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.requests[ip]++
	return rl.requests[ip] <= rl.limit
}

// rateLimitMiddleware is always installed (CORE-40): a host that starts
// without a key and gets one in-process must still throttle guesses, and a
// keyless host must throttle remote join-token guesses.
func (h *Host) rateLimitMiddleware(next http.Handler) http.Handler {
	limiter := newPerIPRateLimiter(100, time.Minute) // 100 requests per minute per IP
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Exempt health checks from rate limiting
		if r.URL.Path == "/host/status" && r.Method == "GET" {
			next.ServeHTTP(w, r)
			return
		}
		// Requests authenticated with the host API key are trusted (controller,
		// CLI via controller, internal tooling). Per-IP limits still apply to
		// missing or wrong credentials so brute-force attempts remain throttled.
		// The controller issues many requests from one address, so a host with
		// a key must not limit it.
		if h.authKeyValid(hostAuthKeyFromRequest(r)) {
			next.ServeHTTP(w, r)
			return
		}
		// Before a key is set, bootstrap and the local daemons talk to this
		// host from this machine; only remote peers are limited.
		if h.currentAuthKey() == "" && httphelper.RequestFromLocalMachine(r) {
			next.ServeHTTP(w, r)
			return
		}
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip == "" {
			ip = r.RemoteAddr
		}
		if !limiter.Allow(ip) {
			httphelper.Error(w, httphelper.JSONError{
				Code:    httphelper.RatelimitedErrorCode,
				Message: "too many requests, try again later",
				Retry:   true,
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

var ErrNotFound = errors.New("host: unknown job")

// stateDBUnavailable turns the two "the state DB is going away" errors into a
// retryable 503: a host update is draining it (ErrDBClosing), or has closed
// it and the new daemon has not taken over yet (ErrDBClosed). The caller can
// retry here or use another host. Other errors pass through.
func stateDBUnavailable(err error) error {
	if err == ErrDBClosing || err == ErrDBClosed {
		return httphelper.JSONError{Code: httphelper.ServiceUnavailableErrorCode, Message: err.Error(), Retry: true}
	}
	return err
}

func (h *Host) StopJob(id string) error {
	return h.StopJobWithReason(id, "")
}

func (h *Host) StopJobWithReason(id, reason string) error {
	log := h.log.New("fn", "StopJob", "job.id", id, "reason", reason)

	log.Info("acquiring state database")
	if err := h.state.AcquireForRequest(); err != nil {
		log.Error("error acquiring state database", "err", err)
		return stateDBUnavailable(err)
	}
	defer h.state.Release()
	// Only a stop that goes ahead records its reason: the write needs the
	// database, and a refused stop must not mark the job.
	if strings.TrimSpace(reason) != "" {
		h.state.SetStopReason(id, reason)
	}

	job := h.state.GetJob(id)
	if job == nil {
		log.Warn("job not found")
		return ErrNotFound
	}
	switch job.Status {
	case host.StatusStarting:
		log.Info("job status is starting, marking it as stopped")
		h.state.SetForceStop(id)

		// if the job doesn't exist in the backend, mark it as done
		// to avoid it remaining in the starting state indefinitely
		if !h.backend.JobExists(id) {
			status := 0
			if host.RunsToEnd(job.Job) {
				status = host.StoppedExitStatus
			}
			h.state.SetStatusDone(id, status)
		}

		return nil
	case host.StatusRunning:
		log.Info("stopping job")
		return h.backend.Stop(id)
	default:
		// Terminal already. A second stop is success so DeleteJob does not
		// surface a 500 and leave the controller job stuck in stopping.
		log.Info("job already stopped")
		return nil
	}
}

func (h *Host) SignalJob(id string, sig int) error {
	log := h.log.New("fn", "SignalJob", "job.id", id, "sig", sig)

	job := h.state.GetJob(id)
	if job == nil {
		log.Warn("job not found")
		return ErrNotFound
	}
	log.Info("signalling job")
	return h.backend.Signal(id, sig)
}

func (h *Host) DiscoverdDeregisterJob(id string) error {
	log := h.log.New("fn", "DiscoverdDeregisterJob", "job.id", id)

	job := h.state.GetJob(id)
	if job == nil {
		log.Warn("job not found")
		return ErrNotFound
	}
	log.Info("deregistering job")
	return h.backend.DiscoverdDeregister(id)
}

func (h *Host) streamEvents(id string, w http.ResponseWriter) error {
	ch := h.state.AddListener(id)
	defer h.state.RemoveListener(id, ch)
	sse.ServeStream(w, ch, nil)
	return nil
}

func (h *Host) ConfigureNetworking(config *host.NetworkConfig) {
	log := h.log.New("fn", "ConfigureNetworking")

	if config.JobID != "" {
		log.Info("persisting flannel job_id", "job.id", config.JobID)
		if err := h.state.SetPersistentSlot("flannel", config.JobID); err != nil {
			log.Error("error assigning flannel to persistent slot")
		}
	}
	h.networkOnce.Do(func() {
		log.Info("configuring network", "subnet", config.Subnet, "mtu", config.MTU, "resolvers", config.Resolvers)
		if err := h.backend.ConfigureNetworking(config); err != nil {
			log.Error("error configuring network", "err", err)
			shutdown.Fatal(err)
		}

		h.statusMtx.Lock()
		h.status.Network = config
		h.statusMtx.Unlock()
	})
	h.statusMtx.Lock()
	if h.status.Network != nil {
		refresh := config.Overlay != "" && h.status.Network.Overlay != config.Overlay
		h.statusMtx.Unlock()
		if refresh {
			if _, err := h.ApplyOverlayNetwork(config.Overlay); err != nil {
				log.Error("error applying overlay", "err", err, "overlay", config.Overlay)
			}
		}
		h.statusMtx.Lock()
		if h.status.Network != nil {
			if config.JobID != "" {
				h.status.Network.JobID = config.JobID
			}
			// A notify that omits overlay must not wipe a CIDR overlay:set stored.
			h.backend.SetNetworkConfig(h.status.Network)
		}
	}
	h.statusMtx.Unlock()
}

// SetStatusNetwork publishes a previously-persisted NetworkConfig on HostStatus
// without (re)configuring the bridge. This lets clients (notably flannel's
// wrapper) learn the host's last-known subnet at startup and request the same
// subnet via -preferred-subnet so the bridge IP stays stable across reboots.
func (h *Host) SetStatusNetwork(config *host.NetworkConfig) {
	h.statusMtx.Lock()
	defer h.statusMtx.Unlock()
	if h.status.Network == nil {
		h.status.Network = config
	}
}

func (h *Host) ConfigureDiscoverd(config *host.DiscoverdConfig) {
	log := h.log.New("fn", "ConfigureDiscoverd")

	if config.JobID != "" {
		log.Info("persisting discoverd job_id", "job.id", config.JobID)
		if err := h.state.SetPersistentSlot("discoverd", config.JobID); err != nil {
			log.Error("error assigning discoverd to persistent slot")
		}
	}

	if config.URL != "" && config.DNS != "" {
		go h.discoverdOnce.Do(func() {
			log.Info("connecting to service discovery", "url", config.URL)
			if err := h.discMan.ConnectLocal(config.URL); err != nil {
				log.Error("error connecting to service discovery", "err", err)
				shutdown.Fatal(err)
			}
		})
	}

	h.statusMtx.Lock()
	h.status.Discoverd = config
	h.backend.SetDiscoverdConfig(h.status.Discoverd)
	h.statusMtx.Unlock()

	if config.URL != "" {
		h.volAPI.ConfigureClusterClient(config.URL)
	}
}

type jobAPI struct {
	host                  *Host
	addJobRateLimitBucket *RateLimitBucket
}

func (h *jobAPI) ListJobs(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		if err := h.host.streamEvents("all", w); err != nil {
			httphelper.Error(w, err)
		}
		return
	}
	var jobs map[string]*host.ActiveJob
	if r.FormValue("active") == "true" {
		jobs = h.host.state.GetActive()
	} else {
		jobs = h.host.state.Get()
	}
	httphelper.JSON(w, 200, jobs)
}

// GetOverlayIP returns the netpolicy registration for a running job's
// overlay IP, or 404 when no starting or running job on this host has it.
func (h *jobAPI) GetOverlayIP(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	ip := net.ParseIP(ps.ByName("ip"))
	if ip == nil {
		httphelper.ValidationError(w, "ip", "is not an IP address")
		return
	}
	job := h.host.state.ActiveJobByIP(ip)
	if job == nil || job.Config.HostNetwork {
		httphelper.ObjectNotFoundError(w, "no job has this overlay ip")
		return
	}
	httphelper.JSON(w, http.StatusOK, &host.OverlayIP{
		IP:    ip.String(),
		JobID: job.ID,
		Meta:  netpolicy.OverlayInstanceMeta(job),
	})
}

func (h *jobAPI) GetJob(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	id := ps.ByName("id")
	log := h.host.log.New("fn", "GetJob", "job.id", id)

	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		log.Info("streaming job events")
		if err := h.host.streamEvents(id, w); err != nil {
			log.Error("error streaming job events", "err", err)
			httphelper.Error(w, err)
		}
		return
	}

	job := h.host.state.GetJob(id)
	if job == nil {
		log.Warn("job not found")
		httphelper.ObjectNotFoundError(w, ErrNotFound.Error())
		return
	}
	httphelper.JSON(w, 200, job)
}

func (h *jobAPI) StopJob(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	id := ps.ByName("id")
	if err := h.host.StopJobWithReason(id, r.URL.Query().Get("reason")); err != nil {
		if errors.Is(err, ErrNotFound) {
			httphelper.ObjectNotFoundError(w, err.Error())
			return
		}
		httphelper.Error(w, err)
		return
	}
	w.WriteHeader(200)
}

func (h *jobAPI) DiscoverdDeregisterJob(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	id := ps.ByName("id")
	if err := h.host.DiscoverdDeregisterJob(id); err != nil {
		httphelper.Error(w, err)
		return
	}
	w.WriteHeader(200)
}

func (h *jobAPI) SignalJob(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	sig := ps.ByName("signal")
	if sig == "" {
		httphelper.ValidationError(w, "sig", "must not be empty")
		return
	}
	sigInt, err := strconv.Atoi(sig)
	if err != nil {
		httphelper.ValidationError(w, "sig", "must be an integer")
		return
	}
	id := ps.ByName("id")
	if err := h.host.SignalJob(id, sigInt); err != nil {
		httphelper.Error(w, err)
		return
	}
	w.WriteHeader(200)
}

func (h *jobAPI) PullImages(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	log := h.host.log.New("fn", "PullImages")
	r.Body.Close()

	query := r.URL.Query()
	repo := query.Get("repository")
	if repo == "" {
		repo = "randy-girard/flynn"
	}

	info := make(chan *ct.ImagePullInfo)
	stream := sse.NewStream(w, info, nil)
	go stream.Serve()

	var d *downloader.Downloader
	baseURL := query.Get("base-url")
	if baseURL != "" {
		d = downloader.NewWithBaseURL(baseURL, h.host.vman, query.Get("version"), log)
		log.Info("pulling images from base URL", "base_url", baseURL, "version", query.Get("version"))
	} else {
		d = downloader.New(repo, h.host.vman, query.Get("version"), log)
		log.Info("pulling images from GitHub", "repo", repo, "version", query.Get("version"))
	}
	if err := d.DownloadImages(query.Get("config-dir"), info); err != nil {
		log.Error("error pulling images", "err", err)
		stream.CloseWithError(err)
		return
	}

	stream.Wait()
}

func (h *jobAPI) PullBinariesAndConfig(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	log := h.host.log.New("fn", "PullBinariesAndConfig")
	var checksums map[string]string
	if err := json.NewDecoder(r.Body).Decode(&checksums); err != nil && err != io.EOF {
		r.Body.Close()
		httphelper.Error(w, err)
		return
	}
	r.Body.Close()

	query := r.URL.Query()
	repo := query.Get("repository")
	if repo == "" {
		repo = "randy-girard/flynn"
	}

	var d *downloader.Downloader
	baseURL := query.Get("base-url")
	if baseURL != "" {
		d = downloader.NewWithBaseURL(baseURL, h.host.vman, query.Get("version"), log)
		log.Info("downloading binaries from base URL", "base_url", baseURL, "version", query.Get("version"))
	} else {
		d = downloader.New(repo, h.host.vman, query.Get("version"), log)
		log.Info("downloading binaries from GitHub", "repo", repo, "version", query.Get("version"))
	}

	paths, err := d.DownloadBinaries(query.Get("bin-dir"), checksums)
	if err != nil {
		log.Error("error downloading binaries", "err", err)
		// Surface the underlying download error verbatim so the
		// orchestrator (flynn-host update) doesn't have to ssh into
		// each remote node to discover why the pull failed. Without
		// this, httphelper collapses the raw error to "unknown_error:
		// Something went wrong".
		httphelper.Error(w, httphelper.JSONError{
			Code:    httphelper.UnknownErrorCode,
			Message: fmt.Sprintf("failed to download binaries from %q: %s", baseURL, err),
		})
		return
	}

	log.Info("downloading config")
	configs, err := d.DownloadConfig(query.Get("config-dir"))
	if err != nil {
		log.Error("error downloading config", "err", err)
		httphelper.Error(w, httphelper.JSONError{
			Code:    httphelper.UnknownErrorCode,
			Message: fmt.Sprintf("failed to download config from %q: %s", baseURL, err),
		})
		return
	}
	for k, v := range configs {
		paths[k] = v
	}

	httphelper.JSON(w, 200, paths)
}

func (h *jobAPI) AddJob(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	// TODO(titanous): validate UUID
	id := ps.ByName("id")

	log := h.host.log.New("fn", "AddJob", "job.id", id)

	if !h.addJobRateLimitBucket.Take() {
		log.Warn("maximum concurrent AddJob calls running")
		httphelper.Error(w, httphelper.JSONError{
			Code:    httphelper.RatelimitedErrorCode,
			Message: "maximum concurrent AddJob calls running, try again later",
			Retry:   true,
		})
		return
	}

	if shutdown.IsActive() {
		log.Warn("refusing to start job due to active shutdown")
		httphelper.JSON(w, 500, struct{}{})
		h.addJobRateLimitBucket.Put()
		return
	}

	log.Info("decoding job")
	job := &host.Job{ID: id}
	if err := httphelper.DecodeJSON(r, job); err != nil {
		log.Error("error decoding job", "err", err)
		httphelper.Error(w, err)
		h.addJobRateLimitBucket.Put()
		return
	}
	compileID := job.ID
	if compileID == "" {
		compileID = id
	}
	if buildadmit.ForeignCompile(job.Metadata["flynn-controller.type"], compileID, h.host.id) {
		log.Warn("rejecting compile whose job id is not for this host")
		httphelper.ValidationError(w, "id", "compile job id is not for this host")
		h.addJobRateLimitBucket.Put()
		return
	}
	// Data-plane engines use the system partition but are not host-trusted.
	// Drop host network, host PID, device profiles, and bind mounts before the
	// system-job allow checks. /data volumes stay.
	netpolicy.StripDatastoreEscape(job)
	// SEC-008: reject HostNetwork/HostPIDNamespace unless the job is
	// host-trusted, and writable cgroups and device profiles unless it is
	// host-trusted or a build job. netpolicy.Classify is the only rule (a
	// tenant build type is never trusted, whatever marker it carries).
	trust := netpolicy.Classify(job)
	if job.Config.HostNetwork && !trust.HostTrusted {
		log.Warn("rejecting non-system job requesting host network")
		httphelper.ValidationError(w, "host_network", "only allowed for system jobs")
		h.addJobRateLimitBucket.Put()
		return
	}
	if job.Config.HostPIDNamespace && !trust.HostTrusted {
		log.Warn("rejecting non-system job requesting host PID namespace")
		httphelper.ValidationError(w, "host_pid_namespace", "only allowed for system jobs")
		h.addJobRateLimitBucket.Put()
		return
	}
	if !trust.HostTrusted && !trust.Build {
		if job.Config.WriteableCgroups {
			log.Warn("rejecting non-system job requesting writable cgroups")
			httphelper.ValidationError(w, "writeable_cgroups", "only allowed for system and build jobs")
			h.addJobRateLimitBucket.Put()
			return
		}
		if len(job.Profiles) > 0 {
			log.Warn("rejecting non-system job requesting device profiles")
			httphelper.ValidationError(w, "profiles", "zfs/kvm/loop profiles are only allowed for system jobs")
			h.addJobRateLimitBucket.Put()
			return
		}
	}

	if err := validateJobServices(job); err != nil {
		log.Warn("rejecting user job with a service it does not own", "err", err)
		httphelper.ValidationError(w, "ports", err.Error())
		h.addJobRateLimitBucket.Put()
		return
	}

	if len(job.Mountspecs) == 0 {
		log.Warn("rejecting job as no mountspecs set")
		httphelper.ValidationError(w, "mountspecs", "must be set")
		h.addJobRateLimitBucket.Put()
		return
	}
	if err := job.Config.ValidateVolumes(); err != nil {
		log.Warn("rejecting job with invalid volume binding", "err", err)
		httphelper.ValidationError(w, "volumes", err.Error())
		h.addJobRateLimitBucket.Put()
		return
	}

	if netpolicy.StampMissingAllow(job) {
		log.Warn("the controller did not say which datastores this job may open: it gets none")
	}

	log.Info("acquiring state database")
	if err := h.host.state.AcquireForRequest(); err != nil {
		log.Error("error acquiring state database", "err", err)
		httphelper.Error(w, stateDBUnavailable(err))
		h.addJobRateLimitBucket.Put()
		return
	}
	// The reference passes to the run goroutine below. Every other return
	// must drop it, or CloseDB (flynn-host update, shutdown) waits forever.
	handedOff := false
	defer func() {
		if !handedOff {
			h.host.state.Release()
		}
	}()

	if err := h.host.state.AddJob(job); err != nil {
		log.Error("error adding job to state database", "err", err)
		var busy ErrVolumesInUse
		switch {
		case err == ErrJobExists:
			httphelper.ConflictError(w, err.Error())
		case errors.As(err, &busy):
			// The caller's request is fine and so is this host: the
			// volume is held by another job here (CORE-24-F2).
			httphelper.Error(w, httphelper.JSONError{Code: httphelper.VolumesInUseErrorCode, Message: busy.Error()})
		default:
			httphelper.Error(w, err)
		}
		h.addJobRateLimitBucket.Put()
		return
	}

	handedOff = true
	go func() {
		log.Info("running job")
		err := h.host.backend.Run(job, nil, h.addJobRateLimitBucket)
		h.host.state.Release()
		if err != nil {
			log.Error("error running job", "err", err)
			h.host.state.SetStatusFailed(job.ID, err)
		}
		h.addJobRateLimitBucket.Put()
	}()

	// TODO(titanous): return 201 Accepted
	httphelper.JSON(w, 200, struct{}{})
}

func (h *jobAPI) ConfigureDiscoverd(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "ConfigureDiscoverd")

	log.Info("decoding config")
	config := &host.DiscoverdConfig{}
	if err := httphelper.DecodeJSON(r, config); err != nil {
		log.Error("error decoding config", "err", err)
		httphelper.Error(w, err)
		return
	}
	log.Info("config decoded", "url", config.URL, "dns", config.DNS)

	h.host.ConfigureDiscoverd(config)
}

func (h *jobAPI) ApplyOverlay(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "ApplyOverlay")
	var req struct {
		Network string `json:"network"`
	}
	if err := httphelper.DecodeJSON(r, &req); err != nil {
		httphelper.Error(w, err)
		return
	}
	network, err := h.host.ApplyOverlayNetwork(req.Network)
	if err != nil {
		log.Error("error applying overlay", "err", err)
		httphelper.Error(w, err)
		return
	}
	httphelper.JSON(w, http.StatusOK, map[string]string{"network": network})
}

func (h *jobAPI) ConfigureNetworking(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "ConfigureNetworking")

	log.Info("decoding config")
	config := &host.NetworkConfig{}
	if err := httphelper.DecodeJSON(r, config); err != nil {
		log.Error("error decoding config", "err", err)
		shutdown.Fatal(err)
	}

	// configure the network before returning a response in case the
	// network coordinator requires the bridge to be created (e.g.
	// when using flannel with the "alloc" backend)
	h.host.ConfigureNetworking(config)
}

func (h *jobAPI) GetStatus(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	h.host.statusMtx.RLock()
	stored := h.host.status
	h.host.statusMtx.RUnlock()
	var status *host.HostStatus
	if stored != nil {
		copied := *stored
		status = &copied
	}
	// Read the counter after releasing the status lock. A line can be
	// dropped between the copy and this load; the next status read sees it.
	if status != nil && h.host.state != nil && h.host.state.logMux != nil {
		status.LogDrops = h.host.state.logMux.Drops()
	}
	// No key yet: full status, including discoverd, for bootstrap and the
	// image builder. After the key is set, unauthenticated callers get
	// liveness only (id and URL stay so host discovery can match the dialed
	// peer). A valid Auth-Key or Basic password still receives the topology.
	// log_drops stays on the liveness body. It is a count, not log text.
	if h.host.currentAuthKey() != "" && !h.host.authKeyValid(hostAuthKeyFromRequest(r)) {
		status = status.Liveness()
	}
	httphelper.JSON(w, 200, status)
}

// GetJobStats returns runtime resource usage stats for a specific job/container.
func (h *jobAPI) GetJobStats(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	id := ps.ByName("id")
	log := h.host.log.New("fn", "GetJobStats", "job.id", id)

	stats, err := h.host.backend.GetJobStats(id)
	if err != nil {
		log.Error("error getting job stats", "err", err)
		httphelper.ObjectNotFoundError(w, err.Error())
		return
	}

	httphelper.JSON(w, 200, stats)
}

// GetAllJobsStats returns runtime resource usage stats for all jobs on this host.
func (h *jobAPI) GetAllJobsStats(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "GetAllJobsStats")

	stats, err := h.host.backend.GetAllJobsStats()
	if err != nil {
		log.Error("error getting all jobs stats", "err", err)
		httphelper.Error(w, err)
		return
	}

	httphelper.JSON(w, 200, stats)
}

// GetHostStats returns aggregated resource usage stats for the host.
func (h *jobAPI) GetHostStats(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "GetHostStats")

	stats, err := h.host.backend.GetHostStats()
	if err != nil {
		log.Error("error getting host stats", "err", err)
		httphelper.Error(w, err)
		return
	}

	httphelper.JSON(w, 200, stats)
}

func (h *jobAPI) UpdateTags(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	var tags map[string]string
	if err := httphelper.DecodeJSON(r, &tags); err != nil {
		httphelper.Error(w, err)
		return
	}
	if err := h.host.UpdateTags(tags); err != nil {
		httphelper.Error(w, err)
		return
	}
	w.WriteHeader(200)
}

func (h *Host) UpdateTags(tags map[string]string) error {
	h.statusMtx.Lock()
	defer h.statusMtx.Unlock()
	if err := h.discMan.UpdateTags(tags); err != nil {
		return err
	}
	h.status.Tags = mergeTagMap(h.status.Tags, tags)
	if tagUpdateTouchesCap(tags) {
		if err := cli.WriteDaemonTags(hostConfigPath(), h.status.Tags); err != nil {
			return err
		}
	}
	return nil
}

func checkPort(port host.Port) bool {
	l, err := net.Listen(port.Proto, fmt.Sprintf(":%d", port.Port))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

// ownJobPorts returns the set of "proto:port" pairs that are declared by the
// host's own currently running (or starting) Flynn jobs. It is used to avoid
// reporting Flynn's own services as resource conflicts, which makes bootstrap
// re-runnable after a partial/failed bootstrap left services listening.
func (h *Host) ownJobPorts() map[string]struct{} {
	owned := make(map[string]struct{})
	for _, job := range h.state.GetActive() {
		if job.Job == nil {
			continue
		}
		for _, p := range job.Job.Config.Ports {
			proto := p.Proto
			if proto == "" {
				proto = "tcp"
			}
			owned[fmt.Sprintf("%s:%d", proto, p.Port)] = struct{}{}
		}
	}
	return owned
}

func (h *jobAPI) ResourceCheck(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	var req host.ResourceCheck
	if err := httphelper.DecodeJSON(r, &req); err != nil {
		httphelper.Error(w, err)
		return
	}
	owned := h.host.ownJobPorts()
	var conflicts []host.Port
	for _, p := range req.Ports {
		if p.Proto == "" {
			p.Proto = "tcp"
		}
		// A port already bound by one of the host's own running Flynn jobs is
		// not a conflict: this is the expected state on a bootstrap re-run.
		if _, ok := owned[fmt.Sprintf("%s:%d", p.Proto, p.Port)]; ok {
			continue
		}
		if !checkPort(p) {
			conflicts = append(conflicts, p)
		}
	}
	if len(conflicts) > 0 {
		resp := host.ResourceCheck{Ports: conflicts}
		detail, err := json.Marshal(resp)
		if err != nil {
			httphelper.Error(w, err)
			return
		}
		httphelper.JSON(w, 409, &httphelper.JSONError{
			Code:    httphelper.ConflictErrorCode,
			Message: "Conflicting resources found",
			Detail:  detail,
		})
		return
	}
	httphelper.JSON(w, 200, struct{}{})
}

func (h *jobAPI) Update(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "Update")

	log.Info("decoding command")
	var cmd host.Command
	if err := httphelper.DecodeJSON(req, &cmd); err != nil {
		log.Error("error decoding command", "err", err)
		httphelper.Error(w, err)
		return
	}

	log.Info("updating host")
	err := h.host.Update(&cmd)
	if err != nil {
		if _, ok := err.(updateBusyError); ok {
			// nothing was closed: this daemon still serves, and the
			// update can be tried again
			httphelper.ServiceUnavailableError(w, err.Error())
			return
		}
		httphelper.Error(w, err)
		return
	}

	// send an ok response and then shutdown after a short delay to give
	// the response chance to reach the client.
	httphelper.JSON(w, http.StatusOK, cmd)
	delay := time.Second
	if cmd.ShutdownDelay != nil {
		delay = *cmd.ShutdownDelay
	}
	log.Info(fmt.Sprintf("shutting down in %s", delay))
	time.AfterFunc(delay, func() {
		log.Info("exiting")
		os.Exit(0)
	})
}

// SystemctlRestart handles POST /host/systemctl-restart by sending an OK
// response and then spawning a detached "systemctl restart flynn-host"
// subprocess. Because KillMode=process in the systemd unit, the detached
// systemctl process survives when systemd terminates the daemon. This
// provides a clean restart that systemd can track properly.
func (h *jobAPI) SystemctlRestart(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "SystemctlRestart")
	log.Info("systemctl restart requested")
	h.scheduleDaemonRestart(log, w)
}

// hostSecretEnvKeys are the only env keys POST /host/auth-key writes into
// host.json next to FLYNN_HOST_AUTH_KEY (CORE-40). The daemon loads every
// host.json env key at start, so anything else (LD_PRELOAD, PATH, ...) would
// run in the root daemon.
var hostSecretEnvKeys = map[string]bool{
	"DISCOVERD_AUTH_KEY": true,
	"AUTH_KEY":           true,
	"CONTROLLER_KEY":     true,
	"DISCOVERD":          true,
}

// ConfigureAuthKey handles POST /host/auth-key.
//
// With a key set, the request must present it. Without one (a fresh host
// before bootstrap, or a new host waiting to join), the claim is accepted
// from this machine (loopback, Unix socket, a local interface IP), or from a
// peer that sends the host's one-time join token (FLYNN_HOST_JOIN_TOKEN from
// flynn-host init) as join_token. A keyless host with no join token refuses
// remote claims. The join token is deleted once a key is set. Only the
// cluster secrets in hostSecretEnvKeys may be written as env.
func (h *jobAPI) ConfigureAuthKey(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "ConfigureAuthKey")

	// One claim at a time, so the keyless check and the write are atomic.
	h.host.authConfigMtx.Lock()
	defer h.host.authConfigMtx.Unlock()

	current := h.host.currentAuthKey()
	if current != "" && !h.host.authKeyValid(hostAuthKeyFromRequest(req)) {
		writeHostUnauthorized(w)
		return
	}

	var input struct {
		Key       string            `json:"key"`
		Env       map[string]string `json:"env,omitempty"`
		JoinToken string            `json:"join_token,omitempty"`
	}
	if err := httphelper.DecodeJSON(req, &input); err != nil {
		httphelper.Error(w, err)
		return
	}

	if current == "" && !httphelper.RequestFromLocalMachine(req) {
		joinToken := h.host.currentJoinToken()
		if joinToken == "" {
			log.Warn("refused remote auth-key claim on a host with no key and no join token", "remote", req.RemoteAddr)
			httphelper.Error(w, httphelper.JSONError{
				Code: httphelper.ForbiddenErrorCode,
				Message: "this host has no auth key and no join token, so it only accepts POST /host/auth-key from this machine; " +
					"run flynn-host init --join-token=TOKEN (or export FLYNN_HOST_AUTH_KEY before flynn-host init) on every host " +
					"and run flynn-host bootstrap with the same FLYNN_HOST_JOIN_TOKEN",
			})
			return
		}
		if !secretEqual(joinToken, input.JoinToken) {
			log.Warn("refused remote auth-key claim with a missing or wrong join token", "remote", req.RemoteAddr)
			writeHostUnauthorized(w)
			return
		}
	}

	if input.Key == "" {
		httphelper.Error(w, httphelper.JSONError{
			Code:    httphelper.ValidationErrorCode,
			Message: "missing auth key",
		})
		return
	}
	for k := range input.Env {
		if !hostSecretEnvKeys[k] {
			httphelper.Error(w, httphelper.JSONError{
				Code:    httphelper.ValidationErrorCode,
				Message: fmt.Sprintf("env key %q is not allowed; only DISCOVERD_AUTH_KEY, AUTH_KEY, CONTROLLER_KEY and DISCOVERD can be set", k),
			})
			return
		}
	}

	kv := map[string]string{"FLYNN_HOST_AUTH_KEY": input.Key}
	for k, v := range input.Env {
		kv[k] = v
	}
	// The join token is one-time: a host with a key never needs it again.
	kv["FLYNN_HOST_JOIN_TOKEN"] = ""
	if err := config.SetEnv(h.host.hostConfigFile(), kv); err != nil {
		log.Error("error writing host auth key", "err", err)
		httphelper.Error(w, httphelper.JSONError{
			Code:    httphelper.UnknownErrorCode,
			Message: fmt.Sprintf("write %s: %s", h.host.hostConfigFile(), err),
		})
		return
	}

	// systemd units restart so host.json env is loaded at process start.
	// start-flynn-host / vagrant-dev use start-stop-daemon, so
	// `systemctl restart flynn-host` never replaces this pid and bootstrap
	// waitForHostAuth times out on GET /host/status (Auth stays false).
	if !daemonManagedBySystemd() {
		h.host.enableAuthInProcess(input.Key, kv)
		log.Info("host auth key applied in-process", "reason", "not systemd-managed")
		httphelper.JSON(w, http.StatusOK, map[string]string{"status": "configured"})
		return
	}

	// Hold the key in memory until systemd replaces this process, so the old
	// daemon refuses a second keyless claim during the restart window.
	// status.Auth stays false so bootstrap still waits for the restart.
	h.host.setAuthKey(input.Key)
	log.Info("host auth key configured, scheduling restart")
	h.scheduleDaemonRestart(log, w)
}

// daemonManagedBySystemd reports whether this flynn-host process is a
// systemd unit. systemd sets INVOCATION_ID; start-stop-daemon does not.
func daemonManagedBySystemd() bool {
	return os.Getenv("INVOCATION_ID") != ""
}

// enableAuthInProcess loads the cluster key and host.json env into this
// running daemon so GET /host/status reports Auth and later jobs inherit
// DISCOVERD_AUTH_KEY without a restart.
func (h *Host) enableAuthInProcess(key string, env map[string]string) {
	h.setAuthKey(key)
	h.statusMtx.Lock()
	if h.status == nil {
		h.status = &host.HostStatus{}
	}
	h.status.Auth = key != ""
	h.statusMtx.Unlock()
	for k, v := range env {
		if k == "" {
			continue
		}
		if v == "" {
			os.Unsetenv(k)
			continue
		}
		os.Setenv(k, v)
	}
}

// setAuthKey stores the host API key. Once a key is set the one-time join
// token is cleared, in memory and in this process's environment.
func (h *Host) setAuthKey(key string) {
	h.authMtx.Lock()
	h.authKey = key
	if key != "" {
		h.joinToken = ""
	}
	h.authMtx.Unlock()
	if key != "" {
		os.Unsetenv("FLYNN_HOST_JOIN_TOKEN")
	}
}

func (h *jobAPI) scheduleDaemonRestart(log log15.Logger, w http.ResponseWriter) {
	cmd := exec.Command("bash", "-c", "sleep 2 && systemctl restart flynn-host")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		log.Error("failed to spawn systemctl restart", "err", err)
		httphelper.Error(w, fmt.Errorf("failed to initiate restart: %s", err))
		return
	}

	log.Info("systemctl restart scheduled", "pid", cmd.Process.Pid)
	httphelper.JSON(w, http.StatusOK, map[string]string{"status": "restarting"})
}

func (h *jobAPI) CleanupImageData(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "CleanupImageData")
	if err := h.host.CleanupImageData(); err != nil {
		log.Error("error cleaning image data", "err", err)
		httphelper.Error(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *jobAPI) ReclaimDisk(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
	log := h.host.log.New("fn", "ReclaimDisk")
	if err := h.host.ReclaimDisk(); err != nil {
		log.Error("error reclaiming disk", "err", err)
		httphelper.Error(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *jobAPI) RegisterRoutes(r *httprouter.Router) error {
	r.GET("/host/jobs", h.ListJobs)
	r.GET("/host/jobs/:id", h.GetJob)
	r.PUT("/host/jobs/:id", h.AddJob)
	r.DELETE("/host/jobs/:id", h.StopJob)
	r.PUT("/host/jobs/:id/discoverd-deregister", h.DiscoverdDeregisterJob)
	r.GET("/host/netpolicy/ips/:ip", h.GetOverlayIP)
	r.PUT("/host/jobs/:id/signal/:signal", h.SignalJob)
	r.GET("/host/jobs/:id/stats", h.GetJobStats)
	r.POST("/host/pull/images", h.PullImages)
	r.POST("/host/pull/binaries", h.PullBinariesAndConfig)
	r.POST("/host/discoverd", h.ConfigureDiscoverd)
	r.POST("/host/network", h.ConfigureNetworking)
	r.POST("/host/overlay", h.ApplyOverlay)
	r.GET("/host/status", h.GetStatus)
	r.GET("/host/stats", h.GetHostStats)
	r.GET("/host/jobs-stats", h.GetAllJobsStats)
	r.POST("/host/resource-check", h.ResourceCheck)
	r.POST("/host/cleanup-image-data", h.CleanupImageData)
	r.POST("/host/reclaim-disk", h.ReclaimDisk)
	r.POST("/host/update", h.Update)
	r.POST("/host/systemctl-restart", h.SystemctlRestart)
	r.POST("/host/auth-key", h.ConfigureAuthKey)
	r.GET("/host/secrets-key", h.GetSecretsKey)
	r.PUT("/host/secrets-key", h.PutSecretsKey)
	r.POST("/host/tags", h.UpdateTags)
	r.POST("/host/webhooks", h.AddWebhook)
	r.GET("/host/webhooks", h.ListWebhooks)
	r.DELETE("/host/webhooks/:id", h.RemoveWebhook)
	return nil
}

func (h *jobAPI) AddWebhook(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	var input struct {
		ID      string            `json:"id"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers,omitempty"`
	}
	if err := httphelper.DecodeJSON(r, &input); err != nil {
		httphelper.Error(w, err)
		return
	}
	if input.URL == "" {
		httphelper.ValidationError(w, "url", "url is required")
		return
	}
	id := input.ID
	if id == "" {
		id = random.UUID()
	}
	wh := &host.WebhookConfig{
		ID:        id,
		URL:       input.URL,
		Headers:   input.Headers,
		CreatedAt: time.Now().UTC(),
	}
	if err := h.host.state.AddWebhook(wh); err != nil {
		httphelper.Error(w, err)
		return
	}
	httphelper.JSON(w, http.StatusOK, wh)
}

func (h *jobAPI) ListWebhooks(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	webhooks := h.host.state.ListWebhooks()
	httphelper.JSON(w, http.StatusOK, webhooks)
}

func (h *jobAPI) RemoveWebhook(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
	id := ps.ByName("id")
	if err := h.host.state.RemoveWebhook(id); err != nil {
		httphelper.Error(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Host) ServeHTTP() {
	r := httprouter.New()

	r.POST("/attach", newAttachHandler(h.state, h.backend, h.log).ServeHTTP)

	jobAPI := &jobAPI{
		host:                  h,
		addJobRateLimitBucket: NewRateLimitBucket(h.maxJobConcurrency),
	}
	jobAPI.RegisterRoutes(r)

	h.volAPI.RegisterRoutes(r)

	h.sman.RegisterRoutes(r)

	// SEC-017: when host auth is enabled, per-IP limit applies only to clients
	// without a valid Auth-Key / Basic password (controller path is exempt).
	go http.Serve(h.listener, h.rateLimitMiddleware(h.authMiddleware(httphelper.ContextInjector("host", httphelper.NewRequestLogger(r)))))
}

func (h *Host) OpenDBs() error {
	if err := h.state.OpenDB(); err != nil {
		return err
	}
	if err := h.sman.OpenDB(); err != nil {
		return err
	}
	return h.vman.OpenDB()
}

func (h *Host) CloseDBs() error {
	if err := h.state.CloseDB(); err != nil {
		return err
	}
	if err := h.sman.CloseDB(); err != nil {
		return err
	}
	return h.vman.CloseDB()
}

// closeDBsForUpdate is CloseDBs for an update that already holds the volume
// DB through vman.LockDBForClose.
func (h *Host) closeDBsForUpdate() error {
	// On an early return the volume database lock is given back: the
	// caller exits, and the exit handlers close that database.
	if err := h.state.CloseDB(); err != nil {
		h.vman.UnlockDBForClose()
		return err
	}
	if err := h.sman.CloseDB(); err != nil {
		h.vman.UnlockDBForClose()
		return err
	}
	return h.vman.CloseLockedDB()
}

func (h *Host) OpenLogs(buffers host.LogBuffers) error {
	return h.backend.OpenLogs(buffers)
}

func (h *Host) CloseLogs() (host.LogBuffers, error) {
	return h.backend.CloseLogs()
}

func (h *Host) startDiskWatch() {
	if h.diskWatchStop != nil {
		return
	}
	h.diskWatchStop = make(chan struct{})
	go h.watchDisk()
}

func (h *Host) watchDisk() {
	ticker := time.NewTicker(diskWatchInterval)
	defer ticker.Stop()
	h.checkHostDisk()
	for {
		select {
		case <-h.diskWatchStop:
			return
		case <-ticker.C:
			h.checkHostDisk()
		}
	}
}

func (h *Host) runImageCleanup() error {
	if h.imageCleanup != nil {
		return h.imageCleanup()
	}
	return h.CleanupImageData()
}

func (h *Host) checkHostDisk() {
	if h.backend == nil {
		return
	}
	now := time.Now()
	stats, err := h.backend.GetHostStats()
	if err != nil {
		stats = nil
	}
	if shouldReclaimImageData(stats, h.lastImageCleanup, now) {
		if cErr := h.runImageCleanup(); cErr != nil {
			if h.log != nil {
				h.log.Error("image cleanup failed", "err", cErr)
			}
		} else {
			h.lastImageCleanup = now
			if h.log != nil && stats != nil && (diskLow(stats) || diskOutOfSpace(stats)) {
				h.log.Info("reclaimed unused image data", "path", stats.DiskPath, "free_bytes", stats.DiskFreeBytes)
			}
		}
		stats, err = h.backend.GetHostStats()
		if err != nil {
			return
		}
	}
	if stats == nil || !diskOutOfSpace(stats) {
		return
	}
	if h.log != nil {
		h.log.Error("host disk out of space", "path", stats.DiskPath, "free_bytes", stats.DiskFreeBytes, "used_percent", diskUsedPercent(stats))
	}
	if h.webhookDispatcher != nil {
		h.webhookDispatcher.SendDiskFull("Host disk out of space", "", nil, diskFullMetadata(stats))
	}
}

func (h *Host) stopDiskWatch() {
	h.diskWatchOnce.Do(func() {
		if h.diskWatchStop != nil {
			close(h.diskWatchStop)
		}
	})
}

func (h *Host) Close() error {
	h.stopDiskWatch()
	// closeListener, not a plain Close: a failed update can leave the shared
	// socket in blocking mode, and Close would then wait for an Accept that
	// only returns when the next connection arrives.
	return closeListener(h.listener)
}

func newHTTPListener(addr string) (net.Listener, error) {
	fdEnv := os.Getenv("FLYNN_HTTP_FD")
	if fdEnv == "" {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, err
		}
		return keepalive.Listener(l), nil
	}
	fd, err := strconv.Atoi(fdEnv)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "http")
	defer file.Close()
	return net.FileListener(file)
}

// RateLimitBucket implements a Token Bucket using a buffered channel
type RateLimitBucket struct {
	ch chan struct{}
}

func NewRateLimitBucket(size uint64) *RateLimitBucket {
	return &RateLimitBucket{ch: make(chan struct{}, size)}
}

// Take attempts to take a token from the bucket, returning whether or not a
// token was taken
func (r *RateLimitBucket) Take() bool {
	select {
	case r.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

// Wait takes the next available token
func (r *RateLimitBucket) Wait() {
	r.ch <- struct{}{}
}

// Put returns a token to the bucket
func (r *RateLimitBucket) Put() {
	<-r.ch
}
