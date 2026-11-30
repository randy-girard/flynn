// Package pluginjobtoken mints the short-lived credential a plugin CLI job
// uses to call its plugin's API (NEW-44). The controller mints it when it
// starts the job and puts it in the job's env; nothing else holds it. The
// token is not a cluster admin and names one app, one plugin and one job.
package pluginjobtoken

import (
	"fmt"
	"strings"
	"time"

	api "github.com/randy-girard/flynn/controller/api"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// DefaultTTL covers the longest plugin task (a 30 minute wait or upgrade).
const DefaultTTL = 30 * time.Minute

// MaxTTL is the ceiling. The controller also refuses the token once the
// job is down, so the lifetime only matters for a job that is still up.
const MaxTTL = 30 * time.Minute

// userPrefix marks the token's label. It carries the plugin app and the job,
// not a user: the token has no UserId, so the controller never expands it
// into an account.
const userPrefix = "plugin-job:"

// Claims are what a plugin-job token names besides its app grant.
type Claims struct {
	AppID       string
	PluginAppID string
	JobID       string
	// Starter is who started the job (NEW-89).
	Starter Starter
}

// Starter is the caller who started a plugin job, as the controller saw it
// then (NEW-89). The proxy passes it to the plugin in the signed caller
// identity, so a plugin API applies that user's own permissions on the job's
// app. It never becomes a controller grant: the token reaches only the proxy.
type Starter struct {
	// UserID is the user who ran the command, empty for the cluster key.
	UserID string
	// Admin is true when a cluster admin ran it.
	Admin bool
	// Permissions are the starter's fine app permissions on the job's app.
	Permissions []string
}

// Starter claims ride in the token's scopes. They match no controller scope.
const (
	starterUserScope  = "plugin-job:user:"
	starterAdminScope = "plugin-job:admin"
	starterPermScope  = "plugin-job:perm:"
)

// ClampTTL bounds a requested lifetime to (0, MaxTTL]. Non-positive uses DefaultTTL.
func ClampTTL(d time.Duration) time.Duration {
	if d <= 0 {
		d = DefaultTTL
	}
	if d > MaxTTL {
		d = MaxTTL
	}
	return d
}

// Mint signs a plugin-job token for one job on app that may call the API of
// plugin through the controller. It returns the token and its expiry.
func Mint(signer *tokensigner.Signer, app, plugin *ct.App, jobID string, ttl time.Duration) (string, time.Time, error) {
	return MintFor(signer, app, plugin, jobID, Starter{}, ttl)
}

// MintFor is Mint for a job that starter started. Only app permissions are
// kept from starter.Permissions.
func MintFor(signer *tokensigner.Signer, app, plugin *ct.App, jobID string, starter Starter, ttl time.Duration) (string, time.Time, error) {
	if signer == nil {
		return "", time.Time{}, fmt.Errorf("ACCESS_TOKEN_SIGNING_KEY is required to mint a plugin job token")
	}
	if app == nil || strings.TrimSpace(app.ID) == "" {
		return "", time.Time{}, fmt.Errorf("app is required to mint a plugin job token")
	}
	if plugin == nil || strings.TrimSpace(plugin.ID) == "" {
		return "", time.Time{}, fmt.Errorf("plugin app is required to mint a plugin job token")
	}
	if strings.TrimSpace(jobID) == "" {
		return "", time.Time{}, fmt.Errorf("job id is required to mint a plugin job token")
	}
	now := time.Now()
	exp := now.Add(ClampTTL(ttl))
	scopes := []string{authz.ScopePluginJob}
	if id := strings.TrimSpace(starter.UserID); id != "" {
		scopes = append(scopes, starterUserScope+id)
	}
	if starter.Admin {
		scopes = append(scopes, starterAdminScope)
	}
	for _, p := range starter.Permissions {
		if authz.KnownAppPermission(p) {
			scopes = append(scopes, starterPermScope+p)
		}
	}
	tok, err := signer.Sign(&api.AccessToken{
		UserEmail:  userPrefix + plugin.ID + "/" + jobID,
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(exp),
		Scopes:     scopes,
		AppGrants:  []*api.AppGrant{{AppId: app.ID, Permissions: []string{authz.PermPluginJob}}},
	})
	return tok, exp, err
}

// Parse returns the claims of a plugin-job token. ok is false for any other
// credential or a malformed label.
func Parse(tok *authorizer.Token) (Claims, bool) {
	if tok == nil || tok.ClusterKey || !authz.IsPluginJobCredential(tok) || !strings.HasPrefix(tok.User, userPrefix) {
		return Claims{}, false
	}
	rest := strings.TrimPrefix(tok.User, userPrefix)
	i := strings.Index(rest, "/")
	if i <= 0 || i == len(rest)-1 {
		return Claims{}, false
	}
	c := Claims{PluginAppID: rest[:i], JobID: rest[i+1:]}
	for _, s := range tok.Scopes {
		switch {
		case strings.HasPrefix(s, starterUserScope):
			c.Starter.UserID = strings.TrimPrefix(s, starterUserScope)
		case s == starterAdminScope:
			c.Starter.Admin = true
		case strings.HasPrefix(s, starterPermScope):
			if p := strings.TrimPrefix(s, starterPermScope); authz.KnownAppPermission(p) {
				c.Starter.Permissions = append(c.Starter.Permissions, p)
			}
		}
	}
	for _, g := range tok.AppGrants {
		for _, p := range g.Permissions {
			if p == authz.PermPluginJob && g.AppID != "" {
				c.AppID = g.AppID
			}
		}
	}
	return c, true
}
