package pluginjobtoken

import (
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
)

func testSigner(t *testing.T) (*tokensigner.Signer, *authorizer.Authorizer) {
	t.Helper()
	pub, priv, err := tokensigner.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	s, err := tokensigner.ParseSigningKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	k, err := authorizer.ParseTokenKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return s, authorizer.New(nil, nil, k, time.Hour)
}

func TestMintIsBoundToOneAppPluginAndJob(t *testing.T) {
	s, a := testSigner(t)
	app := &ct.App{ID: "app-1", Name: "shop", OwnerAccount: "user:u1"}
	plugin := &ct.App{ID: "plugin-1", Name: "redis-plugin"}
	raw, exp, err := Mint(s, app, plugin, "host-job-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(exp); d <= 0 || d > DefaultTTL {
		t.Fatalf("expires in %s", d)
	}
	tok, err := a.AuthorizeToken(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tok.HasClusterAdmin() || tok.UserID != "" || !authz.IsPluginJobCredential(tok) {
		t.Fatalf("token %+v", tok)
	}
	if len(tok.AppGrants) != 1 || tok.AppGrants[0].AppID != "app-1" || len(tok.AppGrants[0].Permissions) != 1 || tok.AppGrants[0].Permissions[0] != authz.PermPluginJob {
		t.Fatalf("grants %+v", tok.AppGrants)
	}
	c, ok := Parse(tok)
	if !ok || c.PluginAppID != "plugin-1" || c.JobID != "host-job-1" {
		t.Fatalf("claims %+v %v", c, ok)
	}
}

func TestMintClampsTheLifetime(t *testing.T) {
	s, _ := testSigner(t)
	_, exp, err := Mint(s, &ct.App{ID: "a"}, &ct.App{ID: "p"}, "j", 10*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(exp); d > MaxTTL {
		t.Fatalf("lifetime %s over %s", d, MaxTTL)
	}
}

func TestMintNeedsASignerAppPluginAndJob(t *testing.T) {
	s, _ := testSigner(t)
	for name, f := range map[string]func() error{
		"signer": func() error { _, _, err := Mint(nil, &ct.App{ID: "a"}, &ct.App{ID: "p"}, "j", 0); return err },
		"app":    func() error { _, _, err := Mint(s, &ct.App{}, &ct.App{ID: "p"}, "j", 0); return err },
		"plugin": func() error { _, _, err := Mint(s, &ct.App{ID: "a"}, nil, "j", 0); return err },
		"job":    func() error { _, _, err := Mint(s, &ct.App{ID: "a"}, &ct.App{ID: "p"}, "", 0); return err },
	} {
		if f() == nil {
			t.Errorf("minted without a %s", name)
		}
	}
}

func TestParseRefusesOtherTokens(t *testing.T) {
	for _, tok := range []*authorizer.Token{
		nil,
		{ClusterKey: true},
		{User: "plugin-job:p/j"},
		{Scopes: []string{authz.ScopePluginJob}, User: "someone@example.com"},
		{Scopes: []string{authz.ScopePluginJob}, User: "plugin-job:/j"},
		{Scopes: []string{authz.ScopePluginJob}, User: "plugin-job:p/"},
	} {
		if c, ok := Parse(tok); ok {
			t.Errorf("parsed %+v from %+v", c, tok)
		}
	}
}

// NEW-89: the token says who started the job, so a plugin API can apply that
// user's own permissions on the job's app (autoscale needs app:scale:write,
// github app:github:write) instead of treating every app:jobs:run holder
// alike. The starter's permissions never become controller grants: the token
// still holds only plugin:job and is not an admin.
func TestMintForCarriesTheStarter(t *testing.T) {
	s, a := testSigner(t)
	app := &ct.App{ID: "app-1", Name: "shop"}
	plugin := &ct.App{ID: "plugin-1", Name: "scheduler"}
	starter := Starter{UserID: "u1", Permissions: []string{"app:jobs:run", "app:scale:write"}}
	raw, _, err := MintFor(s, app, plugin, "host-job-1", starter, 0)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := a.AuthorizeToken(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tok.HasClusterAdmin() || tok.UserID != "" || !authz.IsPluginJobCredential(tok) {
		t.Fatalf("token %+v", tok)
	}
	if len(tok.AppGrants) != 1 || len(tok.AppGrants[0].Permissions) != 1 || tok.AppGrants[0].Permissions[0] != authz.PermPluginJob {
		t.Fatalf("starter permissions leaked into the grants: %+v", tok.AppGrants)
	}
	c, ok := Parse(tok)
	if !ok || c.Starter.UserID != "u1" || c.Starter.Admin || strings.Join(c.Starter.Permissions, ",") != "app:jobs:run,app:scale:write" {
		t.Fatalf("claims %+v %v", c, ok)
	}

	raw, _, err = MintFor(s, app, plugin, "host-job-2", Starter{Admin: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	tok, err = a.AuthorizeToken(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tok.HasClusterAdmin() {
		t.Fatal("an admin's job token must not be a cluster admin")
	}
	c, ok = Parse(tok)
	if !ok || !c.Starter.Admin || c.Starter.UserID != "" {
		t.Fatalf("admin claims %+v %v", c, ok)
	}
}

// A permission that is not an app permission is dropped, so a starter value
// cannot smuggle in a scope such as cluster:admin.
func TestMintForDropsUnknownPermissions(t *testing.T) {
	s, a := testSigner(t)
	raw, _, err := MintFor(s, &ct.App{ID: "a"}, &ct.App{ID: "p"}, "j", Starter{Permissions: []string{"cluster:admin", "*", "app:deploy", "nope"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := a.AuthorizeToken(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tok.HasClusterAdmin() {
		t.Fatal("admin")
	}
	c, _ := Parse(tok)
	if strings.Join(c.Starter.Permissions, ",") != "app:deploy" {
		t.Fatalf("permissions %v", c.Starter.Permissions)
	}
}
