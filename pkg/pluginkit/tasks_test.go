package pluginkit

import (
	"slices"
	"testing"
	"time"
)

// One instance that takes long does not hold up the others, and has one task at a time.
func TestTasksRunNextToEachOther(t *testing.T) {
	var tasks Tasks
	hold, ran := make(chan struct{}), make(chan string, 9)
	start := func(what string, names ...string) bool {
		return tasks.Start(nil, func() {
			if what == "slow" {
				<-hold
			}
			ran <- what
		}, names...)
	}
	next := func() string {
		select {
		case what := <-ran:
			return what
		case <-time.After(5 * time.Second):
			return "nothing"
		}
	}
	if !start("slow", "a", "a1") || !start("other", "b") {
		t.Fatal("not started")
	}
	if got := next(); got != "other" {
		t.Errorf("%s ran while the first task holds", got)
	}
	if start("second", "c", "a1") {
		t.Error("a1 has two tasks")
	}
	close(hold)
	if got := next(); got != "slow" {
		t.Errorf("%s ran", got)
	}
	for limit := time.Now().Add(5 * time.Second); !start("again", "a1", "c"); time.Sleep(time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("a1 stays busy")
		}
	}
	if got := next(); got != "again" {
		t.Errorf("%s ran", got)
	}
}

// The caller can run the tasks itself, and a task that panics leaves no busy name.
func TestTasksRunAsTheCallerSays(t *testing.T) {
	var tasks Tasks
	var ran []string
	run := func(f func()) {
		defer func() { _ = recover() }()
		f()
	}
	for _, what := range []string{"first", "second"} {
		tasks.Start(run, func() { ran = append(ran, what); panic(what) }, "a")
	}
	if !slices.Equal(ran, []string{"first", "second"}) {
		t.Errorf("ran %v", ran)
	}
}

func TestTasksHaveALimit(t *testing.T) {
	var tasks Tasks
	hold, ran := make(chan struct{}), make(chan int, 2*maxTasks)
	for i := range maxTasks + 1 {
		tasks.Start(nil, func() { ran <- i; <-hold }, string(rune('a'+i)))
	}
	for range maxTasks {
		<-ran
	}
	select {
	case <-ran:
		t.Error("one more ran")
	case <-time.After(50 * time.Millisecond):
	}
	close(hold)
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Error("the last one never ran")
	}
}
