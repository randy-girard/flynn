package githubapp

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const userAgent = "flynn-github-deploy"

// Installation is a GitHub App installation (an account that installed the app).
type Installation struct {
	ID      int64   `json:"id"`
	Account Account `json:"account"`
}

// Account is the GitHub user or organization that installed the app.
type Account struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

// Repo is a repository the installation can access.
type Repo struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	CloneURL      string `json:"clone_url"`
}

// Token is a short-lived installation access token.
type Token struct {
	Token     string
	ExpiresAt time.Time
}

// Client talks to the GitHub Apps API with a JWT or installation token.
type Client struct {
	HTTP  *http.Client
	API   string
	AppID int64
	jwt   func() (string, error)
}

// NewClient builds a GitHub Apps API client. jwtFn must return a signed App JWT.
func NewClient(api string, appID int64, jwtFn func() (string, error), httpClient *http.Client) *Client {
	if api == "" {
		api = DefaultAPI
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		HTTP:  httpClient,
		API:   strings.TrimRight(api, "/"),
		AppID: appID,
		jwt:   jwtFn,
	}
}

func (c *Client) do(method, path, token, accept string, body io.Reader) ([]byte, int, error) {
	raw, code, _, err := c.request(method, path, token, accept, body)
	return raw, code, err
}

// maxPages bounds list: 100 pages of 100 items.
const maxPages = 100

// onAPI reports whether link is a URL below the API's. Scheme and host have no
// case.
func (c *Client) onAPI(link string) bool {
	api, err := url.Parse(c.API)
	if err != nil {
		return false
	}
	u, err := url.Parse(link)
	return err == nil && strings.EqualFold(u.Scheme, api.Scheme) && strings.EqualFold(u.Hostname(), api.Hostname()) && port(u) == port(api) &&
		strings.HasPrefix(u.Path, strings.TrimSuffix(api.Path, "/")+"/")
}

func port(u *url.URL) string {
	if u.Port() == "" && strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return cmp.Or(u.Port(), "80")
}

// list GETs path and every page after it and calls add with each body.
func (c *Client) list(path, token, what string, add func(raw []byte) error) error {
	for n := 0; path != ""; n++ {
		if n == maxPages {
			return fmt.Errorf("%s: more than %d pages", what, maxPages)
		}
		raw, code, header, err := c.request(http.MethodGet, path, token, "", nil)
		if err != nil {
			return err
		}
		if code != http.StatusOK {
			return fmt.Errorf("%s: HTTP %d", what, code)
		}
		if err := add(raw); err != nil {
			return fmt.Errorf("decode %s: %w", what, err)
		}
		path = nextPage(header.Get("Link"))
		// The token goes along, so never follow a link to another host.
		if path != "" && !c.onAPI(path) {
			return fmt.Errorf("%s: the next page is not on %s", what, c.API)
		}
	}
	return nil
}

// nextPage is the rel="next" URL of a Link header, or empty on the last page.
func nextPage(link string) string {
	for _, part := range strings.Split(link, ",") {
		target, params, ok := strings.Cut(part, ";")
		if !ok || !strings.Contains(params, `rel="next"`) {
			continue
		}
		return strings.Trim(strings.TrimSpace(target), "<>")
	}
	return ""
}

func (c *Client) request(method, path, token, accept string, body io.Reader) ([]byte, int, http.Header, error) {
	u := path
	if strings.HasPrefix(path, "/") {
		u = c.API + path
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, 0, nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	if accept != "" {
		req.Header.Set("Accept", accept)
	} else {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, 0, nil, err
	}
	return raw, res.StatusCode, res.Header, nil
}

func (c *Client) appJWT() (string, error) {
	if c.jwt == nil {
		return "", fmt.Errorf("GitHub App JWT signer is not configured")
	}
	return c.jwt()
}

// ListInstallations lists accounts that installed the GitHub App.
func (c *Client) ListInstallations() ([]Installation, error) {
	token, err := c.appJWT()
	if err != nil {
		return nil, err
	}
	var all []Installation
	err = c.list("/app/installations?per_page=100", token, "list GitHub App installations", func(raw []byte) error {
		var page []Installation
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		all = append(all, page...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

// InstallationToken mints a token for every repository of an installation,
// with all permissions of the App. Keep it in this process; see RepoToken.
func (c *Client) InstallationToken(installationID int64) (*Token, error) {
	return c.installationToken(installationID, "{}")
}

// tokenError is a refused request for an installation token.
type tokenError struct{ code int }

func (e *tokenError) Error() string {
	return fmt.Sprintf("GitHub installation token: HTTP %d", e.code)
}

func (c *Client) installationToken(installationID int64, body string) (*Token, error) {
	if installationID <= 0 {
		return nil, fmt.Errorf("GitHub installation id is required")
	}
	jwt, err := c.appJWT()
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installationID)
	raw, code, err := c.do(http.MethodPost, path, jwt, "", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	if code != http.StatusCreated && code != http.StatusOK {
		return nil, &tokenError{code}
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode GitHub installation token: %w", err)
	}
	if out.Token == "" {
		return nil, fmt.Errorf("GitHub installation token missing")
	}
	return &Token{Token: out.Token, ExpiresAt: out.ExpiresAt}, nil
}

// ListRepos lists repositories an installation can access.
func (c *Client) ListRepos(installationID int64) ([]Repo, error) {
	tok, err := c.InstallationToken(installationID)
	if err != nil {
		return nil, err
	}
	var all []Repo
	err = c.list("/installation/repositories?per_page=100", tok.Token, "list GitHub installation repos", func(raw []byte) error {
		var page struct {
			Repositories []Repo `json:"repositories"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		all = append(all, page.Repositories...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

// FindRepo looks up owner/repo across installations and returns the matching installation.
func (c *Client) FindRepo(owner, repo string) (*Installation, *Repo, error) {
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	insts, err := c.ListInstallations()
	if err != nil {
		return nil, nil, err
	}
	want := strings.ToLower(owner + "/" + repo)
	for i := range insts {
		repos, err := c.ListRepos(insts[i].ID)
		if err != nil {
			return nil, nil, err
		}
		for j := range repos {
			if strings.ToLower(repos[j].FullName) == want {
				return &insts[i], &repos[j], nil
			}
		}
	}
	return nil, nil, fmt.Errorf("GitHub App cannot access %s/%s; install the app on that account and grant the repository", owner, repo)
}

// StatusError is an answer of GitHub other than the wanted one.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

// NoSuchCommit reports whether err says that the branch, tag or commit is not
// there, and not that GitHub gave no answer.
func NoSuchCommit(err error) bool {
	var status *StatusError
	return errors.As(err, &status) && status.Code == http.StatusUnprocessableEntity
}

// CommitSHA resolves a branch or tag to a commit SHA. heads/<branch> is the
// branch even when a tag has the same name.
func (c *Client) CommitSHA(installationID int64, owner, repo, ref string) (string, error) {
	tok, err := c.InstallationToken(installationID)
	if err != nil {
		return "", err
	}
	path := fmt.Sprintf("/repos/%s/%s/commits/%s", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref))
	raw, code, err := c.do(http.MethodGet, path, tok.Token, "", nil)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("GitHub commit %s/%s@%s: %w", owner, repo, ref, &StatusError{Code: code})
	}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode GitHub commit: %w", err)
	}
	if out.SHA == "" {
		return "", fmt.Errorf("GitHub commit %s/%s@%s missing sha", owner, repo, ref)
	}
	return out.SHA, nil
}

// ChecksForSHA returns GitHub Checks plus combined commit status for a SHA.
func (c *Client) ChecksForSHA(installationID int64, owner, repo, sha string) (CheckState, error) {
	tok, err := c.InstallationToken(installationID)
	if err != nil {
		return "", err
	}
	runs, err := c.listCheckRuns(tok.Token, owner, repo, sha)
	if err != nil {
		return "", err
	}
	combined, statuses, err := c.listStatuses(tok.Token, owner, repo, sha)
	if err != nil {
		return "", err
	}
	if EvaluateChecks(runs, statuses, combined, true) == CheckFailed {
		return CheckFailed, nil
	}
	suites, workflows, err := c.suitesState(tok.Token, owner, repo, sha)
	if err != nil || suites != CheckPassed {
		return suites, err
	}
	return EvaluateChecks(runs, statuses, combined, workflows), nil
}

// actionsApp is the app of the check suites of GitHub Actions.
const actionsApp = "github-actions"

// suitesState judges the check suites of a commit. workflows says whether a
// workflow of GitHub Actions has checked it.
//
// The suite has the result of the workflow. The runs of its jobs do not: a job
// with continue-on-error may fail, and a job gets its run only when the jobs it
// needs are done. A workflow that is not valid has no run at all. A cancelled
// one has not passed. But one that was cancelled before it began, or that waits
// for an approval, has checked nothing and does not count.
//
// GitHub also creates a suite for every other app that may write checks. It
// stays queued without a run when the app does not use it. Those apps are judged
// by their runs, and the suite only says whether more runs will come.
func (c *Client) suitesState(token, owner, repo, sha string) (state CheckState, workflows bool, err error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/check-suites?per_page=100", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	state = CheckPassed
	err = c.list(path, token, fmt.Sprintf("GitHub check-suites %s/%s@%s", owner, repo, sha), func(raw []byte) error {
		var out struct {
			CheckSuites []struct {
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				Runs       int    `json:"latest_check_runs_count"`
				App        struct {
					Slug string `json:"slug"`
				} `json:"app"`
			} `json:"check_suites"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		for _, suite := range out.CheckSuites {
			workflow := suite.App.Slug == actionsApp
			switch {
			case suite.Runs == 0 && !workflow:
			case suite.Status != "completed":
				if state == CheckPassed {
					state = CheckPending
				}
			case !workflow:
			case suite.Runs == 0 && (suite.Conclusion == "cancelled" || suite.Conclusion == "action_required"):
			case failedConclusion(suite.Conclusion):
				state = CheckFailed
			default:
				workflows = true
			}
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return state, workflows, nil
}

// actionsJobURL is the page of a job. A run that a job reports has another one.
var actionsJobURL = regexp.MustCompile(`/actions/runs/\d+/job/\d+`)

// listCheckRuns returns all check runs but the jobs of GitHub Actions, whose
// suites say more. A run that a job reports itself is also one of GitHub
// Actions, but does not change the suite.
func (c *Client) listCheckRuns(token, owner, repo, sha string) ([]CheckRun, error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs?per_page=100", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	var runs []CheckRun
	err := c.list(path, token, fmt.Sprintf("GitHub check-runs %s/%s@%s", owner, repo, sha), func(raw []byte) error {
		var out struct {
			CheckRuns []struct {
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				DetailsURL string `json:"details_url"`
				App        struct {
					Slug string `json:"slug"`
				} `json:"app"`
			} `json:"check_runs"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		for _, r := range out.CheckRuns {
			if r.App.Slug != actionsApp || !actionsJobURL.MatchString(r.DetailsURL) {
				runs = append(runs, CheckRun{Status: r.Status, Conclusion: r.Conclusion})
			}
		}
		return nil
	})
	return runs, err
}

func (c *Client) listStatuses(token, owner, repo, sha string) (string, []CommitStatus, error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/status", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	raw, code, err := c.do(http.MethodGet, path, token, "", nil)
	if err != nil {
		return "", nil, err
	}
	if code != http.StatusOK {
		return "", nil, fmt.Errorf("GitHub commit status %s/%s@%s: HTTP %d", owner, repo, sha, code)
	}
	var out struct {
		State    string `json:"state"`
		Statuses []struct {
			State string `json:"state"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", nil, fmt.Errorf("decode GitHub commit status: %w", err)
	}
	st := make([]CommitStatus, 0, len(out.Statuses))
	for _, s := range out.Statuses {
		st = append(st, CommitStatus{State: s.State})
	}
	return out.State, st, nil
}
