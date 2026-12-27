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
//
// ReleaseRepo.Add looks for the more specific app when it creates the release, under
// a lock. Whoever takes a release that exists asks existingReleaseServiceError.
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
	}
	return nil
}

// existingReleaseServiceError is releaseServiceError for a release that exists. A
// more specific app can be newer than the release.
func (c *controllerAPI) existingReleaseServiceError(ctx context.Context, app *ct.App, release *ct.Release) error {
	if err := c.releaseServiceError(ctx, app, release); err != nil || app.System() {
		return err
	}
	names := release.ServiceNames()
	owners, err := c.appRepo.ServiceOwners(names...)
	if err != nil {
		return err
	}
	for _, name := range names {
		if owner := owners[name]; owner != nil && owner.ID != app.ID {
			return ct.ValidationError{Field: "processes", Message: fmt.Sprintf("service %q belongs to another app", name)}
		}
	}
	return nil
}
