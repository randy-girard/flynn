package discovery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/inconshreveable/log15"
)

// Peers are the other hosts of a cluster that this host joins with a discovery
// token. The discovery service can be an app of the same cluster, and then it
// is down when all hosts start after a power loss. So a host that has been in
// the cluster starts with the peers it knew and asks the service again later.
type Peers struct {
	Info   Info     // what this host registers
	SelfIP string   // left out of the peers
	File   string   // keeps the peers between starts
	Seed   []string // the peers of a host that knows none
	Joined bool     // this host has run in the cluster, even if File does not say so
	Log    log15.Logger

	mtx      sync.Mutex
	ips      []string
	unsaved  bool
	answered bool
}

// The pauses between two attempts to reach the discovery service.
var (
	firstRetry = time.Second
	lastRetry  = time.Minute
)

// peersFile is what Peers keeps on disk. The peers of another cluster are of no
// use. Its URL is a secret, so only a hash is stored.
type peersFile struct {
	Cluster string   `json:"cluster"`
	Peers   []string `json:"peers"`
}

// Start registers this host and gets its peers. When the service does not
// answer, the peers are the last known ones, and Retry asks again. The error is
// a refusal, such as a wrong token, for a host that never joined.
func (p *Peers) Start() error {
	stored, joined := p.read()
	err := p.fetch()
	if err == nil {
		return nil
	}
	if !joined && !p.Joined && isRefusal(err) {
		return err
	}
	if len(stored) == 0 || !joined {
		stored = p.Seed
	}
	p.Log.Error("error reaching the cluster discovery service, starting with the known peers", "peers", stored, "err", err)
	p.mtx.Lock()
	defer p.mtx.Unlock()
	p.ips = stored
	return nil
}

// Retry asks the service until it answers, and then calls found with the peers.
// It returns at once when Start had an answer.
func (p *Peers) Retry(found func(ips []string)) {
	for wait := firstRetry; !p.hasAnswer(); wait = min(2*wait, lastRetry) {
		time.Sleep(wait)
		if err := p.fetch(); err != nil {
			p.Log.Error("error reaching the cluster discovery service", "err", err)
			continue
		}
		found(p.IPs())
	}
}

// IPs are the addresses of the peers.
func (p *Peers) IPs() []string {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	return slices.Clone(p.ips)
}

// Learn adds hosts that are in the cluster now. They can have joined after this
// host asked the service.
func (p *Peers) Learn(ips []string) {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	n := len(p.ips)
	for _, ip := range ips {
		if ip != p.SelfIP && !slices.Contains(p.ips, ip) {
			p.ips = append(p.ips, ip)
		}
	}
	if len(p.ips) > n || p.unsaved {
		p.write()
	}
}

func (p *Peers) hasAnswer() bool {
	p.mtx.Lock()
	defer p.mtx.Unlock()
	return p.answered
}

func (p *Peers) fetch() error {
	if _, err := RegisterInstance(p.Info); err != nil {
		return withoutURL(err)
	}
	instances, err := GetCluster(p.Info.ClusterURL)
	if err != nil {
		return withoutURL(err)
	}
	ips := make([]string, 0, len(instances))
	for _, inst := range instances {
		u, err := url.Parse(inst.URL)
		if err != nil {
			continue
		}
		ip, _, err := net.SplitHostPort(u.Host)
		if err != nil || ip == p.SelfIP || slices.Contains(ips, ip) {
			continue
		}
		ips = append(ips, ip)
	}
	p.mtx.Lock()
	defer p.mtx.Unlock()
	p.ips, p.answered = ips, true
	p.write()
	return nil
}

func (p *Peers) cluster() string {
	sum := sha256.Sum256([]byte(p.Info.ClusterURL))
	return hex.EncodeToString(sum[:])
}

// read returns the stored peers. ok is false for a host that never joined this
// cluster.
func (p *Peers) read() (ips []string, ok bool) {
	raw, err := os.ReadFile(p.File)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	var f peersFile
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err != nil {
		p.Log.Error("error reading the known cluster peers", "file", p.File, "err", err)
		return nil, false
	}
	return f.Peers, f.Cluster == p.cluster()
}

// write stores the peers. The caller holds the lock. Without the file the next
// start needs the service, which is no reason to stop now.
func (p *Peers) write() {
	raw, err := json.Marshal(peersFile{Cluster: p.cluster(), Peers: p.ips})
	if err == nil {
		err = writeFile(p.File, raw)
	}
	if p.unsaved = err != nil; p.unsaved {
		p.Log.Error("error storing the cluster peers", "file", p.File, "err", err)
	}
}

// writeFile replaces the file at once, so that a power loss does not leave half
// of it.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// withoutURL takes the URL out of an error. It has the token of the cluster,
// which does not belong in a log.
func withoutURL(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Err
	}
	return err
}

// isRefusal says whether err is an answer that will not change by itself.
func isRefusal(err error) bool {
	var status statusError
	if !errors.As(err, &status) {
		return false
	}
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}
