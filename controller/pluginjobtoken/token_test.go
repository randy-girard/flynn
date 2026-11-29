package pluginjobtoken

import (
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
