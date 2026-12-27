package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
)

func init() {
	Register("tenancy:check", runTenancyCheck, `
usage: flynn-host tenancy:check

List what crosses the border between two accounts.

The controller refuses these things now. An older one allowed them, or a
cluster admin made them, so look at each one before you change it. Flynn
changes none by itself. The check prints the command that clears a row:

  creator  The user who created the app does not administer its account.
           This is also so for somebody who has left an organization.
           Transfer the app to the account that should have it. When that is
           the account that has it now, transfer it to the same account: this
           confirms it, and the check no longer lists the app.
  name     The app has the name of a service of another account's app. Each
           can get requests that are for the other. Delete one, or rename it with
           POST /apps/<app> (the CLI has no command for it).
  route    A route of the app shows an app of another account. Remove it, or
           give it a service of its own app.
  port     The add-on has the instance port of another add-on. The two
           share one firewall port on the hosts. This can also be within one
           account. Make a backup, destroy the add-on and create it again: the
           new one gets a port of its own.

System apps are not listed. The process exits 1 when it lists something.
Routes that no app has are in flynn-host route:orphans, and apps that run a
release of another app in flynn-host cross-app:check.
`)
}

type tenancyCheckAPI interface {
	Get(path string, out interface{}) error
}

const tenancyLeftoversPath = "/cluster/tenancy-leftovers"

// tenancyRemedies say what to do about each kind, in the order of the output.
var tenancyRemedies = []struct{ kind, text string }{
	{ct.TenancyAppOfNoAdmin, "creator: OTHER created the app and does not administer ACCOUNT. Give the app to the\n  right account, or confirm the one it has:\n    flynn apps:transfer <app> <account>"},
	{ct.TenancySharedName, "name: APP has the name of a service of OTHER. Rename one of the two\n  (POST /apps/<app>), or delete it:\n    flynn -a <app> apps:destroy"},
	{ct.TenancyForeignRoute, "route: the route of APP shows OTHER. If nobody wants that, remove it:\n    flynn -a <app> route:remove <id>"},
	{ct.TenancySharedPort, "port: the add-on shares its instance port with OTHER. Make a backup, then replace it:\n    flynn -a <app> addons:destroy <addon>\n    flynn -a <app> addons:create <type>"},
}

func runTenancyCheck(_ *docopt.Args) error {
	api, err := hostV1()
	if err != nil {
		return err
	}
	return runTenancyCheckWith(os.Stdout, api)
}

func runTenancyCheckWith(w io.Writer, api tenancyCheckAPI) error {
	var rows []*ct.TenancyLeftover
	if err := api.Get(tenancyLeftoversPath, &rows); err != nil {
		return fmt.Errorf("list what crosses accounts: %w", err)
	}
	if len(rows) == 0 {
		fmt.Fprintln(w, "Nothing crosses the border between two accounts.")
		return nil
	}
	or := func(s, empty string) string {
		if s == "" {
			return empty
		}
		return s
	}
	kinds := map[string]bool{}
	tw := tabwriter.NewWriter(w, 2, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tAPP\tACCOUNT\tWHAT\tOTHER\tOTHER ACCOUNT")
	for _, r := range rows {
		kinds[r.Kind] = true
		otherAccount := or(r.OtherAccount, "none")
		if r.Kind == ct.TenancyAppOfNoAdmin {
			otherAccount = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Kind, r.App, or(r.Account, "none"), or(r.Subject, "-"), or(r.Other, "-"), otherAccount)
	}
	tw.Flush()
	for _, remedy := range tenancyRemedies {
		if kinds[remedy.kind] {
			fmt.Fprintf(w, "\n%s\n", remedy.text)
		}
	}
	return ErrAlreadyLogged{Err: errors.New("something crosses accounts")}
}
