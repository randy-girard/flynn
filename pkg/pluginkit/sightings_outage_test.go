package pluginkit

import (
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"
	"unsafe"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

// offBy is t, which time.Now gave, on a host whose clock is wrong by off. Sub and After
// compare two such times by the monotonic clock, as in a process whose clock was set, and
// JSON has the wrong time.
func offBy(t time.Time, off time.Duration) time.Time {
	p := (*struct {
		wall uint64
		ext  int64
		loc  *time.Location
	})(unsafe.Pointer(&t))
	was := t.Round(0)
	p.wall += uint64(int64(off/time.Second)) << 30
	if t.Round(0).Sub(was) != off {
		panic("time.Time is another one now, or has no monotonic time")
	}
	return t
}

// split is an outage in which only y reaches the primary: x, with the lease, loses it at
// 60 s, the controller gives up its host at 80 s, and y reads it on, or loses it at yLost.
type split struct {
	base       time.Time
	d          *pluginkittest.Discoverd
	x, y, z    *Sightings                // z reads and stores before y, when there is one
	xOff, yOff func(n int) time.Duration // how wrong their clocks are at n seconds
	xLost      int
	yLost      int
	yEnds      int
	zLost      int
	before     func(n int)
	beforeLast func(n int)
	position   string // of the last answer of Last
}

func newSplit() *split {
	d := &pluginkittest.Discoverd{}
	none := func(int) time.Duration { return 0 }
	return &split{base: time.Now(), d: d, xOff: none, yOff: none, xLost: 60, yLost: 700, yEnds: 700, before: func(int) {}, beforeLast: func(int) {},
		x: &Sightings{Store: d.Meta("failover"), Later: laterNumber}, y: &Sightings{Store: d.Meta("failover"), Later: laterNumber}}
}

// run gives the seconds at which x may promote.
func (sp *split) run() (promotes []int) {
	at := func(n int, off func(int) time.Duration) time.Time {
		return offBy(sp.base.Add(time.Duration(n)*time.Second), off(n))
	}
	stop := sp.base.Round(0).Add(80 * time.Second)
	read := func(n, lost int) Read {
		return func(string) (string, error) {
			if n >= lost {
				return "", errors.New("timeout")
			}
			return strconv.Itoa(n), nil
		}
	}
	for n := 0; n < 700; n += 5 {
		jobs := []*ct.Job{upJob("a")}
		if n >= 80 {
			jobs = []*ct.Job{lostJob("a", stop)}
		}
		sp.before(n)
		sp.x.Look("db", "x:1", jobs, at(n, sp.xOff), read(n, sp.xLost))
		_ = sp.x.Save(at(n, sp.xOff))
		sp.beforeLast(n)
		if n >= 80+30 { // a watch waits that long
			if seen, err := sp.x.Last("db", jobs, stop, at(n+1, sp.xOff), 30*time.Second); err == nil {
				promotes, sp.position = append(promotes, n+1), seen.Position
			}
		}
		if sp.z != nil {
			right := sp.base.Add(time.Duration(n+1) * time.Second)
			sp.z.Look("db", "x:1", jobs, right, read(n+1, sp.zLost))
			_ = sp.z.Save(right)
		}
		if n < sp.yEnds {
			sp.y.Look("db", "x:1", jobs, at(n+2, sp.yOff), read(n+2, sp.yLost))
			_ = sp.y.Save(at(n+2, sp.yOff))
		}
	}
	return promotes
}

// setAt is a clock that is wrong by off until it is set at when.
func setAt(when int, off time.Duration) func(int) time.Duration {
	return func(n int) time.Duration {
		if n < when {
			return off
		}
		return 0
	}
}

// eachStep runs f with a clock that is set back or forward, by little and by much, before,
// in and after the outage.
func eachStep(t *testing.T, f func(t *testing.T, when int, clock func(int) time.Duration)) {
	for _, off := range []time.Duration{30 * time.Second, time.Minute, 9 * time.Minute, 12 * time.Minute, 5 * time.Hour, 200 * 24 * time.Hour} {
		for _, when := range []int{20, 60, 65, 70, 85, 100, 118, 120} {
			t.Run(fmt.Sprintf("back by %v at %d", off, when), func(t *testing.T) { f(t, when, setAt(when, off)) })
			t.Run(fmt.Sprintf("forward by %v at %d", off, when), func(t *testing.T) { f(t, when, setAt(when, -off)) })
		}
	}
}

// NTP sets the clock of a host that started with a wrong one, while y reads the primary.
func TestAClockThatIsSetWhileThePrimaryRunsOn(t *testing.T) {
	eachStep(t, func(t *testing.T, _ int, clock func(int) time.Duration) {
		sp := newSplit()
		sp.yOff = clock
		if p := sp.run(); len(p) > 0 {
			t.Errorf("the clock of y: x may promote in %d ticks, from %d s to %d s", len(p), p[0], p[len(p)-1])
		}
		sp = newSplit()
		sp.xOff = clock
		if p := sp.run(); len(p) > 0 {
			t.Errorf("the clock of x: it may promote in %d ticks, from %d s to %d s", len(p), p[0], p[len(p)-1])
		}
	})
	// z stores what it reads before y does, so y has only its own word to renew. y cannot
	// write for a minute when z loses the primary, so its word has to be recent then.
	for _, back := range []time.Duration{0, time.Minute, time.Hour} {
		sp := newSplit()
		sp.z, sp.zLost, sp.yOff = &Sightings{Store: sp.d.Meta("failover"), Later: laterNumber}, 320, setAt(160, back)
		down := false
		sp.y.Store, sp.before = &readOnly{sp.y.Store, &down}, func(n int) { down = n >= 320 && n < 380 }
		if p := sp.run(); len(p) > 0 {
			t.Errorf("the clock of y, set back by %v: when z loses the primary x may promote at %v", back, p)
		}
	}
}

// The primary is lost for both, y read it last, and the clock of x is set. The follower
// that has what y read becomes the primary at the same time as without that. A clock that
// is still behind by more than a minute then has to be set first.
func TestAClockThatIsSetInAFailover(t *testing.T) {
	eachStep(t, func(t *testing.T, when int, clock func(int) time.Duration) {
		sp := newSplit()
		sp.xOff, sp.yLost = clock, 65
		want := 111
		if when > want && clock(want) < -time.Minute {
			want = when + 1
		}
		if p := sp.run(); len(p) == 0 || p[0] < want || p[0] > want+5 || sp.position != "62" {
			t.Errorf("x may promote at %v with position %q, want from %d s on and 62", p, sp.position, want)
		}
	})
	// x never read it, and y ended without a word that it is lost. What y stored last counts.
	for _, back := range []time.Duration{0, time.Minute, 9 * time.Minute, 5 * time.Hour} {
		for _, when := range []int{20, 65, 70, 85, 100} {
			sp := newSplit()
			sp.xOff, sp.xLost, sp.yEnds = setAt(when, back), 0, 60
			if p := sp.run(); len(p) == 0 || p[0] > 116 || sp.position != "42" {
				t.Errorf("x, set back by %v at %d s, may promote at %v with position %q", back, when, p, sp.position)
			}
		}
	}
}

// A machine that is paused goes on with a clock that jumps ahead, and its processes do not
// know that. What y stored before is as old as it says.
func TestAWatchThatWasPaused(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	x, y := &Sightings{Store: d.Meta("failover")}, &Sightings{Store: d.Meta("failover")}
	base := time.Now()
	at := func(n int) time.Time {
		if n > 60 {
			return offBy(base.Add(time.Duration(n-540)*time.Second), 540*time.Second)
		}
		return base.Add(time.Duration(n) * time.Second)
	}
	up := []*ct.Job{upJob("a")}
	y.Look("db", "x:1", up, base.Add(50*time.Second), func(string) (string, error) { return "100", nil })
	save(t, y, base.Add(50*time.Second))
	gone := func(string) (string, error) { return "", errors.New("timeout") }
	x.Look("db", "x:1", up, at(55), gone)
	save(t, x, at(55))
	stop := base.Round(0).Add(600 * time.Second)
	for n := 605; n < 900; n += 5 {
		down := []*ct.Job{lostJob("a", stop)}
		x.Look("db", "x:1", down, at(n), gone)
		save(t, x, at(n))
		if seen, err := x.Last("db", down, stop, at(n+1), 30*time.Second); err == nil {
			t.Fatalf("%d s: x may promote with %q, which y read at 50 s", n, seen.Position)
		}
	}
}

// The machine of x is paused from 60 s to 600 s, and so is its monotonic clock. The primary
// ends at 598 s. x read it at 58 s, and y until it ends itself.
func TestAWatchThatReadThePrimaryAndWasPaused(t *testing.T) {
	gone := func(string) (string, error) { return "", errors.New("timeout") }
	for _, yLast := range []int{0, 300, 301, 560, 590} { // At 301 the clock of y is a minute ahead.
		for _, xAsks := range []bool{true, false} {
			d := &pluginkittest.Discoverd{}
			x, y, z := &Sightings{Store: d.Meta("failover"), Later: laterNumber}, &Sightings{Store: d.Meta("failover"), Later: laterNumber}, &Sightings{Store: d.Meta("failover"), Later: laterNumber}
			base := time.Now()
			right := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
			paused := func(n int) time.Time { return offBy(right(n-540), 540*time.Second) }
			up := []*ct.Job{upJob("a")}
			ahead := time.Duration(yLast%10) * time.Minute
			look := func(s *Sightings, n int, off time.Duration) {
				s.Look("db", "x:1", up, offBy(right(n), off), func(string) (string, error) { return strconv.Itoa(n), nil })
				save(t, s, offBy(right(n), off))
			}
			look(x, 40, 0)
			if yLast > 0 {
				look(y, 50, ahead)
			}
			look(x, 58, 0)
			for n := 100; n <= yLast; n += 10 {
				look(y, n, ahead)
			}
			stop := base.Round(0).Add(598 * time.Second)
			ended := lostJob("a", stop)
			status := int32(1)
			ended.ExitStatus = &status
			down, got := []*ct.Job{ended}, ""
			for n := 601; n < 1000 && got == ""; n += 5 {
				x.Look("db", "x:1", down, paused(n), gone)
				save(t, x, paused(n))
				z.Look("db", "x:1", down, right(n+1), gone)
				save(t, z, right(n+1))
				if n < 631 {
					continue
				}
				asks, now := z, right(n+2)
				if xAsks {
					asks, now = x, paused(n+2)
				}
				if seen, err := asks.Last("db", down, stop, now, 30*time.Second); err == nil {
					got = seen.Position
				}
			}
			want := ""
			if yLast == 590 {
				want = "580" // the last one that y stored
			}
			if got != want {
				t.Errorf("y read it until %d s, x asks: %v: a follower that has %q may become the primary, want %q", yLast, xAsks, got, want)
			}
		}
	}
}

func TestTheOwnTimesAfterAPause(t *testing.T) {
	base := time.Now()
	seen := Sighting{At: base, Answered: base.Add(5 * time.Second), Quiet: base.Add(10 * time.Second)}
	at := func(seen Sighting) (at, answered, quiet time.Duration) {
		wall := base.Round(0)
		return seen.At.Sub(wall), seen.Answered.Sub(wall), seen.Quiet.Sub(wall)
	}
	now := base.Add(20 * time.Second)
	for off, want := range map[time.Duration][3]time.Duration{
		0:               {0, 5 * time.Second, 10 * time.Second},
		time.Hour:       {0, 5 * time.Second, time.Hour + 10*time.Second},
		-10 * time.Hour: {-10 * time.Hour, -10*time.Hour + 5*time.Second, -10*time.Hour + 10*time.Second},
	} {
		if a, b, c := at(seen.by(offBy(now, off))); [3]time.Duration{a, b, c} != want {
			t.Errorf("the clock jumped by %v: %v %v %v, want %v", off, a, b, c, want)
		}
	}
}

// x never read the primary, y did and ended. The clock of x is set forward.
func TestAClockThatIsSetForwardAfterTheLastReaderEnded(t *testing.T) {
	for _, off := range []time.Duration{time.Minute, 5 * time.Minute, time.Hour, 200 * 24 * time.Hour} {
		for _, when := range []int{20, 65, 85} {
			sp := newSplit()
			sp.xOff, sp.xLost, sp.yEnds = setAt(when, -off), 0, 60
			if p := sp.run(); len(p) == 0 || p[0] > 116 || sp.position != "42" {
				t.Errorf("x, set forward by %v at %d s, may promote at %v with position %q", off, when, p, sp.position)
			}
		}
	}
}

// The primary answers x while the controller lists it as down. A pause of the machine of x
// is no time in which nobody reached the primary.
func TestAPauseIsNoSilence(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	x := &Sightings{Store: d.Meta("failover"), Later: laterNumber}
	base := time.Now()
	paused := func(n int) time.Time { return offBy(base.Add(time.Duration(n-300)*time.Second), 300*time.Second) }
	stop := base.Round(0).Add(10 * time.Second)
	down := []*ct.Job{lostJob("a", stop)}
	reads := func(string) (string, error) { return "7", nil }
	x.Look("db", "x:1", []*ct.Job{upJob("a")}, base, reads)
	x.Look("db", "x:1", down, base.Add(40*time.Second), reads)
	save(t, x, base.Add(40*time.Second))
	if _, err := x.Last("db", down, stop, paused(345), 30*time.Second); !errors.Is(err, ErrRunsOn) {
		t.Errorf("before it asked again: %v", err)
	}
	x.Look("db", "x:1", down, base.Add(45*time.Second), func(string) (string, error) { return "", errors.New("timeout") })
	save(t, x, base.Add(45*time.Second))
	if _, err := x.Last("db", down, stop, paused(350), 30*time.Second); err == nil {
		t.Error("the primary is quiet for 5 s, and x may promote")
	}
}

// API processes that end before they are old enough to remove what others left.
func TestShortLivesLeaveNoHeap(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	base, last := time.Now(), ""
	for n := range 300 {
		s := &Sightings{Store: d.Meta("failover"), Later: laterNumber}
		now := base.Add(time.Duration(n) * 2 * time.Minute)
		s.Look("db", "x:1", []*ct.Job{upJob("a")}, now, func(string) (string, error) { return strconv.Itoa(n), nil })
		save(t, s, now)
		records, _, err := s.stored()
		if err != nil || len(records) > mostRecords {
			t.Fatalf("after %d processes: %d records, %v", n+1, len(records), err)
		}
		if records[s.id].Sightings["db"].Position != strconv.Itoa(n) || last != "" && records[last].Sightings["db"].Position != strconv.Itoa(n-1) {
			t.Fatalf("after %d processes the last ones are gone", n+1)
		}
		last = s.id
	}
	// One with a clock that is behind keeps what it says itself.
	s, late := &Sightings{Store: d.Meta("failover"), Later: laterNumber}, base.Add(-time.Hour)
	s.Look("db2", "x:1", []*ct.Job{upJob("b")}, late, func(string) (string, error) { return "1", nil })
	save(t, s, late)
	if records, _, _ := s.stored(); records[s.id].Sightings["db2"].Position != "1" {
		t.Error("the record of a process with a slow clock is gone")
	}
}

// A third API process ends and starts again and again while y reads the primary and x does
// not. The clock of y is behind, so its record looks like the oldest one.
func TestShortLivesHideNoReader(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	x, y := &Sightings{Store: d.Meta("failover"), Later: laterNumber}, &Sightings{Store: d.Meta("failover"), Later: laterNumber}
	base := time.Now()
	right := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	young := func(n int) {
		s := &Sightings{Store: d.Meta("failover"), Later: laterNumber}
		s.Look("other"+strconv.Itoa(n), "x:1", []*ct.Job{upJob("o")}, right(n), func(string) (string, error) { return "1", nil })
		save(t, s, right(n))
	}
	for n := -mostRecords - 5; n < 0; n++ {
		young(20 * n)
	}
	stop := base.Round(0).Add(80 * time.Second)
	for n := range 700 {
		jobs := []*ct.Job{upJob("a")}
		if n >= 80 {
			jobs = []*ct.Job{lostJob("a", stop)}
		}
		if n%20 == 4 {
			young(n)
		}
		if n%5 == 0 {
			x.Look("db", "x:1", jobs, right(n), func(string) (string, error) {
				if n >= 60 {
					return "", errors.New("timeout")
				}
				return strconv.Itoa(n), nil
			})
			save(t, x, right(n))
			if _, err := x.Last("db", jobs, stop, right(n), 30*time.Second); n >= 110 && !errors.Is(err, ErrRunsOn) {
				t.Fatalf("after %d s: %v", n, err)
			}
		}
		if n%5 == 2 {
			at := offBy(right(n), -30*time.Minute)
			y.Look("db", "x:1", jobs, at, func(string) (string, error) { return strconv.Itoa(n), nil })
			save(t, y, at)
		}
	}
}

// The only process that saw a primary has ended too. Its record goes after those that say
// nothing that a later one does not.
func TestShortLivesKeepTheLastSighting(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	base := time.Now()
	look := func(app, position string, at time.Time) {
		s := &Sightings{Store: d.Meta("failover"), Later: laterNumber}
		s.Look(app, "x:1", []*ct.Job{upJob(app)}, at, func(string) (string, error) { return position, nil })
		save(t, s, at)
	}
	look("dead", "7", base)
	for n := range 3 * mostRecords {
		look("db", strconv.Itoa(n), base.Add(time.Duration(n+1)*2*time.Minute))
	}
	s, now := &Sightings{Store: d.Meta("failover"), Later: laterNumber}, base.Add(time.Duration(3*mostRecords+1)*2*time.Minute)
	stop := base.Round(0).Add(5 * time.Second)
	if seen, err := s.Last("dead", []*ct.Job{endedJob("dead", stop)}, stop, now, 30*time.Second); err != nil || seen.Position != "7" {
		t.Errorf("%+v, %v", seen, err)
	}
}

// Discoverd is away for both when the controller gives up the host. Afterwards y needs a
// tick to say that the primary runs.
func TestNoPromoteRightAfterDiscoverdWasAway(t *testing.T) {
	for _, from := range []int{60, 70, 80, 110} {
		for _, length := range []int{5, 10, 30, 50, 80, 230} {
			sp := newSplit()
			sp.before = func(n int) { sp.d.SetDown(n >= from && n < from+length) }
			if p := sp.run(); len(p) > 0 {
				t.Errorf("away from %d s for %d s: x may promote at %v", from, length, p)
			}
			sp = newSplit()
			sp.yLost = 60
			sp.before = func(n int) { sp.d.SetDown(n >= from && n < from+length) }
			if p := sp.run(); len(p) == 0 || p[0] > max(126, from+length+20) {
				t.Errorf("away from %d s for %d s, and nobody reads the primary: x may promote at %v", from, length, p)
			}
		}
	}
}

// Without a majority discoverd answers reads and refuses writes. x sees that while it has
// something to say itself.
func TestNoPromoteRightAfterDiscoverdTookNoWrites(t *testing.T) {
	sp := newSplit()
	down := false
	sp.x.Store, sp.y.Store = &readOnly{sp.x.Store, &down}, &readOnly{sp.y.Store, &down}
	sp.before = func(n int) { down = n >= 60 && n < 130 }
	for _, n := range sp.run() {
		if n >= 130 { // Before that it cannot: the lock is a write too.
			t.Errorf("x may promote at %d s", n)
		}
	}
}

type readOnly struct {
	SightingStore
	on *bool
}

func (r *readOnly) SetMeta(meta *discoverd.ServiceMeta) error {
	if *r.on {
		return errors.New("no leader")
	}
	return r.SightingStore.SetMeta(meta)
}

// Discoverd fails for a second, in which x asks for the last sighting. y can have tried to
// write in the same second.
func TestNoPromoteAfterOneFailedRead(t *testing.T) {
	sp := newSplit()
	sp.yLost = 60
	sp.before = func(int) { sp.d.SetDown(false) }
	sp.beforeLast = func(n int) { sp.d.SetDown(n == 110) }
	if p := sp.run(); len(p) == 0 || p[0] != 126 {
		t.Errorf("x may promote at %v, want from 15 s after 111 s on", p)
	}
}

// Two processes write at the same time, and one of them has to try again. That is no
// outage of discoverd.
func TestAConflictDoesNotDelayAPromote(t *testing.T) {
	sp := newSplit()
	sp.yLost = 60
	st := &conflicts{SightingStore: sp.x.Store}
	sp.x.Store = st
	want := sp.run()[0]
	sp = newSplit()
	sp.yLost = 60
	st.SightingStore = sp.x.Store
	sp.x.Store = st
	other := &Sightings{Store: sp.d.Meta("failover")}
	sp.before = func(n int) {
		st.meanwhile = nil
		if n == want-1 {
			// x writes in this tick, because another primary is new.
			sp.x.Record("db2", NewSighting("1", sp.base.Add(time.Duration(n)*time.Second), []*ct.Job{upJob("b")}))
			st.meanwhile = func() {
				at := sp.base.Add(time.Duration(n) * time.Second)
				other.Record("db3", NewSighting("1", at, []*ct.Job{upJob("c")}))
				_ = other.Save(at)
			}
		}
	}
	if p := sp.run(); len(p) == 0 || p[0] != want {
		t.Errorf("x may promote at %v, want from %d on", p, want)
	}
	if st.n != 1 {
		t.Errorf("setup: %d conflicts", st.n)
	}
}

type conflicts struct {
	SightingStore
	meanwhile func()
	n         int
}

func (c *conflicts) SetMeta(meta *discoverd.ServiceMeta) error {
	if c.meanwhile != nil {
		c.meanwhile()
	}
	err := c.SightingStore.SetMeta(meta)
	if err != nil {
		c.n++
	}
	return err
}

// A server of discoverd that is behind answers x with what was stored before y said that
// the primary runs. x had a newer answer before. When discoverd counts from the start
// again, after a restore for example, that has to end.
func TestAnOldAnswerOfDiscoverd(t *testing.T) {
	sp := newSplit()
	st := &oldAnswers{SightingStore: sp.x.Store}
	sp.x.Store = st
	sp.before = func(n int) {
		if n == 75 {
			st.old, _ = st.SightingStore.GetMeta()
		}
		st.on = n == 150
	}
	if p := sp.run(); len(p) > 0 {
		t.Errorf("x may promote at %v", p)
	}
	sp = newSplit()
	sp.yLost = 60
	sp.before = func(n int) {
		if n == 70 {
			sp.x.heardIndex += 1000
		}
	}
	if p := sp.run(); len(p) == 0 || p[0] > 70+130 {
		t.Errorf("discoverd counts from the start again: x may promote at %v", p)
	}
}

// oldAnswers gives old while on.
type oldAnswers struct {
	SightingStore
	old *discoverd.ServiceMeta
	on  bool
}

func (o *oldAnswers) GetMeta() (*discoverd.ServiceMeta, error) {
	if o.on {
		return &discoverd.ServiceMeta{Data: o.old.Data, Index: o.old.Index}, nil
	}
	return o.SightingStore.GetMeta()
}
