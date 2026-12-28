package server

import (
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/randy-girard/flynn/pkg/status"
)

// raftAwayWait is how long this server is without a raft leader before it asks the others, and
// how often it asks then. An election takes less.
const raftAwayWait = 5 * time.Second

// raftAway finds a server that has a raft leader while this one has none (EDGE-152). This one is
// then not in raft any more, as after flynn-host demote --force, or cut off from its leader, and
// what it has is old. When no server has a leader there is nothing better than its own data.
type raftAway struct {
	mu     sync.Mutex
	since  time.Time // since when it has no leader
	asked  time.Time
	asking bool
	peer   string // a server that has one
}

// sendsAway reports whether this server cannot answer r with current data, and sends the client
// to one that can.
func (h *Handler) sendsAway(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case status.Path, "/ping", "/raft/leader": // about this server
		return false
	}
	if proxyWhitelisted(r) {
		return false
	}
	peer := h.peerWithLeader()
	if peer == "" {
		return false
	}
	redirectToHost(w, r, peer)
	return true
}

func (h *Handler) peerWithLeader() string {
	leader := h.Store.Leader()
	a := &h.raftAway
	a.mu.Lock()
	defer a.mu.Unlock()
	if leader != "" {
		a.since, a.asked, a.peer = time.Time{}, time.Time{}, ""
		return ""
	}
	now := h.Now()
	if a.since.IsZero() {
		a.since = now
	}
	if now.Sub(a.since) < raftAwayWait {
		return ""
	}
	if !a.asking && now.Sub(a.asked) >= raftAwayWait {
		a.asking, a.asked = true, now
		go func() {
			peer := h.askPeers()
			a.mu.Lock()
			defer a.mu.Unlock()
			a.asking = false
			if !a.since.IsZero() {
				a.peer = peer
			}
		}()
	}
	return a.peer
}

// askPeers is the first server that knows the raft leader. One that does not, as this one, answers
// with an error, and one that is no server of raft with a redirect. Raft leaves a server that it
// took out with only itself in its list, so the servers of the configuration are asked too.
func (h *Handler) askPeers() string {
	known, _ := h.Store.GetPeers()
	var peers []string
	for _, peer := range slices.Concat(known, h.Peers) {
		if peer != "" && !slices.Contains(peers, peer) {
			peers = append(peers, peer)
		}
	}
	client := &http.Client{
		Timeout:       time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, peer := range peers {
		req, err := http.NewRequest("GET", "http://"+peer+"/raft/leader", nil)
		if err != nil {
			continue
		}
		if h.AuthKey != "" {
			req.Header.Set("Auth-Key", h.AuthKey)
		}
		res, err := client.Do(req)
		if err != nil {
			continue
		}
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return peer
		}
	}
	return ""
}
