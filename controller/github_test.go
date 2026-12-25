package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/redact"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/ctxhelper"
	"github.com/randy-girard/flynn/pkg/githubapp"
	"golang.org/x/net/context"
)

type memGitHubStore struct {
	mu    sync.Mutex
	cfg   *ct.GitHubAppConfig
	conns map[string]*ct.GitHubRepoConnection
}

func newMemGitHubStore() *memGitHubStore {
	return &memGitHubStore{cfg: &ct.GitHubAppConfig{}, conns: map[string]*ct.GitHubRepoConnection{}}
}

func (m *memGitHubStore) GetConfig() (*ct.GitHubAppConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *m.cfg
	return &cp, nil
}

func (m *memGitHubStore) UpdateConfig(cfg *ct.GitHubAppConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *cfg
	m.cfg = &cp
	return nil
}

func (m *memGitHubStore) GetConnection(appID string) (*ct.GitHubRepoConnection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.conns[appID]
	if !ok {
		return nil, ct.ErrNotFound
	}
	cp := *c
	return &cp, nil
}

func (m *memGitHubStore) ListByRepo(owner, repo string) ([]*ct.GitHubRepoConnection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*ct.GitHubRepoConnection
	for _, c := range m.conns {
		if strings.EqualFold(c.Owner, owner) && strings.EqualFold(c.Repo, repo) {
			cp := *c
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (m *memGitHubStore) ListAll() ([]*ct.GitHubRepoConnection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*ct.GitHubRepoConnection, 0, len(m.conns))
	for _, c := range m.conns {
		cp := *c
		out = append(out, &cp)
	}
	return out, nil
}

func (m *memGitHubStore) PutConnection(c *ct.GitHubRepoConnection) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.ID == "" {
		c.ID = "conn-" + c.AppID
	}
	cp := *c
	m.conns[c.AppID] = &cp
	return nil
}

// change applies f to the connection with this id and reports what f did.
func (m *memGitHubStore) change(id string, f func(*ct.GitHubRepoConnection) bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.conns {
		if c.ID == id {
			return f(c)
		}
	}
	return false
}

func (m *memGitHubStore) SetPending(conn *ct.GitHubRepoConnection, sha string) error {
	m.change(conn.ID, func(c *ct.GitHubRepoConnection) bool {
		if sha == "" || c.LastDeploySHA != sha {
			c.PendingSHA = sha
		}
		return true
	})
	return nil
}

func (m *memGitHubStore) SetPendingAfter(conn *ct.GitHubRepoConnection, sha, before string) error {
	m.change(conn.ID, func(c *ct.GitHubRepoConnection) bool {
		if c.LastDeploySHA != sha && (c.PendingSHA == "" || c.PendingSHA == before) {
			c.PendingSHA = sha
		}
		return true
	})
	return nil
}

func (m *memGitHubStore) MovePending(conn *ct.GitHubRepoConnection, sha string) error {
	m.change(conn.ID, func(c *ct.GitHubRepoConnection) bool {
		if c.LastDeploySHA != sha && c.PendingSHA == conn.PendingSHA {
			c.PendingSHA = sha
		}
		return true
	})
	return nil
}

func (m *memGitHubStore) ClaimPending(conn *ct.GitHubRepoConnection, sha string) (bool, error) {
	return m.change(conn.ID, func(c *ct.GitHubRepoConnection) bool {
		if c.PendingSHA != sha {
			return false
		}
		c.PendingSHA, conn.LastDeployAt = "", c.LastDeployAt
		return true
	}), nil
}

func (m *memGitHubStore) RestorePending(conn *ct.GitHubRepoConnection, sha string) error {
	m.change(conn.ID, func(c *ct.GitHubRepoConnection) bool {
		if c.PendingSHA == "" && c.LastDeployAt == conn.LastDeployAt {
			c.PendingSHA = sha
		}
		return true
	})
	return nil
}

func (m *memGitHubStore) RecordDeploy(id, sha string, at time.Time) error {
	m.change(id, func(c *ct.GitHubRepoConnection) bool {
		c.LastDeploySHA, c.LastDeployAt = sha, &at
		if c.PendingSHA == sha {
			c.PendingSHA = ""
		}
		return true
	})
	return nil
}

func (m *memGitHubStore) DeleteConnection(appID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.conns, appID)
	return nil
}

func init() { headRetry = 0 }

type fakeGitHubAPI struct {
	repoCalls int
	headCalls atomic.Int32
	insts     []githubapp.Installation
	repos     map[int64][]githubapp.Repo
	sha       string // of every ref
	headErr   error
	onChecks  func()
	checks    githubapp.CheckState
	token     string
	tokenRepo string
	findErr   error
}

func (f *fakeGitHubAPI) ListInstallations() ([]githubapp.Installation, error) {
	return f.insts, nil
}
func (f *fakeGitHubAPI) ListRepos(id int64) ([]githubapp.Repo, error) {
	f.repoCalls++
	return f.repos[id], nil
}
func (f *fakeGitHubAPI) FindRepo(owner, repo string) (*githubapp.Installation, *githubapp.Repo, error) {
	if f.findErr != nil {
		return nil, nil, f.findErr
	}
	want := strings.ToLower(owner + "/" + repo)
	for _, inst := range f.insts {
		for i := range f.repos[inst.ID] {
			if strings.ToLower(f.repos[inst.ID][i].FullName) == want {
				r := f.repos[inst.ID][i]
				in := inst
				return &in, &r, nil
			}
		}
	}
	return nil, nil, fmtError("not found")
}
func (f *fakeGitHubAPI) CommitSHA(int64, string, string, string) (string, error) {
	f.headCalls.Add(1)
	return f.sha, f.headErr
}
func (f *fakeGitHubAPI) ChecksForSHA(int64, string, string, string) (githubapp.CheckState, error) {
	if f.onChecks != nil {
		f.onChecks()
	}
	if f.checks == "" {
		return githubapp.CheckPassed, nil
	}
	return f.checks, nil
}
func (f *fakeGitHubAPI) RepoToken(_ int64, repo string) (*githubapp.Token, error) {
	f.tokenRepo = repo
	return f.InstallationToken(0)
}
func (f *fakeGitHubAPI) InstallationToken(int64) (*githubapp.Token, error) {
	tok := f.token
	if tok == "" {
		tok = "ghs_test"
	}
	return &githubapp.Token{Token: tok}, nil
}

type fmtError string

func (e fmtError) Error() string { return string(e) }

type fakeTaffy struct {
	mu    sync.Mutex
	calls []map[string]string
	env   map[string]string
	meta  map[string]string
	jobID string
}

func (f *fakeTaffy) Launch(app *ct.App, cloneURL, branch, sha string, meta, env map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.env, f.meta = env, meta
	f.calls = append(f.calls, map[string]string{"app": app.Name, "clone": cloneURL, "branch": branch, "sha": sha})
	if f.jobID == "" {
		return "job-1", nil
	}
	return f.jobID, nil
}

func jsonReq(method, path string, body []byte) *http.Request {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func testPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestGitHubAppConfigRoundTrip(t *testing.T) {
	store := newMemGitHubStore()
	api := &controllerAPI{githubStore: store, githubDomain: "example.local"}
	pemKey := testPEM(t)

	rec := httptest.NewRecorder()
	body, _ := json.Marshal(ct.GitHubAppConfig{AppID: 99, Slug: "flynn-deploy", PrivateKey: pemKey, WebhookSecret: "whsec"})
	req := jsonReq(http.MethodPut, "/github/app", body)
	api.UpdateGitHubApp(context.Background(), rec, req)
	if rec.Code != 200 {
		t.Fatalf("put %d %s", rec.Code, rec.Body.Bytes())
	}
	var got ct.GitHubAppConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.PrivateKey != "" || !got.Configured || got.AppID != 99 || got.WebhookURL == "" {
		t.Fatalf("%+v", got)
	}

	rec = httptest.NewRecorder()
	api.GetGitHubApp(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/github/app", nil))
	if rec.Code != 200 {
		t.Fatalf("get %d", rec.Code)
	}
	var wrap struct {
		Config ct.GitHubAppConfig   `json:"config"`
		Setup  githubapp.SetupGuide `json:"setup"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wrap); err != nil {
		t.Fatal(err)
	}
	if !wrap.Config.Configured || wrap.Config.PrivateKey != "" || len(wrap.Setup.Steps) != 7 {
		t.Fatalf("%+v", wrap)
	}
}

func TestGitHubConnectAndManualDeploy(t *testing.T) {
	store := newMemGitHubStore()
	gh := &fakeGitHubAPI{
		insts: []githubapp.Installation{{ID: 7, Account: githubapp.Account{Login: "acme", Type: "Organization"}}},
		repos: map[int64][]githubapp.Repo{7: {{Name: "app", FullName: "acme/app", DefaultBranch: "main"}}},
		sha:   "deadbeef",
	}
	taffy := &fakeTaffy{}
	api := &controllerAPI{githubStore: store, githubAPI: gh, taffy: taffy, githubDomain: "example.local"}
	app := &ct.App{ID: "app-1", Name: "demo"}
	ctx := context.WithValue(context.Background(), "app", app)

	rec := httptest.NewRecorder()
	body, _ := json.Marshal(ct.GitHubRepoConnection{Repo: "acme/app", AutoDeploy: true, WaitForChecks: true})
	req := jsonReq(http.MethodPut, "/apps/app-1/github", body)
	api.PutAppGitHub(ctx, rec, req)
	if rec.Code != 200 {
		t.Fatalf("connect %d %s", rec.Code, rec.Body.Bytes())
	}
	var conn ct.GitHubRepoConnection
	_ = json.Unmarshal(rec.Body.Bytes(), &conn)
	if conn.InstallationID != 7 || conn.Branch != "main" || conn.Owner != "acme" || !conn.WaitForChecks {
		t.Fatalf("%+v", conn)
	}

	rec = httptest.NewRecorder()
	api.DeployAppGitHub(ctx, rec, jsonReq(http.MethodPost, "/apps/app-1/github/deploy", []byte("{}")))
	if rec.Code != 200 {
		t.Fatalf("deploy %d %s", rec.Code, rec.Body.Bytes())
	}
	if len(taffy.calls) != 1 || taffy.calls[0]["sha"] != "deadbeef" {
		t.Fatalf("taffy %+v", taffy.calls)
	}
	// The token goes in the job's env, not in its args or meta, and covers
	// only this repo.
	if taffy.calls[0]["clone"] != "https://github.com/acme/app.git" || taffy.meta["clone_url"] != taffy.calls[0]["clone"] {
		t.Fatalf("clone %s meta %v", taffy.calls[0]["clone"], taffy.meta)
	}
	if want := githubapp.GitAuthEnv("https://github.com/acme/app.git", "ghs_test"); !reflect.DeepEqual(taffy.env, want) || gh.tokenRepo != "app" {
		t.Fatalf("env %v repo %q", taffy.env, gh.tokenRepo)
	}
}

// PLAT-08: only the commit a push is waiting on may be deployed by a check
// event. Re-running CI on an older commit must not roll the app back.
func TestGitHubChecksDeployOnlyThePendingSHA(t *testing.T) {
	suite := func(sha, branch string) []byte {
		return []byte(`{"action":"completed","check_suite":{"head_sha":"` + sha + `","head_branch":"` + branch + `","status":"completed","conclusion":"success"},"repository":{"name":"app","owner":{"login":"acme"}}}`)
	}
	for _, tc := range []struct {
		name, pending, sha, branch string
		state                      githubapp.CheckState
		deployed                   bool
		left                       string
	}{
		{"pending", "abc", "abc", "main", githubapp.CheckPassed, true, ""},
		// The same commit was first pushed to another branch, whose suite it is.
		{"pending, suite of another branch", "abc", "abc", "topic", githubapp.CheckPassed, true, ""},
		{"nothing pending", "", "old", "main", githubapp.CheckPassed, false, ""},
		{"nothing pending, running", "", "old", "main", githubapp.CheckPending, false, ""},
		{"nothing pending, no branch", "", "old", "", githubapp.CheckPassed, false, ""},
		{"another commit pending", "abc", "old", "main", githubapp.CheckPassed, false, "abc"},
		// A failed run can be run again.
		{"failed", "abc", "abc", "main", githubapp.CheckFailed, false, "abc"},
	} {
		store := newMemGitHubStore()
		_ = store.PutConnection(&ct.GitHubRepoConnection{
			AppID: "app-1", InstallationID: 7, Owner: "acme", Repo: "app", Branch: "main", AutoDeploy: true, WaitForChecks: true, PendingSHA: tc.pending,
		})
		taffy := &fakeTaffy{}
		api := &controllerAPI{githubStore: store, githubAPI: &fakeGitHubAPI{sha: "abc", checks: tc.state}, taffy: taffy}
		if err := api.handleGitHubChecks(githubapp.EventCheckSuite, suite(tc.sha, tc.branch)); err != nil {
			t.Fatal(err)
		}
		conn, _ := store.GetConnection("app-1")
		if (len(taffy.calls) == 1) != tc.deployed || conn.PendingSHA != tc.left {
			t.Errorf("%s: deploys %v, pending %q", tc.name, taffy.calls, conn.PendingSHA)
		}
	}
}

func ghSuite(sha string) []byte {
	return []byte(`{"action":"completed","check_suite":{"head_sha":"` + sha + `","head_branch":"main","status":"completed","conclusion":"success"},"repository":{"name":"app","owner":{"login":"acme"}}}`)
}

func ghPush(sha, extra string) []byte {
	return []byte(`{"ref":"refs/heads/main",` + extra + `"after":"` + sha + `","repository":{"name":"app","owner":{"login":"acme"}}}`)
}

// hookTaffy calls hook in the middle of a launch.
type hookTaffy struct {
	mu   sync.Mutex
	hook func(app, sha string) error
	done []string
}

func (h *hookTaffy) Launch(app *ct.App, _, _, sha string, _, _ map[string]string) (string, error) {
	if h.hook != nil {
		if err := h.hook(app.ID, sha); err != nil {
			return "", err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.done = append(h.done, app.ID+" "+sha)
	return "job-1", nil
}

func waitingApps(t *testing.T, pending string, apps ...string) (*memGitHubStore, *hookTaffy, *controllerAPI) {
	t.Helper()
	store, taffy := newMemGitHubStore(), &hookTaffy{}
	for _, id := range apps {
		if err := store.PutConnection(&ct.GitHubRepoConnection{
			AppID: id, InstallationID: 7, Owner: "acme", Repo: "app", Branch: "main", AutoDeploy: true, WaitForChecks: true, PendingSHA: pending,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return store, taffy, &controllerAPI{githubStore: store, githubAPI: &fakeGitHubAPI{sha: pending, checks: githubapp.CheckPassed}, taffy: taffy}
}

func pendingOf(t *testing.T, store *memGitHubStore, app string) string {
	t.Helper()
	conn, err := store.GetConnection(app)
	if err != nil {
		t.Fatal(err)
	}
	return conn.PendingSHA
}

// Each kind of check event names its commit in another place.
func TestGitHubCheckEventsNameTheCommit(t *testing.T) {
	const repo = `"repository":{"name":"app","owner":{"login":"acme"}}}`
	for name, tc := range map[string]struct {
		event, body string
		deployed    bool
	}{
		"suite":       {githubapp.EventCheckSuite, `{"action":"completed","check_suite":{"head_sha":"abc","status":"completed"},` + repo, true},
		"open suite":  {githubapp.EventCheckSuite, `{"action":"requested","check_suite":{"head_sha":"abc","status":"queued"},` + repo, false},
		"run":         {githubapp.EventCheckRun, `{"action":"completed","check_run":{"head_sha":"abc","status":"completed","conclusion":"success"},` + repo, true},
		"open run":    {githubapp.EventCheckRun, `{"action":"created","check_run":{"head_sha":"abc","status":"queued"},` + repo, false},
		"status":      {githubapp.EventStatus, `{"sha":"abc","state":"success",` + repo, true},
		"open status": {githubapp.EventStatus, `{"sha":"abc","state":"pending",` + repo, false},
	} {
		store, taffy, api := waitingApps(t, "abc", "app-1")
		if err := api.handleGitHubChecks(tc.event, []byte(tc.body)); err != nil {
			t.Fatal(err)
		}
		conn, _ := store.GetConnection("app-1")
		if (len(taffy.done) == 1) != tc.deployed || (conn.LastDeploySHA == "abc") != tc.deployed {
			t.Errorf("%s: deployed %v, last %q", name, taffy.done, conn.LastDeploySHA)
		}
	}
}

// GitHub sends the last check_run and its check_suite together.
func TestGitHubChecksDeployOnceForEventsAtTheSameTime(t *testing.T) {
	_, taffy, api := waitingApps(t, "abc", "app-1")
	// All of them know that the checks passed before one takes the commit.
	var wg, asked sync.WaitGroup
	asked.Add(5)
	api.githubAPI.(*fakeGitHubAPI).onChecks = func() { asked.Done(); asked.Wait() }
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("abc")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(taffy.done) != 1 {
		t.Errorf("one commit was deployed %d times", len(taffy.done))
	}
}

// Finishing the deploy of one commit must not forget a commit that was pushed
// while it was launched, or that waits while somebody deploys another by hand.
func TestGitHubDeployKeepsANewerPendingCommit(t *testing.T) {
	store, taffy, api := waitingApps(t, "a", "app-1")
	taffy.hook = func(_, sha string) error {
		return store.SetPending(&ct.GitHubRepoConnection{ID: "conn-app-1"}, "b")
	}
	if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("a")); err != nil {
		t.Fatal(err)
	}
	if got := pendingOf(t, store, "app-1"); len(taffy.done) != 1 || got != "b" {
		t.Errorf("deployed %v, pending %q, want b", taffy.done, got)
	}
	taffy.hook = nil
	if _, err := api.deployGitHub(&ct.App{ID: "app-1", Name: "app-1"}, "main", "old", false); err != nil {
		t.Fatal(err)
	}
	if got := pendingOf(t, store, "app-1"); got != "b" {
		t.Errorf("after a deploy by hand: pending %q, want b", got)
	}
}

// Many apps can deploy one repository. A failure of one is reported, does not
// stop the others, and leaves its commit pending.
func TestGitHubWebhookFailureOfOneApp(t *testing.T) {
	for name, handle := range map[string]func(*controllerAPI) error{
		"checks": func(api *controllerAPI) error {
			return api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("abc"))
		},
		"push": func(api *controllerAPI) error { return api.handleGitHubPush(ghPush("abc", "")) },
	} {
		store, taffy, api := waitingApps(t, "abc", "app-1", "app-2", "app-3")
		taffy.hook = func(app, _ string) error {
			if app != "app-3" {
				return fmtError("no host for " + app)
			}
			return nil
		}
		err := handle(api)
		if err == nil || !strings.Contains(err.Error(), "app-1") || !strings.Contains(err.Error(), "app-2") {
			t.Errorf("%s: error %v", name, err)
		}
		if len(taffy.done) != 1 || taffy.done[0] != "app-3 abc" {
			t.Errorf("%s: deployed %v", name, taffy.done)
		}
		for app, want := range map[string]string{"app-1": "abc", "app-2": "abc", "app-3": ""} {
			if got := pendingOf(t, store, app); got != want {
				t.Errorf("%s: %s pending %q, want %q", name, app, got, want)
			}
		}
	}
}

// GitHub may deliver an event late, twice or after a newer one, and the event
// then has a commit that is no longer the head of the branch.
func TestGitHubPushDeploysTheHeadOfTheBranch(t *testing.T) {
	at := time.Now()
	for _, tc := range []struct {
		name          string
		wait          bool
		push, before  string
		heads         []string
		last, pending string
		deployed      string
		left          string
	}{
		{name: "newest", push: "c", heads: []string{"c"}, deployed: "c"},
		{name: "older", push: "b", heads: []string{"c"}},
		{name: "the head is not there yet", push: "c", before: "b", heads: []string{"b", "c"}, deployed: "c"},
		{name: "taken back", push: "c", before: "b", heads: []string{"b"}},
		{name: "two behind", push: "c", before: "b", heads: []string{"a", "a", "c"}, last: "a", deployed: "c"},
		{name: "one error", push: "c", heads: []string{"502", "c"}, deployed: "c"},
		{name: "new branch that is not there yet", push: "c", heads: []string{"422", "c"}, deployed: "c"},
		{name: "waiting, newest", wait: true, push: "c", heads: []string{"c"}, deployed: "c"},
		{name: "waiting, older before newest", wait: true, push: "b", heads: []string{"c"}, deployed: "c"},
		{name: "waiting, older after newest was deployed", wait: true, push: "b", heads: []string{"c"}, last: "c"},
		// Its older event was late and has deployed it.
		{name: "waiting, newest was deployed", wait: true, push: "c", heads: []string{"c"}, last: "c"},
		{name: "newest again", push: "c", heads: []string{"c"}, last: "c", deployed: "c"},
		{name: "waiting, pushed again during the checks", wait: true, push: "c", heads: []string{"c", "d"}, left: "c"},
		{name: "waiting, two behind", wait: true, push: "c", before: "b", heads: []string{"a", "a", "c"}, last: "a", deployed: "c"},
		{name: "waiting, one error", wait: true, push: "c", heads: []string{"502", "c"}, deployed: "c"},
		{name: "waiting, old answer after the checks", wait: true, push: "c", heads: []string{"c", "b", "c"}, deployed: "c"},
		{name: "waiting, error after the checks", wait: true, push: "c", heads: []string{"c", "502", "c"}, deployed: "c"},
	} {
		store, taffy, api := waitingApps(t, tc.pending, "app-1")
		conn := store.conns["app-1"]
		conn.WaitForChecks = tc.wait
		if tc.last != "" {
			conn.LastDeploySHA, conn.LastDeployAt = tc.last, &at
		}
		api.githubAPI = &headAPI{fakeGitHubAPI: &fakeGitHubAPI{checks: githubapp.CheckPassed}, heads: tc.heads}
		if err := api.handleGitHubPush(ghPush(tc.push, `"before":"`+tc.before+`",`)); err != nil {
			t.Fatal(err)
		}
		want := []string(nil)
		if tc.deployed != "" {
			want = []string{"app-1 " + tc.deployed}
		}
		if got := pendingOf(t, store, "app-1"); !reflect.DeepEqual(taffy.done, want) || got != tc.left {
			t.Errorf("%s: deployed %v, pending %q", tc.name, taffy.done, got)
		}
	}
}

// headAPI answers with one of heads after the other, and then with the last.
type headAPI struct {
	*fakeGitHubAPI
	heads []string
	tag   string
}

func (h *headAPI) CommitSHA(_ int64, _, _, ref string) (string, error) {
	if !strings.HasPrefix(ref, "heads/") { // a tag may have the same name
		if h.tag != "" {
			return h.tag, nil
		}
		return "", &githubapp.StatusError{Code: http.StatusUnprocessableEntity}
	}
	head := h.heads[0]
	if len(h.heads) > 1 {
		h.heads = h.heads[1:]
	}
	if code, err := strconv.Atoi(head); err == nil {
		return "", &githubapp.StatusError{Code: code}
	}
	return head, nil
}

// The commit waits even when GitHub cannot say whether it is the newest one: its
// checks end later.
func TestGitHubPushIsKeptWhenTheHeadCannotBeRead(t *testing.T) {
	store, taffy, api := waitingApps(t, "", "app-1")
	api.githubAPI.(*fakeGitHubAPI).headErr = fmtError("GitHub is down")
	if err := api.handleGitHubPush(ghPush("abc", "")); err == nil {
		t.Error("no error")
	}
	if got := pendingOf(t, store, "app-1"); got != "abc" || len(taffy.done) != 0 {
		t.Errorf("pending %q, deployed %v", got, taffy.done)
	}
}

// Nobody knows then whether the event is late.
func TestGitHubPushWithoutTheHeadDoesNotReplaceANewerCommit(t *testing.T) {
	for _, tc := range []struct{ name, pending, sha, before, want string }{
		{"follows the waiting one", "b", "c", "b", "c"},
		{"late", "c", "b", "a", "c"},
	} {
		store, taffy, api := waitingApps(t, tc.pending, "app-1")
		gh := api.githubAPI.(*fakeGitHubAPI)
		gh.headErr = &githubapp.StatusError{Code: http.StatusBadGateway}
		if err := api.handleGitHubPush(ghPush(tc.sha, `"before":"`+tc.before+`",`)); err == nil {
			t.Error("no error")
		}
		if got := pendingOf(t, store, "app-1"); got != tc.want || len(taffy.done) != 0 {
			t.Errorf("%s: pending %q, deployed %v", tc.name, got, taffy.done)
		}
		gh.sha, gh.headErr = "c", nil
		for _, sha := range []string{"b", "c", "c"} {
			if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite(sha)); err != nil {
				t.Fatal(err)
			}
		}
		if got := strings.Join(taffy.done, ","); got != "app-1 c" {
			t.Errorf("%s: deployed %s", tc.name, got)
		}
	}
	// The branch was deleted before GitHub sent the push.
	store, _, api := waitingApps(t, "", "app-1")
	api.githubAPI.(*fakeGitHubAPI).headErr = &githubapp.StatusError{Code: http.StatusUnprocessableEntity}
	if err := api.handleGitHubPush(ghPush("abc", "")); err == nil || pendingOf(t, store, "app-1") != "" {
		t.Errorf("%v, pending %q", err, pendingOf(t, store, "app-1"))
	}
}

// An older commit waits because the event of the newest one came to nothing.
func TestGitHubChecksOfTheHeadReplaceAnOlderPendingCommit(t *testing.T) {
	store, taffy, api := waitingApps(t, "b", "app-1", "app-2")
	store.conns["app-2"].PendingSHA = ""
	gh := api.githubAPI.(*fakeGitHubAPI)
	gh.sha = "c"
	run := []byte(`{"action":"completed","check_run":{"head_sha":"c","status":"completed"},"repository":{"name":"app","owner":{"login":"acme"}}}`)
	if err := api.handleGitHubChecks(githubapp.EventCheckRun, run); err != nil || gh.headCalls.Load() != 0 {
		t.Fatalf("GitHub was asked for every check run: %v", err)
	}
	gh.headErr = fmtError("GitHub is down")
	if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("c")); err == nil || pendingOf(t, store, "app-1") != "b" || gh.headCalls.Load() != 3 {
		t.Errorf("%v, pending %q, %d requests", err, pendingOf(t, store, "app-1"), gh.headCalls.Load())
	}
	gh.headErr = nil
	if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("topic")); err != nil || pendingOf(t, store, "app-1") != "b" {
		t.Errorf("%v, pending %q", err, pendingOf(t, store, "app-1"))
	}
	if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("c")); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(taffy.done, ","); got != "app-1 c" {
		t.Errorf("deployed %s", got)
	}
}

// GitHub gives up after ten seconds, and reading the head can take four.
func TestGitHubChecksReadTheHeadOnceForAllApps(t *testing.T) {
	for sha, want := range map[string]struct{ calls, deploys int }{
		"c":     {3 + 3 + 3, 3}, // for each of two installations, and before each deploy
		"topic": {2, 0},
	} {
		store, taffy, api := waitingApps(t, "b", "app-1", "app-2", "app-3")
		store.conns["app-3"].InstallationID = 8
		gh := api.githubAPI.(*fakeGitHubAPI)
		gh.sha = "c"
		if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite(sha)); err != nil || len(taffy.done) != want.deploys || int(gh.headCalls.Load()) != want.calls {
			t.Errorf("%s: %v, deployed %v, %d requests", sha, err, taffy.done, gh.headCalls.Load())
		}
	}
}

// The suite and a status end within seconds of each other. While one reads the
// head, the other launches the deploy.
func TestGitHubChecksDeployAnOlderPendingCommitOnce(t *testing.T) {
	store, taffy, api := waitingApps(t, "b", "app-1")
	api.githubAPI = &pushDuringHead{fakeGitHubAPI: &fakeGitHubAPI{checks: githubapp.CheckPassed}, push: func() {
		// The first event has claimed the commit, and its launch runs.
		store.conns["app-1"].PendingSHA = ""
		taffy.done = append(taffy.done, "app-1 c")
	}}
	if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("c")); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(taffy.done, ","); got != "app-1 c" {
		t.Errorf("deployed %s", got)
	}
}

// The same in a repository whose CI sends only commit statuses.
func TestGitHubStatusOfTheHeadReplacesAnOlderPendingCommit(t *testing.T) {
	store, taffy, api := waitingApps(t, "b", "app-1")
	api.githubAPI.(*fakeGitHubAPI).sha = "c"
	status := []byte(`{"sha":"c","state":"success","repository":{"name":"app","owner":{"login":"acme"}}}`)
	if err := api.handleGitHubChecks(githubapp.EventStatus, status); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(taffy.done, ","); got != "app-1 c" || pendingOf(t, store, "app-1") != "" {
		t.Errorf("deployed %q, pending %q", got, pendingOf(t, store, "app-1"))
	}
}

// The checks of the commit before end right after a push, while GitHub can still
// answer with that commit. It must not take the place of the newest one.
func TestGitHubChecksOfTheCommitBeforeThePush(t *testing.T) {
	defer func(d time.Duration) { headRetry = d }(headRetry)
	headRetry = time.Millisecond
	for _, heads := range [][]string{{"d"}, {"c", "d"}, {"c", "c", "d"}} {
		store, taffy, api := waitingApps(t, "d", "app-1")
		gh := &headAPI{fakeGitHubAPI: &fakeGitHubAPI{checks: githubapp.CheckPassed}, heads: heads}
		api.githubAPI = gh
		if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("c")); err != nil {
			t.Fatal(err)
		}
		if got := pendingOf(t, store, "app-1"); got != "d" || len(taffy.done) != 0 {
			t.Errorf("%v: deployed %q, pending %q", heads, taffy.done, got)
		}
		if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("d")); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(taffy.done, ","); got != "app-1 d" {
			t.Errorf("%v: deployed %q", heads, got)
		}
	}
	// The push comes while GitHub is asked.
	store, taffy, api := waitingApps(t, "b", "app-1")
	gh := &pushDuringHead{fakeGitHubAPI: &fakeGitHubAPI{checks: githubapp.CheckPassed}, push: func() { store.conns["app-1"].PendingSHA = "d" }}
	api.githubAPI = gh
	if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("c")); err != nil {
		t.Fatal(err)
	}
	if got := pendingOf(t, store, "app-1"); got != "d" || len(taffy.done) != 0 {
		t.Errorf("deployed %q, pending %q", taffy.done, got)
	}
}

type pushDuringHead struct {
	*fakeGitHubAPI
	push func()
}

func (h *pushDuringHead) CommitSHA(int64, string, string, string) (string, error) {
	if h.push != nil {
		h.push()
	}
	h.push = nil
	return "c", nil
}

// GitHub gives up after ten seconds.
func TestGitHubPushReadsTheHeadOnceForAllApps(t *testing.T) {
	store, taffy, api := waitingApps(t, "", "app-1", "app-2", "app-3")
	for _, c := range store.conns {
		c.WaitForChecks = false
	}
	store.conns["app-3"].InstallationID = 8
	gh := api.githubAPI.(*fakeGitHubAPI)
	gh.sha = "abc"
	if err := api.handleGitHubPush(ghPush("abc", "")); err != nil || len(taffy.done) != 3 || gh.headCalls.Load() != 2 {
		t.Errorf("%v, deployed %v, %d requests", err, taffy.done, gh.headCalls.Load())
	}
}

func TestGitHubManualDeployTakesTheBranchBeforeTheTag(t *testing.T) {
	_, taffy, api := waitingApps(t, "", "app-1")
	gh := &headAPI{fakeGitHubAPI: &fakeGitHubAPI{}, heads: []string{"c"}, tag: "t"}
	api.githubAPI = gh
	for _, tc := range []struct{ branch, head, want string }{{"", "c", "c"}, {"v1", "422", "t"}, {"v1", "502", ""}} {
		taffy.done, gh.heads = nil, []string{tc.head}
		_, err := api.deployGitHub(&ct.App{ID: "app-1", Name: "app-1"}, tc.branch, "", false)
		if got := strings.Join(taffy.done, ","); (err == nil) != (tc.want != "") || strings.TrimPrefix(got, "app-1 ") != tc.want {
			t.Errorf("%+v: %v, deployed %s", tc, err, got)
		}
	}
}

// Nothing is left to deploy from a branch that is gone.
func TestGitHubPushOfADeletedBranchDropsThePendingCommit(t *testing.T) {
	store, taffy, api := waitingApps(t, "abc", "app-1")
	topic := bytes.Replace(ghPush("0000", `"deleted":true,`), []byte("heads/main"), []byte("heads/topic"), 1)
	if err := api.handleGitHubPush(topic); err != nil {
		t.Fatal(err)
	}
	if got := pendingOf(t, store, "app-1"); got != "abc" {
		t.Errorf("another branch: pending %q", got)
	}
	// The branch can be there again when the event arrives.
	if err := api.handleGitHubPush(ghPush("0000", `"deleted":true,`)); err != nil || pendingOf(t, store, "app-1") != "abc" {
		t.Errorf("late event: %v, pending %q", err, pendingOf(t, store, "app-1"))
	}
	gh := api.githubAPI.(*fakeGitHubAPI)
	gh.headErr = &githubapp.StatusError{Code: http.StatusBadGateway}
	if err := api.handleGitHubPush(ghPush("0000", `"deleted":true,`)); err == nil || pendingOf(t, store, "app-1") != "abc" {
		t.Errorf("GitHub is down: %v, pending %q", err, pendingOf(t, store, "app-1"))
	}
	gh.headErr = &githubapp.StatusError{Code: http.StatusUnprocessableEntity}
	before := gh.headCalls.Load()
	if err := api.handleGitHubPush(ghPush("0000", `"deleted":true,`)); err != nil || gh.headCalls.Load() != before+1 {
		t.Fatal(err, gh.headCalls.Load()-before)
	}
	if err := api.handleGitHubChecks(githubapp.EventCheckSuite, ghSuite("abc")); err != nil {
		t.Fatal(err)
	}
	if got := pendingOf(t, store, "app-1"); got != "" || len(taffy.done) != 0 {
		t.Errorf("pending %q, deployed %v", got, taffy.done)
	}
}

// Everybody who may see the taffy app sees the arguments of its jobs.
func TestTaffyJobHasTheTokenInItsEnvironmentOnly(t *testing.T) {
	const url = "https://github.com/acme/app.git"
	env := githubapp.GitAuthEnv(url, "ghs_secret")
	job := taffyJob("release-1", &ct.App{ID: "app-1", Name: "web"}, url, "main", "abc", map[string]string{"clone_url": url}, env)
	if want := []string{"/bin/taffy", "web", url, "main", "abc"}; !reflect.DeepEqual(job.Args, want) {
		t.Errorf("args %q, want %q", job.Args, want)
	}
	if job.ReleaseID != "release-1" || !job.ReleaseEnv || !reflect.DeepEqual(job.Env, env) || job.Meta["clone_url"] != url {
		t.Errorf("job %+v", job)
	}
	// The controller writes requests to its audit log.
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("ghs_secret")) {
		t.Fatal("the job has no token")
	}
	clean, err := redact.JSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"ghs_secret", base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_secret"))} {
		if bytes.Contains(clean, []byte(secret)) {
			t.Errorf("the audit log would have %s", clean)
		}
	}
}

func TestGitHubWebhookPushAndChecks(t *testing.T) {
	store := newMemGitHubStore()
	_ = store.UpdateConfig(&ct.GitHubAppConfig{AppID: 1, WebhookSecret: "whsec", PrivateKey: "x"})
	_ = store.PutConnection(&ct.GitHubRepoConnection{
		AppID: "app-1", InstallationID: 7, Owner: "acme", Repo: "app", Branch: "main", AutoDeploy: true, WaitForChecks: true,
	})
	gh := &fakeGitHubAPI{sha: "abc", checks: githubapp.CheckPending, token: "tok"}
	taffy := &fakeTaffy{}
	api := &controllerAPI{githubStore: store, githubAPI: gh, taffy: taffy}

	sign := func(body []byte) string {
		mac := hmac.New(sha256.New, []byte("whsec"))
		mac.Write(body)
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	post := func(event string, body []byte) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(body))
		req.Header.Set(githubapp.HeaderEvent, event)
		req.Header.Set(githubapp.HeaderSignature, sign(body))
		api.GitHubWebhook(context.Background(), rec, req)
		return rec
	}

	push := []byte(`{"ref":"refs/heads/main","after":"abc","repository":{"name":"app","full_name":"acme/app","owner":{"login":"acme"}},"installation":{"id":7}}`)
	if rec := post(githubapp.EventPush, push); rec.Code != 200 {
		t.Fatalf("push %d %s", rec.Code, rec.Body.Bytes())
	}
	if len(taffy.calls) != 0 {
		t.Fatalf("should wait for checks: %+v", taffy.calls)
	}
	conn, _ := store.GetConnection("app-1")
	if conn.PendingSHA != "abc" {
		t.Fatalf("pending %s", conn.PendingSHA)
	}

	gh.checks = githubapp.CheckPassed
	suite := []byte(`{"action":"completed","check_suite":{"head_sha":"abc","head_branch":"main","status":"completed","conclusion":"success"},"repository":{"name":"app","owner":{"login":"acme"}},"installation":{"id":7}}`)
	if rec := post(githubapp.EventCheckSuite, suite); rec.Code != 200 {
		t.Fatalf("suite %d %s", rec.Code, rec.Body.Bytes())
	}
	if len(taffy.calls) != 1 || taffy.calls[0]["sha"] != "abc" {
		t.Fatalf("deploy after checks %+v", taffy.calls)
	}

	bad := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(push))
	req.Header.Set(githubapp.HeaderEvent, githubapp.EventPush)
	req.Header.Set(githubapp.HeaderSignature, "sha256=00")
	api.GitHubWebhook(context.Background(), bad, req)
	if bad.Code != 401 {
		t.Fatalf("bad sig %d", bad.Code)
	}
}

func TestGitHubWebhookPingAndAutoDeployWithoutChecks(t *testing.T) {
	store := newMemGitHubStore()
	_ = store.UpdateConfig(&ct.GitHubAppConfig{WebhookSecret: "s"})
	_ = store.PutConnection(&ct.GitHubRepoConnection{
		AppID: "app-1", InstallationID: 7, Owner: "acme", Repo: "app", Branch: "main", AutoDeploy: true,
	})
	taffy := &fakeTaffy{}
	api := &controllerAPI{githubStore: store, githubAPI: &fakeGitHubAPI{sha: "fff", token: "t"}, taffy: taffy}
	body := []byte(`{"zen":"ok"}`)
	mac := hmac.New(sha256.New, []byte("s"))
	mac.Write(body)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(body))
	req.Header.Set(githubapp.HeaderEvent, githubapp.EventPing)
	req.Header.Set(githubapp.HeaderSignature, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	api.GitHubWebhook(context.Background(), rec, req)
	if rec.Code != 200 {
		t.Fatalf("ping %d", rec.Code)
	}

	push := []byte(`{"ref":"refs/heads/main","after":"fff","repository":{"name":"app","owner":{"login":"acme"}}}`)
	mac = hmac.New(sha256.New, []byte("s"))
	mac.Write(push)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/github/webhook", bytes.NewReader(push))
	req.Header.Set(githubapp.HeaderEvent, githubapp.EventPush)
	req.Header.Set(githubapp.HeaderSignature, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	api.GitHubWebhook(context.Background(), rec, req)
	if rec.Code != 200 || len(taffy.calls) != 1 {
		t.Fatalf("auto deploy %d %+v %s", rec.Code, taffy.calls, rec.Body.Bytes())
	}
}

func TestGitHubUpdatePreservesSecrets(t *testing.T) {
	store := newMemGitHubStore()
	pemKey := testPEM(t)
	api := &controllerAPI{githubStore: store}
	rec := httptest.NewRecorder()
	body, _ := json.Marshal(ct.GitHubAppConfig{AppID: 1, PrivateKey: pemKey, WebhookSecret: "keep"})
	api.UpdateGitHubApp(context.Background(), rec, jsonReq(http.MethodPut, "/github/app", body))
	if rec.Code != 200 {
		t.Fatalf("%s", rec.Body.Bytes())
	}
	rec = httptest.NewRecorder()
	api.UpdateGitHubApp(context.Background(), rec, jsonReq(http.MethodPut, "/github/app", []byte(`{"app_id":1,"slug":"x"}`)))
	cfg, _ := store.GetConfig()
	if cfg.PrivateKey != pemKey || cfg.WebhookSecret != "keep" || cfg.Slug != "x" {
		t.Fatalf("%+v", cfg)
	}
}

func TestParseGitHubAppID(t *testing.T) {
	id, err := parseGitHubAppID("12")
	if err != nil || id != 12 {
		t.Fatalf("%d %v", id, err)
	}
	if _, err := parseGitHubAppID(""); err == nil {
		t.Fatal("empty")
	}
}

func githubListAPI() *controllerAPI {
	store := newMemGitHubStore()
	_ = store.PutConnection(&ct.GitHubRepoConnection{AppID: "app-1", InstallationID: 3, Owner: "acme", Repo: "app"})
	return &controllerAPI{
		githubStore: store,
		githubAPI: &fakeGitHubAPI{
			insts: []githubapp.Installation{
				{ID: 3, Account: githubapp.Account{Login: "acme", Type: "Organization"}},
				{ID: 9, Account: githubapp.Account{Login: "other", Type: "User"}},
			},
			repos: map[int64][]githubapp.Repo{
				3: {{Name: "app", FullName: "acme/app", DefaultBranch: "master"}},
				9: {{Name: "secret", FullName: "other/secret", DefaultBranch: "main", Private: true}},
			},
		},
	}
}

func tokenCtx(tok *authorizer.Token) context.Context {
	return context.WithValue(context.Background(), authz.TokenContextKey, tok)
}

func installationReposCtx(tok *authorizer.Token, id string) context.Context {
	ctx := tokenCtx(tok)
	return ctxhelper.NewContextParams(ctx, httprouter.Params{{Key: "installation_id", Value: id}})
}

func TestGitHubListInstallations(t *testing.T) {
	api := githubListAPI()
	rec := httptest.NewRecorder()
	api.ListGitHubInstallations(context.Background(), rec, httptest.NewRequest(http.MethodGet, "/github/installations", nil))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.Bytes())
	}
	var insts []ct.GitHubInstallation
	_ = json.Unmarshal(rec.Body.Bytes(), &insts)
	if len(insts) != 2 {
		t.Fatalf("unauthenticated/admin catalog = %+v, want both installations", insts)
	}
}

func TestGitHubListInstallationsFiltersToLinkedApps(t *testing.T) {
	api := githubListAPI()
	tok := &authorizer.Token{AppGrants: []authorizer.AppGrant{{AppID: "app-1", Permissions: []string{"app:github:write"}}}}
	rec := httptest.NewRecorder()
	api.ListGitHubInstallations(tokenCtx(tok), rec, httptest.NewRequest(http.MethodGet, "/github/installations", nil))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.Bytes())
	}
	var insts []ct.GitHubInstallation
	_ = json.Unmarshal(rec.Body.Bytes(), &insts)
	if len(insts) != 1 || insts[0].ID != 3 || insts[0].Login != "acme" {
		t.Fatalf("filtered catalog = %+v, want only acme (3)", insts)
	}

	rec = httptest.NewRecorder()
	api.ListGitHubInstallationRepos(installationReposCtx(tok, "3"), rec, httptest.NewRequest(http.MethodGet, "/github/installations/3/repos", nil))
	if rec.Code != 200 {
		t.Fatalf("linked repos %d %s", rec.Code, rec.Body.Bytes())
	}
	var repos []ct.GitHubRepo
	_ = json.Unmarshal(rec.Body.Bytes(), &repos)
	if len(repos) != 1 || repos[0].FullName != "acme/app" {
		t.Fatalf("linked repos = %+v", repos)
	}

	rec = httptest.NewRecorder()
	api.ListGitHubInstallationRepos(installationReposCtx(tok, "9"), rec, httptest.NewRequest(http.MethodGet, "/github/installations/9/repos", nil))
	if rec.Code != 200 {
		t.Fatalf("unlinked repos %d %s", rec.Code, rec.Body.Bytes())
	}
	repos = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &repos)
	if len(repos) != 0 {
		t.Fatalf("unlinked installation must not list repos: %+v", repos)
	}
}

// A non-admin with github:write and no linked app has nothing to list. The
// fallback has no installation owners, so "no links yet" must not open the
// whole GitHub App catalog (NEW-41).
func TestGitHubListInstallationsNoLinkedAppsSeesNothing(t *testing.T) {
	for _, perm := range []string{"app:github:write", "app:write"} {
		api := githubListAPI()
		gh := api.githubAPI.(*fakeGitHubAPI)
		tok := &authorizer.Token{UserID: "u-new", AppGrants: []authorizer.AppGrant{{AppID: "app-new", Permissions: []string{perm}}}}
		rec := httptest.NewRecorder()
		api.ListGitHubInstallations(tokenCtx(tok), rec, httptest.NewRequest(http.MethodGet, "/github/installations", nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", perm, rec.Code, rec.Body.Bytes())
		}
		var insts []ct.GitHubInstallation
		_ = json.Unmarshal(rec.Body.Bytes(), &insts)
		if len(insts) != 0 {
			t.Fatalf("%s: a caller with no linked app must not see the catalog: %+v", perm, insts)
		}

		for _, id := range []string{"3", "9"} {
			rec = httptest.NewRecorder()
			api.ListGitHubInstallationRepos(installationReposCtx(tok, id), rec, httptest.NewRequest(http.MethodGet, "/github/installations/"+id+"/repos", nil))
			if rec.Code != 200 {
				t.Fatalf("%s: repos %s %d %s", perm, id, rec.Code, rec.Body.Bytes())
			}
			var repos []ct.GitHubRepo
			_ = json.Unmarshal(rec.Body.Bytes(), &repos)
			if len(repos) != 0 {
				t.Fatalf("%s: installation %s repos leaked: %+v", perm, id, repos)
			}
		}
		if gh.repoCalls != 0 {
			t.Fatalf("%s: GitHub was asked for repos %d times for a caller with no installation", perm, gh.repoCalls)
		}
	}
}

// A grant that names the app by something other than its id links nothing.
func TestGitHubListInstallationsMatchesGrantByExactAppID(t *testing.T) {
	api := githubListAPI()
	tok := &authorizer.Token{AppGrants: []authorizer.AppGrant{
		{AppID: "", Permissions: []string{"app:github:write"}},
		{AppID: "app-1", Permissions: []string{"app:github:read"}},
	}}
	rec := httptest.NewRecorder()
	api.ListGitHubInstallations(tokenCtx(tok), rec, httptest.NewRequest(http.MethodGet, "/github/installations", nil))
	var insts []ct.GitHubInstallation
	_ = json.Unmarshal(rec.Body.Bytes(), &insts)
	if rec.Code != 200 || len(insts) != 0 {
		t.Fatalf("%d %+v, want an empty list", rec.Code, insts)
	}
}

func githubConnect(api *controllerAPI, tok *authorizer.Token, appID string, in ct.GitHubRepoConnection) *httptest.ResponseRecorder {
	ctx := context.Background()
	if tok != nil {
		ctx = tokenCtx(tok)
	}
	ctx = context.WithValue(ctx, "app", &ct.App{ID: appID, Name: appID + "-name"})
	body, _ := json.Marshal(in)
	rec := httptest.NewRecorder()
	api.PutAppGitHub(ctx, rec, jsonReq(http.MethodPut, "/apps/"+appID+"/github", body))
	return rec
}

// The fallback cannot tell whose installation is whose, so a non-admin may
// only connect an installation that one of its apps already uses (NEW-41).
func TestGitHubConnectNonAdminLimitedToLinkedInstallations(t *testing.T) {
	api := githubListAPI()
	store := api.githubStore.(*memGitHubStore)
	newTok := &authorizer.Token{UserID: "u-new", AppGrants: []authorizer.AppGrant{{AppID: "app-new", Permissions: []string{"app:github:write"}}}}

	// By owner/repo: the lookup must not search other accounts' installations.
	rec := githubConnect(api, newTok, "app-new", ct.GitHubRepoConnection{Repo: "other/secret"})
	if rec.Code == 200 {
		t.Fatalf("non-admin connected another installation's private repo by name: %s", rec.Body.Bytes())
	}
	// By installation id.
	rec = githubConnect(api, newTok, "app-new", ct.GitHubRepoConnection{Repo: "other/secret", InstallationID: 9})
	if rec.Code == 200 {
		t.Fatalf("non-admin connected installation 9 by id: %s", rec.Body.Bytes())
	}
	if c, err := store.GetConnection("app-new"); err == nil {
		t.Fatalf("connection stored for app-new: %+v", c)
	}
	// The refusal is the same whether or not the repo exists.
	missing := githubConnect(api, newTok, "app-new", ct.GitHubRepoConnection{Repo: "other/nope"})
	found := githubConnect(api, newTok, "app-new", ct.GitHubRepoConnection{Repo: "other/secret"})
	if missing.Code != found.Code || missing.Body.String() != found.Body.String() {
		t.Fatalf("refusal tells a real repo from a missing one:\n%d %s\n%d %s", found.Code, found.Body.Bytes(), missing.Code, missing.Body.Bytes())
	}

	// An installation already linked to one of the caller's apps still works,
	// by name and by id, on that app and on another app the caller can write.
	linked := &authorizer.Token{UserID: "u-1", AppGrants: []authorizer.AppGrant{
		{AppID: "app-1", Permissions: []string{"app:github:write"}},
		{AppID: "app-2", Permissions: []string{"app:write"}},
	}}
	rec = githubConnect(api, linked, "app-1", ct.GitHubRepoConnection{Repo: "acme/app", Branch: "release"})
	if rec.Code != 200 {
		t.Fatalf("reconnect linked app: %d %s", rec.Code, rec.Body.Bytes())
	}
	rec = githubConnect(api, linked, "app-2", ct.GitHubRepoConnection{Repo: "acme/app", InstallationID: 3})
	if rec.Code != 200 {
		t.Fatalf("connect second app to linked installation: %d %s", rec.Code, rec.Body.Bytes())
	}
	rec = githubConnect(api, linked, "app-2", ct.GitHubRepoConnection{Repo: "other/secret"})
	if rec.Code == 200 {
		t.Fatalf("linked caller connected an unlinked installation: %s", rec.Body.Bytes())
	}

	// Cluster admins are not limited.
	rec = githubConnect(api, &authorizer.Token{Scopes: []string{"cluster:admin"}}, "app-new", ct.GitHubRepoConnection{Repo: "other/secret"})
	if rec.Code != 200 {
		t.Fatalf("admin connect: %d %s", rec.Code, rec.Body.Bytes())
	}
	rec = githubConnect(api, &authorizer.Token{ClusterKey: true}, "app-3", ct.GitHubRepoConnection{Repo: "other/secret", InstallationID: 9})
	if rec.Code != 200 {
		t.Fatalf("controller key connect: %d %s", rec.Code, rec.Body.Bytes())
	}
}

func TestGitHubListInstallationsAdminSeesAll(t *testing.T) {
	api := githubListAPI()
	tok := &authorizer.Token{Scopes: []string{"cluster:admin"}}
	rec := httptest.NewRecorder()
	api.ListGitHubInstallations(tokenCtx(tok), rec, httptest.NewRequest(http.MethodGet, "/github/installations", nil))
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.Bytes())
	}
	var insts []ct.GitHubInstallation
	_ = json.Unmarshal(rec.Body.Bytes(), &insts)
	if len(insts) != 2 {
		t.Fatalf("admin catalog = %+v, want both installations", insts)
	}
}
