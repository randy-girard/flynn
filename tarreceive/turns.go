package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

var (
	errOwnTurns = errors.New("the caller has all the turns that one may have")
	errAllTurns = errors.New("the others have all turns")
)

// turns are places that callers share, so that none of them keeps the others
// waiting (CORE-90). The zero value is ready to use.
type turns struct {
	mu    sync.Mutex
	all   int
	held  map[string]int
	queue []*turn // who waits, the longest first
}

type turn struct {
	who     string
	n, each int
	given   chan struct{}
}

// take waits for one of n places (0 is no limit), of which who has at most each.
// The last free place is for a caller who has none. It gives up after wait (0 is
// never) and when ctx ends. The caller calls leave to give the place back.
func (t *turns) take(ctx context.Context, who string, n, each int, wait time.Duration) (leave func(), err error) {
	w := &turn{who, n, each, make(chan struct{})}
	t.mu.Lock()
	t.queue = append(t.queue, w)
	t.next()
	t.mu.Unlock()
	var late <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		late = timer.C
	}
	select {
	case <-w.given:
	case <-late:
		err = errAllTurns
	case <-ctx.Done():
		err = ctx.Err()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := slices.Index(t.queue, w); i >= 0 {
		t.queue = slices.Delete(t.queue, i, i+1)
		if err == errAllTurns && t.held[who] >= each {
			err = errOwnTurns
		}
		return nil, err
	}
	return sync.OnceFunc(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.all--
		if t.held[who]--; t.held[who] == 0 {
			delete(t.held, who)
		}
		t.next()
	}), nil
}

// next gives the free places to those who wait. t.mu is held.
func (t *turns) next() {
	t.queue = slices.DeleteFunc(t.queue, func(w *turn) bool {
		has := t.held[w.who]
		free := w.n - t.all
		if has >= w.each || w.n > 0 && (free < 1 || free == 1 && has > 0) {
			return false
		}
		if t.held == nil {
			t.held = map[string]int{}
		}
		t.held[w.who]++
		t.all++
		close(w.given)
		return true
	})
}

// waiting is how many wait for a place.
func (t *turns) waiting() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.queue)
}
