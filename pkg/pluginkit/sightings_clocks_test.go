package pluginkit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

// skews are how far the clock of the other host can be ahead.
var skews = []time.Duration{0, 4 * time.Second, 6 * time.Second, 10 * time.Second, 30 * time.Second, time.Minute, -10 * time.Second, -time.Minute}

func (f *lookFake) read(addr string) (string, error) {
	if !f.there || addr == "" && !f.named {
		return "", errors.New("no answer")
	}
	return f.position, nil
}

// watch is a Watch at now. The controller lists jobs, or nothing when there are none.
func (f *lookFake) watch(t *testing.T, s *Sightings, now time.Time, jobs ...*ct.Job) {
	t.Helper()
	s.Watch("db", "leader.db.discoverd:5432", func() ([]*ct.Job, error) {
		if jobs == nil {
			return nil, errors.New("503")
		}
		return jobs, nil
	}, func() time.Time { return now }, f.read)
}

// The process with the lease and the follower do not reach the primary, and the
// controller lists it as down. The other process gets an answer from it in every tick:
// a second primary must not start, whatever the clock of that process says, and also
// when the controller does not list the jobs for it.
func TestAnAnswerToAnotherProcessStopsThePromote(t *testing.T) {
	for _, skew := range skews {
		for _, listed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%v listed=%v", skew, listed), func(t *testing.T) {
				d := &pluginkittest.Discoverd{}
				f := &lookFake{named: true, there: true, position: "100"}
				one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
				one.Later, two.Later = laterNumber, laterNumber
				f.look(t, one, noon, upJob("a"))
				f.look(t, two, noon.Add(skew), upJob("a"))
				save(t, two, noon.Add(skew))
				save(t, one, noon)
				lost := lostJob("a", secs(20))
				for i := 5; i <= 300; i += 5 {
					jobs := []*ct.Job{upJob("a")}
					if i > 20 {
						jobs = []*ct.Job{lost}
					}
					f.there = false
					f.look(t, one, secs(i), jobs...)
					save(t, one, secs(i))
					if !listed {
						jobs = nil
					}
					f.there, f.position = true, fmt.Sprint(100+i)
					f.watch(t, two, secs(i+2).Add(skew), jobs...)
					save(t, two, secs(i+2).Add(skew))
					if i < 25 {
						continue
					}
					for who, s := range map[string]*Sightings{"the process with the lease": one, "one that starts now": f.process(d.Meta("failover"))} {
						if pos, err := rule(s, secs(i+3), secs(20), lost); !errors.Is(err, ErrRunsOn) {
							t.Fatalf("%d s, %s: %q, %v", i, who, pos, err)
						}
					}
				}
			})
		}
	}
}

// Two processes watch a primary that writes all the time, and then its host is lost.
// Each of them promotes, and so does one that starts later: the difference between their
// clocks is not the age of a position.
func TestClocksDoNotMakeAPositionOld(t *testing.T) {
	for _, skew := range skews {
		for _, last := range []string{"one", "two"} {
			t.Run(fmt.Sprintf("%v, %s saw it last", skew, last), func(t *testing.T) {
				d := &pluginkittest.Discoverd{}
				f := &lookFake{named: true, there: true}
				one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
				pos := 100
				tick := func(s *Sightings, at time.Time, jobs ...*ct.Job) {
					s.Later = laterNumber
					pos++
					f.position = fmt.Sprint(pos)
					f.look(t, s, at, jobs...)
					save(t, s, at)
				}
				for i := 0; i <= 60; i += 5 {
					tick(one, secs(i), upJob("a"))
					tick(two, secs(i+2).Add(skew), upJob("a"))
				}
				if last == "one" {
					tick(one, secs(64), upJob("a"))
				}
				want := fmt.Sprint(pos)
				f.there = false
				for i := 65; i <= 80; i += 5 {
					tick(one, secs(i), upJob("a"))
					tick(two, secs(i+2).Add(skew), upJob("a"))
				}
				lost := lostJob("a", secs(85))
				later := f.process(d.Meta("failover"))
				tick(later, secs(90), lost)
				if got, err := rule(one, secs(125), secs(85), lost); err != nil || got != want {
					t.Errorf("the first process: %q, %v, want %s", got, err, want)
				}
				if got, err := rule(two, secs(125).Add(skew), secs(85), lost); err != nil || got != want {
					t.Errorf("the second process: %q, %v, want %s", got, err, want)
				}
				if got, err := rule(later, secs(125), secs(85), lost); err != nil || got != want {
					t.Errorf("one that started later: %q, %v, want %s", got, err, want)
				}
			})
		}
	}
}

// One process is cut off from the primary first. The other one saw more, and its clock
// can be behind or ahead.
func TestTheLaterPositionCountsWhateverTheClocksSay(t *testing.T) {
	for _, skew := range skews {
		d := &pluginkittest.Discoverd{}
		f := &lookFake{named: true, there: true, position: "100"}
		one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
		one.Later, two.Later = laterNumber, laterNumber
		f.look(t, one, noon, upJob("a"))
		save(t, one, noon)
		f.position = "200"
		for i := 2; i <= 80; i += 5 {
			f.there = i < 40
			f.look(t, two, secs(i).Add(skew), upJob("a"))
			save(t, two, secs(i).Add(skew))
			f.there = false
			f.look(t, one, secs(i+3), upJob("a"))
			save(t, one, secs(i+3))
		}
		if pos, err := rule(one, secs(120), secs(55), lostJob("a", secs(55))); err != nil || pos != "200" {
			t.Errorf("the clock of the other process is %v ahead: %q, %v", skew, pos, err)
		}
	}
}

// The controller lists the jobs again only when the primary is down. The first look
// without an answer is not enough then.
func TestAPrimaryThatAnsweredUnlistedHasToBeQuiet(t *testing.T) {
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process((&pluginkittest.Discoverd{}).Meta("failover"))
	f.look(t, s, noon, upJob("a"))
	lost := lostJob("a", secs(20))
	for i := 5; i <= 90; i += 5 {
		f.watch(t, s, secs(i))
	}
	if _, err := rule(s, secs(91), secs(20), lost); !errors.Is(err, ErrRunsOn) {
		t.Errorf("it answers: %v", err)
	}
	f.there = false
	f.watch(t, s, secs(95))
	if _, err := rule(s, secs(124), secs(20), lost); !errors.Is(err, ErrRunsOn) {
		t.Errorf("quiet for 29 s: %v", err)
	}
	if pos, err := rule(s, secs(125), secs(20), lost); err != nil || pos != "100" {
		t.Errorf("quiet for 30 s: %q, %v", pos, err)
	}
}

// The primary started again while the controller did not list its jobs for the other
// process. That one still names the job before, and the primary answers it.
func TestAnAnswerCountsWhateverJobItNames(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	f.look(t, two, noon, upJob("a"))
	save(t, two, noon)
	f.watch(t, two, secs(60))
	save(t, two, secs(60))
	jobs := []*ct.Job{endedJob("a", secs(10)), lostJob("b", secs(30))}
	if pos, err := rule(one, secs(65), secs(30), jobs...); !errors.Is(err, ErrRunsOn) {
		t.Errorf("%q, %v", pos, err)
	}
	// Its position is one of a run before the last one.
	if pos, err := rule(one, secs(300), secs(30), jobs...); !errors.Is(err, ErrNoSighting) {
		t.Errorf("%q, %v", pos, err)
	}
}

// This process lost the primary in the run before the last one, and its clock is a
// minute ahead. What the other one saw of the last run counts.
func TestTheLastRunCountsWhateverTheClockSays(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "900"}
	one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	one.Later, two.Later = laterNumber, laterNumber
	f.look(t, one, secs(60), upJob("a"))
	f.position = "200" // of a copy that was restored, for example
	f.look(t, two, secs(40), upJob("b"))
	save(t, two, secs(40))
	f.there = false
	f.look(t, one, secs(65), upJob("a"))
	f.look(t, two, secs(45), upJob("b"))
	save(t, two, secs(45))
	jobs := []*ct.Job{lostJob("b", secs(60)), endedJob("a", secs(10))}
	if pos, err := rule(one, secs(150), secs(60), jobs...); err != nil || pos != "200" {
		t.Errorf("%q, %v", pos, err)
	}
}

// A sighting from after the end of its primary comes from a wrong clock, so nobody knows
// its age. The primary had written that far all the same: a follower needs it.
func TestThePositionOfAWrongClockCounts(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "210"}
	gone := f.process(d.Meta("failover"))
	f.look(t, gone, secs(90), upJob("a"))
	save(t, gone, secs(90))
	f.position = "206"
	s := f.process(d.Meta("failover"))
	s.Later = laterNumber
	f.look(t, s, secs(2), upJob("a"))
	ended := endedJob("a", secs(20))
	if pos, err := rule(s, secs(200), secs(20), ended); err != nil || pos != "210" {
		t.Errorf("%q, %v", pos, err)
	}
	if pos, err := rule(f.process(d.Meta("failover")), secs(200), secs(20), ended); !errors.Is(err, ErrNoSighting) {
		t.Errorf("alone it proves nothing: %q, %v", pos, err)
	}
}

// Each update of the plugin starts new processes. What the ones before them stored goes
// once it is of no use, and a process knows that after 10 minutes.
func TestTheRecordsOfOldProcessesGo(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	size := func() int {
		meta, err := d.Meta("failover").GetMeta()
		if err != nil {
			t.Fatal(err)
		}
		return len(meta.Data)
	}
	first := 0
	for i := range 50 {
		at := noon.Add(time.Duration(i) * time.Hour)
		s := f.process(d.Meta("failover"))
		f.look(t, s, at, upJob("a"))
		save(t, s, at)
		if first == 0 {
			first = size()
		}
		f.look(t, s, at.Add(11*time.Minute), upJob("a"))
		save(t, s, at.Add(11*time.Minute))
	}
	if got := size(); got > first*3/2 {
		t.Errorf("%d bytes after 50 restarts, %d after the first start", got, first)
	}
	// One that is quiet for hours stays: its follower was not promoted yet.
	f.there = false
	last := f.process(d.Meta("failover"))
	for i := 50; i < 60; i++ {
		at := noon.Add(time.Duration(i) * time.Hour)
		last.Record("other", NewSighting("1", at, []*ct.Job{upJob("x")}))
		f.look(t, last, at, lostJob("a", noon.Add(49*time.Hour+30*time.Second)))
		save(t, last, at)
	}
	if got := f.process(d.Meta("failover")).last("db"); got.Position != "100" {
		t.Errorf("%+v", got)
	}
}

// A plugin from before the records of processes runs next to a new one during an update.
func TestAnOlderPluginNextToANewOne(t *testing.T) {
	meta := (&pluginkittest.Discoverd{}).Meta("failover")
	f := &lookFake{named: true, there: true, position: "150"}
	s := f.process(meta)
	old := func(at time.Time) {
		t.Helper()
		have, err := meta.GetMeta()
		index := uint64(0)
		if err == nil {
			index = have.Index
		}
		text, _ := at.MarshalText()
		if err := meta.SetMeta(&discoverd.ServiceMeta{Index: index, Data: []byte(`{"sightings":{"db":{"position":"100","at":"` + string(text) + `","job":"a"},"other":{"position":"7","at":"` + string(text) + `","job":"x"}}}`)}); err != nil {
			t.Fatal(err)
		}
	}
	old(noon)
	f.look(t, s, secs(25), upJob("a"))
	save(t, s, secs(25))
	next := f.process(meta)
	if a, b := next.last("db").Position, next.last("other").Position; a != "150" || b != "7" {
		t.Errorf("%q and %q", a, b)
	}
	// The old one does not know the records, and replaces them.
	old(secs(26))
	f.look(t, s, secs(50), upJob("a"))
	save(t, s, secs(50))
	if got := f.process(meta).last("db"); got.Position != "150" || !got.At.Equal(secs(50)) {
		t.Errorf("%+v", got)
	}
}

// A list that hangs holds nobody up in the next ticks, and there is one at a time.
func TestAListThatHangsIsNotAskedAgain(t *testing.T) {
	defer func(wait, forget time.Duration) { listWait, listForgotten = wait, forget }(listWait, listForgotten)
	listWait, listForgotten = 100*time.Millisecond, time.Hour
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process((&pluginkittest.Discoverd{}).Meta("failover"))
	f.look(t, s, noon, upJob("a"))
	hang, asked := make(chan struct{}), new(atomic.Int32)
	list := func() ([]*ct.Job, error) { asked.Add(1); <-hang; return nil, errors.New("timeout") }
	tick := func(i int) {
		f.position = fmt.Sprint(100 + i)
		s.Watch("db", "leader.db.discoverd:5432", list, func() time.Time { return secs(i) }, f.read)
	}
	tick(1)
	start := time.Now()
	for i := 2; i < 50; i++ {
		tick(i)
	}
	if took := time.Since(start); took > time.Second || asked.Load() != 1 {
		t.Errorf("48 ticks took %v, and %d lists hang", took, asked.Load())
	}
	if got, _ := s.Own("db"); got.Position != "149" || !got.RunsOn {
		t.Errorf("%+v", got)
	}
	// One that never ends does not keep the watch from the controller for good.
	listForgotten = 0
	tick(50)
	listForgotten = time.Hour
	first := make(chan struct{})
	go func() { defer close(first); hang <- struct{}{} }() // one of the two ends
	<-first
	time.Sleep(20 * time.Millisecond)
	if tick(51); asked.Load() != 2 {
		t.Errorf("%d lists: the end of the forgotten one counts for the other", asked.Load())
	}
	listForgotten = 0
	f.watch(t, s, secs(60), upJob("a"))
	if got, _ := s.Own("db"); got.RunsOn {
		t.Errorf("listed again: %+v", got)
	}
	listForgotten = time.Hour
	close(hang)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if f.watch(t, s, secs(61), upJob("a")); time.Now().After(deadline) {
			t.Fatal("the end of the first list does not count")
		}
		s.mu.Lock()
		n := len(s.lists)
		s.mu.Unlock()
		if n == 0 {
			break
		}
	}
}

// pool is n primaries of a sampler. Those of gone do not answer until hang is closed.
func pool(n int, hang chan struct{}, gone func(i int) bool, asked *atomic.Int32) (out []Primary) {
	for i := range n {
		out = append(out, Primary{
			App: fmt.Sprintf("db-%d", i), Endpoint: "leader.db.discoverd:5432",
			Jobs: func() ([]*ct.Job, error) { return []*ct.Job{upJob("a")}, nil },
			Read: func(string) (string, error) {
				asked.Add(1)
				if gone(i) {
					<-hang
					return "", errors.New("timeout")
				}
				return "100", nil
			},
		})
	}
	return out
}

// Neither a primary that does not answer, nor discoverd, nor the list of the primaries
// holds the next sample up. Each of them can hang when a host is lost.
func TestASampleWaitsForNothingThatHangs(t *testing.T) {
	defer func(wait, known time.Duration) { sampleWait, primariesWait = wait, known }(sampleWait, primariesWait)
	sampleWait, primariesWait = 50*time.Millisecond, 20*time.Millisecond
	hang, asked := make(chan struct{}), new(atomic.Int32)
	defer close(hang)
	store := &hangingStore{SightingStore: (&pluginkittest.Discoverd{}).Meta("failover"), hang: hang}
	s := &Sightings{Store: store}
	all := pool(3, hang, func(i int) bool { return i == 0 }, asked)
	now := noon
	clock := func() time.Time { return now }
	if err := s.Sample(func() []Primary { return all }, clock); err != nil {
		t.Fatal(err)
	}
	if got := (&Sightings{Store: store}).last("db-2"); got.Position != "100" {
		t.Errorf("the ones that answered are not stored: %+v", got)
	}
	store.hangs.Store(true)
	listed := new(atomic.Int32)
	for i := 1; i <= 5; i++ {
		now = secs(30 * i)
		at, done := now, make(chan struct{})
		go func() {
			defer close(done)
			_ = s.Sample(func() []Primary { listed.Add(1); <-hang; return nil }, clock)
		}()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			a, _ := s.Own("db-1")
			b, _ := s.Own("db-2")
			if a.At.Equal(at) && b.At.Equal(at) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("sample %d: %v and %v", i, a.At, b.At)
			}
		}
		if i > 1 { // the first one waits in discoverd
			<-done
		}
	}
	if n := asked.Load(); n != 1+2*6 {
		t.Errorf("%d reads: the one that hangs is asked once", n)
	}
	if n := listed.Load(); n != 1 {
		t.Errorf("the plugin was asked for its primaries %d times while it hangs", n)
	}
}

// hangingStore is a discoverd that does not answer while hangs is set.
type hangingStore struct {
	SightingStore
	hangs atomic.Bool
	hang  chan struct{}
}

func (h *hangingStore) GetMeta() (*discoverd.ServiceMeta, error) {
	if h.hangs.Load() {
		<-h.hang
	}
	return h.SightingStore.GetMeta()
}

// Many primaries are read a few at a time, and lists that hang take no place of a read.
func TestSamplesAreReadAFewAtATime(t *testing.T) {
	defer func(wait time.Duration) { listWait = wait }(listWait)
	listWait = 20 * time.Millisecond
	hang := make(chan struct{})
	defer close(hang)
	var mu sync.Mutex
	now, most, listing, asked := 0, 0, 0, map[string]bool{}
	s := &Sightings{Parallel: 4}
	var all []Primary
	for i := range 40 {
		app := fmt.Sprintf("db-%d", i)
		s.Record(app, NewSighting("1", noon, []*ct.Job{upJob("a")}))
		all = append(all, Primary{
			App: app, Endpoint: "x:1",
			Jobs: func() ([]*ct.Job, error) {
				mu.Lock()
				listing++
				mu.Unlock()
				<-hang
				return nil, nil
			},
			Read: func(string) (string, error) {
				mu.Lock()
				now++
				most, asked[app] = max(most, now), true
				mu.Unlock()
				time.Sleep(time.Millisecond)
				mu.Lock()
				now--
				mu.Unlock()
				return "2", nil
			},
		})
	}
	if err := s.Sample(func() []Primary { return all }, func() time.Time { return secs(5) }); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 40 || most > 4 || most < 2 {
		t.Errorf("%d primaries were asked, %d at a time", len(asked), most)
	}
	mu.Lock()
	defer mu.Unlock()
	if listing != 4 {
		t.Errorf("the controller lists the jobs of %d at a time", listing)
	}
}

// The sampler goes on without anybody who waits for it, until its context ends.
func TestSampleEvery(t *testing.T) {
	asked, failed := new(atomic.Int32), make(chan error, 100)
	d := &pluginkittest.Discoverd{}
	d.SetDown(true)
	s := &Sightings{Store: d.Meta("failover")}
	all := pool(1, nil, func(int) bool { return false }, asked)
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		s.SampleEvery(ctx, time.Millisecond, func() []Primary { return all }, time.Now, func(err error) {
			select {
			case failed <- err:
			default:
			}
		})
	}()
	if err := <-failed; err == nil {
		t.Error("nobody hears that nothing was stored")
	}
	for deadline := time.Now().Add(5 * time.Second); asked.Load() < 3; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d reads", asked.Load())
		}
	}
	stop()
	<-ended
	n := asked.Load()
	time.Sleep(20 * time.Millisecond)
	if asked.Load() != n {
		t.Error("it goes on")
	}
}

func TestLatest(t *testing.T) {
	s := &Sightings{Later: laterNumber}
	a := Sighting{Position: "100", At: secs(60), Answered: secs(60), Quiet: secs(65), Job: "a", Addr: "a:1"}
	b := Sighting{Position: "200", At: secs(2), Answered: secs(2), Job: "a", RunsOn: true}
	other := b
	other.Job = "b"
	full := Sighting{Answered: secs(90), Job: "a", Addr: "b:1"}
	for name, tc := range map[string]struct{ a, b, want Sighting }{
		// The times are those of one answer: the clocks of the two can differ.
		"the later position, the later answer":  {a, b, Sighting{Position: "200", At: secs(60), Answered: secs(60), Quiet: secs(65), Job: "a", Addr: "a:1"}},
		"two runs":                              {a, other, a},
		"an answer without a position":          {b, full, Sighting{Position: "200", At: secs(2), Answered: secs(90), Job: "a", Addr: "b:1"}},
		"nothing yet":                           {Sighting{}, b, b},
		"the address of the other answer":       {b, Sighting{Position: "150", At: secs(1), Answered: secs(1), Job: "a", Addr: "c:1"}, Sighting{Position: "200", At: secs(2), Answered: secs(2), Job: "a", RunsOn: true, Addr: "c:1"}},
		"an earlier position with a later time": {Sighting{Position: "200", At: secs(10), Answered: secs(90), Job: "a"}, Sighting{Position: "100", At: secs(60), Answered: secs(60), Job: "a"}, Sighting{Position: "200", At: secs(60), Answered: secs(90), Job: "a"}},
	} {
		for i, pair := range [][2]Sighting{{tc.a, tc.b}, {tc.b, tc.a}} {
			if got := s.latest(pair[0], pair[1]); got != tc.want {
				t.Errorf("%s (%d): %+v, want %+v", name, i, got, tc.want)
			}
		}
	}
	// Without Later the time of the read decides.
	s.Later = nil
	if got := s.latest(a, b); got.Position != "100" {
		t.Errorf("%+v", got)
	}
}

func TestShiftOfAClock(t *testing.T) {
	s := &Sightings{}
	at := func(index uint64, clock, now int) time.Duration {
		s.hear(map[string]record{"x": {Clock: secs(clock)}}, index, secs(now))
		return s.clocks["x"].shift / time.Second
	}
	var got []time.Duration
	for _, step := range []struct {
		index      uint64
		clock, now int
	}{
		{1, 0, 30},    // an old record: nothing is known
		{1, 0, 35},    // nothing new
		{2, 38, 40},   // its clock can be right
		{3, 105, 45},  // it is ahead: written between 40 and 45
		{4, 107, 50},  // the same shift explains it
		{5, 60, 60},   // set back: it wrote after 50
		{4, 107, 61},  // an old answer of discoverd says nothing
		{6, 5, 65},    // a minute behind: written after 60
		{6, 5, 70},    //
		{7, 200, 100}, // ahead
		{7, 200, 95},  // another read that began before that one
		{8, 30, 105},  // written after 100
	} {
		got = append(got, at(step.index, step.clock, step.now))
	}
	if want := []time.Duration{0, 0, 0, -60, -60, -10, -10, 55, 55, -100, -100, 70}; !slices.Equal(got, want) {
		t.Errorf("shifts %v, want %v", got, want)
	}
}

// A primary that answers while the controller has no job of it at all runs, and nobody
// can say later which run it was.
func TestAnAnswerWithoutAJob(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process(d.Meta("failover"))
	f.look(t, s, noon)
	save(t, s, noon)
	next := f.process(d.Meta("failover"))
	for _, at := range []int{0, 119} {
		if _, err := rule(next, secs(at), noon); !errors.Is(err, ErrRunsOn) {
			t.Error(at, err)
		}
	}
	if _, err := rule(next, secs(120), noon, endedJob("", noon)); !errors.Is(err, ErrNoSighting) {
		t.Error(err)
	}
}

// Nobody stored that the primary went quiet, because discoverd did not answer. The own
// record of this process still says that it runs on, and this process knows better.
func TestTheOwnRecordDoesNotCount(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process(d.Meta("failover"))
	lost := lostJob("a", secs(5))
	f.look(t, s, noon, upJob("a"))
	f.look(t, s, secs(10), lost)
	save(t, s, secs(10))
	f.there = false
	f.look(t, s, secs(15), lost)
	if pos, err := rule(s, secs(45), secs(5), lost); err != nil || pos != "100" {
		t.Errorf("%q, %v", pos, err)
	}
}

// What processes that are gone stored of a primary that nobody sees any more goes after a
// week.
func TestOldRecordsOfOthersAreDropped(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	gone, s := &Sightings{Store: d.Meta("failover")}, &Sightings{Store: d.Meta("failover")}
	gone.Record("old", NewSighting("1", noon, []*ct.Job{upJob("a")}))
	save(t, gone, noon)
	for _, late := range []time.Duration{0, sightingOutdated + time.Second} {
		at := noon.Add(sightingKept + late)
		s.Record("new", NewSighting("1", at, []*ct.Job{upJob("a")}))
		save(t, s, at)
		if has := (&Sightings{Store: d.Meta("failover")}).last("old").Position != ""; has != (late == 0) {
			t.Errorf("%v after a week it is stored: %v", late, has)
		}
	}
}

// The clock of an older plugin can be ahead too, and it did not store what it showed.
func TestAnOlderPluginWhoseClockIsAhead(t *testing.T) {
	meta := (&pluginkittest.Discoverd{}).Meta("failover")
	text, _ := secs(60).MarshalText()
	if err := meta.SetMeta(&discoverd.ServiceMeta{Data: []byte(`{"sightings":{"db":{"position":"100","at":"` + string(text) + `","job":"a"}}}`)}); err != nil {
		t.Fatal(err)
	}
	if pos, err := rule(&Sightings{Store: meta}, secs(40), secs(38), endedJob("a", secs(38))); err != nil || pos != "100" {
		t.Errorf("%q, %v", pos, err)
	}
}

// A process whose clock is an hour off still counts for one that sees it write, and its
// record does not look like one of no use.
func TestAClockThatIsAnHourOff(t *testing.T) {
	for _, skew := range []time.Duration{time.Hour, -time.Hour} {
		d := &pluginkittest.Discoverd{}
		f := &lookFake{named: true, there: true, position: "100"}
		one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
		lost := lostJob("a", secs(20))
		for i := 0; i <= 300; i += 5 {
			jobs := []*ct.Job{upJob("a")}
			if i >= 20 {
				jobs = []*ct.Job{lost}
			}
			f.there = i == 0
			f.look(t, one, secs(i), jobs...)
			one.Record("other", NewSighting("1", secs(i), []*ct.Job{upJob("x")})) // it writes all the time
			save(t, one, secs(i))
			if pos, err := rule(one, secs(i), secs(20), lost); i >= 40 && !errors.Is(err, ErrRunsOn) {
				t.Fatalf("%v ahead, %d s, after its own write: %q, %v", skew, i, pos, err)
			}
			f.there = true
			f.look(t, two, secs(i+2).Add(skew), jobs...)
			save(t, two, secs(i+2).Add(skew))
		}
	}
}
