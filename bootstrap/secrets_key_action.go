package bootstrap

import (
	"fmt"
	"os"
	"time"

	"github.com/randy-girard/flynn/host/secretskey"
)

// SecretsKeyAction gives the key of the stored secrets to every host (CORE-69). It runs
// before the controller starts, so that no secret is ever stored in clear text.
type SecretsKeyAction struct {
	// Set is the keys that a restore needs. Without it they are those of this host, or new.
	Set *secretskey.Set `json:"-"`
}

// SecretsEnableAction turns the encryption of the stored secrets on. It runs before anything
// is in the database, or after a restore, which does not wait for the end of it.
type SecretsEnableAction struct {
	// Saved is true when somebody has the key: a restore was started with it.
	Saved bool `json:"-"`
}

func init() {
	Register("secrets-key", &SecretsKeyAction{})
	Register("secrets-enable", &SecretsEnableAction{})
}

// SecretsKeyInfo is what the log of the bootstrap says. It has no key.
type SecretsKeyInfo struct {
	KeyID string `json:"key_id"`
}

func (i *SecretsKeyInfo) String() string { return "key " + i.KeyID }

const secretsKeyStep = "secrets-key"

var secretsKeyStore = secretskey.NewStore(secretskey.DefaultPath, secretskey.MemoryDir)

func secretsAdmin(s *State) *secretskey.Admin {
	a := &secretskey.Admin{Store: secretsKeyStore, Out: os.Stderr, Poll: time.Second, Wait: time.Minute}
	for _, h := range s.Hosts {
		if loopbackAuthAddr(h.Addr()) != "" {
			a.HostID = h.ID()
			break
		}
	}
	if a.HostID == "" && len(s.Hosts) > 0 {
		// This host publishes an address that is not its own. Any order works: the hosts that
		// have the key send it to one without it.
		a.HostID = s.Hosts[0].ID()
	}
	a.Hosts = func() (hosts []secretskey.Host, err error) {
		for _, h := range s.Hosts {
			hosts = append(hosts, h)
		}
		return hosts, nil
	}
	return a
}

func (a *SecretsKeyAction) Run(s *State) error {
	admin := secretsAdmin(s)
	set := a.Set
	if set == nil {
		var err error
		if set, err = admin.OwnSet(); err != nil {
			return fmt.Errorf("bootstrap: error making the secrets key: %w", err)
		}
	}
	if err := admin.Send(set); err != nil {
		return fmt.Errorf("bootstrap: error giving the secrets key to the hosts: %w", err)
	}
	s.StepData[secretsKeyStep] = &SecretsKeyInfo{KeyID: set.KeyIDs()[0]}
	return nil
}

func (a *SecretsEnableAction) Run(s *State) error {
	info, ok := s.StepData[secretsKeyStep].(*SecretsKeyInfo)
	if !ok {
		return fmt.Errorf("bootstrap: the step %s is missing", secretsKeyStep)
	}
	client, err := s.ControllerClient()
	if err != nil {
		return err
	}
	admin := secretsAdmin(s)
	admin.Controller = client
	if err := admin.Start(info.KeyID, a.Saved); err != nil {
		return fmt.Errorf("bootstrap: error encrypting the stored secrets: %w", err)
	}
	return nil
}
