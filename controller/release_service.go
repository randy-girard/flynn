package main

import (
	"fmt"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"golang.org/x/net/context"
)

// releaseServiceError rejects a release for a non-system app that declares
// a discoverd service the app does not own (CORE-17 / EDGE-01). Allowed
// names are "<app>" and "<app>-*", except platform services and names a
// more specific existing app owns ("shop" may not declare "shop-admin-web"
// when an app "shop-admin" exists). System and plugin apps keep their names.
// The rule applies to every caller: flynn-host enforces the same prefix rule
// and cannot tell an admin-minted release from a tenant one. A service of an
// installed plugin is refused for everyone but a cluster admin, also to an
// app that had the name first.
func (c *controllerAPI) releaseServiceError(ctx context.Context, app *ct.App, release *ct.Release) error {
	if app == nil || release == nil || app.System() {
		return nil
	}
	names := release.ServiceNames()
	if err := c.pluginServiceError(ctx, "service", names...); err != nil {
		return err
	}
	for _, name := range names {
		if err := netpolicy.UserServiceError(app.Name, name); err != nil {
			return ct.ValidationError{Field: "processes", Message: err.Error()}
		}
		owner, err := c.lookupServiceOwnerApp(name)
		if err != nil {
			return err
		}
		if owner != nil && owner.ID != app.ID {
			return ct.ValidationError{Field: "processes", Message: fmt.Sprintf("service %q belongs to another app", name)}
		}
	}
	return nil
}
