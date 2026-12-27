package dashblock

import (
	"encoding/json"
	"fmt"
	"go/build"
	"strings"
	"testing"
)

func foo() (*Resource, Names) {
	return &Resource{
		Noun: "queue", Description: "Queues for this app.",
		Env:      Env{Instance: []string{"FLYNN_FOO", "FLYNN_FOO_OLD"}, Client: []string{"FLYNN_FOO_CERT", "FLYNN_FOO_OLD_CERT", "FLYNN_FOOMQ_X"}},
		Commands: Commands{Connect: "foo shell {instance}"},
	}, Names{Name: "foo", Type: "foo", Provider: "foo", Aliases: []string{"foomq"}, Prefix: "FLYNN_FOOMQ_", Conventional: "FOO_URL"}
}

// The bad values of the block itself are in TestManifestDashboardResourceIsChecked
// of pkg/plugin. This is about the names: the dashboard gives other ones than the
// install, because it has put the type, the provider and the aliases in one list.
func TestCheckOfTheNames(t *testing.T) {
	aliases := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("a%d", i)
		}
		return out
	}
	for _, tc := range []struct {
		change func(*Names)
		want   string
	}{
		{func(n *Names) {}, ""},
		{func(n *Names) { n.Type, n.Provider, n.Title = "", "", "Foo" }, ""},
		{func(n *Names) { n.Name = "" }, "name is required"},
		{func(n *Names) { n.Name = "Foo" }, "name must be lower-case"},
		{func(n *Names) { n.Type = "a b" }, "addon.type must be"},
		{func(n *Names) { n.Provider = "a_b" }, "addon.provider must be"},
		{func(n *Names) { n.Aliases = []string{"ok", ""} }, "addon.aliases is required"},
		{func(n *Names) { n.Title = "Foo\u202egnp" }, "dashboard.card.title must be one line"},
		{func(n *Names) { n.Title = " \u00a0" }, "dashboard.card.title must be one line"},
		{func(n *Names) { n.Title = "\u3164" }, "dashboard.card.title must be one line"},
		{func(n *Names) { n.Title = "\u2800\u115f\u1160\uffa0\u034f\ufe0f" }, "dashboard.card.title must be one line"},
		{func(n *Names) { n.Title = "\u5217" }, ""},
		{func(n *Names) { n.Title = " 1" }, ""},
		{func(n *Names) { n.Title = "\U0001F418" }, ""},
		{func(n *Names) { n.Prefix = "" }, "addon.env.prefix is required"},
		{func(n *Names) { n.Prefix = "FOO_" }, "addon.env.prefix must be"},
		{func(n *Names) { n.Conventional = "" }, "addon.env.conventional is required"},
		{func(n *Names) { n.Conventional = "FOO" }, "addon.env.conventional must be"},
		{func(n *Names) { n.Aliases = aliases(62) }, ""},
		{func(n *Names) { n.Aliases = aliases(63) }, "more than 64 entries"},
		{func(n *Names) { n.Type, n.Aliases = "", aliases(63) }, ""},
		{func(n *Names) { n.Type, n.Provider, n.Aliases = "", "", aliases(64) }, ""},
		{func(n *Names) { n.Type, n.Provider, n.Aliases = "", "", aliases(65) }, "more than 64 entries"},
	} {
		r, n := foo()
		tc.change(&n)
		err := r.Check(n)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%+v: %v, want %q", n, err, tc.want)
		}
	}
	r, n := foo()
	r.Env.Client = append(r.Env.Client, "FLYNN_BAR_X")
	if err := r.Check(n); err == nil || !strings.Contains(err.Error(), "start with FLYNN_FOOMQ_ or FLYNN_FOO_ or FLYNN_FOO_OLD_") {
		t.Errorf("client: %v", err)
	}
}

// The web pages load again when the text of an engine changes, and they have the
// six older engines as text. So the order of the fields is part of the format.
func TestTheOrderOfTheFields(t *testing.T) {
	on := []string{"X"}
	raw, err := json.Marshal(Resource{
		Noun: "n", Description: "d", Sizes: "s", Env: Env{on, "d", "u", "h", on, "l", on}, Commands: Commands{"c", "d", "r", "b"},
		Sections: on, CreateDatabases: true, UserRoles: []UserRole{{"n", "d"}}, AttachExisting: true, Backup: &Backup{true, "f", "n"},
		Scale: &Scale{"f", "n", "p", "c"}, SlowQueries: &SlowQueries{"t", "e", "s", "o"},
		Metrics: &Metrics{"e", on, "a", []AlertMetric{{"k", "l", "u", "d"}}},
	})
	const want = `{"noun":"n","description":"d","sizes":"s",` +
		`"env":{"instance":["X"],"database":"d","user":"u","host":"h","client":["X"],"legacy_prefix":"l","overview":["X"]},` +
		`"commands":{"connect":"c","dump":"d","restore":"r","backups":"b"},"sections":["X"],"create_databases":true,` +
		`"user_roles":[{"name":"n","description":"d"}],"attach_existing":true,"backup":{"scheduled":true,"file":"f","note":"n"},` +
		`"scale":{"field":"f","noun":"n","path":"p","count_key":"c"},"slow_queries":{"title":"t","empty":"e","source":"s","otherwise":"o"},` +
		`"metrics":{"empty":"e","overview":["X"],"alert":"a","alerts":[{"key":"k","label":"l","unit":"u","description":"d"}]}}`
	if err != nil || string(raw) != want {
		t.Fatalf("%v\n%s\nwant\n%s", err, raw, want)
	}
}

// The dashboard uses this package. It must not get the controller client with it.
func TestTheStandardLibraryIsEnough(t *testing.T) {
	p, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range p.Imports {
		if strings.Contains(path, ".") {
			t.Errorf("imports %s", path)
		}
	}
}
