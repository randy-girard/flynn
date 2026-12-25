package data

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// A commit waiting for its checks belongs to the repository and branch it was
// pushed to (PLAT-08). Other settings keep it.
func TestPutConnectionDropsPendingSHAOfAnotherBranch(t *testing.T) {
	db := smallPoolDB(t, "controllertest_github_pending")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	appID := random.UUID()
	must(db.Exec(`INSERT INTO apps (app_id, name) VALUES ($1, 'gh-pending')`, appID))
	repo := NewGitHubAppRepo(db)
	for _, tc := range []struct {
		change func(*ct.GitHubRepoConnection)
		want   string
	}{
		{func(c *ct.GitHubRepoConnection) { c.AutoDeploy = false }, "abc"},
		{func(c *ct.GitHubRepoConnection) { c.Owner, c.Repo = "Acme", "App" }, "abc"},
		{func(c *ct.GitHubRepoConnection) { c.Branch = "release" }, ""},
		{func(c *ct.GitHubRepoConnection) { c.Repo = "other" }, ""},
	} {
		conn := &ct.GitHubRepoConnection{AppID: appID, InstallationID: 7, Owner: "acme", Repo: "app", Branch: "main", AutoDeploy: true, WaitForChecks: true}
		must(repo.PutConnection(conn))
		conn.PendingSHA = "abc"
		must(repo.UpdateDeployState(conn))

		in := *conn
		in.PendingSHA = ""
		tc.change(&in)
		must(repo.PutConnection(&in))
		got, err := repo.GetConnection(appID)
		must(err)
		if got.PendingSHA != tc.want {
			t.Errorf("%s/%s@%s: pending %q, want %q", in.Owner, in.Repo, in.Branch, got.PendingSHA, tc.want)
		}
	}
}
