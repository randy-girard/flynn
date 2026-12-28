package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTurnsAreShared(t *testing.T) {
	var q turns
	now, soon := time.Duration(1), time.Second
	take := func(who string, n, each int, wait time.Duration) (func(), error) {
		t.Helper()
		return q.take(context.Background(), who, n, each, wait)
	}
	must := func(who string, n, each int) func() {
		t.Helper()
		leave, err := take(who, n, each, soon)
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		return leave
	}
	refused := func(who string, n, each int, want error) {
		t.Helper()
		if _, err := take(who, n, each, now); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", who, err, want)
		}
	}

	a1 := must("a", 4, 2)
	a2 := must("a", 4, 2)
	refused("a", 4, 2, errOwnTurns)
	b1 := must("b", 4, 2)
	refused("b", 4, 2, errAllTurns) // the last one is for somebody who has none
	c1 := must("c", 4, 2)
	refused("d", 4, 2, errAllTurns)

	// Who waits gets the turn that is given back, and who waits longest is first.
	order := make(chan string, 2)
	wait := func(who string) {
		before := q.waiting()
		go func() {
			leave, err := take(who, 4, 2, 5*soon)
			if err != nil {
				t.Errorf("%s: %v", who, err)
				return
			}
			order <- who
			leave()
		}()
		for q.waiting() == before {
			time.Sleep(time.Millisecond)
		}
	}
	wait("a") // has two already, so the others do not wait for it
	wait("d")
	wait("e")
	c1()
	if x, y := <-order, <-order; x != "d" || y != "e" {
		t.Errorf("%s was before %s", x, y)
	}
	a1()
	if x := <-order; x != "a" {
		t.Errorf("%s came after a", x)
	}
	a2()
	b1()
	if q.all != 0 || len(q.held) != 0 || q.waiting() != 0 {
		t.Errorf("%d turns are left, %v, %d wait", q.all, q.held, q.waiting())
	}

	// One turn is for everybody; no limit for all still has one for each.
	one := must("a", 1, 1)
	refused("b", 1, 1, errAllTurns)
	one()
	one = must("a", 0, 1)
	refused("a", 0, 1, errOwnTurns)
	must("b", 0, 1)()
	one()

	// Nobody waits for a request that has ended, and without a time one waits as long as it.
	one = must("a", 1, 1)
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() {
		_, err := q.take(ctx, "b", 1, 1, 0)
		gone <- err
	}()
	for q.waiting() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Errorf("a request that ended: %v", err)
	}
	one()
	must("c", 1, 1)()
}
