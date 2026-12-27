package main

import (
	"errors"
	"path/filepath"
	"testing"

	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/pkg/dbruntime"
)

type runtimesClient struct {
	controller.Client
	cat *dbruntime.Catalog
	err error
}

func (c runtimesClient) ListDBRuntimes() (*dbruntime.Catalog, error) { return c.cat, c.err }

// A request that failed gave: database runtime "small" is not published for mysql; custom
// sizes are disabled.
func TestTheRuntimesCannotBeRead(t *testing.T) {
	t.Setenv(dbruntime.EnvFile, filepath.Join(t.TempDir(), "none.json"))
	down := errors.New("connect: no route to host")
	if _, err := databaseRuntimeCatalog(runtimesClient{err: down}); !errors.Is(err, down) {
		t.Errorf("error %v, want %v", err, down)
	}
	// A controller from before the runtimes.
	if cat, err := databaseRuntimeCatalog(runtimesClient{err: controller.ErrNotFound}); err != nil || len(cat.Runtimes) != 0 {
		t.Errorf("%+v, %v", cat, err)
	}
	// A cluster that publishes none yet.
	if cat, err := databaseRuntimeCatalog(runtimesClient{cat: &dbruntime.Catalog{}}); err != nil || len(cat.Runtimes) != 0 {
		t.Errorf("%+v, %v", cat, err)
	}
}
