package pluginkit

import (
	"errors"
	"reflect"
	"testing"
)

// An instance whose refresh failed was "already current" in the answer, because
// it needs no engine upgrade.
func TestRefreshedReplacesAlreadyCurrent(t *testing.T) {
	var r Refreshed
	r.Saw("redis-b", "id-b")
	r.Failed("redis-a", errors.New("list database runtimes: no answer"))
	r.Failed("redis-a", errors.New("list database runtimes: no answer"))
	r.Failed("redis-a", errors.New("redis-a: two"))
	r.Failed("redis-c", nil)
	r.Failed("redis-ff", errors.New("three"))
	r.Note("")
	r.Note("redis-b has a password of its own now")
	r.Moved("redis-e")
	got := r.Skipped([]string{"redis-a: already current", "redis-aa: already current", "redis-aa: already current", "redis-a: an upgrade failed", "redis-e: already current", "redis-f: already current", "id-b: not a running instance", "redis-d: not a running instance"})
	want := []string{"redis-aa: already current", "redis-a: an upgrade failed", "redis-f: already current", "redis-d: not a running instance", "redis-a: list database runtimes: no answer", "redis-a: two", "redis-ff: three"}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(r.Notes, []string{"redis-b has a password of its own now", "redis-e was restarted on the current image"}) {
		t.Errorf("%q, notes %q", got, r.Notes)
	}
	if got := (&Refreshed{}).Skipped(nil); got != nil {
		t.Errorf("%q", got)
	}
}
