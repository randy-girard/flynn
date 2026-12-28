package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/secretskey"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
)

// oneHostCluster is a cluster of one host, for the text of the commands. What they do on more
// hosts is tested in host/secretskey.
type oneHostCluster struct {
	store *secretskey.Store
	st    ct.SecretsStatus
	calls []string
	out   bytes.Buffer
}

func (c *oneHostCluster) ID() string { return "host1" }
func (c *oneHostCluster) GetSecretsKey() (*host.SecretsKeyInfo, error) {
	set, err := c.store.Load()
	return set.Info(), err
}
func (c *oneHostCluster) PutSecretsKey(in *host.SecretsKeyFile) (*host.SecretsKeyInfo, error) {
	set, err := secretskey.Parse([]byte(in.File))
	if err != nil {
		return nil, err
	}
	return set.Info(), c.store.Put(set)
}

func (c *oneHostCluster) GetSecrets() (*ct.SecretsStatus, error) {
	info, err := c.GetSecretsKey()
	if err != nil {
		return nil, err
	}
	st := c.st
	st.Controllers = []*ct.SecretsController{{Name: "web", MasterKeyIDs: info.KeyIDs}}
	return &st, nil
}
func (c *oneHostCluster) CountSecrets() (*ct.SecretsStatus, error) {
	c.calls = append(c.calls, "count")
	return c.GetSecrets()
}
func (c *oneHostCluster) EnableSecrets(id string) (*ct.SecretsStatus, error) {
	c.calls = append(c.calls, "enable")
	c.st.State, c.st.MasterKeyID = ct.SecretsOn, id
	return &c.st, nil
}
func (c *oneHostCluster) DisableSecrets() (*ct.SecretsStatus, error) {
	c.calls = append(c.calls, "disable")
	c.st.State, c.st.MasterKeyID = ct.SecretsOff, ""
	return &c.st, nil
}
func (c *oneHostCluster) RotateSecrets(id string, data bool) (*ct.SecretsStatus, error) {
	c.calls = append(c.calls, map[bool]string{false: "rotate", true: "rotate data"}[data])
	c.st.MasterKeyID, c.st.KeySaved = id, false
	c.st.DataKeyID += "x"
	return &c.st, nil
}
func (c *oneHostCluster) SecretsKeySaved(string) (*ct.SecretsStatus, error) {
	c.calls = append(c.calls, "saved")
	c.st.KeySaved, c.st.SavedKeyID = true, c.st.MasterKeyID
	return &c.st, nil
}

func newOneHostCluster(t *testing.T) *oneHostCluster {
	t.Helper()
	c := &oneHostCluster{store: testKeyStore(t, nil), st: ct.SecretsStatus{State: ct.SecretsOff}}
	old := newSecretsAdmin
	newSecretsAdmin = func(*cluster.Client) (*secretskey.Admin, error) {
		return &secretskey.Admin{Store: c.store, HostID: c.ID(), Controller: c, Out: &c.out,
			Hosts: func() ([]secretskey.Host, error) { return []secretskey.Host{c}, nil }}, nil
	}
	t.Cleanup(func() { newSecretsAdmin = old })
	return c
}

// run is a command as somebody types it.
func (c *oneHostCluster) run(t *testing.T, name string, argv ...string) (string, error) {
	t.Helper()
	c.out.Reset()
	c.calls = nil
	cmd := commands[name]
	if cmd == nil {
		t.Fatalf("no command %s", name)
	}
	args, err := docopt.Parse(cmd.usage, append([]string{name}, argv...), false, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	err = cmd.f.(func(*docopt.Args, *cluster.Client) error)(args, nil)
	return c.out.String(), err
}

func TestSecretsCommands(t *testing.T) {
	c := newOneHostCluster(t)
	secret := func(text string) {
		t.Helper()
		if set, _ := c.store.Load(); set != nil && strings.Contains(text, string(set.Keys.Encode())) {
			t.Error("the text has the key")
		}
	}
	step := func(argv []string, wantErr, calls string, want ...string) {
		t.Helper()
		out, err := c.run(t, argv[0], argv[1:]...)
		if (err == nil) != (wantErr == "") || err != nil && !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("%v: %v, want %q", argv, err, wantErr)
		}
		if got := strings.Join(c.calls, ", "); got != calls {
			t.Errorf("%v: calls %q, want %q", argv, got, calls)
		}
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("%v says %q, want %q", argv, out, w)
			}
		}
		secret(out)
	}
	keyID := func() string {
		t.Helper()
		set, err := c.store.Load()
		if err != nil || set == nil {
			t.Fatalf("no key: %v", err)
		}
		return set.KeyIDs()[0]
	}

	step([]string{"secrets:status"}, "", "", "state:", ct.SecretsOff, "host1")
	step([]string{"secrets:enable"}, "save the key first", "", "flynn-host secrets:enable --key-saved", "flynn-host secrets:export-key --file=FILE")
	id := keyID()
	saved := filepath.Join(t.TempDir(), "key")
	if err := exportSecretsKey(c.store, saved, &c.out, true); err != nil {
		t.Fatal(err)
	}
	step([]string{"secrets:enable", "--key-saved"}, "", "enable, saved", "encrypted with the key "+id)
	step([]string{"secrets:enable"}, "", "enable", "encrypted with the key "+id) // it starts again what failed
	step([]string{"secrets:status"}, "", "", ct.SecretsOn, id, "key saved:    yes")
	step([]string{"secrets:status", "--count"}, "", "count", ct.SecretsOn)
	step([]string{"secrets:rotate"}, "", "rotate", "flynn-host secrets:key-saved", "Keep the file of the old one")
	if keyID() == id {
		t.Error("the key is the same after the rotation")
	}
	step([]string{"secrets:status"}, "", "", "NO: run flynn-host secrets:export-key")
	step([]string{"secrets:rotate"}, "flynn-host secrets:rotate --key-saved ", "")
	step([]string{"secrets:rotate", "--data", "--key-saved"}, "", "saved, rotate data", "The secrets key is changed")
	step([]string{"secrets:key-saved", "--file=" + saved}, "the cluster uses "+keyID(), "")
	step([]string{"secrets:key-saved"}, "", "saved", keyID())
	step([]string{"secrets:rotate", "--data"}, "", "rotate data", "The secrets key is changed")
	step([]string{"secrets:disable"}, "", "disable", "clear text", "Keep the saved key")

	out, err := c.run(t, "secrets:status", "--json")
	var st struct {
		State string
		Hosts []struct {
			ID     string   `json:"id"`
			KeyIDs []string `json:"key_ids"`
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &st) != nil || st.State != ct.SecretsOff || len(st.Hosts) != 1 || st.Hosts[0].ID != "host1" || st.Hosts[0].KeyIDs[0] != keyID() {
		t.Errorf("as JSON: %s, %v", out, err)
	}
}

func TestSecretsStatusShowsProblems(t *testing.T) {
	var out bytes.Buffer
	err := writeSecretsStatus(&out, &ct.SecretsStatus{State: "enabling", MasterKeyID: "k1", OldControllers: 2, Checking: true,
		Tables: []*ct.SecretsTable{{Table: "releases", Bytes: 3 << 20, Progress: 0.429, Failed: 6, Error: "no key", Count: &ct.SecretsCount{Values: 9, Clear: 8, Remaining: 7}},
			{Table: "events", Progress: 1}},
		Controllers: []*ct.SecretsController{{Name: "worker", Error: "no file"}},
	}, []secretskey.HostInfo{{ID: "host2", SecretsKeyInfo: &host.SecretsKeyInfo{Error: "refused"}}})
	if err != nil {
		t.Fatal(err)
	}
	lines := map[string]bool{}
	for _, l := range strings.Split(out.String(), "\n") {
		lines[strings.Join(strings.Fields(l), " ")] = true
	}
	for _, want := range []string{"releases 3 MiB 42% 9 8 7 6 no key", "events 0 B 100% - - - 0 -", "(the controller looks at every value once more)", "worker - no file", "2 of an older version - cannot read an encrypted secret", "host2 - refused"} {
		if !lines[want] {
			t.Errorf("no line %q in\n%s", want, &out)
		}
	}
}

func TestExportSecretsKey(t *testing.T) {
	store := testKeyStore(t, nil)
	var out bytes.Buffer
	file := filepath.Join(t.TempDir(), "key")
	if err := exportSecretsKey(store, file, &out, false); err == nil || !strings.Contains(err.Error(), "no secrets key") {
		t.Errorf("without a key: %v", err)
	}
	if err := store.Put(secretskey.NewSet(testSecretsKey(t))); err != nil {
		t.Fatal(err)
	}
	set, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := exportSecretsKey(store, "", &out, true); err == nil || out.Len() > 0 {
		t.Errorf("on a terminal: %v, %d bytes", err, out.Len())
	}
	if err := exportSecretsKey(store, "", &out, false); err != nil || !bytes.Equal(out.Bytes(), set.Encode()) {
		t.Errorf("to a pipe: %v, %d bytes", err, out.Len())
	}
	out.Reset()
	if err := exportSecretsKey(store, file, &out, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), string(set.Keys.Encode())) || !strings.Contains(out.String(), set.KeyIDs()[0]) {
		t.Error("the text must have the ID and not the key")
	}
	fi, err := os.Stat(file)
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("the file: %v, %v", fi, err)
	}
	if got, err := secretskey.ReadFile(file); err != nil || got.KeyIDs()[0] != set.KeyIDs()[0] {
		t.Errorf("the file has %v, %v", got, err)
	}
	if err := exportSecretsKey(store, file, &out, true); !errors.Is(err, os.ErrExist) {
		t.Errorf("a file that exists: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the file that existed is gone: %v", err)
	}
}

// CORE-69: a controller from before cannot start on an encrypted database, so an older release
// is refused before anything is installed.
func TestRefuseVersionWithoutSecrets(t *testing.T) {
	on, off := &ct.SecretsStatus{State: ct.SecretsOn}, &ct.SecretsStatus{State: ct.SecretsOff}
	for _, c := range []struct {
		target          string
		st              *ct.SecretsStatus
		err             error
		refuse, warning bool
	}{
		{target: "v20261114.0", st: on, refuse: true},
		{target: "v20261114.0", st: &ct.SecretsStatus{State: "disabling"}, refuse: true},
		{target: "v20261114.0", st: off},
		{target: "v20261114.0", err: ct.ErrNotFound},
		{target: "v20261114.0", err: errors.New("no controller"), warning: true},
		{target: "v20261227.0", st: on, refuse: true}, // test clusters have it, without CORE-69
		{target: secretsVersion, st: on},
		{target: "v20270101.3", st: on},
		{target: "", st: on}, // the latest release
	} {
		var out bytes.Buffer
		err := refuseVersionWithoutSecrets(c.target, &out, func() (*ct.SecretsStatus, error) { return c.st, c.err })
		if (err != nil) != c.refuse || (out.Len() > 0) != c.warning {
			t.Errorf("%q with %+v, %v: %v, %q", c.target, c.st, c.err, err, &out)
		}
		if err != nil && !strings.Contains(err.Error(), "secrets:disable") {
			t.Errorf("it does not say what to do: %v", err)
		}
	}
}
