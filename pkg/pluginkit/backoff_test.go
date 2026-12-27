package pluginkit

import (
	"errors"
	"testing"
	"time"
)

func TestBackoff(t *testing.T) {
	b := Backoff{First: 10 * time.Minute, Max: 30 * time.Minute}
	now := time.Unix(1e9, 0)
	failed := errors.New("failed")
	for i, wait := range []time.Duration{10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		if !b.Due("a", now) {
			t.Fatalf("try %d is not due", i)
		}
		if got := b.Tried("a", now, failed); got != wait {
			t.Errorf("try %d: wait %s, want %s", i, got, wait)
		}
		if b.Due("a", now.Add(wait-1)) || !b.Due("b", now) {
			t.Errorf("try %d: a is due too early, or b waits for it", i)
		}
		now = now.Add(wait)
	}
	if b.Tried("a", now, nil) != 0 || !b.Due("a", now) || b.Tried("a", now, failed) != b.First {
		t.Error("a success does not begin anew")
	}
}
