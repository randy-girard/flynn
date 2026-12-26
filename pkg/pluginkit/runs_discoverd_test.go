//go:build !race

package pluginkit

import (
	"testing"
	"time"

	"github.com/randy-girard/flynn/pkg/random"
)

func TestRunsWithDiscoverd(t *testing.T) {
	t.Setenv("EXTERNAL_IP", "10.1.0.1")
	t.Setenv("PORT", "8080")
	client := realDiscoverd(t)
	service := "runs-" + random.Hex(4)
	a := NewRuns(service, client)
	b := NewRunsWith(service, discoverdLocks{client}, "10.1.0.2:8080", time.Hour)
	if run, err := b.Get("foo-1"); err != nil || run.State != "" {
		t.Fatalf("before the first run: %+v %v", run, err)
	}
	a.Start("foo-2", Run{Target: 5})
	end := a.Start("foo-1", Run{Target: 3, Previous: 1})
	if run, err := b.Get("foo-1"); err != nil || run.State != RunRunning || run.Target != 3 || run.Previous != 1 {
		t.Fatalf("while it runs: %+v %v", run, err)
	}
	end(Run{State: RunFailed, Message: "node 3 did not join"})
	if run, err := b.Get("foo-1"); err != nil || run.State != RunFailed || run.Message != "node 3 did not join" {
		t.Fatalf("after the end: %+v %v", run, err)
	}
	if run, err := b.Get("foo-2"); err != nil || run.State != RunRunning || run.Target != 5 {
		t.Fatalf("the other one: %+v %v", run, err)
	}
}
