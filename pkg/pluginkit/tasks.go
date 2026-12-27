package pluginkit

import "sync"

// maxTasks is how many tasks of one Tasks run at a time. The others wait.
const maxTasks = 32

// Tasks runs the work of a failover watch on several instances next to each other, so that
// one that takes minutes does not hold up the look at the others (DATA-17). An instance has
// one task at a time. It says nothing about other processes: a task that changes an
// instance claims it (Locks). The zero value is ready.
type Tasks struct {
	mu    sync.Mutex
	busy  map[string]bool
	slots chan struct{}
}

// Start runs fn with run, or in a goroutine when run is nil. It is false, and fn does not
// run, while a task of one of names runs or waits.
func (t *Tasks) Start(run func(func()), fn func(), names ...string) bool {
	if !t.begin(names) {
		return false
	}
	if run == nil {
		run = func(f func()) { go f() }
	}
	run(func() {
		defer t.end(names)
		t.slots <- struct{}{}
		defer func() { <-t.slots }()
		fn()
	})
	return true
}

func (t *Tasks) begin(names []string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, name := range names {
		if t.busy[name] {
			return false
		}
	}
	if t.busy == nil {
		t.busy, t.slots = map[string]bool{}, make(chan struct{}, maxTasks)
	}
	for _, name := range names {
		t.busy[name] = true
	}
	return true
}

func (t *Tasks) end(names []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, name := range names {
		delete(t.busy, name)
	}
}
