package logmux

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	"github.com/randy-girard/flynn/pkg/publicaddr"
	"github.com/randy-girard/flynn/pkg/syslog/rfc5424"
	"github.com/randy-girard/flynn/pkg/tlsconfig"
)

const (
	// appSinkQueue is how many bytes one AppSink keeps for a target that is away or slow.
	appSinkQueue = 512 << 10
	// appSinkShare is what each one can keep when all together have used up appSinkQueues.
	appSinkShare = 32 << 10
	// appSinkLineCost is what a line costs besides its text.
	appSinkLineCost = 256
	// appSinkTellEvery is how often at most the app hears that its log sink does not work.
	appSinkTellEvery = 10 * time.Minute
)

// These change in tests only.
var (
	// appSinkQueues is how many bytes all log sinks of users on this host keep together.
	appSinkQueues int64 = 64 << 20
	// appSinkRate is how many bytes a second one of them sends. It can send one second of it
	// at once.
	appSinkRate = 1 << 20
	// appSinkIdle is how long a connection stays open without a line.
	appSinkIdle = 10 * time.Minute
	// appSinkTimeout is for DNS, the connection and TLS together, and for the write of a line.
	appSinkTimeout  = 15 * time.Second
	appSinkPublic   = publicaddr.Is
	appSinkResolver *net.Resolver
)

// AppSink sends the lines of one app to a syslog server that a user of the app chose. That user
// is no cluster admin, so the host gives nothing else away for it:
//
//   - It gets the lines of the user jobs of its app (Config.UserJob), as they come. It does not
//     read the log files or listen to the firehose, where the lines of all apps are.
//   - Each connection goes to an address of the public internet that is not one of this cluster.
//     That is checked when DNS has answered.
//   - A target that is slow or away costs lines of this sink. It holds up no job and no other
//     sink, and the memory for it is limited.
type AppSink struct {
	sm     *SinkManager
	info   SinkInfo
	cfg    *ct.SyslogSinkConfig
	host   string
	port   string
	tls    bool
	logger log15.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}

	mtx      sync.Mutex
	queue    []appLine
	size     int
	dropped  uint64
	failures int   // for the tests, as is err
	err      error // of the last failure

	// These belong to run.
	free time.Time // when all that was sent is paid for with appSinkRate
	told time.Time
}

// appLine is a line, or the gap where lost lines were dropped.
type appLine struct {
	msg  rfc5424.Message
	lost uint64
	cost int
}

func newAppSink(sm *SinkManager, info *SinkInfo) (*AppSink, error) {
	if info.AppID == "" {
		return nil, errors.New("a log sink of an app needs the ID of the app")
	}
	cfg, err := ct.ParseAppSyslogConfig(&info.Config)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, errors.New("bad URL")
	}
	s := &AppSink{
		sm: sm,
		info: SinkInfo{
			ID:     info.ID,
			Kind:   ct.SinkKindAppSyslog,
			Config: append(json.RawMessage(nil), info.Config...),
			AppID:  info.AppID,
		},
		cfg:    cfg,
		host:   u.Hostname(),
		port:   u.Port(),
		tls:    u.Scheme == "syslog+tls",
		logger: sm.logger.New("sink.id", info.ID, "app.id", info.AppID),
		wake:   make(chan struct{}, 1),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

// SetClusterAddrs sets how a log sink of a user learns the addresses of the cluster, where it
// never connects to. Without an answer it does not connect at all.
func (sm *SinkManager) SetClusterAddrs(f func() ([]netip.Prefix, error)) {
	sm.keyMtx.Lock()
	defer sm.keyMtx.Unlock()
	sm.clusterAddrs = f
}

// Info has the config as it came: the scheduler compares it with the one of the controller.
func (s *AppSink) Info() *SinkInfo {
	info := s.info
	return &info
}

func (s *AppSink) Shutdown() { s.cancel() }

// String is for logs. It has no secret.
func (s *AppSink) String() string {
	return fmt.Sprintf("log sink %s to %s", s.info.ID, net.JoinHostPort(s.host, s.port))
}

func droppedLines(sink managedSink) uint64 {
	if s, ok := sink.(*AppSink); ok {
		s.mtx.Lock()
		defer s.mtx.Unlock()
		return s.dropped
	}
	return 0
}

func (m *Mux) addAppSink(s *AppSink) {
	m.appSinksMtx.Lock()
	defer m.appSinksMtx.Unlock()
	if m.appSinks[s.info.AppID] == nil {
		m.appSinks[s.info.AppID] = make(map[*AppSink]struct{})
	}
	m.appSinks[s.info.AppID][s] = struct{}{}
}

func (m *Mux) removeAppSink(s *AppSink) {
	m.appSinksMtx.Lock()
	defer m.appSinksMtx.Unlock()
	delete(m.appSinks[s.info.AppID], s)
	if len(m.appSinks[s.info.AppID]) == 0 {
		delete(m.appSinks, s.info.AppID)
	}
}

// toAppSinks hands a line of the job of c to the log sinks that users of its app made. It never
// waits for one of them.
func (m *Mux) toAppSinks(c *Config, msg *rfc5424.Message) {
	if !c.UserJob {
		return
	}
	switch logagg.MsgID(msg.MsgID) {
	case logagg.MsgIDStdout, logagg.MsgIDStderr, logagg.MsgIDSystem:
	default:
		return // flynn-init logs for the operator
	}
	m.appSinksMtx.RLock()
	defer m.appSinksMtx.RUnlock()
	for s := range m.appSinks[c.AppID] {
		s.put(c.AppName, msg, &m.appSinkBytes)
	}
}

// put takes a line when there is room. After a drop it takes none until half of the queue is
// sent, so that the target hears of one gap and not of many.
func (s *AppSink) put(appName string, msg *rfc5424.Message, all *atomic.Int64) {
	line := *msg
	line.StructuredData = nil
	if !s.cfg.UseIDs && appName != "" {
		line.AppName = []byte(appName)
	}
	cost := len(msg.Msg) + appSinkLineCost

	s.mtx.Lock()
	defer s.mtx.Unlock()
	defer func() {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}()
	size, last := s.size+cost, len(s.queue)-1
	gap := last >= 0 && s.queue[last].lost > 0
	if size > appSinkQueue || gap && size > appSinkQueue/2 ||
		size > appSinkShare && all.Load()+int64(cost) > appSinkQueues {
		s.dropped++
		if gap {
			s.queue[last].lost++
		} else {
			line.Msg = nil
			s.queue = append(s.queue, appLine{msg: line, lost: 1})
		}
		return
	}
	s.queue = append(s.queue, appLine{msg: line, cost: cost})
	s.size = size
	all.Add(int64(cost))
}

// first is the oldest line. It stays in the queue until done.
func (s *AppSink) first() (appLine, bool) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if len(s.queue) == 0 {
		return appLine{}, false
	}
	return s.queue[0], true
}

func (s *AppSink) done(l appLine, all *atomic.Int64) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.queue[0].lost > l.lost {
		s.queue[0].lost -= l.lost // the gap grew while it was sent
		return
	}
	s.queue[0] = appLine{}
	s.queue = s.queue[1:]
	s.size -= l.cost
	all.Add(-int64(l.cost))
}

// run sends the lines until Shutdown. It connects when there is one.
func (s *AppSink) run(m *Mux) {
	defer func() {
		m.removeAppSink(s) // after this nobody puts a line
		s.mtx.Lock()
		defer s.mtx.Unlock()
		m.appSinkBytes.Add(-int64(s.size))
		s.queue, s.size = nil, 0
	}()
	for {
		if _, ok := s.first(); !ok {
			select {
			case <-s.wake:
				continue
			case <-s.ctx.Done():
				return
			}
		}
		start := time.Now()
		conn, err := s.connect()
		if err == nil {
			err = s.send(conn, &m.appSinkBytes)
			conn.Close()
		}
		if s.ctx.Err() != nil {
			return
		}
		if err != nil {
			s.failed(m, err)
			start = time.Now()
		}
		// Also when all went well: a target can close each connection after one line.
		if !s.sleep(time.Until(start.Add(sinkReconnectDelay))) {
			return
		}
	}
}

func (s *AppSink) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// errNotPublic says nothing about the address: DNS inside of a network can answer with one that
// is not for the users of an app.
var (
	errNotPublic    = errors.New("the address is not public")
	errClusterAddr  = errors.New("the address is one of this cluster")
	errTargetClosed = errors.New("the target closed the connection")
)

func (s *AppSink) connect() (net.Conn, error) {
	s.sm.keyMtx.Lock()
	clusterAddrs := s.sm.clusterAddrs
	s.sm.keyMtx.Unlock()
	if clusterAddrs == nil {
		return nil, errors.New("the addresses of the cluster are not known")
	}
	cluster, err := clusterAddrs()
	if err != nil {
		return nil, fmt.Errorf("the addresses of the cluster are not known: %s", err)
	}

	ctx, cancel := context.WithTimeout(s.ctx, appSinkTimeout)
	defer cancel()
	d := &net.Dialer{
		Resolver: appSinkResolver,
		// Here is the address that the socket connects to, whatever DNS said before.
		Control: func(_, address string, _ syscall.RawConn) error { return checkAppSinkAddr(address, cluster) },
	}
	host := s.host
	if _, err := netip.ParseAddr(host); err != nil {
		host += "." // no search domain of this host
	}
	// IPv4 only: the IPv6 addresses of the other hosts are not known.
	conn, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(host, s.port))
	if err != nil {
		return nil, err
	}
	if !s.tls {
		return conn, nil
	}
	tlsConn := tls.Client(conn, tlsconfig.SecureCiphers(&tls.Config{ServerName: s.host, InsecureSkipVerify: s.cfg.Insecure}))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return tlsConn, nil
}

func checkAppSinkAddr(address string, cluster []netip.Prefix) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return errNotPublic
	}
	ip := ap.Addr().Unmap()
	if !appSinkPublic(ip) {
		return errNotPublic
	}
	for _, p := range cluster {
		if p.Contains(ip) {
			return errClusterAddr
		}
	}
	return nil
}

// send writes the lines to conn. It returns nil when none came for appSinkIdle.
func (s *AppSink) send(conn net.Conn, all *atomic.Int64) error {
	// A write to a target that takes nothing ends with the sink.
	defer context.AfterFunc(s.ctx, func() { conn.Close() })()
	// The target has nothing to say. The read ends when it closes the connection.
	closed := make(chan struct{})
	go func() {
		if _, err := conn.Read(make([]byte, 1)); err != nil {
			close(closed)
		}
	}()
	idle := time.NewTimer(appSinkIdle)
	defer idle.Stop()
	for {
		select {
		case <-closed:
			return errTargetClosed
		default:
		}
		line, ok := s.first()
		if !ok {
			idle.Reset(appSinkIdle)
			select {
			case <-s.wake:
				continue
			case <-closed:
				if _, ok := s.first(); !ok {
					return nil // nothing is lost: connect again with the next line
				}
				return errTargetClosed
			case <-idle.C:
				return nil
			case <-s.ctx.Done():
				return s.ctx.Err()
			}
		}
		data := s.encode(line)
		conn.SetWriteDeadline(time.Now().Add(appSinkTimeout))
		if _, err := conn.Write(data); err != nil {
			return err
		}
		s.done(line, all)
		if !s.pay(len(data)) {
			return s.ctx.Err()
		}
	}
}

// pay waits until the sink can send again after n bytes.
func (s *AppSink) pay(n int) bool {
	if past := time.Now().Add(-time.Second); s.free.Before(past) {
		s.free = past
	}
	s.free = s.free.Add(time.Duration(n) * time.Second / time.Duration(appSinkRate))
	if d := time.Until(s.free); d > 0 {
		return s.sleep(d)
	}
	return true
}

func (s *AppSink) encode(l appLine) []byte {
	if l.lost > 0 {
		l.msg.ProcID, l.msg.MsgID = []byte("log-sink"), []byte(logagg.MsgIDSystem)
		l.msg.Msg = []byte(fmt.Sprintf("%d lines were not sent to this log sink: they came faster than it took them", l.lost))
	}
	return encodeLine(s.cfg.Format, []byte(s.cfg.Prefix), &l.msg)
}

// failed tells the operator in the log of the host, and the users in the log of their app.
func (s *AppSink) failed(m *Mux, err error) {
	s.mtx.Lock()
	s.failures++
	s.err = err
	s.mtx.Unlock()
	if !s.told.IsZero() && time.Since(s.told) < appSinkTellEvery {
		return
	}
	s.told = time.Now()
	s.logger.Warn("a log sink of an app cannot send", "target", net.JoinHostPort(s.host, s.port), "err", err)
	reason := "the connection failed"
	var dns *net.DNSError
	var ne net.Error
	switch {
	case errors.Is(err, errNotPublic):
		reason = errNotPublic.Error()
	case errors.Is(err, errClusterAddr):
		reason = errClusterAddr.Error()
	case errors.Is(err, errTargetClosed):
		reason = errTargetClosed.Error()
	case errors.As(err, &dns):
		reason = "DNS has no IPv4 address for it"
	case errors.As(err, &ne) && ne.Timeout():
		reason = "it does not answer in time"
	case errors.As(err, new(*tls.CertificateVerificationError)):
		reason = "its certificate is not good"
	}
	// Not a line of a job, so it goes to no log sink of a user.
	m.Write(logagg.MsgIDSystem, &Config{AppID: s.info.AppID, HostID: m.hostID, JobID: "log-sink"},
		fmt.Sprintf("log sink %s cannot send to %s: %s", s.info.ID, net.JoinHostPort(s.host, s.port), reason))
}
