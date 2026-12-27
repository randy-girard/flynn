package main

import (
	"fmt"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/githubapp"
)

func (c *controllerAPI) deployGitHub(app *ct.App, branch, sha string, fromWebhook bool) (*ct.GitHubDeploy, error) {
	if app == nil {
		return nil, fmt.Errorf("missing app")
	}
	// The deploy runs in a job of the taffy app, which no account owns.
	if err := c.rejectAppIfSuspended(app); err != nil {
		return nil, err
	}
	conn, err := c.githubStore.GetConnection(app.ID)
	if err != nil {
		return nil, err
	}
	if branch == "" {
		branch = conn.Branch
	}
	if branch == "" {
		branch = "main"
	}
	api, err := c.gitHubAPI()
	if err != nil {
		return nil, err
	}
	if sha == "" {
		// A tag can have the name of the branch.
		sha, err = c.branchHead(conn, branch)
		if githubapp.NoSuchCommit(err) {
			sha, err = api.CommitSHA(conn.InstallationID, conn.Owner, conn.Repo, branch)
		}
		if err != nil {
			return nil, err
		}
	}
	tok, err := api.RepoToken(conn.InstallationID, conn.Repo)
	if err != nil {
		return nil, err
	}
	host := githubapp.APIHostFromURL("")
	if cfg, err := c.githubStore.GetConfig(); err == nil {
		host = githubapp.APIHostFromURL(cfg.APIURL)
	}
	cloneURL := githubapp.CloneURL(host, conn.Owner, conn.Repo, "")
	meta := map[string]string{
		"github":      "true",
		"github_user": conn.Owner,
		"github_repo": conn.Repo,
		"branch":      branch,
		"rev":         sha,
		"clone_url":   cloneURL,
		"app":         app.ID,
	}
	if fromWebhook {
		meta["github_webhook"] = "true"
	}
	launcher := c.taffy
	if launcher == nil {
		launcher = &liveTaffyLauncher{api: c}
	}
	jobID, err := launcher.Launch(app, cloneURL, branch, sha, meta, githubapp.GitAuthEnv(cloneURL, tok.Token))
	if err != nil {
		return nil, err
	}
	// The job runs already, so a failure here is not a failure of the deploy.
	_ = c.githubStore.RecordDeploy(conn.ID, sha, time.Now().UTC())
	return &ct.GitHubDeploy{
		AppID:    app.ID,
		JobID:    jobID,
		Owner:    conn.Owner,
		Repo:     conn.Repo,
		Branch:   branch,
		SHA:      sha,
		CloneURL: cloneURL,
	}, nil
}

type liveTaffyLauncher struct {
	api *controllerAPI
}

func (l *liveTaffyLauncher) Launch(app *ct.App, cloneURL, branch, sha string, meta, env map[string]string) (string, error) {
	if l.api == nil || l.api.appRepo == nil || l.api.releaseRepo == nil {
		return "", fmt.Errorf("taffy launcher is not configured")
	}
	raw, err := l.api.appRepo.Get("taffy")
	if err != nil {
		return "", fmt.Errorf("get taffy app: %w", err)
	}
	taffyApp := raw.(*ct.App)
	if taffyApp.ReleaseID == "" {
		return "", fmt.Errorf("taffy has no release")
	}
	job, err := l.api.startDetachedJob(taffyApp, taffyJob(taffyApp.ReleaseID, app, cloneURL, branch, sha, meta, env))
	if err != nil {
		return "", err
	}
	return job.ID, nil
}

// taffyJob is the job that clones and deploys app. Readers of the taffy app see
// its arguments and meta, so credentials belong in env.
func taffyJob(releaseID string, app *ct.App, cloneURL, branch, sha string, meta, env map[string]string) *ct.NewJob {
	return &ct.NewJob{
		ReleaseID:  releaseID,
		ReleaseEnv: true,
		Args:       []string{"/bin/taffy", app.Name, cloneURL, branch, sha},
		Env:        env,
		Meta:       meta,
	}
}
