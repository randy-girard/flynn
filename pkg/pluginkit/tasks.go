package pluginkit

import (
	"slices"
	"sync"
)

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

// Work is something that a watch has to do on the instances Names.
type Work struct {
	Names []string
	Do    func()
}

// Together joins the works that share a name, so each instance is in one of them. The parts
// of one run in the order of works. Start them so when a tick has more than one thing to do
// on an instance: of two tasks with the same name the second one is left out, in each tick.
func Together(works []Work) []Work {
	var groups [][]int // into works
	for i, w := range works {
		joined := []int{i}
		groups = slices.DeleteFunc(groups, func(group []int) bool {
			shares := slices.ContainsFunc(group, func(j int) bool {
				return slices.ContainsFunc(works[j].Names, func(name string) bool { return slices.Contains(w.Names, name) })
			})
			if shares {
				joined = append(joined, group...)
			}
			return shares
		})
		slices.Sort(joined)
		groups = append(groups, joined)
	}
	slices.SortFunc(groups, slices.Compare[[]int]) // by the first work of each
	var out []Work
	for _, group := range groups {
		var names []string
		for _, i := range group {
			names = append(names, works[i].Names...)
		}
		slices.Sort(names)
		out = append(out, Work{Names: slices.Compact(names), Do: func() {
			for _, i := range group {
				works[i].Do()
			}
		}})
	}
	return out
}
