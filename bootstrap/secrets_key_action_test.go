package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/secretskey"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

type secretsHost struct {
	*cluster.Host
	store *secretskey.Store
}

// newSecretsHost is the host API of a host with a key file of its own.
func newSecretsHost(t *testing.T, id string) *secretsHost {
	t.Helper()
	dir := t.TempDir()
	store := secretskey.NewStore(filepath.Join(dir, "secrets-key"), filepath.Join(dir, "run"))
	store.InMemory = func(string) error { return nil }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/host/secrets-key" {
			http.NotFound(w, r)
			return
		}
		if r.Method == "PUT" {
			var in host.SecretsKeyFile
			json.NewDecoder(r.Body).Decode(&in)
			set, err := secretskey.Parse([]byte(in.File))
			if err == nil {
				err = store.Put(set)
			}
			if err != nil {
				httphelper.ConflictError(w, err.Error())
				return
			}
		}
		set, err := store.Load()
		if err != nil {
			t.Error(err)
		}
		httphelper.JSON(w, 200, set.Info())
	}))
	t.Cleanup(srv.Close)
	return &secretsHost{cluster.NewHost(id, strings.TrimPrefix(srv.URL, "http://"), srv.Client(), nil), store}
}

// secretsState is a bootstrap that runs on the first host.
func secretsState(t *testing.T, hosts ...*secretsHost) *State {
	t.Helper()
	old := secretsKeyStore
	secretsKeyStore = hosts[0].store
	t.Cleanup(func() { secretsKeyStore = old })
	s := &State{StepData: map[string]interface{}{}}
	for _, h := range hosts {
		s.Hosts = append(s.Hosts, h.Host)
	}
	return s
}

func keyOf(t *testing.T, h *secretsHost) string {
	t.Helper()
	set, err := h.store.Load()
	if err != nil || set == nil {
		t.Fatalf("%s has %v, %v", h.ID(), set, err)
	}
	return set.KeyIDs()[0]
}

func TestSecretsKeyAction(t *testing.T) {
	a, b := newSecretsHost(t, "a"), newSecretsHost(t, "b")
	s := secretsState(t, a, b)
	if err := (&SecretsKeyAction{}).Run(s); err != nil {
		t.Fatal(err)
	}
	id := keyOf(t, a)
	if keyOf(t, b) != id {
		t.Error("the hosts have different keys")
	}
	// The log of the bootstrap shows the step data as text and as JSON.
	info := s.StepData["secrets-key"]
	j, _ := json.Marshal(info)
	if got := fmt.Sprint(info) + string(j); got != "key "+id+`{"key_id":"`+id+`"}` {
		t.Errorf("the log says %s", got)
	}
	// A bootstrap that failed later runs again.
	if err := (&SecretsKeyAction{}).Run(s); err != nil || keyOf(t, a) != id {
		t.Errorf("the second run: %v, key %s, want %s", err, keyOf(t, a), id)
	}

	// The key of a restore.
	key, err := secretbox.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	c := newSecretsHost(t, "c")
	s = secretsState(t, c)
	if err := (&SecretsKeyAction{Set: secretskey.NewSet(key)}).Run(s); err != nil || keyOf(t, c) != key.ID() {
		t.Errorf("a restore: %v, key %s, want %s", err, keyOf(t, c), key.ID())
	}

	// A host that was in another cluster.
	s = secretsState(t, newSecretsHost(t, "d"), c)
	if err := (&SecretsKeyAction{}).Run(s); err == nil || !strings.Contains(err.Error(), "host c") {
		t.Errorf("a host of another cluster: %v", err)
	}
}

type secretsController struct {
	controller.Client
	keys  []string
	calls []string
	err   error
}

func (c *secretsController) GetSecrets() (*ct.SecretsStatus, error) {
	return &ct.SecretsStatus{State: ct.SecretsOn, Controllers: []*ct.SecretsController{{Name: "web", MasterKeyIDs: c.keys}}}, nil
}

func (c *secretsController) EnableSecrets(id string) (*ct.SecretsStatus, error) {
	c.calls = append(c.calls, "enable "+id)
	return nil, c.err
}

func (c *secretsController) SecretsKeySaved(id string) (*ct.SecretsStatus, error) {
	c.calls = append(c.calls, "saved "+id)
	return nil, nil
}

// The address that a host publishes can be one that no interface of it has (behind NAT). Such a
// cluster could always be bootstrapped, so the key must not stop it.
func TestSecretsKeyActionPublishedAddress(t *testing.T) {
	a := newSecretsHost(t, "a")
	real := a.Addr()
	a.Host = cluster.NewHost("a", "203.0.113.9:1113", &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, real)
		},
	}}, nil)
	s := secretsState(t, a)
	if err := (&SecretsKeyAction{}).Run(s); err != nil {
		t.Fatal(err)
	}
	keyOf(t, a)
}

func TestSecretsEnableAction(t *testing.T) {
	s := secretsState(t, newSecretsHost(t, "a"))
	cc := &secretsController{keys: []string{"k1"}}
	s.controller = cc
	if err := (&SecretsEnableAction{}).Run(s); err == nil || !strings.Contains(err.Error(), "the step secrets-key is missing") {
		t.Errorf("without a key: %v", err)
	}
	s.StepData["secrets-key"] = &SecretsKeyInfo{KeyID: "k1"}
	if err := (&SecretsEnableAction{}).Run(s); err != nil {
		t.Fatal(err)
	}
	if err := (&SecretsEnableAction{Saved: true}).Run(s); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cc.calls, ", "); got != "enable k1, enable k1, saved k1" {
		t.Errorf("calls: %s", got)
	}
	cc.err = errors.New("refused")
	if err := (&SecretsEnableAction{}).Run(s); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("got %v", err)
	}
}
