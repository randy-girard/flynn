package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/randy-girard/flynn/controller/access"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/data"
	"github.com/randy-girard/flynn/controller/tenancy"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"golang.org/x/net/context"
)

func (c *controllerAPI) SuspendAccount(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	account := accountParam(ctx)
	if err := c.tenancy.SetAccountSuspended(account, true); err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.setAccountUserSuspended(account, true); err != nil {
		respondWithError(w, err)
		return
	}
	// The account is marked suspended before its apps are scaled down, so
	// a failed scale still blocks logins and new work. The error is
	// returned so the caller (billing) retries instead of believing the
	// tenant is stopped; a retry is safe.
	scaleErr := c.scaleAccountToZero(account)
	audit := map[string]string{"intent": "scale_to_zero"}
	if scaleErr != nil {
		audit["scale_failed"] = "true"
	}
	_ = c.tenancy.Audit(c.actor(ctx), "account.suspend", account, "", audit)
	if scaleErr != nil {
		respondWithError(w, scaleErr)
		return
	}
	w.WriteHeader(200)
}

func (c *controllerAPI) UnsuspendAccount(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	account := accountParam(ctx)
	if err := c.tenancy.SetAccountSuspended(account, false); err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.setAccountUserSuspended(account, false); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "account.unsuspend", account, "", map[string]string{
		"intent": "restore_logins_only",
	})
	w.WriteHeader(200)
}

// setAccountUserSuspended mirrors the suspension onto the user row when the
// account is a user's own ("user:<id>"). An account with no user row (an
// org, or a user that was never created) has nothing to update.
func (c *controllerAPI) setAccountUserSuspended(account string, suspended bool) error {
	id, ok := strings.CutPrefix(account, "user:")
	if !ok {
		return nil
	}
	u, err := c.tenancy.GetUser(id)
	if err == data.ErrNotFound {
		return nil
	} else if err != nil {
		return err
	}
	u.Suspended = suspended
	return c.tenancy.UpdateUser(u)
}

// scaleAccountToZero asks for every process of every formation of the
// account's own (non-system) apps to scale to zero, and stops their one-off
// jobs and builds. It tries every one and returns the failures joined, so one
// bad app does not leave the others running and the caller still learns that
// the account is not fully stopped.
func (c *controllerAPI) scaleAccountToZero(account string) error {
	apps, err := c.appRepo.ListByOwner(account)
	if err != nil {
		return fmt.Errorf("list apps of %s: %w", account, err)
	}
	var errs []error
	for _, app := range apps {
		if app.System() {
			continue
		}
		forms, err := c.formationRepo.List(app.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("list formations of app %s: %w", app.Name, err))
			continue
		}
		for _, f := range forms {
			relRaw, err := c.releaseRepo.Get(f.ReleaseID)
			if err == data.ErrNotFound {
				continue
			} else if err != nil {
				errs = append(errs, fmt.Errorf("get release %s of app %s: %w", f.ReleaseID, app.Name, err))
				continue
			}
			rel, _ := relRaw.(*ct.Release)
			if rel == nil {
				continue
			}
			zeros := map[string]int{}
			for name := range rel.Processes {
				zeros[name] = 0
			}
			if len(zeros) == 0 {
				continue
			}
			req := newScaleRequest(&ct.Formation{AppID: app.ID, ReleaseID: f.ReleaseID, Processes: zeros}, rel)
			if _, err := c.formationRepo.AddScaleRequest(req, false); err != nil {
				errs = append(errs, fmt.Errorf("scale app %s to zero: %w", app.Name, err))
			}
		}
	}
	// Last, because a job may need its whole stop timeout.
	err = c.stopOneOffs(apps)
	if len(errs) == 0 {
		return err
	}
	return errors.Join(append(errs, err)...)
}

func (c *controllerAPI) GetQuota(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	account := accountParam(ctx)
	settings, err := c.tenancy.GetSettings()
	if err != nil {
		respondWithError(w, err)
		return
	}
	stored, err := c.tenancy.GetQuota(account)
	if err != nil && err != data.ErrNotFound {
		respondWithError(w, err)
		return
	}
	var explicit *tenancy.Limits
	source := "unlimited"
	if stored != nil {
		explicit = quotaLimits(stored)
		source = "explicit"
	} else if settings.Mode == tenancy.ModeHosted {
		source = "hosted_default"
	}
	limits, err := tenancy.EffectiveLimits(settings.Mode, explicit)
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, ct.AccountQuota{
		Account:          account,
		MaxApps:          limits.MaxApps,
		MaxProcesses:     limits.MaxProcesses,
		MaxMemoryMB:      limits.MaxMemoryMB,
		MaxResources:     limits.MaxResources,
		MaxCollaborators: limits.MaxCollaborators,
		Source:           source,
	})
}

func (c *controllerAPI) PutQuota(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	account := accountParam(ctx)
	var body ct.AccountQuota
	if err := httphelper.DecodeJSON(req, &body); err != nil {
		respondWithError(w, err)
		return
	}
	body.Account = account
	if _, err := tenancy.EffectiveLimits(tenancy.ModeSelfHosted, quotaLimits(&body)); err != nil {
		httphelper.ValidationError(w, "quota", err.Error())
		return
	}
	if err := c.tenancy.SetQuota(&body); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "quota.set", account, "", body)
	c.GetQuota(ctx, w, req)
}

func quotaLimits(q *ct.AccountQuota) *tenancy.Limits {
	if q == nil {
		return nil
	}
	return &tenancy.Limits{
		MaxApps: q.MaxApps, MaxProcesses: q.MaxProcesses, MaxMemoryMB: q.MaxMemoryMB,
		MaxResources: q.MaxResources, MaxCollaborators: q.MaxCollaborators,
	}
}

func (c *controllerAPI) CreateHandle(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var body ct.Handle
	if err := httphelper.DecodeJSON(req, &body); err != nil {
		respondWithError(w, err)
		return
	}
	body.Handle = strings.TrimSpace(strings.ToLower(body.Handle))
	if err := tenancy.ValidateHandle(body.Handle); err != nil {
		httphelper.ValidationError(w, "handle", err.Error())
		return
	}
	switch body.Kind {
	case "user", "org", "enterprise_account":
	default:
		httphelper.ValidationError(w, "kind", "must be user, org, or enterprise_account")
		return
	}
	if body.Account == "" {
		httphelper.ValidationError(w, "account", "is required")
		return
	}
	if err := c.tenancy.ReserveHandle(&body); err != nil {
		if err == data.ErrConflict {
			httphelper.ConflictError(w, "handle is already taken")
			return
		}
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, body)
}

func (c *controllerAPI) DeleteHandle(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	if err := c.tenancy.DeleteHandle(params.ByName("handles_id")); err != nil {
		respondWithError(w, err)
		return
	}
	w.WriteHeader(200)
}

func (c *controllerAPI) GetHandle(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	h, err := c.tenancy.GetHandle(params.ByName("handles_id"))
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, h)
}

func (c *controllerAPI) PutMembership(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	if !c.requireClusterKey(ctx, w) {
		return
	}
	var body ct.Membership
	if err := httphelper.DecodeJSON(req, &body); err != nil {
		respondWithError(w, err)
		return
	}
	if body.UserID == "" || body.Subject == "" || body.Role == "" {
		httphelper.ValidationError(w, "membership", "user_id, subject, and role are required")
		return
	}
	if err := c.tenancy.PutMembership(body); err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, body)
}

func (c *controllerAPI) DeleteMembership(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	if !c.requireClusterKey(ctx, w) {
		return
	}
	q := req.URL.Query()
	if err := c.tenancy.DeleteMembership(q.Get("user_id"), q.Get("subject")); err != nil {
		respondWithError(w, err)
		return
	}
	w.WriteHeader(200)
}

func (c *controllerAPI) ListMemberships(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	rows, err := c.tenancy.ListMemberships(req.URL.Query().Get("user_id"))
	if err != nil {
		respondWithError(w, err)
		return
	}
	if rows == nil {
		rows = []ct.Membership{}
	}
	httphelper.JSON(w, 200, rows)
}

func accountParam(ctx context.Context) string {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	return canonicalAccount(params.ByName("accounts_id"))
}

func (c *controllerAPI) accessFor(ctx context.Context, app *ct.App) access.Result {
	tok := authz.TokenFromContext(ctx)
	owner := ""
	appID := ""
	if app != nil {
		owner = app.OwnerAccount
		appID = app.ID
	}
	if tok == nil || tok.ClusterKey || tok.HasClusterAdmin() {
		return access.Resolve(access.Input{ClusterAdmin: true, CallerUserID: "cluster", AppID: appID, OwnerAccount: owner})
	}
	if c.tenancy == nil || tok.UserID == "" {
		return access.Result{}
	}
	rows, err := c.tenancy.AccessibleApps(tok.UserID)
	if err != nil {
		return access.Result{}
	}
	for _, row := range rows {
		if app != nil && row.AppID != app.ID {
			continue
		}
		var ledger []access.LedgerRole
		if row.OrgRole != "" && row.OwnerAccount != "" {
			ledger = append(ledger, access.LedgerRole{Subject: row.OwnerAccount, Role: row.OrgRole})
		}
		if row.AppLedgerRole != "" {
			ledger = append(ledger, access.LedgerRole{Subject: "app:" + row.AppID, Role: row.AppLedgerRole})
		}
		return access.Resolve(access.Input{
			CallerUserID:   tok.UserID,
			AppID:          row.AppID,
			OwnerAccount:   row.OwnerAccount,
			AccountRole:    row.AccountRole,
			AppRole:        row.AppRole,
			Ledger:         ledger,
			OwnerSuspended: row.OwnerSuspended,
		})
	}
	if app != nil {
		return access.Resolve(access.Input{CallerUserID: tok.UserID, AppID: app.ID, OwnerAccount: app.OwnerAccount})
	}
	return access.Result{}
}

func (c *controllerAPI) accessForAccount(ctx context.Context, account string) access.Result {
	tok := authz.TokenFromContext(ctx)
	if tok == nil || tok.ClusterKey || tok.HasClusterAdmin() {
		return access.Resolve(access.Input{ClusterAdmin: true, CallerUserID: "cluster", OwnerAccount: account})
	}
	if c.tenancy == nil || tok.UserID == "" {
		return access.Result{}
	}
	var role string
	if cols, err := c.tenancy.ListAccountCollaborators(account); err == nil {
		for _, col := range cols {
			if col.UserID == tok.UserID {
				role = col.Role
			}
		}
	}
	memberships, err := c.tenancy.ListMemberships(tok.UserID)
	if err != nil {
		memberships = nil
	}
	suspended, _ := c.tenancy.AccountSuspended(account)
	return resolveAccountAccess(tok.UserID, account, role, memberships, suspended)
}

// resolveAccountAccess is the account-level access a user holds from an
// account collaborator role and the user's ledger rows. accessForAccount
// (one account) and adminOwnerAccounts (every account, batched) share it.
func resolveAccountAccess(userID, account, role string, memberships []ct.Membership, suspended bool) access.Result {
	var ledger []access.LedgerRole
	for _, row := range memberships {
		if row.Subject == account {
			ledger = append(ledger, access.LedgerRole{Subject: row.Subject, Role: row.Role})
		}
	}
	return access.Resolve(access.Input{
		CallerUserID:    userID,
		OwnerAccount:    account,
		AccountRole:     role,
		Ledger:          ledger,
		OwnerSuspended:  suspended,
		CallerSuspended: false,
	})
}

// adminsAccount is true for owner, org owner/admin or an admin role.
func adminsAccount(res access.Result) bool {
	return access.Has(res.Permissions, access.PermAppAdmin) || res.ImplicitOwner || res.OrgManager
}

// adminOwnerAccounts lists every account a user token administers, with a
// fixed number of queries: the caller's account collaborations, its ledger
// rows, and which of those accounts are suspended. Only those accounts can
// resolve to admin (accessForAccount gives nothing else), so a list filtered
// to them by owner in SQL keeps the rows the per-account check kept.
func (c *controllerAPI) adminOwnerAccounts(ctx context.Context) ([]string, error) {
	tok := authz.TokenFromContext(ctx)
	if c.tenancy == nil || tok == nil || tok.UserID == "" {
		return nil, nil
	}
	roles, err := c.tenancy.ListUserAccountCollaborations(tok.UserID)
	if err != nil {
		return nil, err
	}
	// memberships.user_id is a uuid: accessForAccount's lookup fails, and
	// so finds no rows, for any other id.
	var memberships []ct.Membership
	if validUserUUID(tok.UserID) {
		if memberships, err = c.tenancy.ListMemberships(tok.UserID); err != nil {
			return nil, err
		}
	}
	candidates := []string{"user:" + tok.UserID}
	seen := map[string]bool{candidates[0]: true}
	add := func(account string) {
		if account != "" && !seen[account] {
			seen[account] = true
			candidates = append(candidates, account)
		}
	}
	for account := range roles {
		add(account)
	}
	for _, m := range memberships {
		add(m.Subject)
	}
	suspended, err := c.tenancy.SuspendedAccounts(candidates)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, account := range candidates {
		if adminsAccount(resolveAccountAccess(tok.UserID, account, roles[account], memberships, suspended[account])) {
			out = append(out, account)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (c *controllerAPI) ListAccountCollaborators(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	account := accountParam(ctx)
	if !c.canAdminAccount(ctx, w, account) {
		return
	}
	rows, err := c.tenancy.ListAccountCollaborators(account)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if rows == nil {
		rows = []ct.Collaborator{}
	}
	httphelper.JSON(w, 200, rows)
}

func (c *controllerAPI) canAdminAccount(ctx context.Context, w http.ResponseWriter, account string) bool {
	res := c.accessForAccount(ctx, account)
	if access.Has(res.Permissions, access.PermAppAdmin) || res.ImplicitOwner || res.OrgManager {
		return true
	}
	tok := authz.TokenFromContext(ctx)
	if tok != nil && (tok.ClusterKey || tok.HasClusterAdmin()) {
		return true
	}
	httphelper.Forbidden(w, "admin on the account is required")
	return false
}

func (c *controllerAPI) AddAccountCollaborator(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	account := accountParam(ctx)
	if !c.canAdminAccount(ctx, w, account) {
		return
	}
	body, user, ok := c.readCollaborator(w, req)
	if !ok {
		return
	}
	if account == "user:"+user.ID {
		httphelper.ConflictError(w, "the personal account owner cannot be added or removed as a collaborator")
		return
	}
	if err := c.rejectIfSuspended(account); err != nil {
		respondWithError(w, err)
		return
	}
	n, err := c.tenancy.CountCollaborators(account)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.quotaAllows(account, 0, 0, 0, 0, n+1); err != nil {
		respondWithError(w, err)
		return
	}
	if err := c.tenancy.UpsertAccountCollaborator(account, user.ID, body.Role); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "collaborator.add", account, "", map[string]string{"user_id": user.ID, "role": body.Role})
	httphelper.JSON(w, 200, ct.Collaborator{UserID: user.ID, Email: user.Email, Handle: user.Handle, Role: body.Role})
}

func (c *controllerAPI) DeleteAccountCollaborator(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	account := accountParam(ctx)
	if !c.canAdminAccount(ctx, w, account) {
		return
	}
	params, _ := ctxhelper.ParamsFromContext(ctx)
	userID := params.ByName("users_id")
	if account == "user:"+userID {
		httphelper.ConflictError(w, "the personal account owner cannot be removed")
		return
	}
	if err := c.tenancy.DeleteAccountCollaborator(account, userID); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "collaborator.remove", account, "", map[string]string{"user_id": userID})
	w.WriteHeader(200)
}

func (c *controllerAPI) readCollaborator(w http.ResponseWriter, req *http.Request) (ct.CollaboratorCreate, *ct.User, bool) {
	var body ct.CollaboratorCreate
	if err := httphelper.DecodeJSON(req, &body); err != nil {
		respondWithError(w, err)
		return body, nil, false
	}
	if !validCollabRole(body.Role) {
		httphelper.ValidationError(w, "role", "must be view, deploy, manage, or admin")
		return body, nil, false
	}
	var user *ct.User
	var err error
	if body.UserID != "" {
		user, err = c.tenancy.GetUser(body.UserID)
	} else if strings.Contains(body.Email, "@") {
		user, err = c.tenancy.GetUserByEmail(strings.ToLower(strings.TrimSpace(body.Email)))
	} else {
		httphelper.ValidationError(w, "email", "email is required")
		return body, nil, false
	}
	if err != nil {
		respondWithError(w, err)
		return body, nil, false
	}
	return body, user, true
}

func (c *controllerAPI) ListAppCollaborators(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	app := c.getApp(ctx)
	if !c.canReadApp(ctx, w, app) {
		return
	}
	rows, err := c.tenancy.ListAppCollaborators(app.ID)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if rows == nil {
		rows = []ct.Collaborator{}
	}
	httphelper.JSON(w, 200, rows)
}

func (c *controllerAPI) AddAppCollaborator(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	res := c.accessFor(ctx, app)
	if !access.Has(res.Permissions, access.PermAppAdmin) {
		httphelper.ForbiddenAppGrant(w, "admin on the app is required")
		return
	}
	body, user, ok := c.readCollaborator(w, req)
	if !ok {
		return
	}
	if app.OwnerAccount == "user:"+user.ID {
		httphelper.ConflictError(w, "the personal account owner cannot be removed")
		return
	}
	if err := c.tenancy.UpsertAppCollaborator(app.ID, user.ID, body.Role); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "app_collaborator.add", app.OwnerAccount, app.ID, map[string]string{"user_id": user.ID, "role": body.Role})
	httphelper.JSON(w, 200, ct.Collaborator{UserID: user.ID, Email: user.Email, Handle: user.Handle, Role: body.Role})
}

func (c *controllerAPI) DeleteAppCollaborator(ctx context.Context, w http.ResponseWriter, _ *http.Request) {
	app := c.getApp(ctx)
	res := c.accessFor(ctx, app)
	if !access.Has(res.Permissions, access.PermAppAdmin) {
		httphelper.ForbiddenAppGrant(w, "admin on the app is required")
		return
	}
	params, _ := ctxhelper.ParamsFromContext(ctx)
	userID := params.ByName("users_id")
	if app.OwnerAccount == "user:"+userID {
		httphelper.ConflictError(w, "the personal account owner cannot be removed")
		return
	}
	if err := c.tenancy.DeleteAppCollaborator(app.ID, userID); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "app_collaborator.remove", app.OwnerAccount, app.ID, map[string]string{"user_id": userID})
	w.WriteHeader(200)
}

func (c *controllerAPI) canReadApp(ctx context.Context, w http.ResponseWriter, app *ct.App) bool {
	res := c.accessFor(ctx, app)
	if len(res.Permissions) > 0 {
		return true
	}
	httphelper.ForbiddenAppGrant(w, "you cannot access this app")
	return false
}

// maxTransferWith bounds the apps of one transfer: each keeps a lock until its end.
const maxTransferWith = 50

func (c *controllerAPI) TransferApp(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	var body ct.TransferRequest
	if err := httphelper.DecodeJSON(req, &body); err != nil {
		respondWithError(w, err)
		return
	}
	body.OwnerAccount = canonicalAccount(body.OwnerAccount)
	if body.OwnerAccount == "" {
		httphelper.ValidationError(w, "owner_account", "is required")
		return
	}
	if len(body.With) > maxTransferWith {
		httphelper.ValidationError(w, "with", fmt.Sprintf("must have at most %d apps", maxTransferWith))
		return
	}
	target := c.accessFor(ctx, &ct.App{OwnerAccount: body.OwnerAccount})
	tok := authz.TokenFromContext(ctx)
	admin := tok != nil && (tok.ClusterKey || tok.HasClusterAdmin())
	const refused = "transfer requires admin on the source and target; collaborators cannot transfer apps"
	apps := []*ct.App{app}
	for _, ref := range body.With {
		other, err := c.appRepo.Get(strings.TrimSpace(ref))
		if err == data.ErrNotFound {
			if admin {
				httphelper.ValidationError(w, "with", fmt.Sprintf("there is no app %s", ref))
			} else {
				httphelper.Forbidden(w, refused) // as for an app that is there
			}
			return
		}
		if err != nil {
			respondWithError(w, err)
			return
		}
		apps = append(apps, other.(*ct.App))
	}
	var ids []string
	moving := 0
	for _, a := range apps {
		if !admin && !access.CanTransfer(c.accessFor(ctx, a), target) {
			httphelper.Forbidden(w, refused)
			return
		}
		if !slices.Contains(ids, a.ID) {
			if ids = append(ids, a.ID); a.OwnerAccount != body.OwnerAccount {
				moving++
			}
		}
	}
	if err := c.rejectIfSuspended(body.OwnerAccount); err != nil {
		respondWithError(w, err)
		return
	}
	n, err := c.tenancy.CountOwnedApps(body.OwnerAccount)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if moving > 0 {
		if err := c.quotaAllows(body.OwnerAccount, n+moving, 0, 0, 0, 0); err != nil {
			respondWithError(w, err)
			return
		}
	}
	shared, err := c.tenancy.SharedResourceBlocksTransfer(ids, body.OwnerAccount)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if shared {
		httphelper.ConflictError(w, "detach resources shared with another account before transfer")
		return
	}
	if err := c.tenancy.TransferApps(ids, body.OwnerAccount); err != nil {
		respondWithError(w, c.orUserDeleted(ctx, err))
		return
	}
	cutover := time.Now().UTC().Format(time.RFC3339)
	for i, a := range apps {
		if slices.ContainsFunc(apps[:i], func(b *ct.App) bool { return b.ID == a.ID }) {
			continue
		}
		_ = c.tenancy.Audit(c.actor(ctx), "app.transfer", body.OwnerAccount, a.ID, map[string]string{
			"from": a.OwnerAccount, "to": body.OwnerAccount, "cutover": cutover,
		})
	}
	app.OwnerAccount = body.OwnerAccount
	httphelper.JSON(w, 200, app)
}

// domainClaimTTL is how long an unverified claim holds a hostname against
// other accounts (CORE-55). After that another account may claim it.
const domainClaimTTL = 7 * 24 * time.Hour

func (c *controllerAPI) VerifyDomain(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var body struct {
		Hostname     string `json:"hostname"`
		OwnerAccount string `json:"owner_account"`
		// Rotate gives a verified name a new token too, and takes its verification away.
		Rotate bool `json:"rotate"`
	}
	if err := httphelper.DecodeJSON(req, &body); err != nil {
		respondWithError(w, err)
		return
	}
	body.Hostname = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(body.Hostname)), ".")
	body.OwnerAccount = canonicalAccount(body.OwnerAccount)
	if body.Hostname == "" || body.OwnerAccount == "" {
		httphelper.ValidationError(w, "hostname", "hostname and owner_account are required")
		return
	}
	if !c.canAdminAccount(ctx, w, body.OwnerAccount) {
		return
	}
	if err := tenancy.ValidateDomainClaim(body.Hostname, c.platformDomains()); err != nil {
		httphelper.ValidationError(w, "hostname", err.Error())
		return
	}
	// A verified claim of another account keeps the name only while its
	// TXT record is still published. Look a stale one up again first, so a
	// domain that expired or changed hands does not stay blocked (CORE-56).
	// A failed lookup leaves the claim as it is and the insert below is 409.
	if prev, err := c.tenancy.GetDomain(body.Hostname); err == nil && prev.OwnerAccount != body.OwnerAccount && domainStale(prev) {
		_, _ = c.recheckDomain(ctx, prev)
	}
	token := random.Hex(16)
	if err := c.tenancy.InsertDomain(body.Hostname, body.OwnerAccount, token, domainClaimTTL, body.Rotate); err != nil {
		if err == data.ErrDomainClaimed {
			httphelper.ConflictError(w, "hostname is already claimed by another account; an unverified claim can be replaced 7 days after it was made")
			return
		}
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "domain.claim", body.OwnerAccount, "", map[string]string{"hostname": body.Hostname})
	d, err := c.tenancy.GetDomain(body.Hostname)
	if err != nil {
		respondWithError(w, err)
		return
	}
	d.TXTName = tenancy.TXTName(body.Hostname)
	httphelper.JSON(w, 200, d)
}

// ListDomains is GET /domains?owner_account=<account>: the account's claims,
// with their tokens, for its admins. With no owner_account only the cluster
// key or a cluster admin may list, and gets every claim.
func (c *controllerAPI) ListDomains(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	owner := canonicalAccount(req.URL.Query().Get("owner_account"))
	if owner == "" {
		if tok := authz.TokenFromContext(ctx); tok == nil || !(tok.ClusterKey || tok.HasClusterAdmin()) {
			httphelper.ValidationError(w, "owner_account", "is required")
			return
		}
	} else if !c.canAdminAccount(ctx, w, owner) {
		return
	}
	list, err := c.tenancy.ListDomains(owner)
	if err != nil {
		respondWithError(w, err)
		return
	}
	for _, d := range list {
		d.TXTName = tenancy.TXTName(d.Hostname)
	}
	httphelper.JSON(w, 200, list)
}

// DeleteDomain is DELETE /domains/:hostname, for an admin of the owning
// account or the cluster key. Routes already added under the name stay;
// new ones need the name claimed and verified again.
func (c *controllerAPI) DeleteDomain(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	hostname := strings.TrimSuffix(strings.ToLower(params.ByName("hostname")), ".")
	d, err := c.tenancy.GetDomain(hostname)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if !c.canAdminAccount(ctx, w, d.OwnerAccount) {
		return
	}
	if err := c.tenancy.DeleteDomain(hostname); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "domain.delete", d.OwnerAccount, "", map[string]interface{}{
		"hostname": hostname, "verified": d.VerifiedAt != nil,
	})
	w.WriteHeader(200)
}

func (c *controllerAPI) CheckDomain(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	hostname := strings.TrimSuffix(strings.ToLower(params.ByName("hostname")), ".")
	d, err := c.tenancy.GetDomain(hostname)
	if err != nil {
		respondWithError(w, err)
		return
	}
	if !c.canAdminAccount(ctx, w, d.OwnerAccount) {
		return
	}
	if err := tenancy.ValidateDomainClaim(hostname, c.platformDomains()); err != nil {
		httphelper.ValidationError(w, "hostname", err.Error())
		return
	}
	var body ct.DomainCheck
	_ = httphelper.DecodeJSON(req, &body)
	records := body.Records
	if len(records) > 0 {
		// Supplied records are an operator and test shortcut. Anyone else
		// could send their own token and skip DNS.
		if tok := authz.TokenFromContext(ctx); tok == nil || !tok.ClusterKey {
			httphelper.ValidationError(w, "records", "may only be supplied by the cluster key; publish the TXT record and check again")
			return
		}
	} else {
		looked, err := c.resolveTXT(ctx, tenancy.TXTName(hostname))
		if err != nil {
			httphelper.ValidationError(w, "hostname", "TXT lookup for "+tenancy.TXTName(hostname)+" failed")
			return
		}
		records = looked
	}
	if !tenancy.VerifyTXT(records, d.Token) {
		httphelper.ValidationError(w, "hostname", "TXT record does not match the verification token")
		return
	}
	now := time.Now().UTC()
	if err := c.tenancy.MarkDomainVerified(hostname, now); err != nil {
		respondWithError(w, err)
		return
	}
	d.VerifiedAt, d.CheckedAt = &now, &now
	d.TXTName = tenancy.TXTName(hostname)
	httphelper.JSON(w, 200, d)
}

// domainRecheckAge is how long a TXT check stays trusted (CORE-56). After
// that a verified name is looked up again before it allows a new route.
const domainRecheckAge = 24 * time.Hour

// domainLastChecked is when d's TXT record was last found: checked_at, or
// verified_at for a row verified with no checked_at.
func domainLastChecked(d *ct.DomainVerification) time.Time {
	if d.CheckedAt != nil {
		return *d.CheckedAt
	}
	if d.VerifiedAt != nil {
		return *d.VerifiedAt
	}
	return time.Time{}
}

// domainStale reports whether a verified claim must be looked up again
// before it is trusted.
func domainStale(d *ct.DomainVerification) bool {
	return d.VerifiedAt != nil && time.Since(domainLastChecked(d)) > domainRecheckAge
}

// recheckDomain looks a verified claim's TXT record up again (CORE-56).
// When the token is still published it moves checked_at and returns true.
// When the lookup answers without it (no record, NXDOMAIN, another value)
// it clears verification, writes a domain.unverify audit row and returns
// false. A failed lookup returns the error and changes nothing.
func (c *controllerAPI) recheckDomain(ctx context.Context, d *ct.DomainVerification) (bool, error) {
	records, err := c.resolveTXT(ctx, tenancy.TXTName(d.Hostname))
	if err != nil {
		var dnsErr *net.DNSError
		if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
			return false, err
		}
		records = nil
	}
	if tenancy.VerifyTXT(records, d.Token) {
		now := time.Now().UTC()
		if err := c.tenancy.MarkDomainChecked(d.Hostname, d.Token, now); err != nil {
			return false, err
		}
		d.CheckedAt = &now
		return true, nil
	}
	cleared, err := c.tenancy.ClearDomainVerification(d.Hostname, d.Token)
	if err != nil {
		return false, err
	}
	if cleared {
		_ = c.tenancy.Audit(c.actor(ctx), "domain.unverify", d.OwnerAccount, "", map[string]string{
			"hostname": d.Hostname, "reason": "TXT record not found at re-check",
		})
	}
	d.VerifiedAt, d.CheckedAt = nil, nil
	return false, nil
}

// domainTXTTimeout bounds the controller's own TXT lookup for CheckDomain.
const domainTXTTimeout = 5 * time.Second

func (c *controllerAPI) resolveTXT(ctx context.Context, name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, domainTXTTimeout)
	defer cancel()
	if c.lookupTXT != nil {
		return c.lookupTXT(ctx, name)
	}
	return net.DefaultResolver.LookupTXT(ctx, name)
}

// platformDomains are the cluster's own domains. No account may claim one,
// a name under one, or a parent of one.
func (c *controllerAPI) platformDomains() []string {
	out := []string{os.Getenv("DEFAULT_ROUTE_DOMAIN")}
	if c.appRepo != nil {
		out = append(out, c.appRepo.DefaultDomain())
	}
	return out
}
