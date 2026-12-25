package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/githubapp"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugincaller"
	"golang.org/x/net/context"
)

type githubStore interface {
	GetConfig() (*ct.GitHubAppConfig, error)
	UpdateConfig(*ct.GitHubAppConfig) error
	GetConnection(appID string) (*ct.GitHubRepoConnection, error)
	ListByRepo(owner, repo string) ([]*ct.GitHubRepoConnection, error)
	ListAll() ([]*ct.GitHubRepoConnection, error)
	PutConnection(*ct.GitHubRepoConnection) error
	SetPending(conn *ct.GitHubRepoConnection, sha string) error
	ClaimPending(conn *ct.GitHubRepoConnection, sha string) (bool, error)
	RestorePending(conn *ct.GitHubRepoConnection, sha string) error
	RecordDeploy(id, sha string, at time.Time) error
	DeleteConnection(appID string) error
}

type githubAPI interface {
	ListInstallations() ([]githubapp.Installation, error)
	ListRepos(installationID int64) ([]githubapp.Repo, error)
	FindRepo(owner, repo string) (*githubapp.Installation, *githubapp.Repo, error)
	CommitSHA(installationID int64, owner, repo, ref string) (string, error)
	ChecksForSHA(installationID int64, owner, repo, sha string) (githubapp.CheckState, error)
	RepoToken(installationID int64, repo string) (*githubapp.Token, error)
}

type taffyLauncher interface {
	Launch(app *ct.App, cloneURL, branch, sha string, meta, env map[string]string) (string, error)
}

func (c *controllerAPI) clusterDomain() string {
	if c.githubDomain != "" {
		return c.githubDomain
	}
	if d := os.Getenv("DEFAULT_ROUTE_DOMAIN"); d != "" {
		return d
	}
	return ""
}

func (c *controllerAPI) publicGitHubConfig(cfg *ct.GitHubAppConfig) *ct.GitHubAppConfig {
	out := *cfg
	out.HasPrivateKey = strings.TrimSpace(cfg.PrivateKey) != ""
	out.HasWebhookSecret = strings.TrimSpace(cfg.WebhookSecret) != ""
	out.Configured = cfg.AppID > 0 && out.HasPrivateKey && out.HasWebhookSecret
	out.PrivateKey = ""
	out.WebhookSecret = ""
	out.ClientSecret = ""
	out.ClearCredentials = false
	out.InstallURL = githubapp.InstallURL(cfg.Slug)
	ctrl, git := githubapp.WebhookURLs(c.clusterDomain())
	out.WebhookURL = ctrl
	out.GitWebhookURL = git
	return &out
}

func (c *controllerAPI) GetGitHubApp(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	cfg, err := c.githubStore.GetConfig()
	if err != nil {
		respondWithError(w, err)
		return
	}
	out := c.publicGitHubConfig(cfg)
	httphelper.JSON(w, 200, map[string]interface{}{
		"config": out,
		"setup":  githubapp.Setup(c.clusterDomain(), out.WebhookURL, out.GitWebhookURL),
	})
}

func (c *controllerAPI) UpdateGitHubApp(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var in ct.GitHubAppConfig
	if err := httphelper.DecodeJSON(req, &in); err != nil {
		respondWithError(w, err)
		return
	}
	existing, err := c.githubStore.GetConfig()
	if err != nil {
		respondWithError(w, err)
		return
	}
	githubapp.KeepBlankSecrets(&in, existing)
	if in.AppID < 0 {
		respondWithError(w, ct.ValidationError{Field: "app_id", Message: "must be >= 0"})
		return
	}
	if in.AppID > 0 {
		if _, err := githubapp.ParseRSAPrivateKey([]byte(in.PrivateKey)); err != nil {
			respondWithError(w, ct.ValidationError{Field: "private_key", Message: "must be a PEM-encoded RSA private key"})
			return
		}
		if strings.TrimSpace(in.WebhookSecret) == "" {
			respondWithError(w, ct.ValidationError{Field: "webhook_secret", Message: "is required"})
			return
		}
	}
	if in.APIURL == "" {
		in.APIURL = githubapp.DefaultAPI
	}
	if err := c.githubStore.UpdateConfig(&in); err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, c.publicGitHubConfig(&in))
}

func (c *controllerAPI) ListGitHubInstallations(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	api, err := c.gitHubAPI()
	if err != nil {
		respondWithError(w, err)
		return
	}
	insts, err := api.ListInstallations()
	if err != nil {
		respondWithError(w, err)
		return
	}
	allow, restricted := c.githubInstallationAllowlist(ctx)
	out := make([]ct.GitHubInstallation, 0, len(insts))
	for _, in := range insts {
		if restricted {
			if _, ok := allow[in.ID]; !ok {
				continue
			}
		}
		out = append(out, ct.GitHubInstallation{ID: in.ID, Login: in.Account.Login, Type: in.Account.Type})
	}
	httphelper.JSON(w, 200, out)
}

func (c *controllerAPI) ListGitHubInstallationRepos(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	params, _ := ctxhelper.ParamsFromContext(ctx)
	id, err := strconv.ParseInt(params.ByName("installation_id"), 10, 64)
	if err != nil || id <= 0 {
		respondWithError(w, ct.ValidationError{Field: "installation_id", Message: "is invalid"})
		return
	}
	allow, restricted := c.githubInstallationAllowlist(ctx)
	if restricted {
		if _, ok := allow[id]; !ok {
			httphelper.JSON(w, 200, []ct.GitHubRepo{})
			return
		}
	}
	api, err := c.gitHubAPI()
	if err != nil {
		respondWithError(w, err)
		return
	}
	repos, err := api.ListRepos(id)
	if err != nil {
		respondWithError(w, err)
		return
	}
	out := make([]ct.GitHubRepo, 0, len(repos))
	for _, r := range repos {
		out = append(out, ct.GitHubRepo{Name: r.Name, FullName: r.FullName, DefaultBranch: r.DefaultBranch, Private: r.Private})
	}
	httphelper.JSON(w, 200, out)
}

// githubInstallationAllowlist returns the GitHub App installations a caller
// may list and connect when the controller serves GitHub itself (the github
// plugin is not installed or not healthy). restricted is false only for a
// cluster admin. Anyone else gets the installations already linked to apps it
// holds github:write on, matched by exact app id as pkg/plugincaller does.
//
// The controller keeps no installation owners (the plugin does), so it cannot
// tell which account an unlinked installation belongs to. A caller with no
// linked app therefore gets an empty list, never the whole catalog.
func (c *controllerAPI) githubInstallationAllowlist(ctx context.Context) (allow map[int64]struct{}, restricted bool) {
	tok := authz.TokenFromContext(ctx)
	if tok.HasClusterAdmin() {
		return nil, false
	}
	allow = make(map[int64]struct{})
	if c.githubStore == nil {
		return allow, true
	}
	for _, appID := range plugincaller.FromToken(tok).AppIDs(authz.PermAppGitHubWrite) {
		conn, err := c.githubStore.GetConnection(appID)
		if err != nil {
			continue
		}
		if conn != nil && conn.InstallationID > 0 {
			allow[conn.InstallationID] = struct{}{}
		}
	}
	return allow, true
}

// errGitHubRepoUnavailable is the one answer for a repository the caller's
// installations cannot reach, whether or not it exists somewhere else.
var errGitHubRepoUnavailable = ct.ValidationError{Field: "repo", Message: "the GitHub App installation cannot access that repository"}

// findGitHubRepo returns the repository owner/repo inside installation id.
func findGitHubRepo(api githubAPI, id int64, owner, repo string) (*githubapp.Repo, error) {
	repos, err := api.ListRepos(id)
	if err != nil {
		return nil, err
	}
	want := strings.ToLower(owner + "/" + repo)
	for i := range repos {
		if strings.ToLower(repos[i].FullName) == want {
			return &repos[i], nil
		}
	}
	return nil, nil
}

func (c *controllerAPI) GetAppGitHub(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	conn, err := c.githubStore.GetConnection(app.ID)
	if err != nil {
		if err == ct.ErrNotFound {
			w.WriteHeader(404)
			return
		}
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, conn)
}

func (c *controllerAPI) PutAppGitHub(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	var in ct.GitHubRepoConnection
	if err := httphelper.DecodeJSON(req, &in); err != nil {
		respondWithError(w, err)
		return
	}
	in.AppID = app.ID
	if strings.Contains(in.Repo, "/") && in.Owner == "" {
		owner, repo, err := githubapp.SplitOwnerRepo(in.Repo)
		if err != nil {
			respondWithError(w, ct.ValidationError{Field: "repo", Message: err.Error()})
			return
		}
		in.Owner, in.Repo = owner, repo
	}
	if in.Owner == "" || in.Repo == "" {
		respondWithError(w, ct.ValidationError{Field: "repo", Message: "owner and repo are required"})
		return
	}
	api, err := c.gitHubAPI()
	if err != nil {
		respondWithError(w, err)
		return
	}
	// A caller that is not a cluster admin stays inside the installations its
	// apps already use, and never learns whether a repository exists elsewhere.
	allow, restricted := c.githubInstallationAllowlist(ctx)
	var ghRepo *githubapp.Repo
	switch {
	case in.InstallationID > 0:
		if _, ok := allow[in.InstallationID]; restricted && !ok {
			respondWithError(w, errGitHubRepoUnavailable)
			return
		}
		if ghRepo, err = findGitHubRepo(api, in.InstallationID, in.Owner, in.Repo); err != nil {
			respondWithError(w, err)
			return
		}
	case restricted:
		ids := make([]int64, 0, len(allow))
		for id := range allow {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			if ghRepo, err = findGitHubRepo(api, id, in.Owner, in.Repo); err != nil {
				respondWithError(w, err)
				return
			}
			if ghRepo != nil {
				in.InstallationID = id
				break
			}
		}
	default:
		inst, repo, err := api.FindRepo(in.Owner, in.Repo)
		if err != nil {
			respondWithError(w, err)
			return
		}
		in.InstallationID = inst.ID
		in.AccountLogin = inst.Account.Login
		ghRepo = repo
	}
	if ghRepo == nil {
		respondWithError(w, errGitHubRepoUnavailable)
		return
	}
	if in.AccountLogin == "" {
		if insts, err := api.ListInstallations(); err == nil {
			for _, inst := range insts {
				if inst.ID == in.InstallationID {
					in.AccountLogin = inst.Account.Login
					break
				}
			}
		}
	}
	in.Branch = githubapp.DefaultBranch(ghRepo.DefaultBranch, in.Branch)
	in.FullName = in.Owner + "/" + in.Repo
	if err := c.githubStore.PutConnection(&in); err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, &in)
}

func (c *controllerAPI) DeleteAppGitHub(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	if err := c.githubStore.DeleteConnection(app.ID); err != nil {
		respondWithError(w, err)
		return
	}
	w.WriteHeader(200)
}

func (c *controllerAPI) DeployAppGitHub(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	app := c.getApp(ctx)
	var in ct.GitHubDeployRequest
	if req.Body != nil {
		_ = httphelper.DecodeJSON(req, &in)
	}
	dep, err := c.deployGitHub(app, in.Branch, in.SHA, false)
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, dep)
}

func (c *controllerAPI) GitHubWebhook(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(io.LimitReader(req.Body, 8<<20))
	if err != nil {
		respondWithError(w, err)
		return
	}
	cfg, err := c.githubStore.GetConfig()
	if err != nil {
		respondWithError(w, err)
		return
	}
	if err := githubapp.VerifySignature(cfg.WebhookSecret, body, req.Header.Get(githubapp.HeaderSignature)); err != nil {
		httphelper.Error(w, httphelper.JSONError{Code: httphelper.UnauthorizedErrorCode, Message: err.Error()})
		return
	}
	event := req.Header.Get(githubapp.HeaderEvent)
	switch event {
	case githubapp.EventPing:
		httphelper.JSON(w, 200, map[string]string{"status": "ok"})
		return
	case githubapp.EventPush:
		if err := c.handleGitHubPush(body); err != nil {
			respondWithError(w, err)
			return
		}
	case githubapp.EventCheckSuite, githubapp.EventCheckRun, githubapp.EventStatus:
		if err := c.handleGitHubChecks(event, body); err != nil {
			respondWithError(w, err)
			return
		}
	}
	httphelper.JSON(w, 200, map[string]string{"status": "ok"})
}

func (c *controllerAPI) handleGitHubPush(body []byte) error {
	ev, err := githubapp.ParsePushEvent(body)
	if err != nil {
		return err
	}
	branch := githubapp.BranchFromRef(ev.Ref)
	if branch == "" {
		return nil
	}
	owner, repo := ev.Repository.OwnerLogin(), ev.Repository.RepoName()
	conns, err := c.githubStore.ListByRepo(owner, repo)
	if err != nil {
		return err
	}
	// One app that fails must not keep the others from their deploy.
	var errs []error
	for _, conn := range conns {
		if !conn.AutoDeploy || !githubapp.MatchesDeployBranch(conn.Branch, branch) {
			continue
		}
		if err := c.pushToConnection(conn, branch, ev); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// pushToConnection deploys the head of branch, which is not always the commit of
// ev: GitHub may deliver an event late, twice, or after a newer one.
func (c *controllerAPI) pushToConnection(conn *ct.GitHubRepoConnection, branch string, ev *githubapp.PushEvent) error {
	head, err := c.pushedHead(conn, branch, ev)
	if ev.Deleted {
		if githubapp.NoSuchCommit(err) {
			return c.githubStore.SetPending(conn, "")
		}
		return err
	}
	if !conn.WaitForChecks {
		if err != nil || head != ev.After {
			return err // a newer push has its own event
		}
		app, err := c.lookupApp(conn.AppID)
		if err != nil {
			return err
		}
		_, err = c.deployGitHub(app, branch, head, true)
		return err
	}
	if err != nil {
		// The head is read again before the deploy.
		return errors.Join(err, c.githubStore.SetPending(conn, ev.After))
	}
	if err := c.githubStore.SetPending(conn, head); err != nil {
		return err
	}
	return c.deployPendingGitHub(conn, branch, head)
}

// headRetry is the wait before pushedHead asks again.
var headRetry = 2 * time.Second

// pushedHead reads the head of branch. Right after the push GitHub can still
// answer with the commit from before it.
func (c *controllerAPI) pushedHead(conn *ct.GitHubRepoConnection, branch string, ev *githubapp.PushEvent) (string, error) {
	for try := 1; ; try++ {
		head, err := c.branchHead(conn, branch)
		if err != nil || head != ev.Before || try == 3 {
			return head, err
		}
		time.Sleep(headRetry)
	}
}

func (c *controllerAPI) branchHead(conn *ct.GitHubRepoConnection, branch string) (string, error) {
	api, err := c.gitHubAPI()
	if err != nil {
		return "", err
	}
	return api.CommitSHA(conn.InstallationID, conn.Owner, conn.Repo, "heads/"+branch)
}

// deployPendingGitHub deploys sha if its checks have passed and it is still the
// commit that waits. GitHub sends several events at the end of the checks, so
// the first one takes it.
func (c *controllerAPI) deployPendingGitHub(conn *ct.GitHubRepoConnection, branch, sha string) error {
	state, err := c.checksOrPending(conn, sha)
	if err != nil || state != githubapp.CheckPassed {
		// It stays pending after a failure too: a re-run may pass.
		return err
	}
	if head, err := c.branchHead(conn, branch); err != nil || head != sha {
		return err // the push of the new head has its own event
	}
	if ok, err := c.githubStore.ClaimPending(conn, sha); err != nil || !ok {
		return err
	}
	app, err := c.lookupApp(conn.AppID)
	if err == nil {
		_, err = c.deployGitHub(app, branch, sha, true)
	}
	if err != nil {
		return errors.Join(err, c.githubStore.RestorePending(conn, sha))
	}
	return nil
}

func (c *controllerAPI) handleGitHubChecks(event string, body []byte) error {
	var owner, repo, sha string
	switch event {
	case githubapp.EventCheckSuite:
		ev, err := githubapp.ParseCheckSuiteEvent(body)
		if err != nil {
			return err
		}
		if ev.Action != "completed" && ev.CheckSuite.Status != "completed" {
			return nil
		}
		owner, repo = ev.Repository.OwnerLogin(), ev.Repository.RepoName()
		sha = ev.CheckSuite.HeadSHA
	case githubapp.EventCheckRun:
		ev, err := githubapp.ParseCheckRunEvent(body)
		if err != nil {
			return err
		}
		owner, repo = ev.Repository.OwnerLogin(), ev.Repository.RepoName()
		sha = ev.CheckRun.HeadSHA
	case githubapp.EventStatus:
		ev, err := githubapp.ParseStatusEvent(body)
		if err != nil {
			return err
		}
		owner, repo = ev.Repository.OwnerLogin(), ev.Repository.RepoName()
		sha = ev.SHA
	}
	if sha == "" {
		return nil
	}
	conns, err := c.githubStore.ListByRepo(owner, repo)
	if err != nil {
		return err
	}
	var errs []error
	for _, conn := range conns {
		// Only a push to the deploy branch makes a commit pending, so this is
		// also the branch check. The event may name another branch that has
		// the same commit, or none.
		if !conn.AutoDeploy || !conn.WaitForChecks || conn.PendingSHA != sha {
			continue
		}
		if err := c.deployPendingGitHub(conn, conn.Branch, sha); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *controllerAPI) checksOrPending(conn *ct.GitHubRepoConnection, sha string) (githubapp.CheckState, error) {
	api, err := c.gitHubAPI()
	if err != nil {
		return "", err
	}
	return api.ChecksForSHA(conn.InstallationID, conn.Owner, conn.Repo, sha)
}

func (c *controllerAPI) lookupApp(id string) (*ct.App, error) {
	if c.appRepo == nil {
		return &ct.App{ID: id, Name: id}, nil
	}
	data, err := c.appRepo.Get(id)
	if err != nil {
		return nil, err
	}
	return data.(*ct.App), nil
}

func (c *controllerAPI) gitHubAPI() (githubAPI, error) {
	if c.githubAPI != nil {
		return c.githubAPI, nil
	}
	cfg, err := c.githubStore.GetConfig()
	if err != nil {
		return nil, err
	}
	if cfg.AppID <= 0 || strings.TrimSpace(cfg.PrivateKey) == "" {
		return nil, ct.ValidationError{Field: "github", Message: "GitHub App is not configured. A cluster admin must run flynn-host github:configure or save credentials in Cluster → GitHub."}
	}
	key, err := githubapp.ParseRSAPrivateKey([]byte(cfg.PrivateKey))
	if err != nil {
		return nil, err
	}
	return githubapp.NewClient(cfg.APIURL, cfg.AppID, func() (string, error) {
		return githubapp.SignAppJWT(cfg.AppID, key, time.Now())
	}, c.githubHTTP), nil
}

func parseGitHubAppID(raw string) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, fmt.Errorf("app id is required")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid GitHub App id")
	}
	return id, nil
}

// SetGitHubInstallationOwner is reached only when the github plugin is not
// serving: maybeGitHubPlugin proxies PUT /github/installations/:id/owner to
// it otherwise. Installation owners live only in the plugin's store.
func (c *controllerAPI) SetGitHubInstallationOwner(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	httphelper.Error(w, httphelper.JSONError{
		Code:    httphelper.ServiceUnavailableErrorCode,
		Message: "installation owners need the github plugin (flynn-host plugin:install github); it is not serving",
	})
}
