package app_deletion

import (
	"encoding/json"
	"testing"

	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/random"
)

// CORE-90: the log sinks of a deleted app stayed on every host.
func TestDeletionRemovesTheLogSinks(t *testing.T) {
	fx := newFixture(t)
	other := &ct.App{Name: "other-" + random.String(8)}
	if err := fx.apps.Add(other); err != nil {
		t.Fatal(err)
	}
	sinks := data.NewSinkRepo(fx.db)
	add := func(app string, kind ct.SinkKind) *ct.Sink {
		t.Helper()
		config := json.RawMessage(`{"url":"syslog://logs.example.com:514"}`)
		sink := &ct.Sink{Kind: kind, AppID: app, Config: &config}
		if err := sinks.Add(sink); err != nil {
			t.Fatal(err)
		}
		return sink
	}
	add(fx.app.ID, ct.SinkKindSyslog)
	add(fx.app.ID, ct.SinkKindAppSyslog)
	add("", ct.SinkKindSyslog)
	add(other.ID, ct.SinkKindAppSyslog)
	if err := fx.run(); err != nil {
		t.Fatal(err)
	}
	fx.assertCompleted()
	for app, want := range map[string]int{fx.app.ID: 0, other.ID: 1} {
		list, err := sinks.ListApp(app)
		if err != nil || len(list) != want {
			t.Errorf("app %s has %d sinks (%v), want %d", app, len(list), err, want)
		}
	}
	all, err := sinks.List()
	if err != nil {
		t.Fatal(err)
	}
	cluster := 0
	for _, sink := range all {
		if sink.AppID == "" {
			cluster++
		}
	}
	if cluster != 1 {
		t.Errorf("the cluster has %d sinks, want 1", cluster)
	}
	config := json.RawMessage(`{}`)
	if err := sinks.Add(&ct.Sink{Kind: ct.SinkKindAppSyslog, AppID: fx.app.ID, Config: &config}); err != data.ErrNotFound {
		t.Errorf("a sink for the deleted app: %v", err)
	}
}
