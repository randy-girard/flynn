package data

import (
	"strings"
	"time"

	"github.com/jackc/pgx"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
)

type GitHubAppRepo struct {
	db *postgres.DB
}

func NewGitHubAppRepo(db *postgres.DB) *GitHubAppRepo {
	return &GitHubAppRepo{db: db}
}

func scanGitHubAppConfig(secrets *Secrets, s postgres.Scanner) (*ct.GitHubAppConfig, error) {
	cfg := &ct.GitHubAppConfig{}
	var slug, privateKey, webhookSecret, clientID, clientSecret, apiURL *string
	err := s.Scan(&cfg.AppID, &slug, &privateKey, &webhookSecret, &clientID, &clientSecret, &apiURL, &cfg.CreatedAt, &cfg.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if slug != nil {
		cfg.Slug = *slug
	}
	if clientID != nil {
		cfg.ClientID = *clientID
	}
	if apiURL != nil {
		cfg.APIURL = *apiURL
	}
	for _, v := range []struct {
		col    secretColumn
		stored *string
		clear  *string
	}{
		{secretGitHubKey, privateKey, &cfg.PrivateKey},
		{secretGitHubWebhook, webhookSecret, &cfg.WebhookSecret},
		{secretGitHubClient, clientSecret, &cfg.ClientSecret},
	} {
		if v.stored == nil {
			continue
		}
		if *v.clear, err = secrets.openText(v.col, configRow, *v.stored); err != nil {
			return nil, err
		}
	}
	cfg.HasPrivateKey = strings.TrimSpace(cfg.PrivateKey) != ""
	cfg.HasWebhookSecret = strings.TrimSpace(cfg.WebhookSecret) != ""
	cfg.Configured = cfg.AppID > 0 && cfg.HasPrivateKey && cfg.HasWebhookSecret
	return cfg, nil
}

func (r *GitHubAppRepo) GetConfig() (*ct.GitHubAppConfig, error) {
	return scanGitHubAppConfig(secretsOf(r.db), r.db.QueryRow("github_app_config_select"))
}

func (r *GitHubAppRepo) UpdateConfig(cfg *ct.GitHubAppConfig) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	w, err := newSealer(tx)
	if err != nil {
		return err
	}
	privateKey, err := w.text(secretGitHubKey, configRow, cfg.PrivateKey)
	if err != nil {
		return err
	}
	webhookSecret, err := w.text(secretGitHubWebhook, configRow, cfg.WebhookSecret)
	if err != nil {
		return err
	}
	clientSecret, err := w.text(secretGitHubClient, configRow, cfg.ClientSecret)
	if err != nil {
		return err
	}
	if err := tx.QueryRow("github_app_config_update",
		cfg.AppID,
		nullIfEmpty(cfg.Slug),
		nullIfEmpty(privateKey),
		nullIfEmpty(webhookSecret),
		nullIfEmpty(cfg.ClientID),
		nullIfEmpty(clientSecret),
		nullIfEmpty(cfg.APIURL),
	).Scan(&cfg.CreatedAt, &cfg.UpdatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func scanGitHubRepo(s postgres.Scanner) (*ct.GitHubRepoConnection, error) {
	c := &ct.GitHubRepoConnection{}
	var pending, lastSHA *string
	err := s.Scan(
		&c.ID, &c.AppID, &c.InstallationID, &c.AccountLogin, &c.Owner, &c.Repo, &c.Branch,
		&c.AutoDeploy, &c.WaitForChecks, &pending, &lastSHA, &c.LastDeployAt, &c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			err = ErrNotFound
		}
		return nil, err
	}
	if pending != nil {
		c.PendingSHA = *pending
	}
	if lastSHA != nil {
		c.LastDeploySHA = *lastSHA
	}
	c.FullName = c.Owner + "/" + c.Repo
	return c, nil
}

func (r *GitHubAppRepo) GetConnection(appID string) (*ct.GitHubRepoConnection, error) {
	return scanGitHubRepo(r.db.QueryRow("github_repo_select_by_app", appID))
}

func (r *GitHubAppRepo) ListByRepo(owner, repo string) ([]*ct.GitHubRepoConnection, error) {
	rows, err := r.db.Query("github_repo_list_by_repo", owner, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanGitHubRepos(rows)
}

func (r *GitHubAppRepo) ListAll() ([]*ct.GitHubRepoConnection, error) {
	rows, err := r.db.Query("github_repo_list_all")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanGitHubRepos(rows)
}

func scanGitHubRepos(rows *pgx.Rows) ([]*ct.GitHubRepoConnection, error) {
	var out []*ct.GitHubRepoConnection
	for rows.Next() {
		c, err := scanGitHubRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PutConnection stores the settings of c. The deploy state is not a setting: c
// gets the stored one.
func (r *GitHubAppRepo) PutConnection(c *ct.GitHubRepoConnection) error {
	c.PendingSHA, c.LastDeploySHA, c.LastDeployAt = "", "", nil
	existing, err := r.GetConnection(c.AppID)
	if err == ErrNotFound {
		if c.ID == "" {
			c.ID = random.UUID()
		}
		return r.db.QueryRow("github_repo_insert",
			c.ID, c.AppID, c.InstallationID, c.AccountLogin, c.Owner, c.Repo, c.Branch, c.AutoDeploy, c.WaitForChecks,
		).Scan(&c.CreatedAt, &c.UpdatedAt)
	}
	if err != nil {
		return err
	}
	c.ID = existing.ID
	var pending, last *string
	if err := r.db.QueryRow("github_repo_update",
		c.ID, c.InstallationID, c.AccountLogin, c.Owner, c.Repo, c.Branch, c.AutoDeploy, c.WaitForChecks,
	).Scan(&pending, &last, &c.LastDeployAt, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return err
	}
	if pending != nil {
		c.PendingSHA = *pending
	}
	if last != nil {
		c.LastDeploySHA = *last
	}
	return nil
}

// SetPending makes sha the commit that is deployed when its checks pass, in
// place of an older one. No sha means that nothing waits. It does nothing when
// sha is deployed already, or when the app has another repository or branch
// than conn by now.
func (r *GitHubAppRepo) SetPending(conn *ct.GitHubRepoConnection, sha string) error {
	return r.db.Exec("github_repo_set_pending", conn.ID, nullIfEmpty(sha), conn.Owner, conn.Repo, conn.Branch)
}

// SetPendingAfter is SetPending for a push whose place among the others is not
// known: it only follows before, the commit it was pushed on, or nothing.
func (r *GitHubAppRepo) SetPendingAfter(conn *ct.GitHubRepoConnection, sha, before string) error {
	return r.db.Exec("github_repo_set_pending_after", conn.ID, sha, conn.Owner, conn.Repo, conn.Branch, before)
}

// MovePending replaces the waiting commit of conn by sha, if it still waits.
func (r *GitHubAppRepo) MovePending(conn *ct.GitHubRepoConnection, sha string) error {
	return r.db.Exec("github_repo_move_pending", conn.ID, sha, conn.Owner, conn.Repo, conn.Branch, conn.PendingSHA)
}

// ClaimPending reports whether sha was the waiting commit, and then nothing
// waits any more. Of several callers only one gets true. conn gets the time of
// the last deploy, for RestorePending.
func (r *GitHubAppRepo) ClaimPending(conn *ct.GitHubRepoConnection, sha string) (bool, error) {
	err := r.db.QueryRow("github_repo_claim_pending", conn.ID, sha).Scan(&conn.LastDeployAt)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// RestorePending undoes ClaimPending after a deploy that did not start, unless
// another commit waits or was deployed by now, or conn has changed.
func (r *GitHubAppRepo) RestorePending(conn *ct.GitHubRepoConnection, sha string) error {
	return r.db.Exec("github_repo_restore_pending", conn.ID, sha, conn.Owner, conn.Repo, conn.Branch, conn.LastDeployAt)
}

// RecordDeploy stores that sha was deployed. Another waiting commit stays.
func (r *GitHubAppRepo) RecordDeploy(id, sha string, at time.Time) error {
	return r.db.Exec("github_repo_record_deploy", id, sha, at)
}

func (r *GitHubAppRepo) DeleteConnection(appID string) error {
	return r.db.Exec("github_repo_delete", appID)
}

func nullIfEmpty(s string) interface{} {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}
