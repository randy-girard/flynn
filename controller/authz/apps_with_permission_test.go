package authz

import (
	"slices"
	"testing"

	"github.com/randy-girard/flynn/controller/authorizer"
)

func TestAppsWithPermission(t *testing.T) {
	tok := &authorizer.Token{AppGrants: []authorizer.AppGrant{
		{AppID: "logs", Permissions: []string{PermAppLogsRead}},
		{AppID: "reader", Permissions: []string{PermAppRead}},
		{AppID: "", Permissions: []string{PermAppAdmin}},
		{AppID: "two", Permissions: []string{PermAppResourcesWrite}},
		{AppID: "none"},
		{AppID: "two", Permissions: []string{PermAppLogsRead}},
	}}
	if got, want := AppsWithPermission(tok, PermAppResourcesRead), []string{"reader", "two"}; !slices.Equal(got, want) {
		t.Errorf("apps %q, want %q", got, want)
	}
	for _, g := range tok.AppGrants {
		if one := HasAppPermission(GrantFor(tok, g.AppID), PermAppResourcesRead); one != slices.Contains(AppsWithPermission(tok, PermAppResourcesRead), g.AppID) {
			t.Errorf("%q: GrantFor says %v", g.AppID, one)
		}
	}
	if got := AppsWithPermission(nil, PermAppRead); got != nil {
		t.Errorf("no token: %q", got)
	}
}
