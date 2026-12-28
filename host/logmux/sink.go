package logmux

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/julienschmidt/httprouter"
	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/logaggregator/buffer"
	"github.com/randy-girard/flynn/logaggregator/client"
	"github.com/randy-girard/flynn/logaggregator/utils"
	"github.com/randy-girard/flynn/pkg/dialer"
	hh "github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/lru"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/syslog/rfc5424"
	"github.com/randy-girard/flynn/pkg/syslog/rfc6587"
	"github.com/randy-girard/flynn/pkg/tlsconfig"
	bolt "go.etcd.io/bbolt"
)

var SinkExistsError = errors.New("sink with that id already exists")
var SinkNotFoundError = errors.New("sink with that id couldn't be found")

type SinkManager struct {
	mtx    sync.RWMutex
	mux    *Mux
	logger log15.Logger
	sinks  map[string]managedSink
	state  JobStateGetter
	// clusterAddrs is where an AppSink never connects to, besides what is not public.
	clusterAddrs func() ([]netip.Prefix, error)

	// aggregatorKey resolves the cluster key for the logaggregator API. It
	// has its own lock so a slow lookup never holds up sink changes.
	keyMtx        sync.Mutex
	aggregatorKey func() string
	appLister     func() ([]string, error)

	dbPath string
	db     *bolt.DB

	closed     bool
	shutdownCh chan struct{}
}

type JobStateGetter interface {
	GetJob(id string) *host.ActiveJob
}

func NewSinkManager(dbPath string, mux *Mux, state JobStateGetter, logger log15.Logger) *SinkManager {
	return &SinkManager{
		dbPath:     dbPath,
		mux:        mux,
		logger:     logger,
		sinks:      make(map[string]managedSink),
		state:      state,
		shutdownCh: make(chan struct{}),
	}
}

type SinkHTTPAPI struct {
	sm *SinkManager
}

func (s *SinkHTTPAPI) GetSinks(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	s.sm.mtx.RLock()
	sinks := make([]*ct.Sink, 0, len(s.sm.sinks))
	for _, s := range s.sm.sinks {
		info := s.Info()
		sinks = append(sinks, &ct.Sink{
			ID:          info.ID,
			Kind:        info.Kind,
			Config:      &info.Config,
			HostManaged: info.HostManaged,
			AppID:       info.AppID,
			Dropped:     droppedLines(s),
		})
	}
	s.sm.mtx.RUnlock()
	hh.JSON(w, 200, sinks)
}

func (s *SinkHTTPAPI) AddSink(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	var info SinkInfo
	if err := hh.DecodeJSON(req, &info); err != nil {
		hh.Error(w, err)
		return
	}
	err := s.sm.AddSink(ps.ByName("id"), &info)
	if err != nil && err != SinkExistsError {
		hh.Error(w, err)
		return
	}
	hh.JSON(w, 200, info)
}

func (s *SinkHTTPAPI) RemoveSink(w http.ResponseWriter, req *http.Request, ps httprouter.Params) {
	err := s.sm.RemoveSink(ps.ByName("id"))
	if err == SinkNotFoundError {
		hh.ObjectNotFoundError(w, err.Error())
		return
	} else if err != nil {
		hh.Error(w, err)
		return
	}
	hh.JSON(w, 200, struct{}{})
}

func (sm *SinkManager) RegisterRoutes(r *httprouter.Router) {
	api := &SinkHTTPAPI{sm}
	r.GET("/sinks", api.GetSinks)
	r.PUT("/sinks/:id", api.AddSink)
	r.DELETE("/sinks/:id", api.RemoveSink)
}

// OpenDB opens the persistence DB and starts the sinks in it. After a CloseDB, for a host
// update that failed, it starts the sinks that this process has (CORE-71).
func (sm *SinkManager) OpenDB() error {
	sm.mtx.Lock()
	defer sm.mtx.Unlock()
	if sm.dbPath == "" || sm.db != nil {
		return nil
	}

	// open database file
	if err := os.MkdirAll(filepath.Dir(sm.dbPath), 0755); err != nil {
		return fmt.Errorf("could not mkdir for sink persistence db: %s", err)
	}
	db, err := bolt.Open(sm.dbPath, 0600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("could not open sink persistence db: %s", err)
	}

	// create buckets if they don't already exist
	if err := db.Update(func(tx *bolt.Tx) error {
		tx.CreateBucketIfNotExists([]byte("sinks"))
		return nil
	}); err != nil {
		return fmt.Errorf("could not initialise sink persistence db: %s", err)
	}
	sm.db = db

	if sm.closed {
		sm.closed, sm.shutdownCh = false, make(chan struct{})
		if err := sm.restart(); err != nil {
			return err
		}
	} else if err := sm.restore(); err != nil { // restore previous state if any
		return err
	}

	// start persistence routine
	go sm.persistSinks(sm.shutdownCh)
	go sm.watchOldLogs(sm.shutdownCh)
	return nil
}

// restart starts every sink again that a CloseDB has ended. discoverd can have named a
// new logaggregator since, or taken one away: what this process has counts, not the DB.
func (sm *SinkManager) restart() error {
	stored := make(map[string]struct{})
	if err := sm.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("sinks")).ForEach(func(k, _ []byte) error {
			stored[string(k)] = struct{}{}
			return nil
		})
	}); err != nil {
		return err
	}
	for id, old := range sm.sinks {
		sink, err := sm.newSink(old.Info())
		if err != nil {
			sm.logger.Warn("skipping sink", "id", id, "err", err)
			continue
		}
		sm.sinks[id] = sink
		stored[id] = struct{}{}
		sm.start(sink)
	}
	for id := range stored {
		if err := sm.persistSink(id); err != nil {
			return err
		}
	}
	return nil
}

func (sm *SinkManager) CloseDB() error {
	sm.mtx.Lock()
	defer sm.mtx.Unlock()

	// Shutdown persistence routine
	if !sm.closed {
		sm.closed = true
		close(sm.shutdownCh)
	}

	for id, s := range sm.sinks {
		s.Shutdown()
		sm.persistSink(id)
	}

	if sm.db == nil {
		return nil
	}
	if err := sm.db.Close(); err != nil {
		return err
	}
	sm.db = nil
	return nil
}

type SinkInfo struct {
	ID          string            `json:"id"`
	Kind        ct.SinkKind       `json:"kind"`
	Cursor      *utils.HostCursor `json:"cursor,omitempty"`
	Config      json.RawMessage   `json:"config"`
	HostManaged bool              `json:"host_managed"`
	AppID       string            `json:"app_id,omitempty"`
}

func (sm *SinkManager) restore() error {
	// read back from buckets into in-memory structure
	return sm.db.View(func(tx *bolt.Tx) error {
		sinkBucket := tx.Bucket([]byte("sinks"))
		return sinkBucket.ForEach(func(k, v []byte) error {
			sinkInfo := &SinkInfo{}
			if err := json.Unmarshal(v, sinkInfo); err != nil {
				return fmt.Errorf("failed to deserialize sink info: %s", err)
			}
			if err := sm.addSink(string(k), sinkInfo, false); err != nil {
				if sm.logger != nil {
					sm.logger.Warn("skipping sink", "id", string(k), "kind", sinkInfo.Kind, "err", err)
				}
				return nil
			}
			return nil
		})
	})
}

// managedSink is what the SinkManager needs of a sink. All but an AppSink are a Sink as well.
type managedSink interface {
	Info() *SinkInfo
	Shutdown()
}

func (sm *SinkManager) start(sink managedSink) {
	switch s := sink.(type) {
	case *AppSink:
		sm.mux.addAppSink(s)
		go s.run(sm.mux)
	case Sink:
		go sm.mux.addSink(s)
	}
}

func (sm *SinkManager) newSink(s *SinkInfo) (managedSink, error) {
	switch s.Kind {
	case ct.SinkKindAppSyslog:
		return newAppSink(sm, s)
	case ct.SinkKindLogaggregator:
		return NewLogAggregatorSink(sm, s)
	case ct.SinkKindSyslog:
		return NewSyslogSink(sm, s)
	default:
		return nil, fmt.Errorf("unknown sink kind: %q", s.Kind)
	}
}

var ErrDBClosed = errors.New("sink DB closed")

func (sm *SinkManager) persistSink(id string) error {
	if sm.db == nil {
		return ErrDBClosed
	}
	if err := sm.db.Update(func(tx *bolt.Tx) error {
		sinkBucket := tx.Bucket([]byte("sinks"))
		k := []byte(id)

		// remove sink from database if not found in current sinks
		sink, sinkExists := sm.sinks[id]
		if !sinkExists {
			sinkBucket.Delete(k)
			return nil
		}

		// serialize sink info and persist to disk
		b, err := json.Marshal(sink.Info())
		if err != nil {
			return fmt.Errorf("failed to serialize sink info: %s", err)
		}
		err = sinkBucket.Put(k, b)
		if err != nil {
			return fmt.Errorf("failed to persist sink info to boltdb: %s", err)
		}
		return nil
	}); err != nil {
		return err
	}
	return nil
}

func (sm *SinkManager) persistSinks(shutdownCh chan struct{}) {
	log := sm.logger.New("fn", "persistSinks")
	log.Info("starting sink persistence routine")
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-shutdownCh:
			return
		case <-ticker.C:
			sm.persistCursors(log)
		}
	}
}

func (sm *SinkManager) persistCursors(log log15.Logger) {
	sm.mtx.Lock()
	defer sm.mtx.Unlock()
	for id, sink := range sm.sinks {
		if _, ok := sink.(*AppSink); ok {
			continue // it has no cursor, and there can be many: each write waits for the disk
		}
		if err := sm.persistSink(id); err != nil {
			log.Warn("error persisting sink", "sink.id", id, "err", err)
		}
	}
}

func (sm *SinkManager) AddSink(id string, s *SinkInfo) error {
	sm.mtx.Lock()
	defer sm.mtx.Unlock()

	return sm.addSink(id, s, true)
}

func (sm *SinkManager) addSink(id string, s *SinkInfo, persist bool) error {
	if _, ok := sm.sinks[id]; ok {
		// TODO: handle sink config change
		return SinkExistsError
	}
	sink, err := sm.newSink(s)
	if err != nil {
		return err
	}
	sm.sinks[id] = sink
	if persist {
		if err := sm.persistSink(id); err != nil {
			return err
		}
	}
	sm.start(sink)
	return nil
}

func (sm *SinkManager) RemoveSink(id string) error {
	sm.mtx.Lock()
	defer sm.mtx.Unlock()

	return sm.removeSink(id)
}

func (sm *SinkManager) removeSink(id string) error {
	if s, ok := sm.sinks[id]; !ok {
		return SinkNotFoundError
	} else {
		s.Shutdown()
	}
	delete(sm.sinks, id)
	return sm.persistSink(id)
}

func (sm *SinkManager) StreamToAggregators(s discoverd.Service) error {
	log := sm.logger.New("fn", "StreamToAggregators")
	ch := make(chan *discoverd.Event)
	_, err := s.Watch(ch)
	if err != nil {
		log.Error("failed to connect to discoverd watch", "error", err)
		return err
	}
	log.Info("connected to discoverd watch")
	sm.mtx.RLock()
	initial := make(map[string]struct{})
	for id, sink := range sm.sinks {
		if sink.Info().Kind == ct.SinkKindLogaggregator && sink.Info().HostManaged == true {
			initial[id] = struct{}{}
		}
	}
	sm.mtx.RUnlock()

	go func() {
		for e := range ch {
			switch e.Kind {
			case discoverd.EventKindUp:
				if _, ok := initial[e.Instance.Addr]; ok {
					delete(initial, e.Instance.Addr)
					continue // skip adding as we already have this sink.
				}
				log.Info("connecting to new aggregator", "addr", e.Instance.Addr)
				cfg, _ := json.Marshal(ct.LogAggregatorSinkConfig{Addr: e.Instance.Addr})
				info := &SinkInfo{ID: e.Instance.Addr, Kind: ct.SinkKindLogaggregator, Config: cfg, HostManaged: true}
				sm.AddSink(e.Instance.Addr, info)
			case discoverd.EventKindDown:
				log.Info("disconnecting from aggregator", "addr", e.Instance.Addr)
				sm.RemoveSink(e.Instance.Addr)
			case discoverd.EventKindCurrent:
				for id := range initial {
					log.Info("removing stale aggregator", "addr", id)
					delete(initial, id)
					sm.RemoveSink(id)
				}
			}
		}
	}()
	return nil
}

type Sink interface {
	Info() *SinkInfo
	Name() string
	Connect() error
	Close()
	GetCursor(hostID string) (*utils.HostCursor, error)
	Write(m message) error
	Shutdown()
	ShutdownCh() chan struct{}
}

type LogAggregatorSink struct {
	sm *SinkManager

	id          string
	logger      log15.Logger
	addr        string
	hostManaged bool
	appID       string

	conn             net.Conn
	aggregatorClient *client.Client

	// limits is what the aggregator advertised on the last GetCursor.
	limitsMtx sync.Mutex
	limits    resendLimits

	shutdownOnce sync.Once
	shutdownCh   chan struct{}
}

// aggregatorAPIURL is the logaggregator HTTP API for a sink's syslog host.
// Tests point it at a local server.
var aggregatorAPIURL = func(host string) string { return "http://" + host }

// SetAggregatorKey sets how logaggregator sinks find the cluster key the
// logaggregator API requires (EDGE-04). It is called on every connect, so a
// key that was not resolvable at boot is picked up on the next reconnect.
func (sm *SinkManager) SetAggregatorKey(f func() string) {
	sm.keyMtx.Lock()
	defer sm.keyMtx.Unlock()
	sm.aggregatorKey = f
}

// SetAppLister sets how logaggregator sinks, and watchOldLogs, list the app ids the
// controller knows (EDGE-85).
func (sm *SinkManager) SetAppLister(f func() ([]string, error)) {
	sm.keyMtx.Lock()
	defer sm.keyMtx.Unlock()
	sm.appLister = f
}

func (sm *SinkManager) aggregatorAPIKey() string {
	sm.keyMtx.Lock()
	f := sm.aggregatorKey
	sm.keyMtx.Unlock()
	if f == nil {
		return ""
	}
	return f()
}

func NewLogAggregatorSink(sm *SinkManager, info *SinkInfo) (*LogAggregatorSink, error) {
	cfg := &ct.LogAggregatorSinkConfig{}
	if err := json.Unmarshal(info.Config, cfg); err != nil {
		return nil, err
	}
	return &LogAggregatorSink{
		sm:          sm,
		id:          info.ID,
		addr:        cfg.Addr,
		hostManaged: info.HostManaged,
		appID:       info.AppID,
		shutdownCh:  make(chan struct{}),
	}, nil
}

func (s *LogAggregatorSink) Name() string {
	return s.addr
}

func (s *LogAggregatorSink) Info() *SinkInfo {
	config, _ := json.Marshal(ct.LogAggregatorSinkConfig{Addr: s.addr})
	return &SinkInfo{
		ID:          s.id,
		Kind:        ct.SinkKindLogaggregator,
		Config:      config,
		HostManaged: s.hostManaged,
		AppID:       s.appID,
	}
}

func (s *LogAggregatorSink) Connect() error {
	// Connect TCP connection to aggregator
	conn, err := dialer.Retry.Dial("tcp", s.addr)
	if err != nil {
		return err
	}
	// Connect to logaggregator HTTP endpoint
	host, _, _ := net.SplitHostPort(s.addr)
	c, err := client.NewWithKey(aggregatorAPIURL(host), s.sm.aggregatorAPIKey())
	if err != nil {
		conn.Close()
		return err
	}
	s.conn = conn
	s.aggregatorClient = c
	return nil
}

func (s *LogAggregatorSink) Close() {
	if s.conn != nil {
		s.conn.Close()
	}
}

func (s *LogAggregatorSink) GetCursor(hostID string) (*utils.HostCursor, error) {
	cursors, bl, err := s.aggregatorClient.GetCursorsWithLimits()
	// An aggregator that does not say keeps the standard ring and may keep
	// lines of any age (one from before LOG_BUFFER_TTL kept them forever).
	limits := resendLimits{Lines: buffer.DefaultCapacity}
	if bl.Lines > 0 {
		limits.Lines = bl.Lines
	}
	limits.MaxAge = bl.TTL
	s.limitsMtx.Lock()
	s.limits = limits
	s.limitsMtx.Unlock()
	if err != nil {
		return nil, err
	}
	var aggCursor *utils.HostCursor
	if c, ok := cursors[hostID]; ok {
		aggCursor = &c
	}
	return aggCursor, nil
}

// resendLimits is how much of each app's history the aggregator keeps, as it
// said on the last GetCursor (EDGE-85). The resend sends no more.
func (s *LogAggregatorSink) resendLimits() resendLimits {
	s.limitsMtx.Lock()
	defer s.limitsMtx.Unlock()
	return s.limits
}

// knownApps returns the app ids the controller has. Lines of any other app
// id would recreate the ring of a deleted app on the aggregator. An empty
// list is an error: it would skip every app.
func (s *LogAggregatorSink) knownApps() (map[string]bool, error) { return s.sm.knownApps() }

func (sm *SinkManager) knownApps() (map[string]bool, error) {
	sm.keyMtx.Lock()
	f := sm.appLister
	sm.keyMtx.Unlock()
	if f == nil {
		return nil, errors.New("no app lister")
	}
	ids, err := f()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, errors.New("the controller listed no apps")
	}
	known := make(map[string]bool, len(ids))
	for _, id := range ids {
		known[id] = true
	}
	return known, nil
}

func (s *LogAggregatorSink) Write(m message) error {
	appID, system := s.sm.jobMeta(m)
	if !ct.AcceptSinkLog("", s.appID, appID, system) {
		return nil
	}
	return writeFrame(s.conn, rfc6587.Bytes(m.Message), s.shutdownCh)
}

// sinkWriteTimeouts are the write deadlines for one line. After a timeout
// the rest of the line is written under the next one, so a sink that stalls
// for a few seconds (an aggregator busy taking a resend from every host)
// does not cost a reconnect. The last timeout fails the write.
var sinkWriteTimeouts = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}

// writeFrame writes b to conn, going on after a write timeout with the next
// deadline in sinkWriteTimeouts, until stop is closed.
func writeFrame(conn net.Conn, b []byte, stop <-chan struct{}) error {
	var err error
	for _, d := range sinkWriteTimeouts {
		conn.SetWriteDeadline(time.Now().Add(d))
		var n int
		n, err = conn.Write(b)
		b = b[n:]
		if err == nil {
			return nil
		}
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			return err
		}
		select {
		case <-stop:
			return err
		default:
		}
	}
	return err
}

func (s *LogAggregatorSink) Shutdown() {
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
}

func (s *LogAggregatorSink) ShutdownCh() chan struct{} {
	return s.shutdownCh
}

// SyslogSink is a flexible sink that can connect to TCP/TLS endpoints that use syslog framing.
// The prefix of the message can be customised using a template.
type SyslogSink struct {
	sm *SinkManager

	id             string
	url            string
	prefix         string
	useIDs         bool
	insecure       bool
	structuredData bool
	format         ct.SyslogFormat
	appID          string
	scope          string

	mtx          sync.RWMutex
	cache        *lru.Cache
	cursor       *utils.HostCursor
	template     *template.Template
	conn         net.Conn
	shutdownOnce sync.Once
	shutdownCh   chan struct{}
}

func NewSyslogSink(sm *SinkManager, info *SinkInfo) (sink *SyslogSink, err error) {
	cfg := &ct.SyslogSinkConfig{}
	if err := json.Unmarshal(info.Config, cfg); err != nil {
		return nil, err
	}
	var t *template.Template
	if cfg.Prefix != "" {
		t, err = template.New("").Parse(cfg.Prefix)
		if err != nil {
			return nil, err
		}
	}
	format := cfg.Format
	if format == "" {
		format = ct.SyslogFormatRFC6587
	}
	scope, err := ct.ParseSinkScope(cfg.Scope)
	if err != nil {
		return nil, err
	}

	return &SyslogSink{
		sm:             sm,
		id:             info.ID,
		url:            cfg.URL,
		prefix:         cfg.Prefix,
		useIDs:         cfg.UseIDs,
		insecure:       cfg.Insecure,
		structuredData: cfg.StructuredData,
		format:         format,
		appID:          info.AppID,
		scope:          scope,
		cache:          lru.New(1000),
		template:       t,
		cursor:         info.Cursor,
		shutdownCh:     make(chan struct{}),
	}, nil
}

func (s *SyslogSink) Name() string {
	return s.url
}

func (s *SyslogSink) Info() *SinkInfo {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	config, _ := json.Marshal(ct.SyslogSinkConfig{
		URL:            s.url,
		Prefix:         s.prefix,
		UseIDs:         s.useIDs,
		Insecure:       s.insecure,
		StructuredData: s.structuredData,
		Format:         s.format,
		Scope:          s.scope,
	})
	return &SinkInfo{
		ID:     s.id,
		Kind:   ct.SinkKindSyslog,
		Config: config,
		Cursor: s.cursor,
		AppID:  s.appID,
	}
}

var syslogDialer = &net.Dialer{
	Timeout: 10 * time.Second,
}

func (s *SyslogSink) Connect() error {
	u, err := url.Parse(s.url)
	if err != nil {
		return err
	}
	host, port, _ := net.SplitHostPort(u.Host)
	if port == "" {
		port = "514"
	}
	addr := net.JoinHostPort(host, port)
	var conn net.Conn
	switch u.Scheme {
	case "syslog":
		conn, err = syslogDialer.Dial("tcp", addr)
	case "syslog+tls":
		tlsConfig := tlsconfig.SecureCiphers(&tls.Config{})
		if s.insecure {
			tlsConfig.InsecureSkipVerify = true
		}
		conn, err = tls.DialWithDialer(syslogDialer, "tcp", addr, tlsConfig)
	default:
		return fmt.Errorf("unknown protocol %s", u.Scheme)
	}
	if err != nil {
		return err
	}
	s.conn = conn
	return nil
}

func (s *SyslogSink) GetCursor(_ string) (*utils.HostCursor, error) {
	s.mtx.RLock()
	defer s.mtx.RUnlock()
	return s.cursor, nil
}

// Parses JobID and ProcType from header ProcID field
// Always returns JobID, returns ProcType if available
func parseProcID(procID []byte) (string, string) {
	procTypeID := strings.SplitN(string(procID), ".", 2)
	if len(procTypeID) == 2 {
		return procTypeID[1], procTypeID[0]
	}
	return procTypeID[0], ""
}

var msgSep = []byte{' '}

type cachedJob struct {
	AppName string
	Prefix  []byte
}

func (sm *SinkManager) jobAppID(m message) string {
	appID, _ := sm.jobMeta(m)
	return appID
}

func (sm *SinkManager) jobMeta(m message) (appID string, system bool) {
	jobID, _ := parseProcID(m.Message.ProcID)
	job := sm.state.GetJob(jobID)
	if job != nil && job.Job != nil {
		appID = job.Job.Metadata["flynn-controller.app"]
		system = netpolicy.IsSystemJob(job.Job)
	}
	return appID, system
}

func (s *SyslogSink) Write(m message) error {
	appID, system := s.sm.jobMeta(m)
	if !ct.AcceptSinkLog(s.scope, s.appID, appID, system) {
		return nil
	}
	// Lookup job in cache
	var appName string
	var prefix []byte
	if cached, ok := s.cache.Get(string(m.Message.ProcID)); ok {
		if c, ok := cached.(cachedJob); ok {
			appName = c.AppName
			prefix = c.Prefix
		}
	}

	var updateCache bool
	// Get the job name if the cache hasn't been populated yet
	var job *host.ActiveJob
	if appName == "" {
		jobID, _ := parseProcID(m.Message.ProcID)
		job = s.sm.state.GetJob(jobID)
		if job != nil && job.Job != nil {
			appName = job.Job.Metadata["flynn-controller.app_name"]
			updateCache = true
		}
	}

	// If not in the cache execute the template
	if s.template != nil && prefix == nil {
		if job != nil && job.Job != nil {
			var buf bytes.Buffer
			if err := s.template.Execute(&buf, job.Job); err != nil {
				return err
			}
			prefix = buf.Bytes()
			updateCache = true
		}
	}

	// Update the cache with app name and prefix
	if updateCache {
		s.cache.Add(string(m.Message.ProcID), cachedJob{
			AppName: appName,
			Prefix:  prefix,
		})
	}

	// Copy the message as we need to mutate it, this also drops structured data
	msg := rfc5424.NewMessage(&m.Message.Header, m.Message.Msg)
	if s.structuredData {
		msg.StructuredData = make([]byte, len(m.Message.StructuredData))
		copy(msg.StructuredData, m.Message.StructuredData)
	}

	// Overwrite syslog APP_NAME with controller app name unless IDs are to be used
	if !s.useIDs {
		msg.AppName = []byte(appName)
	}

	// Write to the remote syslog
	if err := writeFrame(s.conn, encodeLine(s.format, prefix, msg), s.shutdownCh); err != nil {
		return err
	}

	// Cursor needs to be mutex protected to prevent race when persisting to
	// disk. It is the newest line written: a resend interleaves older lines
	// with live ones.
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.cursor == nil || m.HostCursor.After(*s.cursor) {
		s.cursor = m.HostCursor
	}
	return nil
}

// encodeLine is msg as it is sent. msg is changed.
func encodeLine(format ct.SyslogFormat, prefix []byte, msg *rfc5424.Message) []byte {
	if format == ct.SyslogFormatPrefixedNewline {
		return bytes.Join([][]byte{prefix, {' '}, msg.Bytes(), {'\n'}}, nil)
	}
	if len(prefix) != 0 {
		msg.Msg = bytes.Join([][]byte{prefix, msg.Msg}, msgSep)
	}
	if format == ct.SyslogFormatNewline {
		return append(msg.Bytes(), '\n')
	}
	return rfc6587.Bytes(msg)
}

func (s *SyslogSink) Close() {
	if s.conn != nil {
		s.conn.Close()
	}
}

func (s *SyslogSink) Shutdown() {
	s.shutdownOnce.Do(func() { close(s.shutdownCh) })
}

func (s *SyslogSink) ShutdownCh() chan struct{} {
	return s.shutdownCh
}
