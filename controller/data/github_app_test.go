package data

import (
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// githubConnection returns a repo and a stored connection of acme/app@main
// that deploys when the checks pass.
func githubConnection(t *testing.T, dbname string) (*GitHubAppRepo, *ct.GitHubRepoConnection) {
	t.Helper()
	db := smallPoolDB(t, dbname)
	appID := random.UUID()
	if err := db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1, 'gh-app')`, appID); err != nil {
		t.Fatal(err)
	}
	repo := NewGitHubAppRepo(db)
	conn := &ct.GitHubRepoConnection{AppID: appID, InstallationID: 7, Owner: "acme", Repo: "app", Branch: "main", AutoDeploy: true, WaitForChecks: true}
	if err := repo.PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	return repo, conn
}

// A commit waiting for its checks belongs to the repository and branch it was
// pushed to (PLAT-08), and nothing waits when the app does not deploy on its
// own or does not wait. Other settings keep it.
func TestPutConnectionKeepsPendingOnlyForTheSameBranch(t *testing.T) {
	repo, conn := githubConnection(t, "controllertest_github_pending")
	for name, tc := range map[string]struct {
		change func(*ct.GitHubRepoConnection)
		want   string
	}{
		"same":               {func(c *ct.GitHubRepoConnection) {}, "abc"},
		"other spelling":     {func(c *ct.GitHubRepoConnection) { c.Owner, c.Repo = "Acme", "App" }, "abc"},
		"another branch":     {func(c *ct.GitHubRepoConnection) { c.Branch = "release" }, ""},
		"another repo":       {func(c *ct.GitHubRepoConnection) { c.Repo = "other" }, ""},
		"no auto-deploy":     {func(c *ct.GitHubRepoConnection) { c.AutoDeploy = false }, ""},
		"no waiting":         {func(c *ct.GitHubRepoConnection) { c.WaitForChecks = false }, ""},
		"state in the input": {func(c *ct.GitHubRepoConnection) { c.PendingSHA, c.LastDeploySHA = "evil", "evil" }, "abc"},
	} {
		start := *conn
		if err := repo.PutConnection(&start); err != nil {
			t.Fatal(err)
		}
		if err := repo.RecordDeploy(conn.ID, "last", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := repo.SetPending(conn, "abc"); err != nil {
			t.Fatal(err)
		}
		in := ct.GitHubRepoConnection{AppID: conn.AppID, InstallationID: 7, Owner: "acme", Repo: "app", Branch: "main", AutoDeploy: true, WaitForChecks: true}
		tc.change(&in)
		if err := repo.PutConnection(&in); err != nil {
			t.Fatal(err)
		}
		got, err := repo.GetConnection(conn.AppID)
		if err != nil {
			t.Fatal(err)
		}
		if got.PendingSHA != tc.want || got.LastDeploySHA != "last" {
			t.Errorf("%s: pending %q, want %q, last %q", name, got.PendingSHA, tc.want, got.LastDeploySHA)
		}
		// The answer to the caller is what is stored.
		if in.ID != conn.ID || in.PendingSHA != got.PendingSHA || in.LastDeploySHA != "last" || in.LastDeployAt == nil {
			t.Errorf("%s: returned %+v", name, in)
		}
	}
}

// Webhooks arrive at the same time, so each step changes only its own columns
// and only when the commit it is about is still the one that waits.
func TestPendingDeploySteps(t *testing.T) {
	repo, conn := githubConnection(t, "controllertest_github_claim")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pending := func(want string) {
		t.Helper()
		got, err := repo.GetConnection(conn.AppID)
		must(err)
		if got.PendingSHA != want {
			t.Fatalf("pending %q, want %q", got.PendingSHA, want)
		}
	}
	claim := func(sha string, want bool) {
		t.Helper()
		if ok, err := repo.ClaimPending(conn, sha); err != nil || ok != want {
			t.Fatalf("claim %s: %t %v", sha, ok, err)
		}
	}
	must(repo.SetPending(conn, "a"))
	must(repo.SetPending(conn, "")) // the branch is gone before the first deploy
	pending("")
	must(repo.SetPending(conn, "a"))
	claim("b", false)
	pending("a")
	claim("a", true)
	claim("a", false)
	pending("")

	// A push whose place is not known follows only the commit it was made on.
	must(repo.SetPendingAfter(conn, "b", "a"))
	pending("b")
	must(repo.SetPendingAfter(conn, "x", "a"))
	pending("b")
	must(repo.SetPendingAfter(conn, "c", "b"))
	pending("c")
	claim("c", true)

	// Only the commit that the caller saw is replaced.
	must(repo.SetPending(conn, "a"))
	seen := *conn
	seen.PendingSHA = "a"
	must(repo.MovePending(&seen, "b"))
	pending("b")
	must(repo.MovePending(&seen, "x"))
	pending("b")
	claim("b", true)
	must(repo.MovePending(&seen, "x"))
	pending("")

	// A failed launch puts it back, unless a newer push waits by now.
	must(repo.RestorePending(conn, "a"))
	pending("a")
	must(repo.SetPending(conn, "b"))
	must(repo.RestorePending(conn, "a"))
	pending("b")

	// Somebody deploys by hand while the launch fails: that was the newer wish.
	claim("b", true)
	must(repo.RecordDeploy(conn.ID, "a", time.Now()))
	must(repo.RestorePending(conn, "b"))
	pending("")
	// The deploy before the claim does not count.
	must(repo.SetPending(conn, "b"))
	claim("b", true)
	must(repo.RestorePending(conn, "b"))
	pending("b")

	// A late event does not deploy the same commit again.
	claim("b", true)
	must(repo.SetPending(conn, "a"))
	must(repo.SetPendingAfter(conn, "a", ""))
	pending("")
	must(repo.SetPending(conn, "b"))
	pending("b")

	// The settings of the caller can be old. A commit of another branch or
	// repository never waits.
	for _, other := range []func(*ct.GitHubRepoConnection){
		func(c *ct.GitHubRepoConnection) { c.Branch = "topic" },
		func(c *ct.GitHubRepoConnection) { c.Repo = "other" },
		func(c *ct.GitHubRepoConnection) { c.Owner = "other" },
	} {
		old := *conn
		other(&old)
		must(repo.SetPending(&old, "c"))
		must(repo.SetPending(&old, ""))
		pending("b")
		claim("b", true)
		old.LastDeployAt = conn.LastDeployAt
		must(repo.RestorePending(&old, "c"))
		pending("")
		must(repo.SetPending(conn, "b"))
	}

	// Deploying another commit by hand does not forget the waiting one.
	must(repo.RecordDeploy(conn.ID, "a", time.Now()))
	pending("b")
	must(repo.RecordDeploy(conn.ID, "b", time.Now()))
	pending("")

	// A deploy does not write settings that were changed in the meantime.
	off := *conn
	off.AutoDeploy = false
	must(repo.PutConnection(&off))
	must(repo.RecordDeploy(conn.ID, "c", time.Now()))
	must(repo.SetPending(conn, "d"))
	must(repo.RestorePending(conn, "d"))
	pending("")
	if got, err := repo.GetConnection(conn.AppID); err != nil || got.AutoDeploy || got.LastDeploySHA != "c" {
		t.Fatalf("%+v %v", got, err)
	}
}
