package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/randy-girard/flynn/pkg/plugin"
)

// One command reads the catalog of its cluster once. A failed read is not
// kept, and another cluster (-c) has its own.
func TestCatalogIsReadOncePerCluster(t *testing.T) {
	calls := map[string]int{}
	fail := true
	serve := func(name string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/plugin-catalog" {
				w.WriteHeader(500)
				return
			}
			calls[name]++
			if fail {
				w.WriteHeader(500)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"commands": [{"command": %q}]}`, name)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	rc := filepath.Join(t.TempDir(), "flynnrc")
	body := fmt.Sprintf("default = \"one\"\n[[cluster]]\nName = \"one\"\nControllerURL = %q\nKey = \"flynn_pat_test\"\n[[cluster]]\nName = \"two\"\nControllerURL = %q\nKey = \"flynn_pat_test\"\n", serve("one"), serve("two"))
	if err := os.WriteFile(rc, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLYNNRC", rc)
	prevConfig, prevConf, prevFlag := config, clusterConf, flagCluster
	config, clusterConf, flagCluster = nil, nil, ""
	t.Cleanup(func() {
		config, clusterConf, flagCluster = prevConfig, prevConf, prevFlag
		clusterCatalogs = map[string]*plugin.Catalog{}
	})

	if _, err := fetchClusterPluginCatalog(); err == nil {
		t.Fatal("no error")
	}
	fail = false
	calls["one"] = 0
	for _, name := range []string{"one", "one", "two", "one", "two"} {
		flagCluster = name
		cat, err := fetchClusterPluginCatalog()
		if err != nil {
			t.Fatal(err)
		}
		if !cat.HasCommand(name) {
			t.Fatalf("%s got the catalog %+v", name, cat)
		}
	}
	if calls["one"] != 1 || calls["two"] != 1 {
		t.Fatalf("calls %v", calls)
	}
}
