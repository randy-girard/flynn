package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cfg "github.com/randy-girard/flynn/cli/config"
	ct "github.com/randy-girard/flynn/controller/types"
)

// CORE-84: the command said that it migrates, did nothing and exited 0 when
// it could not follow the events of the controller.
func TestMigrateDomainFailsWithoutTheEvents(t *testing.T) {
	resetCLIClusterState(t)
	t.Setenv("FLYNN_CLUSTER", "")
	t.Setenv("FLYNNRC", filepath.Join(t.TempDir(), "flynnrc")) // never the real one
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		asked = append(asked, req.Method+" "+req.URL.Path)
		if req.URL.Path == "/apps/controller/release" {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(&ct.Release{ID: "r1", Env: map[string]string{"DEFAULT_ROUTE_DOMAIN": "old.example.com"}})
			return
		}
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer srv.Close()
	config = &cfg.Config{Default: "test", Clusters: []*cfg.Cluster{{Name: "test", ControllerURL: srv.URL, Key: "flynn_pat_test"}}}

	stdin, answer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	answer.WriteString("yes\n")
	answer.Close()
	prev := os.Stdin
	os.Stdin = stdin
	defer func() { os.Stdin = prev }()

	err = runClusterMigrateDomain(parseDelete(t, "cluster:migrate-domain", "new.example.com"))
	got := strings.Join(asked, ", ")
	if !strings.Contains(got, "GET /events") || strings.Contains(got, "PUT") {
		t.Fatalf("requests = %s, want the events and no migration", got)
	}
	if err == nil {
		t.Fatal("no error, and nothing was migrated")
	}
}
