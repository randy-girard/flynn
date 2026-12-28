package secretskey

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/inconshreveable/log15"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
)

// Host is the API of a host, as far as the keys need it. It takes keys and gives none.
type Host interface {
	ID() string
	GetSecretsKey() (*host.SecretsKeyInfo, error)
	PutSecretsKey(*host.SecretsKeyFile) (*host.SecretsKeyInfo, error)
}

// Send gives the set to every host, in the place of the keys that replace has for the host. It
// goes on after an error, and tries every host.
func Send(hosts []Host, set *Set, replace map[string][]string) error {
	var failed []error
	for _, h := range hosts {
		if _, err := h.PutSecretsKey(&host.SecretsKeyFile{File: string(set.Encode()), Replace: replace[h.ID()]}); err != nil {
			failed = append(failed, hostError(h, err))
		}
	}
	return errors.Join(failed...)
}

func hostError(h Host, err error) error {
	if isNotFound(err) {
		return fmt.Errorf("host %s: it runs an older version of Flynn: update it first", h.ID())
	}
	return fmt.Errorf("host %s: %w", h.ID(), err)
}

// isNotFound: a host of an older version does not have the API.
func isNotFound(err error) bool { return errors.Is(err, cluster.ErrNotFound) }

// Syncer brings the keys of this host to the hosts that are behind: a new one, and one that
// was down when the key was rotated.
type Syncer struct {
	Store *Store
	// Hosts are the other hosts of the cluster.
	Hosts func() ([]Host, error)
	Log   log15.Logger

	generation int64
	done       map[string]bool   // the hosts that have this generation
	failed     map[string]string // what the log has about the others
}

// Sync asks the hosts that it does not know to be up to date. It is for a call every few
// seconds, from every host.
func (s *Syncer) Sync() {
	set, err := s.Store.Load()
	if err == nil && set == nil {
		return
	}
	failed := map[string]string{}
	defer func() { s.failed = failed }()
	fail := func(host string, err error) {
		failed[host] = err.Error()
		if s.failed[host] != failed[host] {
			s.Log.Error("cannot bring the secrets key to every host", "host", host, "err", err)
		}
	}
	if err != nil {
		fail("this one", err)
		return
	}
	hosts, err := s.Hosts()
	if err != nil {
		fail("all", err)
		return
	}
	done := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		if !s.done[h.ID()] || s.generation != set.Generation {
			if err := s.sync(h, set); err != nil {
				fail(h.ID(), err)
				continue
			}
		}
		done[h.ID()] = true
	}
	// A host that left is asked again when it is back.
	s.generation, s.done = set.Generation, done
}

func (s *Syncer) sync(h Host, set *Set) error {
	info, err := h.GetSecretsKey()
	if err != nil {
		return hostError(h, err)
	}
	switch {
	case info.Error != "":
		return errors.New(info.Error)
	case info.Cluster != "" && info.Cluster != set.Cluster:
		return fmt.Errorf("it has the secrets key %s of another cluster", strings.Join(info.KeyIDs, ", "))
	case info.Generation == set.Generation && !slices.Equal(info.KeyIDs, set.KeyIDs()):
		return fmt.Errorf("it has the secrets keys %s, and this host has %s: two commands changed them at the same time. Run the last one (flynn-host secrets:rotate or secrets:enable) again, on one host", strings.Join(info.KeyIDs, ", "), strings.Join(set.KeyIDs(), ", "))
	case info.Generation >= set.Generation:
		return nil
	}
	if _, err := h.PutSecretsKey(&host.SecretsKeyFile{File: string(set.Encode())}); err != nil {
		return hostError(h, err)
	}
	s.Log.Info("sent the secrets key to a host", "host", h.ID(), "key.ids", set.KeyIDs(), "generation", set.Generation)
	return nil
}
