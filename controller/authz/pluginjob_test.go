package authz

import (
	"net/http"
	"testing"

	"github.com/randy-girard/flynn/controller/authorizer"
)

func pluginJobTok(app string) *authorizer.Token {
	return &authorizer.Token{
		User:      "plugin-job:plugin-1/job-1",
		Scopes:    []string{ScopePluginJob},
		AppGrants: []authorizer.AppGrant{{AppID: app, Permissions: []string{PermPluginJob}}},
	}
}

// NEW-44: the per-job plugin token reaches the plugin API proxy for its own
// app and nothing else on the controller.
func TestPluginJobTokenReachesOnlyItsProxy(t *testing.T) {
	tok := pluginJobTok("app-a")
	if !PluginJob().Allows(tok, "app-a", nil) {
		t.Fatal("plugin-job token refused on its own app's proxy")
	}
	if PluginJob().Allows(tok, "app-b", nil) {
		t.Fatal("plugin-job token allowed on another app's proxy")
	}
	for _, req := range []Requirement{
		ClusterOnly(), AnyAuth(), UserSession(), AppAnyGrant(), App(PermAppRead),
		App(PermAppJobsRun), App(PermAppEnvRead), AppReleaseWrite(), CreateRelease(),
		ManageProvider(), Events(), ArtifactGet(), BuildArtifact(), GitreceiveBuild(),
		GitHubCatalog(), AccountQuota(),
	} {
		if req.Allows(tok, "app-a", nil) {
			t.Errorf("plugin-job token allowed on %s", req)
		}
	}
	if UserBound(tok) {
		t.Error("a plugin-job token is not a user")
	}
}

// Only a plugin-job token may call the proxy: not the cluster key, a cluster
// admin, or a user who administers the app (the plugin would otherwise get a
// request that names no job).
func TestPluginJobProxyNeedsAPluginJobToken(t *testing.T) {
	for name, tok := range map[string]*authorizer.Token{
		"cluster key":   {ClusterKey: true},
		"cluster admin": {UserID: "admin", Scopes: []string{"cluster:admin"}},
		"app admin":     {UserID: "u1", AppGrants: []authorizer.AppGrant{{AppID: "app-a", Permissions: []string{PermAppAdmin}}}},
		"grant only":    {AppGrants: []authorizer.AppGrant{{AppID: "app-a", Permissions: []string{PermPluginJob}}}},
		"scope only":    {Scopes: []string{ScopePluginJob}},
	} {
		if PluginJob().Allows(tok, "app-a", nil) {
			t.Errorf("%s reaches the plugin-job proxy", name)
		}
	}
}

func TestRouteTableCatchAll(t *testing.T) {
	tab := NewRouteTable()
	tab.Add(http.MethodGet, "/apps/:apps_id/plugin-api/*path", PluginJob())
	tab.Add(http.MethodGet, "/apps/:apps_id", AppAnyGrant())
	for _, p := range []string{"/apps/app-a/plugin-api/instances/r1/progress", "/apps/app-a/plugin-api/x", "/apps/app-a/plugin-api/"} {
		req, app, ok := tab.Lookup(http.MethodGet, p)
		if !ok || app != "app-a" || req.String() != "plugin-job" {
			t.Errorf("%s: lookup = %v %q %v", p, req, app, ok)
		}
	}
	if p := tab.Pattern(http.MethodGet, "/apps/app-a"); p != "/apps/:apps_id" {
		t.Errorf("pattern = %q", p)
	}
	if !tab.Allowed(pluginJobTok("app-a"), http.MethodGet, "/apps/app-a/plugin-api/instances/r1", nil) {
		t.Error("plugin-job token refused on its proxy")
	}
	if tab.Allowed(pluginJobTok("app-a"), http.MethodGet, "/apps/app-a", nil) {
		t.Error("plugin-job token reaches GET /apps/:id")
	}
}
