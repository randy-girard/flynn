package main

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/randy-girard/flynn/controller/access"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/tenancy"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

// prepareNewApp checks and fills in the owner and the creator of app.
// ownerIsUser is true when the owner is a user that must still be there when
// the app is written: any that a user token names, and any that is there now.
// Only an operator may name a user that this cluster never had.
func (c *controllerAPI) prepareNewApp(ctx context.Context, app *ct.App) (ownerIsUser bool, err error) {
	if c == nil || app == nil {
		return false, nil
	}
	tok := authz.TokenFromContext(ctx)
	// Only the cluster key and cluster admins (bootstrap, plugins, operator
	// imports) may create an app for another account or name its creator
	// (CORE-30).
	operator := tok == nil || tok.ClusterKey || tok.HasClusterAdmin()
	if !operator {
		app.CreatedBy = tok.UserID
		if err := c.pluginServiceError(ctx, "app name", app.Name); err != nil {
			return false, err
		}
	}
	if tok != nil && tok.UserID != "" && app.CreatedBy == "" {
		app.CreatedBy = tok.UserID
	}
	app.CreatedBy = strings.TrimPrefix(strings.TrimSpace(app.CreatedBy), "user:")
	if app.CreatedBy != "" && !validUserUUID(app.CreatedBy) {
		// Dashboard user ids are random base64. Putting them in created_by
		// makes Postgres reject the UUID and httphelper maps that to 500
		// "no rows in result set".
		app.CreatedBy = ""
	}
	if c.tenancy == nil {
		return false, nil
	}
	if app.CreatedBy != "" {
		if _, err := c.tenancy.GetUser(app.CreatedBy); err != nil {
			if err == data.ErrNotFound && authz.UserBound(tok) && app.CreatedBy == tok.UserID {
				return false, userDeletedError()
			}
			app.CreatedBy = ""
		}
	}
	if app.OwnerAccount == "" && tok != nil && !tok.ClusterKey && tok.UserID != "" {
		app.OwnerAccount = "user:" + tok.UserID
	}
	app.OwnerAccount = canonicalAccount(app.OwnerAccount)
	if app.OwnerAccount == "" {
		return false, nil
	}
	if !operator && app.OwnerAccount != "user:"+tok.UserID && !c.canCreateAppIn(ctx, app.OwnerAccount) {
		return false, httphelper.JSONError{
			Code:    httphelper.ForbiddenErrorCode,
			Message: "you can create apps only in your own account or an account you administer",
		}
	}
	if err := c.rejectIfSuspended(app.OwnerAccount); err != nil {
		return false, err
	}
	if ownerIsUser, err = c.ownerIsUser(app, operator); err != nil {
		return false, err
	}
	usage, err := c.tenancy.Usage(app.OwnerAccount)
	if err != nil {
		return false, err
	}
	return ownerIsUser, c.quotaAllows(app.OwnerAccount, usage.Apps+1, 0, 0, 0, 0)
}

func (c *controllerAPI) ownerIsUser(app *ct.App, operator bool) (bool, error) {
	id, ok := splitUserAccount(app.OwnerAccount)
	if !ok || !validUserUUID(id) {
		return false, nil
	}
	if !operator {
		return true, nil
	}
	_, err := c.tenancy.GetUser(id)
	if err == data.ErrNotFound {
		return false, nil
	}
	return err == nil, err
}

func userDeletedError() error {
	return httphelper.JSONError{Code: httphelper.UnauthorizedErrorCode, Message: errUserDeleted.Error()}
}

// orUserDeleted is err, or the 401 of a deleted user when the write failed
// because the caller was deleted after their token was checked.
func (c *controllerAPI) orUserDeleted(ctx context.Context, err error) error {
	tok := authz.TokenFromContext(ctx)
	if err == nil || c == nil || c.tenancy == nil || !authz.UserBound(tok) || !validUserUUID(tok.UserID) {
		return err
	}
	if _, uerr := c.tenancy.GetUser(tok.UserID); uerr == data.ErrNotFound {
		return userDeletedError()
	}
	return err
}

// canCreateAppIn reports whether the caller may put a new app in account: an
// org owner or admin, or an admin collaborator on the account. Org members
// and billing roles may not.
func (c *controllerAPI) canCreateAppIn(ctx context.Context, account string) bool {
	res := c.accessForAccount(ctx, account)
	return res.ImplicitOwner || res.OrgManager ||
		access.Has(res.Permissions, access.PermAppAdmin) || access.Has(res.Permissions, access.PermOrgAppsCreate)
}

// listVisibleApps is GET /apps: the apps the caller may see, as appVisible
// says for a user token. SQL picks them, so a tenant's list does not read the
// apps of the others. Without a count it is all of them.
func (c *controllerAPI) listVisibleApps(ctx context.Context, includeAll bool, page *listPage) ([]*ct.App, error) {
	tok := authz.TokenFromContext(ctx)
	vis := data.AppVisibility{PlatformNames: authz.PlatformAppNames()}
	switch {
	case tok == nil:
		// No middleware, no filter.
	case tok.HasClusterAdmin():
		vis.DropInternal = !includeAll
	case authz.HasAccountQuota(tok), authz.HasACMEIssue(tok):
		vis.DropInternal = true
	default:
		// Never the operator catalog, even with ?all=1.
		vis.DropInternal = true
		vis.UserScope = true
		vis.Owner = "user:" + tok.UserID
		vis.GrantKeys = visibleGrantKeys(tok)
	}
	if !page.paged() {
		return c.appRepo.ListVisible(vis)
	}
	return c.appRepo.ListVisiblePage(vis, page.Before, page.BeforeID, page.Count)
}

func visibleGrantKeys(tok *authorizer.Token) []string {
	keys := []string{}
	if tok == nil {
		return keys
	}
	for _, g := range tok.AppGrants {
		if !authz.HasAppPermission(g.Permissions, "") {
			continue
		}
		id := strings.TrimSpace(g.AppID)
		if id != "" {
			keys = append(keys, id)
		}
	}
	return keys
}

// catalogInternalApp is true for bootstrap/platform apps that cluster-admin
// GET /apps hides. Only plugins Flynn has already installed stay listed:
// flynn-host plugin:install sets flynn-plugin=true on that app. Known catalog
// names with no such app do not appear. Remaining system apps still need
// ?all=true / ?system=true.
func catalogInternalApp(app *ct.App) bool {
	if app == nil {
		return false
	}
	if app.Plugin() {
		return false
	}
	return app.System() || authz.IsPlatformAppName(app.Name)
}

func wantCatalogAll(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	q := req.URL.Query()
	return truthyQuery(q.Get("all")) || truthyQuery(q.Get("system"))
}

func truthyQuery(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func appVisible(tok *authorizer.Token, app *ct.App) bool {
	if tok == nil || app == nil {
		return false
	}
	if catalogInternalApp(app) {
		return false
	}
	if tok.UserID != "" && app.OwnerAccount == "user:"+tok.UserID {
		return true
	}
	return authz.HasAppPermission(authz.GrantFor(tok, app.ID), "")
}

// errAccountSuspended is the answer to new work for a suspended account.
var errAccountSuspended = ct.ValidationError{Message: "account is suspended"}

// rejectAppIfSuspended is rejectIfSuspended for the owner of app. The platform
// itself is never suspended.
func (c *controllerAPI) rejectAppIfSuspended(app *ct.App) error {
	if app == nil || app.System() {
		return nil
	}
	return c.rejectIfSuspended(app.OwnerAccount)
}

func (c *controllerAPI) rejectIfSuspended(account string) error {
	if c == nil || c.tenancy == nil || account == "" {
		return nil
	}
	suspended, err := c.tenancy.AccountSuspended(account)
	if err != nil {
		return err
	}
	if suspended {
		return errAccountSuspended
	}
	if id, ok := splitUserAccount(account); ok {
		u, err := c.tenancy.GetUser(id)
		if err == data.ErrNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if u.Suspended || u.Disabled {
			return errAccountSuspended
		}
	}
	return nil
}

func splitUserAccount(account string) (string, bool) {
	const prefix = "user:"
	if len(account) > len(prefix) && account[:len(prefix)] == prefix {
		return account[len(prefix):], true
	}
	return "", false
}

// canonicalAccount is account as it is stored and compared: a user id is in lower case, as
// Postgres returns it. The id of an org is a name that another service gives.
func canonicalAccount(account string) string {
	account = strings.TrimSpace(account)
	if id, ok := splitUserAccount(account); ok && validUserUUID(id) {
		return "user:" + strings.ToLower(strings.TrimSpace(id))
	}
	return account
}

func validUserUUID(id string) bool {
	id = strings.TrimSpace(id)
	if len(id) != 36 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' {
				continue
			}
			return false
		}
	}
	return true
}

func (c *controllerAPI) quotaAllows(account string, apps, procs, memoryMB, resources, collaborators int) error {
	if c == nil || c.tenancy == nil || account == "" {
		return nil
	}
	limits, err := c.accountLimits(account)
	if err != nil {
		return err
	}
	return limitsAllow(limits, apps, procs, memoryMB, resources, collaborators)
}

func (c *controllerAPI) accountLimits(account string) (tenancy.Limits, error) {
	settings, err := c.tenancy.GetSettings()
	if err != nil {
		return tenancy.Limits{}, err
	}
	stored, err := c.tenancy.GetQuota(account)
	if err != nil && err != data.ErrNotFound {
		return tenancy.Limits{}, err
	}
	var explicit *tenancy.Limits
	if stored != nil {
		explicit = quotaLimits(stored)
	}
	return tenancy.EffectiveLimits(settings.Mode, explicit)
}

// limitsAllow is quotaAllows without the database.
func limitsAllow(limits tenancy.Limits, apps, procs, memoryMB, resources, collaborators int) error {
	checks := []struct {
		name  string
		limit *int
		used  int
	}{
		{"max_apps", limits.MaxApps, apps},
		{"max_processes", limits.MaxProcesses, procs},
		{"max_memory_mb", limits.MaxMemoryMB, memoryMB},
		{"max_resources", limits.MaxResources, resources},
		{"max_collaborators", limits.MaxCollaborators, collaborators},
	}
	for _, check := range checks {
		if check.name == "max_memory_mb" {
			if err := memoryAllows(check.limit, int64(check.used)); err != nil {
				return err
			}
			continue
		}
		if check.used == 0 {
			continue
		}
		if tenancy.Exceeds(check.limit, check.used) {
			return ct.ValidationError{Field: check.name, Message: ct.AccountQuotaExceeded}
		}
	}
	return nil
}

func (c *controllerAPI) hostedTenantSafe(ctx context.Context, p *ct.Provider) error {
	if p == nil || p.TenantSafe {
		return nil
	}
	restricted, err := c.hostedTenantRestricted(ctx)
	if err != nil || !restricted {
		return err
	}
	return ct.ValidationError{Field: "provider", Message: "provider is not tenant_safe; hosted tenants cannot provision it"}
}

func (c *controllerAPI) requireAppManage(ctx context.Context, w http.ResponseWriter, app *ct.App) bool {
	res := c.accessFor(ctx, app)
	if access.Has(res.Permissions, access.PermAppWrite) || access.Has(res.Permissions, access.PermAppAdmin) {
		return true
	}
	tok := authz.TokenFromContext(ctx)
	if tok != nil && (tok.ClusterKey || tok.HasClusterAdmin()) {
		return true
	}
	// Keep explicit grant tokens working before membership rows exist.
	if tok != nil && (authz.HasAppPermission(grantPerms(tok, app), authz.PermAppWrite) || authz.HasAppPermission(grantPerms(tok, app), authz.PermAppAdmin)) {
		return true
	}
	httphelper.ForbiddenAppGrant(w, "admin or manage on the app is required")
	return false
}

func grantPerms(tok *authorizer.Token, app *ct.App) []string {
	if tok == nil || app == nil {
		return nil
	}
	return authz.GrantFor(tok, app.ID)
}

func (c *controllerAPI) checkHostname(ctx context.Context, app *ct.App, hostname string) error {
	if c == nil || c.tenancy == nil || app == nil || hostname == "" {
		return nil
	}
	settings, err := c.tenancy.GetSettings()
	if err != nil {
		return err
	}
	domain := ""
	if c.appRepo != nil {
		domain = c.appRepo.DefaultDomain()
	}
	if settings.Mode != tenancy.ModeHosted {
		return nil
	}
	var rows []*ct.DomainVerification
	if app.OwnerAccount != "" {
		rows, err = c.tenancy.VerifiedDomains(app.OwnerAccount)
		if err != nil {
			return err
		}
	}
	// Trust a verification only while its last TXT check is recent
	// (CORE-56). Stale ones are looked up again below, only when no fresh
	// one already allows the name.
	var fresh []string
	var stale []*ct.DomainVerification
	for _, d := range rows {
		if domainStale(d) {
			stale = append(stale, d)
		} else {
			fresh = append(fresh, d.Hostname)
		}
	}
	allowErr := tenancy.HostnameAllowed(settings.Mode, hostname, app.Name, domain, fresh)
	if allowErr == nil {
		return nil
	}
	for _, d := range stale {
		if tenancy.HostnameAllowed(settings.Mode, hostname, app.Name, domain, []string{d.Hostname}) != nil {
			continue
		}
		ok, err := c.recheckDomain(ctx, d)
		if err != nil {
			return ct.ValidationError{Field: "domain", Message: fmt.Sprintf(
				"could not re-check the TXT record for %s (%s); try again or run flynn domain:check %s", d.Hostname, tenancy.TXTName(d.Hostname), d.Hostname)}
		}
		if ok {
			return nil
		}
		allowErr = fmt.Errorf("%s (the TXT record at %s is no longer published; publish it and run flynn domain:check %s)",
			allowErr.Error(), tenancy.TXTName(d.Hostname), d.Hostname)
	}
	return ct.ValidationError{Field: "domain", Message: allowErr.Error()}
}

func existingProcesses(c *controllerAPI, appID, releaseID string) map[string]int {
	if c == nil || c.formationRepo == nil {
		return nil
	}
	f, err := c.formationRepo.Get(appID, releaseID)
	if err != nil || f == nil {
		return nil
	}
	return f.Processes
}

func (c *controllerAPI) routeListScope(ctx context.Context) data.RouteListScope {
	tok := authz.TokenFromContext(ctx)
	if tok == nil || tok.ClusterKey || tok.HasClusterAdmin() || c == nil || c.appRepo == nil {
		return data.RouteListScope{PlatformNames: []string{}, GrantKeys: []string{}}
	}
	if authz.HasACMEIssue(tok) {
		// The letsencrypt plugin lists the same apps as its GET /apps:
		// every owner, catalog-internal apps hidden.
		return data.RouteListScope{
			UserScope:     true,
			AnyOwner:      true,
			GrantKeys:     []string{},
			PlatformNames: authz.PlatformAppNames(),
		}
	}
	return data.RouteListScope{
		UserScope:     true,
		Owner:         "user:" + tok.UserID,
		GrantKeys:     visibleGrantKeys(tok),
		PlatformNames: authz.PlatformAppNames(),
	}
}

func (c *controllerAPI) enforceScale(ctx context.Context, app *ct.App, release *ct.Release, oldCounts, newCounts map[string]int, newTags map[string]map[string]string, applyTags bool) error {
	if !scaleQuotaApplies(c, app) {
		return nil
	}
	// ScaleIncreases gates suspension only. A shrink of the merged process
	// or memory total skips the quota check so a scale-down can succeed
	// while the account is already over the limit. The same counts, and
	// any growth, still go through quotaAllows.
	if tenancy.ScaleIncreases(oldCounts, newCounts) {
		if err := c.rejectIfSuspended(app.OwnerAccount); err != nil {
			return err
		}
	}
	forms, err := c.accountFormations(app.OwnerAccount)
	if err != nil {
		return err
	}
	scaled, err := c.scaledFormations(forms, app, release, newCounts, newTags, applyTags)
	if err != nil {
		return err
	}
	moves, err := c.tenancy.OpenDeployments(app.OwnerAccount)
	if err != nil {
		return err
	}
	// Only the steps of a deployment itself get its room. With it, a user could scale the old release
	// up again, and both would go on running after the deployment.
	all := moves
	step := isClusterKey(ctx) && partOfDeployment(moves, app.ID, release.ID)
	if step {
		moves = asStep(moves, app.ID)
	} else {
		moves = withoutApp(moves, app.ID)
	}
	cur, err := c.formationsUse(app.OwnerAccount, forms, moves)
	if err != nil {
		return err
	}
	next, err := c.formationsUse(app.OwnerAccount, scaled, moves)
	if err != nil {
		return err
	}
	if step && next.within(cur) {
		return nil
	}
	// Running one-offs hold processes and memory too. They are the same
	// before and after the scale, so they never turn a shrink into growth.
	oneOffProcs, oneOffMem, err := c.oneOffUsage(app.OwnerAccount)
	if err != nil {
		return err
	}
	oneOffs := accountUse{procs: oneOffProcs, memMB: oneOffMem}
	if cur, err = cur.plus(oneOffs); err != nil {
		return err
	}
	if next, err = next.plus(oneOffs); err != nil {
		return err
	}
	// A shrink is allowed while the account is already over the limit so
	// autoscale can step down. The same counts, and any growth that exceeds
	// the limit, still go through quotaAllows.
	if scaleTotalsShrink(cur.procs, next.procs, cur.memMB, next.memMB) {
		return nil
	}
	if len(moves) < len(all) {
		// The deployment still brings its counts to one of its releases, also when they were scaled
		// down meanwhile. The new one can need more.
		held, err := c.formationsUse(app.OwnerAccount, scaled, all)
		if err != nil {
			return err
		}
		if held, err = held.plus(oneOffs); err != nil {
			return err
		}
		next = accountUse{max(next.procs, held.procs), max(next.memMB, held.memMB)}
	}
	return c.useAllowed(app.OwnerAccount, next)
}
