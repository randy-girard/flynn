package main

import (
	"net"
	"slices"
	"sync"

	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// userEngines keeps iptables.UserEngineSet: the user jobs of this host, each with the engines
// of the add-ons that are attached to its app (DATA-77). The kernel keeps the set while
// flynn-host is stopped, and the jobs run on. So it is written only when both the jobs and the
// engines are known again.
type userEngines struct {
	// mu is held from the look at the jobs until the set is written, so that the last
	// one that writes has seen the newest state.
	mu sync.Mutex
	// jobsKnown is set when the jobs that ran on are tracked again, and enginesKnown
	// when discoverd has answered once.
	jobsKnown, enginesKnown bool
	engines                 []netpolicy.DatastorePeer
	// written is what the set has, when that is known.
	written []netpolicy.EngineAccess
	// closed is set when the rules of an earlier version are gone that let every job
	// open every engine.
	closed bool

	// served is the services of each address that this host has seen a signature for.
	// Only syncDatastorePeers uses it.
	served map[string]servedServices

	// replace, drop and close are iptables.ReplaceUserEngines, DropUserEngines and
	// CloseDatastores; tests replace them.
	replace func([]netpolicy.EngineAccess) error
	drop    func(job net.IP) error
	close   func() error
}

type servedServices struct {
	since    int64
	services []string
}

// services sets what the engine serves. A signed registration without services is of a
// flynn-host from before them, or of an engine that took them out to open that one to every
// job. When this host has seen them with the same time before, it is the second.
func (u *userEngines) services(peer *netpolicy.DatastorePeer, meta map[string]string, key string) {
	services, known := netpolicy.DatastoreServicesFromMeta(meta, key, peer.IP)
	if peer.Signed {
		at := peer.IP.String()
		if known {
			if u.served == nil {
				u.served = make(map[string]servedServices)
			}
			u.served[at] = servedServices{peer.Since, services}
		} else if s, seen := u.served[at]; seen && s.since == peer.Since {
			services, known = s.services, true
		}
	}
	peer.Services, peer.AllUsers = services, !known
}

// jobsRestored says that the jobs which ran on while flynn-host was away are tracked again.
// Jobs that are tracked later are new.
func (p *netPolicy) jobsRestored() {
	p.userEngines.mu.Lock()
	p.userEngines.jobsKnown = true
	p.userEngines.mu.Unlock()
	p.nudgeDatastorePeers()
}

// syncUserEngines takes the engines of the cluster and writes the set, also when it has not
// changed. The first time it then closes what an earlier version left open.
func (p *netPolicy) syncUserEngines(engines []netpolicy.DatastorePeer) error {
	u := &p.userEngines
	u.mu.Lock()
	defer u.mu.Unlock()
	u.engines, u.enginesKnown = engines, true
	if !u.jobsKnown {
		return nil
	}
	if err := u.write(p.userAccess()); err != nil {
		return err
	}
	if !u.closed {
		if err := u.close(); err != nil {
			return err
		}
		u.closed = true
	}
	return nil
}

// userJobChanged writes the set after the job with this address started or ended. A job
// must not start before: its first connection would be dropped, or it would have what the
// job before it with the address had.
func (p *netPolicy) userJobChanged(ip net.IP) error {
	u := &p.userEngines
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case !u.jobsKnown:
		return nil // it ran on, and has its entries
	case !u.enginesKnown:
		return u.drop(ip)
	}
	access := p.userAccess()
	if slices.Equal(access, u.written) {
		return nil
	}
	return u.write(access)
}

func (u *userEngines) write(access []netpolicy.EngineAccess) error {
	if err := u.replace(access); err != nil {
		return err
	}
	u.written = access
	return nil
}

// userAccess is what the set must have. The caller has the lock of userEngines.
func (p *netPolicy) userAccess() []netpolicy.EngineAccess {
	p.mu.Lock()
	defer p.mu.Unlock()
	var jobs []netpolicy.UserJob
	for _, e := range p.pending {
		if len(e.services) > 0 {
			jobs = append(jobs, netpolicy.UserJob{IP: e.ip, Services: e.services})
		}
	}
	return netpolicy.UserEngineAccess(jobs, p.userEngines.engines, p.overlay)
}
