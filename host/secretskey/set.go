// Package secretskey keeps the master keys of the stored secrets on the hosts of a cluster
// (CORE-69). Every host has the same keys in a file that only root reads, and gives them to
// the jobs of the controller as a file in memory.
package secretskey

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// Set is the keys of a cluster.
type Set struct {
	// Cluster names the cluster that the keys are for. A host that was in another cluster
	// before does not bring its keys along.
	Cluster string
	// Generation grows with each change: of two sets of a cluster the higher one counts.
	Generation int64
	// Keys has the key in use first. There are two while the key is rotated.
	Keys secretbox.Keys
}

// NewSet is the first set of a cluster.
func NewSet(key *secretbox.MasterKey) *Set {
	return &Set{Cluster: random.Hex(8), Generation: 1, Keys: secretbox.Keys{key}}
}

// Next is the set that takes the place of s.
func (s *Set) Next(keys ...*secretbox.MasterKey) *Set {
	return &Set{Cluster: s.Cluster, Generation: s.Generation + 1, Keys: keys}
}

// Format prints no key for every verb.
func (s Set) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "secrets keys %s of cluster %s, generation %d", strings.Join(s.KeyIDs(), ", "), s.Cluster, s.Generation)
}

func (s *Set) KeyIDs() []string {
	ids, _ := s.Keys.MasterKeyIDs()
	return ids
}

func (s *Set) Has(keyID string) bool { return slices.Contains(s.KeyIDs(), keyID) }

func (s *Set) equal(o *Set) bool {
	return s.Cluster == o.Cluster && s.Generation == o.Generation && slices.Equal(s.KeyIDs(), o.KeyIDs())
}

func (s *Set) Info() *host.SecretsKeyInfo {
	if s == nil {
		return &host.SecretsKeyInfo{KeyIDs: []string{}}
	}
	return &host.SecretsKeyInfo{Cluster: s.Cluster, Generation: s.Generation, KeyIDs: s.KeyIDs()}
}

const (
	setPrefix = "flynn-secrets-set:1:"
	fileNote  = "# The secrets key of a Flynn cluster. It opens the backups of the cluster: keep it secret,\n" +
		"# and keep a copy away from the cluster.\n"
)

// Encode is the key file, with the keys.
func (s *Set) Encode() []byte {
	return []byte(fileNote + setPrefix + s.Cluster + ":" + strconv.FormatInt(s.Generation, 10) + "\n" + string(s.Keys.Encode()))
}

var errNoKey = errors.New("there is no secrets key in it")

// Parse reads a key file. Cluster is "" when only the keys were copied from one. No error has
// a part of the file.
func Parse(file []byte) (*Set, error) {
	set := &Set{}
	lines := bytes.Split(file, []byte("\n"))
	for i, line := range lines {
		rest, ok := strings.CutPrefix(strings.TrimSpace(string(line)), setPrefix)
		if !ok {
			continue
		}
		cluster, generation, _ := strings.Cut(rest, ":")
		n, err := strconv.ParseInt(generation, 10, 64)
		if cluster == "" || err != nil || n < 1 || set.Cluster != "" {
			return nil, fmt.Errorf("line %d: not the start of a key file", i+1)
		}
		set.Cluster, set.Generation = cluster, n
		lines[i] = nil
	}
	var err error
	if set.Keys, err = secretbox.ParseKeys(bytes.Join(lines, []byte("\n"))); err != nil {
		return nil, err
	}
	if len(set.Keys) == 0 {
		return nil, errNoKey
	}
	return set, nil
}
