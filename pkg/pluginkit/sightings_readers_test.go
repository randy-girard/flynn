package pluginkit

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

// Three processes with exact clocks. x has the failover lease and is cut off from the
// primary, z loses it minutes later, and y reads it to the end. What z stores must not keep
// y from saying so. discoverd does not answer y for a while when z loses the primary, so
// what y said before has to be recent.
func TestAReaderIsNotSilencedByAnother(t *testing.T) {
	for name, tc := range map[string]struct{ unlisted bool }{
		"all get the jobs":         {},
		"one gets no jobs in time": {unlisted: true},
	} {
		t.Run(name, func(t *testing.T) {
			d := &pluginkittest.Discoverd{}
			f := &lookFake{named: true, there: true}
			x, y, z := f.process(d.Meta("failover")), f.process(d.Meta("failover")), f.process(d.Meta("failover"))
			x.Later, y.Later, z.Later = laterNumber, laterNumber, laterNumber
			for i := 0; i <= 700; i += 5 {
				jobs := []*ct.Job{upJob("a")}
				if i >= 60 {
					jobs = []*ct.Job{endedJob("a", secs(60)), upJob("b")}
				}
				if i >= 120 {
					jobs = []*ct.Job{endedJob("a", secs(60)), lostJob("b", secs(120))}
				}
				f.position = fmt.Sprint(100 + i)
				f.there = true
				f.look(t, y, secs(i), jobs...)
				if i < 320 || i > 380 {
					save(t, y, secs(i))
				}
				f.there = i < 320
				if tc.unlisted && i >= 50 {
					f.watch(t, z, secs(i+1)) // it still names job a
				} else {
					f.look(t, z, secs(i+1), jobs...)
				}
				save(t, z, secs(i+1))
				f.there = i < 90
				f.look(t, x, secs(i+2), jobs...)
				save(t, x, secs(i+2))
				if i < 150 {
					continue
				}
				if pos, err := rule(x, secs(i+2), secs(120), jobs...); !errors.Is(err, ErrRunsOn) {
					t.Fatalf("%d s: x gets %q, %v two seconds after y read the primary", i+2, pos, err)
				}
			}
		})
	}
}

// Every process that said that the primary runs takes it back when it goes quiet, also when
// its job was listed again in between. The others do not wait for one that has nothing to say.
func TestEveryReaderTakesItsWordBack(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	x, y, z := f.process(d.Meta("failover")), f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	tick := func(i int, jobs ...*ct.Job) {
		for _, s := range []*Sightings{x, y, z} {
			f.look(t, s, secs(i), jobs...)
			save(t, s, secs(i))
		}
	}
	runsOn := func() (n int) {
		records, _, err := x.stored()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			if r.Sightings["db"].runsOn() {
				n++
			}
		}
		return n
	}
	down := lostJob("a", secs(20))
	tick(0, upJob("a"))
	tick(25, down)
	if n := runsOn(); n != 3 {
		t.Errorf("%d of 3 say that it runs", n)
	}
	tick(30, upJob("a"))
	f.there = false
	tick(35, down)
	if n := runsOn(); n != 0 {
		t.Errorf("%d still say that it runs", n)
	}
	tick(65, down)
	if pos, err := rule(x, secs(65), secs(20), down); err != nil || pos != "100" {
		t.Errorf("30 s later: %q, %v", pos, err)
	}
}

// The API processes lose a primary that still takes writes, and it ends later. When the
// controller saw that, the position must not be older than that by more than 30 s, also
// when it did not list the jobs at the last answer.
func TestAPositionLongBeforeAnEndThatWasSeen(t *testing.T) {
	for _, listed := range []bool{true, false} {
		for _, end := range []int{30, 60, 120, 200, 230, 300} {
			d := &pluginkittest.Discoverd{}
			f := &lookFake{named: true, there: true, position: "100"}
			s := f.process(d.Meta("failover"))
			f.look(t, s, noon, upJob("a"))
			if listed {
				f.look(t, s, secs(5), upJob("a"))
			} else {
				f.watch(t, s, secs(5))
			}
			f.there = false
			for i := 10; i <= end+40; i += 5 {
				if i < end {
					f.look(t, s, secs(i), upJob("a"))
				} else {
					f.look(t, s, secs(i), endedJob("a", secs(end)))
				}
			}
			pos, err := rule(s, secs(end+40), secs(end), endedJob("a", secs(end)))
			if ok := end-5 <= 30; ok != (err == nil) {
				t.Errorf("listed=%v, the end is %d s after the position: %q, %v", listed, end-5, pos, err)
			}
		}
	}
}

// The controller lists nothing in time for one process, so that one still names the run
// before. Its position is one of the last run all the same.
func TestAnAnswerAfterTheLastRunWasSeenIsOfThatRun(t *testing.T) {
	for _, stored := range []bool{false, true} {
		d := &pluginkittest.Discoverd{}
		f := &lookFake{named: true, there: true, position: "100"}
		x, y := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
		x.Later, y.Later = laterNumber, laterNumber
		f.look(t, x, noon, upJob("a"))
		save(t, x, noon)
		f.position = "200"
		f.look(t, y, secs(20), upJob("b"))
		f.there = false
		f.look(t, y, secs(25), upJob("b"))
		save(t, y, secs(25))
		for i := 27; i <= 140; i += 5 {
			f.there = true
			f.position = fmt.Sprint(200 + i)
			f.watch(t, x, secs(i))
			save(t, x, secs(i))
		}
		newest := f.position
		f.there = false
		f.watch(t, x, secs(142))
		save(t, x, secs(142))
		asks := x
		if stored { // the process that read it to the end is gone
			asks = y
		}
		jobs := []*ct.Job{endedJob("a", secs(5)), lostJob("b", secs(160))}
		if pos, err := rule(asks, secs(280), secs(160), jobs...); err != nil || pos != newest {
			t.Errorf("stored=%v: a follower with %q is enough (%v), want %s", stored, pos, err, newest)
		}
	}
}

// The two minutes count from when a process hears that the primary answered: what the clock
// of the other one says can be wrong by any time, and the process can be new.
func TestAnAnswerCountsFromWhenItIsHeard(t *testing.T) {
	for _, off := range []time.Duration{0, -time.Minute, -3 * time.Minute, -time.Hour, time.Hour} {
		d := &pluginkittest.Discoverd{}
		f := &lookFake{named: true, there: true, position: "100"}
		x, y := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
		down := lostJob("a", secs(-60))
		f.look(t, y, secs(-70).Add(off), upJob("a"))
		save(t, y, secs(-70).Add(off))
		f.look(t, y, noon.Add(off), down)
		save(t, y, noon.Add(off))
		f.there = false
		for i := 5; i <= 200; i += 5 {
			f.look(t, x, secs(i), down)
			save(t, x, secs(i))
			if _, err := rule(x, secs(i), secs(-60), down); errors.Is(err, ErrRunsOn) != (i < 125) {
				t.Fatalf("clock off by %v: %v at %d s", off, err, i)
			}
		}
	}
}

// It answered without its position after the last run was seen, so the one that the other
// process read of that run counts.
func TestAnAnswerWithoutAPositionAfterTheLastRunWasSeen(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	x, y := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	x.Later, y.Later = laterNumber, laterNumber
	f.look(t, x, noon, upJob("a"))
	f.position = "200"
	f.look(t, y, secs(20), upJob("b"))
	save(t, y, secs(20))
	full := func(string) (string, error) { return "", ErrNoPosition }
	x.Watch("db", "leader.db.discoverd:5432", func() ([]*ct.Job, error) { return nil, errors.New("503") }, func() time.Time { return secs(25) }, full)
	f.there = false
	f.look(t, x, secs(30), lostJob("b", secs(28)))
	if pos, err := rule(x, secs(70), secs(28), endedJob("a", secs(10)), lostJob("b", secs(28))); err != nil || pos != "200" {
		t.Errorf("%q, %v", pos, err)
	}
}

// A process whose clock is ahead saw the run before the last one, listed. That is no answer
// of the last run, whatever its time says.
func TestAListedAnswerIsOfTheRunThatItNames(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "900"}
	x, y := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	x.Later, y.Later = laterNumber, laterNumber
	f.look(t, x, secs(40), upJob("a"))
	save(t, x, secs(40))
	f.position = "200"
	f.look(t, y, secs(20), upJob("b"))
	jobs := []*ct.Job{endedJob("a", secs(12)), endedJob("b", secs(30))}
	if pos, err := rule(y, secs(60), secs(30), jobs...); err != nil || pos != "200" {
		t.Errorf("%q, %v", pos, err)
	}
}

// Another run is stored at once, by each process once. One that gets no list goes on to
// name the run before, and that causes no more writes.
func TestAnotherRunIsStoredOnce(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	y, z := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	f.look(t, z, noon, upJob("a"))
	save(t, z, noon)
	f.look(t, y, secs(1), upJob("a"))
	n := writes(d, func() {
		save(t, y, secs(1))
		for i := 5; i < 60; i += 5 {
			f.watch(t, z, secs(i))
			save(t, z, secs(i))
			f.look(t, y, secs(i+1), upJob("b"))
			save(t, y, secs(i+1))
		}
	})
	// z every 20 s from 5 on, and y the new run.
	if n != 4 {
		t.Errorf("%d writes", n)
	}
}

// An answer from before the last run says nothing about it.
func TestAnAnswerBeforeTheLastRunWasSeenDoesNotCount(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "900"}
	x, y := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	x.Later, y.Later = laterNumber, laterNumber
	f.look(t, x, noon, upJob("a"))
	f.watch(t, x, secs(5))
	f.there = false
	f.watch(t, x, secs(10))
	save(t, x, secs(10))
	f.there, f.position = true, "200"
	f.look(t, y, secs(20), upJob("b"))
	save(t, y, secs(20))
	jobs := []*ct.Job{endedJob("a", secs(12)), endedJob("b", secs(30))}
	for name, s := range map[string]*Sightings{"own": x, "stored": y} {
		if pos, err := rule(s, secs(200), secs(30), jobs...); err != nil || pos != "200" {
			t.Errorf("%s: %q, %v", name, pos, err)
		}
	}
}

// Nobody samples the primary after the last answer, for example because its auto-failover
// was turned off. That it answered a month ago does not stop a plain promote.
func TestAnUnlistedAnswerGetsOld(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process(d.Meta("failover"))
	f.look(t, s, noon, upJob("a"))
	f.watch(t, s, secs(5))
	for after, want := range map[time.Duration]error{time.Minute: ErrRunsOn, time.Hour: ErrNoSighting, 30 * 24 * time.Hour: ErrNoSighting} {
		now := noon.Add(after)
		if _, err := s.Last("db", []*ct.Job{lostJob("a", now.Add(-10*time.Second))}, now, now, 30*time.Second); !errors.Is(err, want) {
			t.Errorf("%v after the last answer: %v, want %v", after, err, want)
		}
	}
}

// Every list hangs until the controller's client gives up, for a long time.
func TestHangingListsDoNotPileUp(t *testing.T) {
	defer func(a, b, c, e time.Duration) { listWait, listForgotten, sampleWait, primariesWait = a, b, c, e }(listWait, listForgotten, sampleWait, primariesWait)
	listWait, listForgotten, sampleWait, primariesWait = 20*time.Millisecond, 60*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond
	s := &Sightings{}
	var all []Primary
	for i := range 100 {
		app := fmt.Sprintf("db-%d", i)
		s.Record(app, NewSighting("1", noon, []*ct.Job{upJob("a")}))
		all = append(all, Primary{App: app, Endpoint: "x:1",
			Jobs: func() ([]*ct.Job, error) { time.Sleep(100 * time.Millisecond); return nil, errors.New("timeout") },
			Read: func(string) (string, error) { return "2", nil }})
	}
	before, most := runtime.NumGoroutine(), 0
	for start := time.Now(); time.Since(start) < 2*time.Second; time.Sleep(10 * time.Millisecond) {
		if err := s.Sample(func() []Primary { return all }, time.Now); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > time.Second {
			time.Sleep(50 * time.Millisecond) // the samples are over, the lists are not
			most = max(most, runtime.NumGoroutine()-before)
		}
	}
	if most > 40 {
		t.Errorf("%d goroutines wait for the controller", most)
	}
	for _, p := range all {
		if seen, _ := s.Own(p.App); seen.Position != "2" {
			t.Errorf("%s was not read", p.App)
		}
	}
}

// A primary whose list had to wait for those of others for too long is asked for again at
// the next look.
func TestAListThatNeverBeganIsAskedForAgain(t *testing.T) {
	defer func(a time.Duration) { listWait = a }(listWait)
	listWait = 20 * time.Millisecond
	s := &Sightings{Parallel: 1}
	hang, up := make(chan struct{}), []*ct.Job{upJob("a")}
	s.Record("db", NewSighting("1", noon, up))
	read := func(string) (string, error) { return "2", nil }
	s.Watch("other", "x:1", func() ([]*ct.Job, error) { <-hang; return up, nil }, time.Now, read)
	s.Watch("db", "x:1", func() ([]*ct.Job, error) { return up, nil }, time.Now, read)
	if seen, _ := s.Own("db"); !seen.RunsOn {
		t.Fatal("setup: its jobs were listed")
	}
	close(hang)
	time.Sleep(20 * time.Millisecond)
	s.Watch("db", "x:1", func() ([]*ct.Job, error) { return up, nil }, time.Now, read)
	if seen, _ := s.Own("db"); seen.RunsOn {
		t.Error("its jobs were not listed")
	}
}

// Right before the fence the primary is asked once more. That waits for no other primary
// of the lost host.
func TestTheLastLookWaitsForNoOther(t *testing.T) {
	s := &Sightings{Parallel: 2}
	hang := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(hang)
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Watch(fmt.Sprintf("db-%d", i), "x:1", func() ([]*ct.Job, error) { return []*ct.Job{lostJob("a", noon)}, nil }, time.Now,
				func(string) (string, error) { <-hang; return "", errors.New("timeout") })
		}()
	}
	time.Sleep(50 * time.Millisecond)
	looked := make(chan struct{})
	go func() {
		s.Look("db-9", "x:1", []*ct.Job{lostJob("a", noon)}, noon, func(string) (string, error) { return "7", nil })
		close(looked)
	}()
	select {
	case <-looked:
	case <-time.After(5 * time.Second):
		t.Fatal("it waits for the reads of other primaries")
	}
	if seen, _ := s.Own("db-9"); seen.Position != "7" {
		t.Errorf("got %+v", seen)
	}
}

// A list that has answered does not hang: the next look has the jobs too. Without them it
// takes a primary that answers for one that outlives its job.
func TestAListThatAnsweredDoesNotHang(t *testing.T) {
	s := &Sightings{}
	for i := range 20000 {
		if _, ok := s.jobs("redis-harbor-11111", func() ([]*ct.Job, error) { return nil, nil }); !ok {
			t.Fatalf("look %d has no jobs", i)
		}
	}
}
