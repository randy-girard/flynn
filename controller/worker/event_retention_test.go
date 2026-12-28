package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
)

type fakeRetention struct {
	days   []int // what the setting is each time; -1 is an error
	pruned []int
	fail   bool
	stop   func()
}

func (f *fakeRetention) GetEventRetention() (int, error) {
	if len(f.days) == 0 {
		f.stop()
		return 0, errors.New("over")
	}
	days := f.days[0]
	f.days = f.days[1:]
	if days < 0 {
		return 0, errors.New("no database")
	}
	return days, nil
}

func (f *fakeRetention) Prune(_ context.Context, days int, _ time.Duration) (int64, error) {
	f.pruned = append(f.pruned, days)
	if f.fail {
		return 3, errors.New("no database")
	}
	return 3, nil
}

func TestPruneEventsReadsTheSettingEachTime(t *testing.T) {
	for _, fail := range []bool{false, true} {
		ctx, stop := context.WithCancel(context.Background())
		f := &fakeRetention{days: []int{90, -1, 30, 0}, fail: fail, stop: stop}
		done := make(chan struct{})
		go func() {
			pruneEvents(ctx, f, f, time.Millisecond, time.Millisecond, log15.New())
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("it does not end")
		}
		// An error of one day does not end it, and without the setting nothing is deleted.
		if want := []int{90, 30, 0}; !reflect.DeepEqual(f.pruned, want) {
			t.Errorf("fail %v: pruned %v, want %v", fail, f.pruned, want)
		}
	}
}
