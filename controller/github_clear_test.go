package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
	"golang.org/x/net/context"
)

// NEW-57: a blank secret keeps the stored one, so an operator could replace
// the private key but never remove it. clear_credentials removes it.
func TestUpdateGitHubAppClearCredentialsRemovesStoredSecrets(t *testing.T) {
	store := newMemGitHubStore()
	_ = store.UpdateConfig(&ct.GitHubAppConfig{AppID: 9, PrivateKey: testPEM(t), WebhookSecret: "whsec", ClientSecret: "csec", Slug: "flynn"})
	api := &controllerAPI{githubStore: store}

	put := func(body string) ct.GitHubAppConfig {
		t.Helper()
		rec := httptest.NewRecorder()
		api.UpdateGitHubApp(context.Background(), rec, jsonReq(http.MethodPut, "/github/app", []byte(body)))
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body.Bytes())
		}
		var out ct.GitHubAppConfig
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// app_id 0 alone keeps the secrets (the old behavior, still documented).
	out := put(`{"app_id":0}`)
	if !out.HasPrivateKey || !out.HasWebhookSecret {
		t.Fatalf("blank fields without clear_credentials must keep the stored secrets: %+v", out)
	}

	out = put(`{"app_id":0,"private_key":null,"clear_credentials":true}`)
	if out.HasPrivateKey || out.HasWebhookSecret || out.Configured || out.ClearCredentials {
		t.Fatalf("response %+v", out)
	}
	cfg, _ := store.GetConfig()
	if cfg.PrivateKey != "" || cfg.WebhookSecret != "" || cfg.ClientSecret != "" || cfg.AppID != 0 {
		t.Fatalf("stored %+v", cfg)
	}
}

// clear_credentials with an app id needs the new key and secret in the same
// request: it cannot leave a configured app without a key.
func TestUpdateGitHubAppClearCredentialsWithAppIDNeedsNewKey(t *testing.T) {
	store := newMemGitHubStore()
	_ = store.UpdateConfig(&ct.GitHubAppConfig{AppID: 9, PrivateKey: testPEM(t), WebhookSecret: "whsec"})
	api := &controllerAPI{githubStore: store}
	rec := httptest.NewRecorder()
	api.UpdateGitHubApp(context.Background(), rec, jsonReq(http.MethodPut, "/github/app", []byte(`{"app_id":9,"clear_credentials":true}`)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "private_key") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	cfg, _ := store.GetConfig()
	if cfg.PrivateKey == "" {
		t.Fatal("a refused request must not clear the key")
	}
}

// NEW-57: PUT /github/installations/<id>/owner reaches the plugin through the
// controller for a cluster admin, with the controller key and no user origin.
func TestGitHubInstallationOwnerProxiedForClusterAdmin(t *testing.T) {
	t.Setenv("AUTH_KEY", "owner-proxy-key")
	t.Setenv("CONTROLLER_KEY", "")
	type seen struct{ method, path, origin, key, body string }
	got := make(chan seen, 2)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/status" {
			_, _ = io.WriteString(w, `{"status":"ok"}`)
			return
		}
		_, key, _ := r.BasicAuth()
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.Path, r.Header.Get("X-Flynn-Origin"), key, string(b)}
		_, _ = io.WriteString(w, `{"installation_id":941001,"owner_account":""}`)
	}))
	defer ts.Close()
	githubPluginMu.Lock()
	githubPluginOK = false
	githubPluginChecked = time.Time{}
	githubPluginMu.Unlock()

	api := &controllerAPI{githubPluginURL: ts.URL, githubHTTP: ts.Client()}
	ctx := context.WithValue(context.Background(), authz.TokenContextKey, &authorizer.Token{Scopes: []string{"cluster:admin"}})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/github/installations/941001/owner", strings.NewReader(`{"owner_account":""}`))
	api.maybeGitHubPlugin(api.SetGitHubInstallationOwner)(ctx, rec, req)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	s := <-got
	if s.method != http.MethodPut || s.path != "/github/installations/941001/owner" || s.origin != "" || s.key != "owner-proxy-key" || s.body != `{"owner_account":""}` {
		t.Fatalf("plugin saw %+v", s)
	}
}

// Without the plugin the controller has no installation owners to change.
func TestGitHubInstallationOwnerWithoutPluginIsUnavailable(t *testing.T) {
	githubPluginMu.Lock()
	githubPluginOK = false
	githubPluginChecked = time.Time{}
	githubPluginMu.Unlock()
	api := &controllerAPI{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/github/installations/941001/owner", strings.NewReader(`{}`))
	api.maybeGitHubPlugin(api.SetGitHubInstallationOwner)(context.Background(), rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "github plugin") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// The route is cluster-admin only: a tenant, an app writer, or a GitHub
// grant gets 403 from the router before the proxy runs.
func TestGitHubInstallationOwnerRouteIsClusterAdminOnly(t *testing.T) {
	const path = "/github/installations/941001/owner"
	if req, _, ok := controllerRoutes.Lookup(http.MethodPut, path); !ok || req.String() != "cluster" {
		t.Fatalf("PUT %s: route ok=%v requirement %v, want a cluster route", path, ok, req)
	}
	for _, tc := range []struct {
		name    string
		tok     *authorizer.Token
		allowed bool
	}{
		{"cluster_key", &authorizer.Token{ClusterKey: true}, true},
		{"admin_bearer", &authorizer.Token{Scopes: []string{"cluster:admin"}}, true},
		{"user", &authorizer.Token{UserID: "u1"}, false},
		{"app_write", &authorizer.Token{AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{"app:write"}}}}, false},
		{"github_write", &authorizer.Token{AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{"app:github:write"}}}}, false},
	} {
		if got := httpAllowed(tc.tok, http.MethodPut, path); got != tc.allowed {
			t.Errorf("%s: allowed=%v, want %v", tc.name, got, tc.allowed)
		}
	}
}
