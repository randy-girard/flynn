package appliancehttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// These cases moved here from the redis, mysql, mongodb, kafka and
// clickhouse plugins' adminauth_test.go (REF-APPLIANCE). Each plugin kept a
// copy of the instance-side helpers; this package is now the only one.

// An isolated instance authenticates admin HTTP with its own APPLIANCE_KEY
// only. The plugin copies fell back to CONTROLLER_KEY and AUTH_KEY, so an
// instance release that still carried the cluster key accepted it.
func TestInstanceKeyIsApplianceKeyOnly(t *testing.T) {
	t.Setenv(ApplianceKeyEnv, " db-secret ")
	t.Setenv("CONTROLLER_KEY", "cluster-secret")
	t.Setenv("AUTH_KEY", "auth-secret")
	if got := InstanceKey(); got != "db-secret" {
		t.Fatalf("InstanceKey()=%q, want the trimmed APPLIANCE_KEY", got)
	}
	t.Setenv(ApplianceKeyEnv, "")
	if got := InstanceKey(); got != "" {
		t.Fatalf("InstanceKey()=%q: an instance without APPLIANCE_KEY must not fall back to the cluster key", got)
	}
}

// An instance handler built on InstanceKey takes only its own key: the
// cluster key, a wrong key and no key are refused, and the health check
// stays public (mongodb DATA-07 case).
func TestInstanceHandlerAcceptsOnlyItsApplianceKey(t *testing.T) {
	t.Setenv(ApplianceKeyEnv, "instance-secret")
	t.Setenv("CONTROLLER_KEY", "cluster-secret")
	t.Setenv("AUTH_KEY", "cluster-secret")
	key := InstanceKey()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !PublicStatusPath(r.URL.Path) && !Authorized(r, key) {
			Unauthorized(w)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	call := func(path, basic, bearer string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if basic != "" {
			req.SetBasicAuth("", basic)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct {
		name, basic, bearer string
		want                int
	}{
		{"no key", "", "", http.StatusUnauthorized},
		{"cluster key", "cluster-secret", "", http.StatusUnauthorized},
		{"wrong key", "instance-secreu", "", http.StatusUnauthorized},
		{"prefix of key", "instance-secre", "", http.StatusUnauthorized},
		{"basic", "instance-secret", "", http.StatusOK},
		{"bearer", "", "instance-secret", http.StatusOK},
	} {
		if got := call("/stop", tc.basic, tc.bearer); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := call("/.well-known/status", "", ""); got != http.StatusOK {
		t.Errorf("health check: %d, want public", got)
	}
	if got := call("/status", "", ""); got != http.StatusUnauthorized {
		t.Errorf("sirenia /status: %d, want 401", got)
	}
}

func TestIsolateInstanceEnvDropsClusterSecretsAndMintsKey(t *testing.T) {
	env := map[string]string{
		"CONTROLLER_KEY":           "cluster",
		"AUTH_KEY":                 "cluster",
		"ACCESS_TOKEN_KEY":         "a",
		"ACCESS_TOKEN_SIGNING_KEY": "b",
		"ACCESS_TOKEN_PRIVATE_KEY": "c",
		"REDIS_PASSWORD":           "data",
	}
	IsolateInstanceEnv(env, "")
	for _, k := range []string{"CONTROLLER_KEY", "AUTH_KEY", "ACCESS_TOKEN_KEY", "ACCESS_TOKEN_SIGNING_KEY", "ACCESS_TOKEN_PRIVATE_KEY"} {
		if _, ok := env[k]; ok {
			t.Errorf("%s left on an isolated instance", k)
		}
	}
	if env["REDIS_PASSWORD"] != "data" {
		t.Error("engine env must stay")
	}
	minted := env[ApplianceKeyEnv]
	if len(minted) != 64 || minted == "cluster" {
		t.Fatalf("minted key %q, want 32 random bytes in hex", minted)
	}

	// A re-run keeps the key the release already has.
	IsolateInstanceEnv(env, "")
	if env[ApplianceKeyEnv] != minted {
		t.Fatal("an existing APPLIANCE_KEY must be kept")
	}

	// A follower takes its leader's key so the group shares one key.
	IsolateInstanceEnv(env, "  leader-key ")
	if env[ApplianceKeyEnv] != "leader-key" {
		t.Fatalf("peer key %q", env[ApplianceKeyEnv])
	}

	other := map[string]string{}
	IsolateInstanceEnv(other, "")
	if other[ApplianceKeyEnv] == minted {
		t.Fatal("each new instance must get its own key")
	}
	IsolateInstanceEnv(nil, "x") // no panic
}

func TestAuthTransportSendsKeyOnACopy(t *testing.T) {
	var saw string
	var sawOK bool
	tr := AuthTransport{Key: "instance-secret", Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, saw, sawOK = r.BasicAuth()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/status", nil)
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if !sawOK || saw != "instance-secret" {
		t.Fatalf("peer request basic password=%q ok=%v", saw, sawOK)
	}
	if req.Header.Get("Authorization") != "" {
		t.Fatal("RoundTrip must not modify the caller's request")
	}

	// No key: the request goes out without credentials and the peer refuses it.
	saw, sawOK = "", false
	tr.Key = ""
	if _, err := tr.RoundTrip(httptest.NewRequest(http.MethodGet, "http://127.0.0.1/status", nil)); err != nil {
		t.Fatal(err)
	}
	if sawOK {
		t.Fatal("an empty key must not send credentials")
	}
}

func TestAuthTransportDefaultsToDefaultTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !Authorized(r, "k") {
			Unauthorized(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := &http.Client{Transport: AuthTransport{Key: "k"}}
	res, err := c.Get(srv.URL + "/stop")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("status %d", res.StatusCode)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
