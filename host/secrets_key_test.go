package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/inconshreveable/log15"
	"github.com/julienschmidt/httprouter"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/host/secretskey"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

func newSecretsKeyHost(t *testing.T) (*Host, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	h := &Host{id: "node1", authKey: "the-host-key", log: log15.New(),
		secretsKey: secretskey.NewStore(filepath.Join(dir, "secrets-key"), filepath.Join(dir, "run"))}
	h.log.SetHandler(log15.DiscardHandler())
	h.secretsKey.InMemory = func(string) error { return nil } // only root can
	r := httprouter.New()
	if err := (&jobAPI{host: h}).RegisterRoutes(r); err != nil {
		t.Fatal(err)
	}
	return h, h.authMiddleware(r)
}

func testSecretsKeySet(t *testing.T) *secretskey.Set {
	t.Helper()
	key, err := secretbox.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	return secretskey.NewSet(key)
}

func TestSecretsKeyAPI(t *testing.T) {
	h, handler := newSecretsKeyHost(t)
	var bodies strings.Builder
	var replace []string
	call := func(method, key string, set *secretskey.Set) (int, *host.SecretsKeyInfo, string) {
		t.Helper()
		var body []byte
		if set != nil {
			body, _ = json.Marshal(&host.SecretsKeyFile{File: string(set.Encode()), Replace: replace})
		}
		req := httptest.NewRequest(method, "/host/secrets-key", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:4000" // a local request needs the key too
		if key != "" {
			req.Header.Set("Auth-Key", key)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		bodies.WriteString(rr.Body.String())
		info := &host.SecretsKeyInfo{}
		json.Unmarshal(rr.Body.Bytes(), info)
		return rr.Code, info, rr.Body.String()
	}
	set := testSecretsKeySet(t)
	for _, key := range []string{"", "wrong"} {
		if code, _, _ := call("PUT", key, set); code != 401 {
			t.Errorf("PUT with the host key %q: %d, want 401", key, code)
		}
		if code, _, _ := call("GET", key, nil); code != 401 {
			t.Errorf("GET with the host key %q: %d, want 401", key, code)
		}
	}
	if code, info, _ := call("GET", h.authKey, nil); code != 200 || info.Generation != 0 || info.KeyIDs == nil || len(info.KeyIDs) > 0 {
		t.Errorf("a host without a key says %d, %+v", code, info)
	}
	for i := 0; i < 2; i++ {
		if code, info, _ := call("PUT", h.authKey, set); code != 200 || !reflect.DeepEqual(info, set.Info()) {
			t.Errorf("PUT: %d, %+v", code, info)
		}
	}
	if code, info, _ := call("GET", h.authKey, nil); code != 200 || !reflect.DeepEqual(info, set.Info()) {
		t.Errorf("GET: %d, %+v, want %+v", code, info, set.Info())
	}
	other := testSecretsKeySet(t)
	if code, _, body := call("PUT", h.authKey, other); code != 409 || !strings.Contains(body, "another cluster") {
		t.Errorf("the key of another cluster: %d, %s", code, body)
	}
	replace = set.KeyIDs()
	if code, info, body := call("PUT", h.authKey, other); code != 200 || !reflect.DeepEqual(info, other.Info()) {
		t.Errorf("in the place of the keys that it has: %d, %s", code, body)
	}
	if code, _, body := call("PUT", h.authKey, &secretskey.Set{Cluster: "x", Generation: 1}); code != 400 || !strings.Contains(body, `"file"`) {
		t.Errorf("no key in the file: %d, %s", code, body)
	}
	for _, s := range []*secretskey.Set{set, other} {
		enc := s.Keys[0].Encode()
		if strings.Contains(bodies.String(), enc[strings.LastIndex(enc, ":")+1:]) {
			t.Error("an answer of the host API has a key")
		}
	}
}

// Only the web and worker jobs of the controller get the keys, and they get them in no way
// that the host API or the job's env shows.
func TestSecretsKeyMount(t *testing.T) {
	h, _ := newSecretsKeyHost(t)
	job := trusttest.Cases()
	if got := h.secretsKeyMounts(&host.Job{}); got != nil {
		t.Errorf("got %v", got)
	}
	for _, c := range job {
		if got := h.secretsKeyMounts(c.Job); got != nil {
			t.Errorf("%s: a directory that is not there is mounted: %v", c.Name, got)
		}
	}
	if err := h.secretsKey.Publish(); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range job {
		got := h.secretsKeyMounts(c.Job)
		if !netpolicy.GetsSecretsKey(c.Job) {
			if got != nil {
				t.Errorf("%s gets the secrets key", c.Name)
			}
			continue
		}
		n++
		if len(got) != 1 || got[0].Source != h.secretsKey.JobDir() || got[0].Destination != "/run/flynn-secrets" ||
			got[0].Flags&syscall.MS_RDONLY == 0 || got[0].Flags&syscall.MS_BIND == 0 {
			t.Errorf("%s gets %+v", c.Name, got)
		}
		if len(c.Job.Config.Mounts) > 0 || len(c.Job.Config.Secrets) > 0 || len(c.Job.Config.Env) > 0 {
			t.Errorf("%s: the config of the job shows it: %+v", c.Name, c.Job.Config)
		}
	}
	if n != 2 {
		t.Errorf("%d kinds of jobs get the secrets key, want the web and the worker of the controller", n)
	}
	// Tests and tools run the backend without a host.
	if got := (*Host)(nil).secretsKeyMounts(job[len(job)-1].Job); got != nil {
		t.Errorf("without a host: %v", got)
	}
}

func TestSecretsKeyPeers(t *testing.T) {
	h, _ := newSecretsKeyHost(t)
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, hostAuthKeyFromRequest(r))
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	inst := func(id string) *discoverd.Instance {
		return &discoverd.Instance{Addr: addr, Meta: map[string]string{"id": id}}
	}
	list := []*discoverd.Instance{inst("node1"), inst("node2"), inst("node2"), inst("node3"), inst("")}
	peers := h.secretsKeyPeers(list, http.DefaultClient)
	var ids []string
	for _, p := range peers {
		ids = append(ids, p.ID())
	}
	if want := []string{"node2", "node3"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("the peers are %v, want %v", ids, want)
	}
	if _, err := peers[0].GetSecretsKey(); err != nil || !reflect.DeepEqual(auth, []string{h.authKey}) {
		t.Errorf("it sent the host key %q, %v", auth, err)
	}
	h.authKey = ""
	if got := h.secretsKeyPeers(list, http.DefaultClient); got != nil {
		t.Errorf("without a host key the peers are %v", got)
	}
}
