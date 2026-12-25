package discovery

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
)

// service is a discovery service. While status is not 0 it answers only that.
type service struct {
	mtx    sync.Mutex
	status int
	hosts  []string
	*httptest.Server
}

func newService(t *testing.T, hosts ...string) *service {
	s := &service{hosts: hosts}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mtx.Lock()
		defer s.mtx.Unlock()
		if s.status != 0 {
			w.WriteHeader(s.status)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusConflict) // this host is registered already
			_, _ = w.Write([]byte(`{"data":{"id":"me"}}`))
			return
		}
		var out struct {
			Data []Instance `json:"data"`
		}
		for _, ip := range s.hosts {
			out.Data = append(out.Data, Instance{URL: "http://" + ip + ":1113"})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *service) set(status int, hosts ...string) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.status, s.hosts = status, hosts
}

func newPeers(url, file string) *Peers {
	log := log15.New()
	log.SetHandler(log15.DiscardHandler())
	return &Peers{Info: Info{ClusterURL: url + "/clusters/secret-token", InstanceURL: "http://10.0.0.1:1113", Name: "node1"}, SelfIP: "10.0.0.1", File: file, Log: log}
}

func wantIPs(t *testing.T, p *Peers, want ...string) {
	t.Helper()
	if got := p.IPs(); len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("peers %v, want %v", got, want)
	}
}

// PLAT-11: the discovery service can be an app of the cluster. When all hosts
// start again after a power loss, it is down until enough of them run.
func TestPeersOfAHostThatJoinedBefore(t *testing.T) {
	defer func(a, b time.Duration) { firstRetry, lastRetry = a, b }(firstRetry, lastRetry)
	firstRetry, lastRetry = time.Millisecond, 4*time.Millisecond
	s := newService(t, "10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.3", "not an address")
	file := filepath.Join(t.TempDir(), "peers.json")
	p := newPeers(s.URL, file)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	wantIPs(t, p, "10.0.0.2", "10.0.0.3")
	p.Retry(func([]string) { t.Error("asked again") })
	// A host that joined later, and this one.
	p.Learn([]string{"10.0.0.4", "10.0.0.2", "10.0.0.1"})

	for _, status := range []int{http.StatusServiceUnavailable, http.StatusNotFound, http.StatusUnauthorized} {
		s.set(status)
		p = newPeers(s.URL, file)
		if err := p.Start(); err != nil {
			t.Fatalf("%d: %v", status, err)
		}
		wantIPs(t, p, "10.0.0.2", "10.0.0.3", "10.0.0.4")
	}

	found, done := make(chan []string, 1), make(chan struct{})
	go func() {
		p.Retry(func(ips []string) { found <- ips })
		close(done)
	}()
	select {
	case ips := <-found:
		t.Errorf("found %v without an answer", ips)
	case <-time.After(30 * time.Millisecond):
	}
	s.set(0, "10.0.0.1", "10.0.0.5")
	select {
	case ips := <-found:
		if !reflect.DeepEqual(ips, []string{"10.0.0.5"}) {
			t.Errorf("found %v", ips)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not ask again")
	}
	<-done

	// Nobody listens.
	s.Close()
	p = newPeers(s.URL, file)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	wantIPs(t, p, "10.0.0.5")

	raw, err := os.ReadFile(file)
	if err != nil || strings.Contains(string(raw), "secret-token") {
		t.Errorf("%s %v", raw, err)
	}
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", st, err)
	}
	if rest, err := filepath.Glob(file + "?*"); err != nil || len(rest) > 0 {
		t.Errorf("left %v %v", rest, err)
	}
}

func TestPeersOfANewHost(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		refused bool
	}{
		"wrong token":   {http.StatusUnauthorized, true},
		"wrong address": {http.StatusBadRequest, true},
		"no cluster":    {http.StatusNotFound, true},
		"slow":          {http.StatusRequestTimeout, false},
		"overloaded":    {http.StatusTooManyRequests, false},
		"starting":      {http.StatusServiceUnavailable, false},
	} {
		s := newService(t)
		s.set(tc.status)
		p := newPeers(s.URL, filepath.Join(t.TempDir(), "peers.json"))
		p.Seed = []string{"10.0.0.9"}
		err := p.Start()
		if (err != nil) != tc.refused || (err != nil && strings.Contains(err.Error(), "secret-token")) {
			t.Errorf("%s: %v", name, err)
		}
		if !tc.refused {
			wantIPs(t, p, "10.0.0.9")
		}
	}
}

// A host from before the file, or one that lost it, has jobs of the cluster.
func TestPeersOfAHostWithJobs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "peers.json")
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusNotFound, http.StatusUnauthorized} {
		s := newService(t)
		s.set(status)
		p := newPeers(s.URL, file)
		p.Joined, p.Seed = true, []string{"10.0.0.9"}
		if err := p.Start(); err != nil {
			t.Fatalf("%d: %v", status, err)
		}
		wantIPs(t, p, "10.0.0.9")
	}
	// It joined when it was the only host. Another one is known by --peer-ips.
	s := newService(t, "10.0.0.1")
	if err := newPeers(s.URL, file).Start(); err != nil {
		t.Fatal(err)
	}
	s.set(http.StatusServiceUnavailable)
	p := newPeers(s.URL, file)
	p.Seed = []string{"10.0.0.9"}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	wantIPs(t, p, "10.0.0.9")
}

// A disk that was full for a moment must not lose the hosts that joined then.
func TestPeersAreStoredAfterAFailedWrite(t *testing.T) {
	s := newService(t, "10.0.0.2")
	dir := filepath.Join(t.TempDir(), "state")
	file := filepath.Join(dir, "peers.json")
	p := newPeers(s.URL, file)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	p.Learn([]string{"10.0.0.3"})
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p.Learn([]string{"10.0.0.3"})
	s.set(http.StatusServiceUnavailable)
	p = newPeers(s.URL, file)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	wantIPs(t, p, "10.0.0.2", "10.0.0.3")
	// Nothing new, nothing to write.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	p.Learn([]string{"10.0.0.3"})
	if _, err := os.Stat(file); err == nil {
		t.Error("written again")
	}
}

// host.json has the token of another cluster now, or the file is damaged.
func TestPeersIgnoreAFileThatIsNotTheirs(t *testing.T) {
	s := newService(t, "10.0.0.2")
	file := filepath.Join(t.TempDir(), "peers.json")
	if err := newPeers(s.URL, file).Start(); err != nil {
		t.Fatal(err)
	}
	p := newPeers(s.URL, file)
	p.Info.ClusterURL += "-of-another"
	s.set(http.StatusServiceUnavailable)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	wantIPs(t, p)
	if err := os.WriteFile(file, []byte(`{"cluster":`), 0o600); err != nil {
		t.Fatal(err)
	}
	p = newPeers(s.URL, file)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	wantIPs(t, p)

	// The disk is not writable. The host still starts.
	s.set(0, "10.0.0.2")
	p = newPeers(s.URL, filepath.Join(t.TempDir(), "missing", "peers.json"))
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	wantIPs(t, p, "10.0.0.2")
}

func TestServiceThatDoesNotAnswer(t *testing.T) {
	if client.Timeout <= 0 || client.Timeout > time.Minute {
		t.Errorf("limit %s", client.Timeout)
	}
	defer func(d time.Duration) { client.Timeout = d }(client.Timeout)
	client.Timeout = 50 * time.Millisecond
	stop := make(chan struct{})
	var registers atomic.Bool // the request that hangs is the first or the second
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if registers.Load() && r.Method == http.MethodPost {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"data":{"id":"me"}}`))
			return
		}
		<-stop
	}))
	defer srv.Close()
	defer close(stop)
	for _, ok := range []bool{false, true} {
		registers.Store(ok)
		p := newPeers(srv.URL, filepath.Join(t.TempDir(), "peers.json"))
		if err := p.Start(); err != nil || p.hasAnswer() {
			t.Errorf("%v", err)
		}
		if err := p.fetch(); err == nil || strings.Contains(err.Error(), "secret-token") {
			t.Errorf("%v", err)
		}
	}
}
