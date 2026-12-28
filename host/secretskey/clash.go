package secretskey

import (
	"fmt"
	"slices"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
)

// Two commands at the same time on two hosts make two keys, and each host takes the one that
// comes first. No command goes on before every host has its set, so the controller is asked to
// use neither of them, and both commands stop. settle is how the next one gets out of it.

// settle looks if set, that of this host, can take the place of what the other hosts have, and
// returns it so that they take it: a step newer when one has other keys of the same age, and
// with the keys to replace for a host with a set of its own. The database of the controller
// says which keys count. A host that does not answer is a problem of Send.
func (a *Admin) settle(st *ct.SecretsStatus, set *Set) (*Set, map[string][]string, error) {
	hosts, err := a.Hosts()
	if err != nil {
		return nil, nil, err
	}
	replace := map[string][]string{}
	next := set
	for _, h := range hosts {
		info, err := h.GetSecretsKey()
		if err != nil || info.Cluster == "" || same(info, set) {
			continue
		}
		if h.ID() == a.HostID {
			return nil, nil, otherKeys(h)
		}
		if info.Cluster == set.Cluster && info.Generation > set.Generation {
			return nil, nil, isAhead(h)
		}
		for _, id := range info.KeyIDs {
			// While new values are encrypted the key for all of them is st.MasterKeyID, and this
			// host has it. When they are not, older ones can still need another key.
			if st.MasterKeyID == "" && slices.Contains(st.KnownKeyIDs, id) && !set.Has(id) {
				return nil, nil, fmt.Errorf("the stored secrets need the key %s, which this host does not have: run the command on host %s", id, h.ID())
			}
		}
		switch {
		case info.Cluster != set.Cluster:
			replace[h.ID()] = info.KeyIDs
			fmt.Fprintf(a.Out, "Host %s has the secrets key %s, which this cluster does not use. It gets the key %s, and keeps the other one in %s.\n",
				h.ID(), strings.Join(info.KeyIDs, ", "), set.KeyIDs()[0], keptName(DefaultPath, info.KeyIDs))
		case info.Generation == set.Generation:
			next = set.Next(set.Keys...)
		}
	}
	return next, replace, nil
}

// agree fails when a host has other keys than set after Send: another command settled the same
// clash meanwhile. A host without keys, or with older ones, gets them from the others.
func (a *Admin) agree(set *Set) error {
	hosts, err := a.Hosts()
	if err != nil {
		return err
	}
	for _, h := range hosts {
		info, err := h.GetSecretsKey()
		if err != nil {
			return hostError(h, err)
		}
		if info.Cluster != "" && !same(info, set) && (info.Cluster != set.Cluster || info.Generation >= set.Generation) {
			return otherKeys(h)
		}
	}
	return nil
}

func same(info *host.SecretsKeyInfo, set *Set) bool {
	return info.Cluster == set.Cluster && info.Generation == set.Generation && slices.Equal(info.KeyIDs, set.KeyIDs())
}

func otherKeys(h Host) error {
	return fmt.Errorf("host %s has other secrets keys now: another secrets command runs at the same time. The controller was not asked to change anything. Run the command again, on one host only", h.ID())
}

func isAhead(h Host) error {
	return fmt.Errorf("host %s has a newer secrets key, and sends it to this host in less than a minute: try again then", h.ID())
}
