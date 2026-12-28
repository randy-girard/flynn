package logmux

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/miekg/dns"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	"github.com/randy-girard/flynn/pkg/syslog/rfc5424"
	"github.com/randy-girard/flynn/pkg/tlscert"
	bolt "go.etcd.io/bbolt"
)

// testDNS answers every name with the address that is set.
type testDNS struct{ addr atomic.Value }

func (d *testDNS) set(ip string) { d.addr.Store(ip) }

func (d *testDNS) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	m := new(dns.Msg)
	m.SetReply(req)
	q := req.Question[0]
	hdr := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: q.Qclass}
	switch ip := net.ParseIP(d.addr.Load().(string)); {
	case q.Qtype == dns.TypeA && ip.To4() != nil:
		m.Answer = []dns.RR{&dns.A{Hdr: hdr, A: ip}}
	case q.Qtype == dns.TypeAAAA && ip.To4() == nil:
		m.Answer = []dns.RR{&dns.AAAA{Hdr: hdr, AAAA: ip}}
	}
	w.WriteMsg(m)
}

func startTestDNS(t *testing.T) *testDNS {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &testDNS{}
	d.set("127.0.0.1")
	srv := &dns.Server{PacketConn: pc, Handler: d}
	go srv.ActivateAndServe()
	old := appSinkResolver
	appSinkResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
	t.Cleanup(func() { appSinkResolver = old; srv.Shutdown() })
	return d
}

// loopbackIsPublic lets a test send to itself. All other checks stay.
func loopbackIsPublic(t *testing.T) *atomic.Bool {
	old, is := appSinkPublic, &atomic.Bool{}
	is.Store(true)
	appSinkPublic = func(a netip.Addr) bool { return is.Load() && a.IsLoopback() || old(a) }
	t.Cleanup(func() { appSinkPublic = old })
	return is
}

func quickReconnect(t *testing.T) {
	old := sinkReconnectDelay
	sinkReconnectDelay = 20 * time.Millisecond
	t.Cleanup(func() { sinkReconnectDelay = old })
}

func appSinkInfo(app, url string) *SinkInfo {
	cfg, _ := json.Marshal(ct.SyslogSinkConfig{URL: url, Prefix: "key-1", Format: ct.SyslogFormatNewline})
	return &SinkInfo{ID: "s-" + app, Kind: ct.SinkKindAppSyslog, AppID: app, Config: cfg}
}

func newAppSinkManager(t *testing.T, mux *Mux) *SinkManager {
	t.Helper()
	logger := log15.New()
	logger.SetHandler(log15.DiscardHandler())
	sm := NewSinkManager(filepath.Join(t.TempDir(), "sinks.bolt"), mux, noJobs{}, logger)
	sm.SetClusterAddrs(func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("198.41.0.4/32")}, nil })
	if err := sm.OpenDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sm.CloseDB()
		sinksEnd(t, mux) // before the variables of the test are set back
	})
	return sm
}

func sinksEnd(t *testing.T, mux *Mux) {
	t.Helper()
	eventually(t, "the sinks end", func() bool {
		mux.appSinksMtx.RLock()
		defer mux.appSinksMtx.RUnlock()
		return len(mux.appSinks) == 0
	})
}

// target is a syslog server on the loopback address, with a name for it.
func target(t *testing.T) (url string, l net.Listener) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return fmt.Sprintf("syslog://logs.example.com:%d", l.Addr().(*net.TCPAddr).Port), l
}

func readLines(l net.Listener) <-chan string {
	lines := make(chan string, 100000)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for s := bufio.NewScanner(c); s.Scan(); {
					lines <- s.Text()
				}
			}()
		}
	}()
	return lines
}

func userJob(app string) *Config {
	return &Config{AppID: app, AppName: "name-of-" + app, HostID: "h", JobID: "h-1", JobType: "web", UserJob: true}
}

// CORE-90: whose lines go to the log sinks of users.
func TestConfigOf(t *testing.T) {
	job := func(meta ...string) *host.Job {
		j := &host.Job{ID: "h-1", Metadata: map[string]string{}}
		for i := 0; i < len(meta); i += 2 {
			j.Metadata["flynn-controller."+meta[i]] = meta[i+1]
		}
		return j
	}
	system := job("app", "a", "app_name", "controller", "type", "web")
	system.Metadata["flynn-system-app"] = "true"
	partition := job("app", "a", "type", "web")
	partition.Partition = "system"
	for what, tc := range map[string]struct {
		job  *host.Job
		user bool
	}{
		"a web job":                     {job("app", "a", "app_name", "shop", "type", "web"), true},
		"a one-off job":                 {job("app", "a", "app_name", "shop"), true},
		"a build":                       {job("app", "a", "type", "slugbuilder"), true},
		"slugrunner":                    {job("app", "a", "type", "slugrunner"), false},
		"a job without an app":          {job("type", "web"), false},
		"a system app":                  {system, false},
		"a job in the system partition": {partition, false},
	} {
		c := ConfigOf("h", tc.job)
		if c.UserJob != tc.user || c.HostID != "h" || c.JobID != "h-1" || c.AppID != tc.job.Metadata["flynn-controller.app"] ||
			c.AppName != tc.job.Metadata["flynn-controller.app_name"] || c.JobType != tc.job.Metadata["flynn-controller.type"] {
			t.Errorf("%s: %+v, want UserJob %v", what, c, tc.user)
		}
	}
}

// A log sink of a user gets the lines of the jobs of its app and no other line of the host.
func TestAppSinkLines(t *testing.T) {
	startTestDNS(t)
	loopbackIsPublic(t)
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	url, l := target(t)
	lines := readLines(l)
	if err := sm.AddSink("s1", appSinkInfo("app-1", url)); err != nil {
		t.Fatal(err)
	}
	system, unmarked := userJob("app-1"), userJob("app-1")
	system.UserJob, unmarked.UserJob, unmarked.AppName = false, false, ""
	mux.Write(logagg.MsgIDStdout, userJob("app-2"), "no: of another app")
	mux.Write(logagg.MsgIDStdout, userJob("_all"), "no: of an app with the name of the firehose")
	mux.Write(logagg.MsgIDStdout, system, "no: of a system job")
	mux.Write(logagg.MsgIDSystem, unmarked, "no: of a job that nobody marked")
	mux.Write(logagg.MsgIDInit, userJob("app-1"), "no: of flynn-init")
	mux.Write(logagg.MsgIDStdout, userJob("app-1"), "out")
	mux.Write(logagg.MsgIDStderr, userJob("app-1"), "err")
	mux.Write(logagg.MsgIDSystem, userJob("app-1"), "sys")
	r, w := io.Pipe()
	mux.Follow(r, "", logagg.MsgIDStdout, userJob("app-1"))
	io.WriteString(w, "followed\n")
	w.Close()
	for _, want := range []string{"out", "err", "sys", "followed"} {
		select {
		case got := <-lines:
			if !regexp.MustCompile(`^<190>1 \S+ h name-of-app-1 web\.h-1 ID\d - key-1 ` + want + `$`).MatchString(got) {
				t.Errorf("got %q, want the line %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the line %q does not come", want)
		}
	}
	select {
	case got := <-lines:
		t.Errorf("one line too many: %q", got)
	case <-time.After(200 * time.Millisecond):
	}

	// After its removal nothing comes.
	if err := sm.RemoveSink("s1"); err != nil {
		t.Fatal(err)
	}
	sinksEnd(t, mux)
	mux.Write(logagg.MsgIDStdout, userJob("app-1"), "late")
	select {
	case got := <-lines:
		t.Errorf("a removed sink got %q", got)
	case <-time.After(200 * time.Millisecond):
	}
}

func failures(s *AppSink) (int, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.failures, s.err
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited too long: %s", what)
		}
	}
}

// The address counts at each connection, after DNS: a name that was good can point inside later.
func TestAppSinkAddress(t *testing.T) {
	quickReconnect(t)
	names := startTestDNS(t)
	public := loopbackIsPublic(t)
	public.Store(false)
	url, l := target(t)
	var conns atomic.Int32
	open := make(chan net.Conn, 100)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			open <- c
		}
	}()
	addrs := struct {
		sync.Mutex
		list []netip.Prefix
		err  error
	}{}
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	sm.SetClusterAddrs(func() ([]netip.Prefix, error) {
		addrs.Lock()
		defer addrs.Unlock()
		return addrs.list, addrs.err
	})
	if err := sm.AddSink("s1", appSinkInfo("app-1", url)); err != nil {
		t.Fatal(err)
	}
	sink := sm.sinks["s1"].(*AppSink)
	refused := func(what, want string) {
		t.Helper()
		before, _ := failures(sink)
		had := conns.Load()
		mux.Write(logagg.MsgIDStdout, userJob("app-1"), "secret")
		eventually(t, what, func() bool { n, _ := failures(sink); return n > before+1 })
		if conns.Load() != had {
			t.Errorf("%s: the host connected", what)
		}
		if _, err := failures(sink); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	refused("a name with the loopback address", "not public")
	addrs.Lock()
	addrs.err = fmt.Errorf("discoverd is away")
	addrs.Unlock()
	public.Store(true)
	refused("nobody knows the addresses of the cluster", "discoverd is away")
	addrs.Lock()
	addrs.err, addrs.list = nil, []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	addrs.Unlock()
	refused("an address of the cluster", "of this cluster")

	addrs.Lock()
	addrs.list = nil
	addrs.Unlock()
	eventually(t, "a good address", func() bool { return conns.Load() == 1 })
	// The target ends the connection, and its name points to a metadata service now.
	names.set("169.254.169.254")
	(<-open).Close()
	refused("the name changed", "not public")
	// The hosts of the cluster can have IPv6 addresses that nobody registered.
	names.set("::1")
	refused("an IPv6 address", "lookup logs.example.com") // and no connection to it
}

// A target that hangs is given up, and one that ends an idle connection is no failure.
func TestAppSinkConnections(t *testing.T) {
	quickReconnect(t)
	startTestDNS(t)
	loopbackIsPublic(t)
	idle, timeout := appSinkIdle, appSinkTimeout
	set := func(i, o time.Duration) { appSinkIdle, appSinkTimeout = i, o }
	defer set(idle, timeout)
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	start := func(app string) (*AppSink, <-chan net.Conn) {
		url, l := target(t)
		conns := make(chan net.Conn, 100)
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				conns <- c
			}
		}()
		if err := sm.AddSink(app, appSinkInfo(app, url)); err != nil {
			t.Fatal(err)
		}
		return sm.sinks[app].(*AppSink), conns
	}
	stop := func(app string) {
		sm.RemoveSink(app)
		sinksEnd(t, mux)
	}
	line := func(app string) { mux.Write(logagg.MsgIDStdout, userJob(app), "out") }
	read := func(c net.Conn) {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(10 * time.Second))
		if s, err := bufio.NewReader(c).ReadString('\n'); err != nil || !strings.HasSuffix(s, " out\n") {
			t.Fatalf("read %q: %v", s, err)
		}
	}
	flood := func(app string) {
		for i := 0; i < 5000; i++ {
			mux.toAppSinks(userJob(app), testMessage(strings.Repeat("x", 4000)))
			if i%50 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}

	sink, conns := start("closes")
	for i := 0; i < 2; i++ {
		line("closes")
		c := <-conns
		read(c)
		c.Close()
		time.Sleep(50 * time.Millisecond)
	}
	if n, err := failures(sink); n != 0 {
		t.Errorf("the target closes an idle connection: %d failures, %v", n, err)
	}
	stop("closes")

	set(50*time.Millisecond, timeout)
	sink, conns = start("idle")
	line("idle")
	c := <-conns
	read(c)
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("an idle connection: %v, want its end", err)
	}
	line("idle")
	read(<-conns)
	if n, err := failures(sink); n != 0 {
		t.Errorf("an idle connection: %d failures, %v", n, err)
	}
	stop("idle")

	rate := appSinkRate
	appSinkRate = 1 << 30
	defer func() { appSinkRate = rate }()
	set(idle, 200*time.Millisecond)
	sink, _ = start("hangs")
	flood("hangs")
	eventually(t, "a target that hangs is given up", func() bool {
		_, err := failures(sink)
		var ne net.Error
		return errors.As(err, &ne) && ne.Timeout()
	})
	stop("hangs")

	set(idle, time.Minute)
	start("removed")
	flood("removed")
	begin := time.Now()
	stop("removed")
	if d := time.Since(begin); d > 10*time.Second {
		t.Errorf("the end of a sink waited %s for its target", d)
	}
}

// A target that takes nothing costs its own lines, and no time of a job or of another sink.
func TestAppSinkSlowTarget(t *testing.T) {
	startTestDNS(t)
	loopbackIsPublic(t)
	rate := appSinkRate
	appSinkRate = 1 << 30
	t.Cleanup(func() { appSinkRate = rate })
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	slowURL, slow := target(t)
	goodURL, good := target(t)
	lines := readLines(good)
	for id, url := range map[string]string{"slow": slowURL, "good": goodURL} {
		info := appSinkInfo("app-1", url)
		info.ID = id
		if err := sm.AddSink(id, info); err != nil {
			t.Fatal(err)
		}
	}
	// It connects, as the kernel takes it, but nobody reads.
	const n, size = 3000, 4000
	text := strings.Repeat("x", size)
	var longest time.Duration
	got := 0
	for i := 0; i < n; i++ {
		start := time.Now()
		mux.toAppSinks(userJob("app-1"), testMessage(fmt.Sprintf("%d %s", i, text)))
		longest = max(longest, time.Since(start))
		if i%50 == 49 {
			for ; got <= i; got++ { // the good one keeps pace
				select {
				case <-lines:
				case <-time.After(20 * time.Second):
					t.Fatalf("the good sink got %d lines of %d", got, i+1)
				}
			}
		}
	}
	if longest > 500*time.Millisecond {
		t.Errorf("a line waited %s for the slow target", longest)
	}
	dropped := map[string]uint64{}
	for _, id := range []string{"slow", "good"} {
		s := sm.sinks[id].(*AppSink)
		dropped[id] = droppedLines(s)
		s.mtx.Lock()
		if s.size > appSinkQueue {
			t.Errorf("%s: %d bytes wait", id, s.size)
		}
		s.mtx.Unlock()
	}
	if dropped["slow"] == 0 || dropped["good"] != 0 {
		t.Fatalf("dropped lines: %v", dropped)
	}
	if mux.Drops() != 0 {
		t.Errorf("the lines count as lost by the host: %d", mux.Drops())
	}

	// When it reads again, it gets the rest in order, and is told how many are missing.
	last, told, count := -1, 0, 0
	timeout := time.After(60 * time.Second)
	for slowLines := readLines(slow); count+told < n; {
		select {
		case line := <-slowLines:
			if m := regexp.MustCompile(` log-sink ID4 - key-1 (\d+) lines were not sent`).FindStringSubmatch(line); m != nil {
				k, _ := strconv.Atoi(m[1])
				told += k
				continue
			}
			k, err := strconv.Atoi(strings.Fields(line)[8])
			if err != nil || k <= last {
				t.Fatalf("after the line %d came %.80q", last, line)
			}
			last = k
			count++
		case <-timeout:
			t.Fatalf("%d lines came and %d are said to be missing, of %d", count, told, n)
		}
	}
	if uint64(told) != dropped["slow"] {
		t.Errorf("the target heard of %d missing lines, the host counted %d", told, dropped["slow"])
	}
}

// All log sinks of users together keep a limited number of bytes, and each of them some.
func TestAppSinksShareTheMemory(t *testing.T) {
	old := appSinkQueues
	appSinkQueues = 100000
	defer func() { appSinkQueues = old }()
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	fill := func(app string) int {
		s, err := newAppSink(sm, appSinkInfo(app, "syslog://logs.example.com"))
		if err != nil {
			t.Fatal(err)
		}
		mux.addAppSink(s) // and nobody runs it
		defer mux.removeAppSink(s)
		for i := 0; i < 1000; i++ {
			mux.toAppSinks(userJob(app), testMessage(strings.Repeat("x", 1000)))
		}
		return s.size
	}
	a, b := fill("a"), fill("b")
	if a < 90000 || a > 100000 || b < appSinkShare-2000 || b > appSinkShare {
		t.Errorf("a keeps %d bytes and b %d", a, b)
	}
}

func testMessage(line string) *rfc5424.Message {
	return rfc5424.NewMessage(&rfc5424.Header{Hostname: []byte("h"), ProcID: []byte("web.h-1"), MsgID: []byte(logagg.MsgIDStdout)}, []byte(line))
}

// What one that is no cluster admin asked for is checked again here: the controller can be wrong.
func TestAppSinkConfig(t *testing.T) {
	sm := newAppSinkManager(t, newTestMux(t))
	const good = "syslog://logs.example.com:514"
	for what, change := range map[string]func(*SinkInfo){
		"no app":           func(i *SinkInfo) { i.AppID = "" },
		"no config":        func(i *SinkInfo) { i.Config = nil },
		"a template":       func(i *SinkInfo) { i.Config = json.RawMessage(`{"url":"` + good + `","template":"{{ .Config.Env }}"}`) },
		"a scope":          func(i *SinkInfo) { i.Config = json.RawMessage(`{"url":"` + good + `","scope":"all"}`) },
		"a private target": func(i *SinkInfo) { i.Config = json.RawMessage(`{"url":"syslog://10.0.0.1:514"}`) },
	} {
		info := appSinkInfo("app-1", good)
		change(info)
		if err := sm.AddSink("s1", info); err == nil || len(sm.sinks) != 0 {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// The kind and the config stay as they were sent, also in the database: the scheduler compares
// them, and a flynn-host from before the kind skips it.
func TestAppSinkIsKept(t *testing.T) {
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	info := appSinkInfo("app-1", "syslog+tls://logs.example.com")
	if err := sm.AddSink("s1", info); err != nil {
		t.Fatal(err)
	}
	if got := sm.sinks["s1"].Info(); !reflect.DeepEqual(got, info) {
		t.Errorf("got %+v, want %+v", got, info)
	}
	if err := sm.CloseDB(); err != nil {
		t.Fatal(err)
	}
	next := NewSinkManager(sm.dbPath, mux, noJobs{}, sm.logger)
	if err := next.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer next.CloseDB()
	if s, ok := next.sinks["s1"].(*AppSink); !ok || !reflect.DeepEqual(s.Info(), info) {
		t.Errorf("after a restart: %+v", next.sinks["s1"])
	}
	if s := fmt.Sprint(next.sinks["s1"]); strings.Contains(s, "key-1") {
		t.Errorf("the sink prints its secret: %s", s)
	}
}

// The users of the app read in its log why nothing comes, and not again and again.
func TestAppSinkTellsTheApp(t *testing.T) {
	quickReconnect(t)
	startTestDNS(t)
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	log := make(chan message, 100)
	defer mux.subscribe("app-1", log)()
	if err := sm.AddSink("s1", appSinkInfo("app-1", "syslog://logs.example.com:514")); err != nil {
		t.Fatal(err)
	}
	sink := sm.sinks["s1"].(*AppSink)
	mux.Write(logagg.MsgIDStdout, userJob("app-1"), "out")
	eventually(t, "it tries again", func() bool { n, _ := failures(sink); return n > 5 })
	var got []string
	for len(log) > 0 {
		m := <-log
		got = append(got, string(m.MsgID)+" "+string(m.Msg))
	}
	want := []string{"ID1 out", "ID4 log sink s-app-1 cannot send to logs.example.com:514: the address is not public"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the log of the app has %q, want %q", got, want)
	}
	sink.mtx.Lock()
	defer sink.mtx.Unlock()
	if len(sink.queue) != 1 {
		t.Errorf("%d lines wait for the target, want the one of the job", len(sink.queue))
	}
}

// A target that closes each connection after a line gets a new one only now and then.
func TestAppSinkDoesNotHurry(t *testing.T) {
	startTestDNS(t)
	loopbackIsPublic(t)
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	url, l := target(t)
	var conns atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			bufio.NewReader(c).ReadString('\n')
			c.Close()
		}
	}()
	if err := sm.AddSink("s1", appSinkInfo("app-1", url)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		mux.Write(logagg.MsgIDStdout, userJob("app-1"), "out")
		time.Sleep(10 * time.Millisecond)
	}
	if n := conns.Load(); n != 1 {
		t.Errorf("%d connections in half a second, want 1", n)
	}
	// Its end does not wait for the next connection.
	sm.RemoveSink("s1")
	eventually(t, "the sink ends", func() bool { return mux.appSinkBytes.Load() == 0 })
}

// A sink sends no more than appSinkRate for long, and waits no longer than it lives.
func TestAppSinkRate(t *testing.T) {
	startTestDNS(t)
	loopbackIsPublic(t)
	rate := appSinkRate
	appSinkRate = 20000
	defer func() { appSinkRate = rate }()
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	url, l := target(t)
	lines := readLines(l)
	if err := sm.AddSink("s1", appSinkInfo("app-1", url)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for i := 0; i < 100; i++ {
		mux.toAppSinks(userJob("app-1"), testMessage(strings.Repeat("x", 930))) // 1000 bytes with the rest
	}
	for i := 0; i < 35; i++ {
		<-lines
	}
	if d := time.Since(start); d < 500*time.Millisecond || d > 5*time.Second {
		t.Errorf("35000 bytes took %s, want some 700ms, as one second is free", d)
	}
	sm.RemoveSink("s1")
	eventually(t, "the sink ends", func() bool { return mux.appSinkBytes.Load() == 0 })
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Errorf("the sink sent on for %s after its end", d)
	}
}

// The target hears of each gap once, with the right number, also when it grows meanwhile.
func TestAppSinkGaps(t *testing.T) {
	mux := newTestMux(t)
	s, err := newAppSink(newAppSinkManager(t, mux), appSinkInfo("app-1", "syslog://logs.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	put := func(n int) {
		for i := 0; i < n; i++ {
			s.put("", testMessage(strings.Repeat("x", 1000-appSinkLineCost)), &mux.appSinkBytes)
		}
	}
	const fits = appSinkQueue / 1000
	gap := func(what string, want uint64) {
		t.Helper()
		if last := s.queue[len(s.queue)-1]; last.lost != want {
			t.Errorf("%s: the queue ends with a gap of %d lines, want %d", what, last.lost, want)
		}
	}
	take := func(n int) {
		for i := 0; i < n; i++ {
			l, _ := s.first()
			s.done(l, &mux.appSinkBytes)
		}
	}
	put(fits + 3)
	gap("it is full", 3)
	take(1)
	put(1)
	gap("one line is sent", 4)
	take(fits/2 + 1)
	put(1)
	gap("half of it is sent", 0)
	if n := len(s.queue); n != fits-fits/2-2+1+1 {
		t.Errorf("%d entries wait", n)
	}
	take(len(s.queue) - 2)
	first, _ := s.first()
	if first.lost != 4 {
		t.Fatalf("the gap is %d lines", first.lost)
	}
	take(2)
	put(fits + 1)
	take(fits)
	first, _ = s.first() // it is sent now
	put(fits)
	if first.lost != 1 || s.dropped != 5 {
		t.Fatalf("a gap of %d, %d dropped", first.lost, s.dropped)
	}
	s.queue = s.queue[:1]
	s.queue[0].lost += 2
	s.done(first, &mux.appSinkBytes)
	if len(s.queue) != 1 || s.queue[0].lost != 2 {
		t.Errorf("the gap grew by 2 while it was sent: %+v", s.queue)
	}
}

func TestAppSinkFormats(t *testing.T) {
	sm := newAppSinkManager(t, newTestMux(t))
	var all atomic.Int64
	for config, want := range map[string]string{
		`{"url":"syslog://logs.example.com"}`:                                                    `^\d+ <190>1 \S+ h shop web\.h-1 ID1 - x$`,
		`{"url":"syslog://logs.example.com","use_ids":true,"template":"key","format":"newline"}`: `^<190>1 \S+ h app-1 web\.h-1 ID1 - key x\n$`,
		`{"url":"syslog://logs.example.com","template":"key","format":"prefixed_newline"}`:       `^key <190>1 \S+ h shop web\.h-1 ID1 - x\n$`,
	} {
		s, err := newAppSink(sm, &SinkInfo{ID: "s1", AppID: "app-1", Config: json.RawMessage(config)})
		if err != nil {
			t.Fatal(err)
		}
		msg := testMessage("x")
		msg.AppName, msg.Facility, msg.Severity, msg.StructuredData = []byte("app-1"), 23, 6, []byte(`[flynn seq="1"]`)
		s.put("shop", msg, &all)
		for i := 0; i < 2; i++ { // a line can be sent again
			line, _ := s.first()
			if got := string(s.encode(line)); !regexp.MustCompile(want).MatchString(got) {
				t.Errorf("%s: %q, want %s", config, got, want)
			}
		}
	}
}

// Only the sinks with a cursor are written again and again.
func TestAppSinkIsWrittenOnce(t *testing.T) {
	sm := newAppSinkManager(t, newTestMux(t))
	if err := sm.AddSink("app", appSinkInfo("app-1", "syslog://logs.example.com")); err != nil {
		t.Fatal(err)
	}
	url, _ := syslogServer(t)
	if err := sm.AddSink("cluster", syslogSink(url)); err != nil {
		t.Fatal(err)
	}
	stored := func() (ids []string) {
		sm.db.View(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte("sinks")).ForEach(func(k, _ []byte) error { ids = append(ids, string(k)); return nil })
		})
		return ids
	}
	if got := stored(); !reflect.DeepEqual(got, []string{"app", "cluster"}) {
		t.Fatalf("stored: %v", got)
	}
	sm.db.Update(func(tx *bolt.Tx) error {
		tx.Bucket([]byte("sinks")).Delete([]byte("app"))
		return tx.Bucket([]byte("sinks")).Delete([]byte("cluster"))
	})
	sm.persistCursors(sm.logger)
	if got := stored(); !reflect.DeepEqual(got, []string{"cluster"}) {
		t.Errorf("written again: %v", got)
	}
}

func TestAppSinkTLS(t *testing.T) {
	quickReconnect(t)
	startTestDNS(t)
	loopbackIsPublic(t)
	cert, err := tlscert.Generate([]string{"logs.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(cert.Cert), []byte(cert.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	mux := newTestMux(t)
	sm := newAppSinkManager(t, mux)
	for _, insecure := range []bool{false, true} {
		url, l := target(t)
		lines := readLines(tls.NewListener(l, &tls.Config{Certificates: []tls.Certificate{pair}}))
		cfg, _ := json.Marshal(ct.SyslogSinkConfig{URL: strings.Replace(url, "syslog", "syslog+tls", 1), Insecure: insecure, Format: ct.SyslogFormatNewline})
		app := fmt.Sprintf("app-%v", insecure)
		if err := sm.AddSink(app, &SinkInfo{ID: app, Kind: ct.SinkKindAppSyslog, AppID: app, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		mux.Write(logagg.MsgIDStdout, userJob(app), "out")
		if !insecure {
			eventually(t, "a certificate of nobody", func() bool { n, _ := failures(sm.sinks[app].(*AppSink)); return n > 1 })
			if _, err := failures(sm.sinks[app].(*AppSink)); !errors.As(err, new(*tls.CertificateVerificationError)) {
				t.Errorf("the certificate: %v", err)
			}
		} else {
			eventually(t, "a line comes", func() bool { return len(lines) > 0 })
		}
	}
}

func TestAppSinkNeedsTheClusterAddrs(t *testing.T) {
	sm := newAppSinkManager(t, newTestMux(t))
	sm.SetClusterAddrs(nil)
	s, err := newAppSink(sm, appSinkInfo("app-1", "syslog://logs.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.connect(); err == nil || !strings.Contains(err.Error(), "not known") {
		t.Errorf("connect: %v", err)
	}
}
