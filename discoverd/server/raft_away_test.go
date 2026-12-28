package server_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/randy-girard/flynn/discoverd/client"
)

// raftPeer is another discoverd server that says leader has the lead, "" for nobody.
func raftPeer(t *testing.T, leader *atomic.Value) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/raft/leader" || r.Header.Get("Auth-Key") != "secret" {
			t.Errorf("unexpected request %s with key %q", r.URL.Path, r.Header.Get("Auth-Key"))
		}
		if leader.Load() == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"host":"` + leader.Load().(string) + `"}`))
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// EDGE-152: a server that is not in raft any more, as after flynn-host demote --force, answered
// reads with 200 and its old data.
func TestAServerOutsideRaftSendsReadsToOneInIt(t *testing.T) {
	var leader, own, clock atomic.Value
	leader.Store("10.0.0.9:1111")
	own.Store("")
	clock.Store(time.Now())
	later := func(d time.Duration) { clock.Store(clock.Load().(time.Time).Add(d)) }
	h := NewHandler()
	h.AuthKey = "secret"
	h.Now = func() time.Time { return clock.Load().(time.Time) }
	peer := raftPeer(t, &leader)
	h.Store.LeaderFn = func() string { return own.Load().(string) }
	h.Store.GetPeersFn = func() ([]string, error) { return []string{"127.0.0.1:1", peer}, nil }
	h.Store.InstancesFn = func(string) ([]*discoverd.Instance, error) { return []*discoverd.Instance{}, nil }
	get := func(path string) *httptest.ResponseRecorder {
		req := MustNewHTTPRequest("GET", path, nil)
		req.Host = "10.0.0.7:1111"
		req.Header.Set("Auth-Key", "secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	const read = "/services/abc/instances"
	// soon looks again until the answer is code: the server asks its peers beside the requests.
	soon := func(what string, code int) *httptest.ResponseRecorder {
		t.Helper()
		var w *httptest.ResponseRecorder
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if w = get(read); w.Code == code {
				return w
			}
		}
		t.Fatalf("%s: status %d, want %d", what, w.Code, code)
		return nil
	}

	if w := get(read); w.Code != 200 {
		t.Fatalf("during an election: status %d", w.Code)
	}
	later(4 * time.Second)
	get(read)
	time.Sleep(20 * time.Millisecond)
	if w := get(read); w.Code != 200 {
		t.Fatalf("during an election: status %d", w.Code)
	}
	later(2 * time.Second)
	w := soon("another server has a leader", http.StatusTemporaryRedirect)
	if to := w.Header().Get("Location"); to != "http://127.0.0.1:1111"+read {
		t.Fatalf("sent to %q", to)
	}
	if peers := w.Header().Get("Discoverd-Peers"); peers != "" {
		t.Fatalf("it tells its old list of servers: %q", peers)
	}
	// Its peers must see that it has no leader.
	if w := get("/raft/leader"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/raft/leader: status %d", w.Code)
	}
	if w := get("/ping"); w.Code != 200 {
		t.Fatalf("/ping: status %d", w.Code)
	}

	// No server has a leader: raft has no majority. Old data is better than none then.
	leader.Store("")
	later(6 * time.Second)
	soon("nobody has a leader", 200)
	leader.Store("10.0.0.9:1111")
	later(6 * time.Second)
	soon("the others have one again", http.StatusTemporaryRedirect)

	own.Store("10.0.0.9:1111")
	if w := get(read); w.Code != 200 || !strings.Contains(w.Header().Get("Discoverd-Peers"), peer) {
		t.Fatalf("in raft again: status %d, peers %q", w.Code, w.Header().Get("Discoverd-Peers"))
	}
	own.Store("")
	if w := get(read); w.Code != 200 {
		t.Fatalf("during the next election: status %d", w.Code)
	}
}
