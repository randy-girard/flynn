package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

type fakeLeftoverAPI struct {
	rows []*ct.TenancyLeftover
	err  error
	path string
}

func (f *fakeLeftoverAPI) Get(path string, out interface{}) error {
	f.path = path
	if f.err == nil {
		*(out.(*[]*ct.TenancyLeftover)) = f.rows
	}
	return f.err
}

func TestTenancyCheckListsWhatCrossesAccounts(t *testing.T) {
	if commands["tenancy:check"] == nil {
		t.Fatal("missing tenancy:check")
	}
	if name, _, _ := ResolveCommand("tenancy", []string{"check"}); name != "tenancy:check" {
		t.Fatalf("got %q", name)
	}
	rows := []*ct.TenancyLeftover{
		{Kind: ct.TenancyAppOfNoAdmin, App: "shop", Account: "ada", Other: "bob"},
		{Kind: ct.TenancySharedName, App: "shop-web", Account: "", Subject: "shop-web", Other: "shop", OtherAccount: "ada"},
		{Kind: ct.TenancyForeignRoute, App: "blog", Account: "bob", Subject: "http/r1 to shop-web", Other: "shop", OtherAccount: "ada"},
		{Kind: ct.TenancySharedPort, App: "", Account: "bob", Subject: "redis-harbor-48291 port 3001", Other: "redis-fjord-1", OtherAccount: "ada"},
	}
	want := map[string][]string{
		ct.TenancyAppOfNoAdmin: {"shop", "ada", "bob", "flynn apps:transfer <app> <account>"},
		ct.TenancySharedName:   {"shop-web", "none", "ada", "flynn -a <app> apps:destroy"},
		ct.TenancyForeignRoute: {"blog", "http/r1 to shop-web", "flynn -a <app> route:remove <id>"},
		ct.TenancySharedPort:   {"redis-harbor-48291 port 3001", "redis-fjord-1", "flynn -a <app> addons:destroy <addon>"},
	}
	for i, row := range rows {
		api := &fakeLeftoverAPI{rows: rows[i : i+1]}
		var out bytes.Buffer
		if err := runTenancyCheckWith(&out, api); !errors.As(err, &ErrAlreadyLogged{}) {
			t.Fatalf("%s: got %v", row.Kind, err)
		}
		if api.path != "/cluster/tenancy-leftovers" {
			t.Fatalf("path %q", api.path)
		}
		for kind, texts := range want {
			remedy := texts[len(texts)-1]
			if got := strings.Contains(out.String(), remedy); got != (kind == row.Kind) {
				t.Errorf("%s: remedy %q: %v in\n%s", row.Kind, remedy, got, out.String())
			}
		}
		for _, text := range want[row.Kind] {
			if !strings.Contains(out.String(), text) {
				t.Errorf("%s: missing %q in\n%s", row.Kind, text, out.String())
			}
		}
	}

	// A kind that a newer controller knows is shown too.
	var out bytes.Buffer
	if err := runTenancyCheckWith(&out, &fakeLeftoverAPI{rows: []*ct.TenancyLeftover{{Kind: "new", App: "shop"}}}); err == nil || !strings.Contains(out.String(), "new") || !strings.Contains(out.String(), "shop") {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	out.Reset()
	if err := runTenancyCheckWith(&out, &fakeLeftoverAPI{}); err != nil || !strings.Contains(out.String(), "Nothing crosses") {
		t.Fatalf("%v: %s", err, out.String())
	}
	if err := runTenancyCheckWith(&out, &fakeLeftoverAPI{err: errors.New("down")}); err == nil || !strings.Contains(err.Error(), "down") {
		t.Fatalf("got %v", err)
	}
}
