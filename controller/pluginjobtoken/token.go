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
}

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
	tok, err := signer.Sign(&api.AccessToken{
		UserEmail:  userPrefix + plugin.ID + "/" + jobID,
		IssueTime:  timestamppb.New(now),
		ExpireTime: timestamppb.New(exp),
		Scopes:     []string{authz.ScopePluginJob},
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
	for _, g := range tok.AppGrants {
		for _, p := range g.Permissions {
			if p == authz.PermPluginJob && g.AppID != "" {
				c.AppID = g.AppID
			}
		}
	}
	return c, true
}
