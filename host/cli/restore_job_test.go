package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/plugin"
)

// A restore starts its jobs on a host, without the controller, which says for all other jobs
// which datastores they may open. The host gives a job without that none, and then
// leader.postgres.discoverd is not found (seen live on 2026-12-28, after CORE-35-F1).
func TestAJobOfARestoreMayOpenItsDatabase(t *testing.T) {
	// The restore writes the plugins of the backup to this file before its first job.
	file := filepath.Join(t.TempDir(), "plugins.json")
	t.Setenv(plugin.EnvInstalledFile, file)
	if err := plugin.WriteInstalled(file, []plugin.Installed{{Name: "mysql", Aliases: []string{"mariadb"}, Datastore: true}}); err != nil {
		t.Fatal(err)
	}
	for want, env := range map[string]map[string]string{
		"postgres": {"PGHOST": "leader.postgres.discoverd", "PGUSER": "flynn"},
		"mariadb":  {"MYSQL_HOST": "leader.mariadb.discoverd", "MYSQL_PWD": "pw"},
		"":         {"PGUSER": "flynn"},
	} {
		cmd := restoreJob(nil, nil, env, "psql", "--echo-queries")
		if strings.Join(cmd.Args, " ") != "psql --echo-queries" || len(cmd.Env) != len(env) {
			t.Errorf("the job runs %q with %v", cmd.Args, cmd.Env)
		}
		job := &host.Job{Metadata: cmd.Meta, Config: host.ContainerConfig{Env: cmd.Env}}
		if netpolicy.StampMissingAllow(job) {
			t.Errorf("%v: the host has to guess what the job may open, and gives it nothing", env)
		}
		if got := netpolicy.OverlayInstanceMeta(job)[netpolicy.MetaDiscoverdAllow]; got != want {
			t.Errorf("%v: the job may open %q, want %q", env, got, want)
		}
	}
}

func TestEveryJobOfARestoreIsARestoreJob(t *testing.T) {
	src, err := os.ReadFile("bootstrap.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "exec."); n != 0 {
		t.Errorf("bootstrap.go starts %d jobs that do not say which database they may open: use restoreJob", n)
	}
	if n := strings.Count(string(src), "restoreJob("); n != 4 {
		t.Errorf("bootstrap.go has %d restore jobs, want 4", n)
	}
}
