package data

import (
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// A closed subscriber stops when nobody reads its events any more, also while
// it waits to hand one over. A stream that ends because its user lost the
// access stops reading first (CORE-48-F1).
func TestClosedSubscriberStopsWithoutAReader(t *testing.T) {
	l := NewEventListener(nil)
	sub := &EventSubscriber{
		Events: make(chan *ct.Event),
		l:      l,
		queue:  make(chan *ct.Event, 1),
		stop:   make(chan struct{}),
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		sub.loop()
	}()
	sub.Notify(&ct.Event{ID: 1})
	for len(sub.queue) > 0 {
		time.Sleep(time.Millisecond)
	}
	sub.Close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop of a closed subscriber did not stop")
	}
}
