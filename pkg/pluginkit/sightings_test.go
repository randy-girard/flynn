package pluginkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

var noon = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

// endedJob is a job that the controller saw end. The one of a host that it gave up
// has no exit status (lostJob).
func endedJob(id string, at time.Time) *ct.Job {
	status := int32(0)
	return &ct.Job{UUID: id, State: ct.JobStateDown, UpdatedAt: &at, ExitStatus: &status}
}

func lostJob(id string, at time.Time) *ct.Job {
	return &ct.Job{UUID: id, HostID: "h", State: ct.JobStateDown, UpdatedAt: &at}
}

func after(d time.Duration) time.Time { return noon.Add(d) }

func secs(n int) time.Time { return after(time.Duration(n) * time.Second) }

func blockedJob(at time.Time) *ct.Job {
	return &ct.Job{UUID: "blocked", State: ct.JobStateBlocked, UpdatedAt: &at}
}

func upJob(id string) *ct.Job { return &ct.Job{UUID: id, State: ct.JobStateUp} }

func position(t *testing.T, s *Sightings, app string, stopped time.Time, jobs ...*ct.Job) string {
	t.Helper()
	seen, err := s.Last(app, jobs, stopped, stopped.Add(30*time.Second), 30*time.Second)
	if err != nil && !errors.Is(err, ErrNoSighting) {
		t.Fatal(err)
	}
	return seen.Position
}

// writes is how often f writes sightings.
func writes(d *pluginkittest.Discoverd, f func()) int {
	before := d.MetaWrites()
	f()
	return d.MetaWrites() - before
}

func save(t *testing.T, s *Sightings, now time.Time) {
	t.Helper()
	if err := s.Save(now); err != nil {
		t.Fatal(err)
	}
}

func TestSightingsAreStoredForTheNextProcess(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	one, two := &Sightings{Store: d.Meta("failover")}, &Sightings{Store: d.Meta("failover")}
	next := func(app, job string, stop time.Time) string {
		t.Helper()
		return position(t, &Sightings{Store: d.Meta("failover")}, app, stop, endedJob(job, stop))
	}
	want := func(s *Sightings, now time.Time, n int) {
		t.Helper()
		if got := writes(d, func() { save(t, s, now) }); got != n {
			t.Fatalf("%d writes at %v, want %d", got, now.Sub(noon), n)
		}
	}
	want(one, noon, 0) // it has seen nothing
	one.Record("db-1", NewSighting("100", noon, []*ct.Job{{State: ct.JobStateBlocked, UUID: "b"}, upJob("a")}))
	one.Record("db-2", NewSighting("200", noon, []*ct.Job{upJob("c")}))
	want(one, noon, 1)
	want(one, noon, 0)
	if a, b := next("db-1", "a", secs(20)), next("db-2", "c", secs(20)); a != "100" || b != "200" {
		t.Errorf("the next process has %q and %q", a, b)
	}

	// The processes share the writes, and none has to lead.
	two.Record("db-2", NewSighting("205", secs(19), []*ct.Job{upJob("c")}))
	want(two, secs(19), 0)
	two.Record("db-2", NewSighting("210", secs(20), []*ct.Job{upJob("c")}))
	want(two, secs(20), 1)
	one.Record("db-2", NewSighting("209", secs(18), []*ct.Job{upJob("c")}))
	want(one, secs(20), 0)
	one.Record("db-1", NewSighting("110", secs(21), []*ct.Job{upJob("a")}))
	want(one, secs(21), 1)
	if a, b := next("db-1", "a", secs(30)), next("db-2", "c", secs(30)); a != "110" || b != "210" {
		t.Errorf("after the second process: %q and %q", a, b)
	}
}

// Every process has the primaries of a lost host at another moment. Each writes at
// most once in an outage, whatever its clock says.
func TestWritesInAnOutage(t *testing.T) {
	for skew, most := range map[time.Duration]int{0: 2, 2 * time.Second: 2, time.Minute: 3, -time.Minute: 3} {
		t.Run(skew.String(), func(t *testing.T) {
			d := &pluginkittest.Discoverd{}
			fake := &lookFake{named: true, there: true, position: "100"}
			one, two := fake.process(d.Meta("failover")), fake.process(d.Meta("failover"))
			run := func(from, to int, jobs ...*ct.Job) int {
				return writes(d, func() {
					for i := from; i < to; i += 5 {
						fake.look(t, one, secs(i), jobs...)
						save(t, one, secs(i))
						fake.look(t, two, secs(i+2).Add(skew), jobs...)
						save(t, two, secs(i+2).Add(skew))
					}
				})
			}
			if n := run(0, 300, upJob("a")); n > 2*300/20 {
				t.Errorf("%d writes in five minutes", n)
			} else if skew.Abs() < time.Minute && n > 300/20 {
				t.Errorf("the processes do not share the writes: %d", n)
			}
			fake.there, fake.named = false, false
			if n := run(300, 600, lostJob("a", secs(343))); n < 1 || n > most {
				t.Errorf("%d writes in the outage, want at most %d", n, most)
			}
		})
	}
}

// One from the future proves nothing and is replaced.
func TestSightingFromTheFutureIsReplaced(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	one, two := &Sightings{Store: d.Meta("failover")}, &Sightings{Store: d.Meta("failover")}
	two.Record("db", NewSighting("210", secs(60), []*ct.Job{upJob("c")}))
	save(t, two, secs(60))
	for _, at := range []int{2, 23} {
		one.Record("db", NewSighting(fmt.Sprint(200+at), secs(at), []*ct.Job{upJob("c")}))
		save(t, one, secs(at+1))
	}
	if got := position(t, &Sightings{Store: d.Meta("failover")}, "db", secs(40), endedJob("c", secs(40))); got != "223" {
		t.Errorf("%q", got)
	}
}

func TestStoredSightingOfAnotherRunDoesNotCount(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	s := &Sightings{Store: d.Meta("failover")}
	s.Record("db", NewSighting("100", noon, []*ct.Job{upJob("a")}))
	save(t, s, noon)
	next := &Sightings{Store: d.Meta("failover")}
	at := func(s int) time.Time { return noon.Add(time.Duration(s) * time.Second) }
	for name, tc := range map[string]struct {
		app     string
		stopped time.Time
		jobs    []*ct.Job
		want    string
	}{
		"the job that was seen ended":           {"db", at(30), []*ct.Job{endedJob("a", at(30)), endedJob("old", at(-90))}, "100"},
		"a blocked job never ran":               {"db", at(10), []*ct.Job{blockedJob(at(500)), endedJob("a", at(10))}, "100"},
		"it is too old":                         {"db", at(31), []*ct.Job{endedJob("a", at(31))}, ""},
		"another job ran after it":              {"db", at(20), []*ct.Job{endedJob("a", at(10)), endedJob("b", at(20))}, ""},
		"it did, by the clock of the database":  {"db", at(-3), []*ct.Job{endedJob("a", at(-5)), endedJob("b", at(-3))}, ""},
		"nobody knows when another job ran":     {"db", at(20), []*ct.Job{endedJob("a", at(20)), {UUID: "b", HostID: "h", State: ct.JobStateDown}}, ""},
		"the jobs are of another instance":      {"db", at(20), []*ct.Job{endedJob("copy", at(-1))}, ""},
		"there are no jobs":                     {"db", at(20), nil, ""},
		"the clock of its host was wrong":       {"db", at(-6), []*ct.Job{endedJob("a", at(-6))}, ""},
		"the clocks differ a little":            {"db", at(-5), []*ct.Job{endedJob("a", at(-5))}, "100"},
		"no primary of this name was ever seen": {"other", at(20), []*ct.Job{endedJob("a", at(20))}, ""},
	} {
		if got := position(t, next, tc.app, tc.stopped, tc.jobs...); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	// What this process saw itself counts as before.
	if got := position(t, s, "db", at(20)); got != "100" {
		t.Errorf("its own sighting: %q", got)
	}
	if got := position(t, s, "db", at(31)); got != "" {
		t.Errorf("its own old sighting: %q", got)
	}
}

// The other process may have seen the primary later, and then a follower needs
// more.
func TestNewestSightingCounts(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	one, two := &Sightings{Store: d.Meta("failover")}, &Sightings{Store: d.Meta("failover")}
	jobs := []*ct.Job{upJob("a")}
	one.Record("db", NewSighting("100", noon, jobs))
	two.Record("db", NewSighting("105", noon.Add(5*time.Second), jobs))
	save(t, two, noon.Add(5*time.Second))
	stop := noon.Add(10 * time.Second)
	if got := position(t, one, "db", stop, endedJob("a", stop)); got != "105" {
		t.Errorf("%q", got)
	}
	one.Record("db", NewSighting("108", noon.Add(8*time.Second), jobs))
	if got := position(t, one, "db", stop, endedJob("a", stop)); got != "108" {
		t.Errorf("%q", got)
	}
}

func TestSightingsWithoutDiscoverd(t *testing.T) {
	stop := noon.Add(time.Second)
	jobs := []*ct.Job{endedJob("a", stop)}
	d := &pluginkittest.Discoverd{}
	s := &Sightings{Store: d.Meta("failover")}
	d.SetDown(true)
	last := func(s *Sightings) error {
		_, err := s.Last("db", jobs, stop, stop, time.Minute)
		return err
	}
	if err := last(s); err == nil || errors.Is(err, ErrNoSighting) {
		t.Errorf("nobody knows whether there is one: %v", err)
	}
	s.Record("db", NewSighting("100", noon, []*ct.Job{upJob("a")}))
	if err := s.Save(noon); err == nil {
		t.Error("Save hides that nothing was stored")
	}
	if err := last(s); err == nil || errors.Is(err, ErrNoSighting) {
		t.Errorf("another process can have reached the primary: %v", err)
	}
	d.SetDown(false)
	save(t, s, noon)
	memory := &Sightings{}
	save(t, memory, noon)
	if err := last(memory); !errors.Is(err, ErrNoSighting) {
		t.Errorf("in memory only: %v", err)
	}
	memory.Record("db", NewSighting("100", noon, []*ct.Job{upJob("a")}))
	save(t, memory, noon)
	if got := position(t, memory, "db", stop, jobs...); got != "100" {
		t.Errorf("in memory only: %q", got)
	}

	// What is no sighting proves nothing, and goes with the next write.
	meta, _ := s.Store.GetMeta()
	if err := s.Store.SetMeta(&discoverd.ServiceMeta{Data: json.RawMessage(`"?"`), Index: meta.Index}); err != nil {
		t.Fatal(err)
	}
	next := &Sightings{Store: s.Store}
	if err := last(next); !errors.Is(err, ErrNoSighting) {
		t.Error(err)
	}
	s.Record("db", NewSighting("101", stop, []*ct.Job{upJob("a")}))
	save(t, s, stop)
	if got := position(t, next, "db", stop, jobs...); got != "101" {
		t.Errorf("%q", got)
	}
}

// staleMeta answers GetMeta with what was there before another process wrote.
type staleMeta struct {
	SightingStore
	between func()
}

func (m staleMeta) GetMeta() (*discoverd.ServiceMeta, error) {
	meta, err := m.SightingStore.GetMeta()
	m.between()
	return meta, err
}

func TestSaveDoesNotOverwriteAnotherProcess(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	jobs := []*ct.Job{upJob("a")}
	other := &Sightings{Store: d.Meta("failover")}
	other.Record("db-2", NewSighting("200", noon, jobs))
	s := &Sightings{Store: staleMeta{d.Meta("failover"), func() {
		if err := other.Save(noon); err != nil {
			t.Error(err)
		}
	}}}
	s.Record("db-1", NewSighting("100", noon, jobs))
	if err := s.Save(noon); err == nil {
		t.Error("the write was based on an old answer")
	}
	save(t, s, noon)
	for app, want := range map[string]string{"db-1": "100", "db-2": "200"} {
		if got := position(t, &Sightings{Store: d.Meta("failover")}, app, noon, endedJob("a", noon)); got != want {
			t.Errorf("%s: %q, want %s", app, got, want)
		}
	}
}

// lookFake is a primary as one API process reaches it: by the name that it has in
// discoverd, and at its address.
type lookFake struct {
	named, there bool
	position     string
	full         bool // it answers that it has no connection left
	reads        []string
	dials        int
}

func (f *lookFake) process(store SightingStore) *Sightings {
	return &Sightings{
		Store: store,
		Resolve: func(_ context.Context, host string) ([]string, error) {
			if host != "leader.db.discoverd" || !f.named {
				return nil, errors.New("no such host")
			}
			return []string{"10.1.0.7"}, nil
		},
		Dial: func(_ context.Context, _, addr string) (net.Conn, error) {
			f.dials++
			if addr != "10.1.0.7:5432" || !f.there {
				return nil, errors.New("no route to host")
			}
			c, _ := net.Pipe()
			return c, nil
		},
	}
}

func (f *lookFake) look(t *testing.T, s *Sightings, now time.Time, jobs ...*ct.Job) {
	t.Helper()
	s.Look("db", "leader.db.discoverd:5432", jobs, now, func(addr string) (string, error) {
		f.reads = append(f.reads, addr)
		if !f.there || addr == "" && !f.named {
			return "", errors.New("no answer")
		}
		if f.full {
			return "", fmt.Errorf("too many connections: %w", ErrNoPosition)
		}
		return f.position, nil
	})
}

// rule asks for the position at now, 30 s being the most that it can be too old.
func rule(s *Sightings, now, stopped time.Time, jobs ...*ct.Job) (string, error) {
	seen, err := s.Last("db", jobs, stopped, now, 30*time.Second)
	return seen.Position, err
}

// The scheduler lists the jobs of a host that it cannot reach as down. The
// primary can run on there and take writes, also when discoverd has lost it.
func TestNoLastSightingOfAPrimaryThatRunsOn(t *testing.T) {
	for name, tc := range map[string]struct{ named, full bool }{
		"discoverd still has it":             {named: true},
		"only its address answers":           {},
		"it answers without its position":    {named: true, full: true},
		"so does its address when only that": {full: true},
	} {
		t.Run(name, func(t *testing.T) {
			d := &pluginkittest.Discoverd{}
			f := &lookFake{named: true, there: true, position: "100"}
			one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
			f.look(t, one, noon, upJob("a"))
			f.look(t, two, noon, upJob("a"))
			save(t, two, noon)
			// Its host does not answer the scheduler any more, nor the first process.
			down := []*ct.Job{lostJob("a", secs(20)), blockedJob(secs(20))}
			f.there = false
			f.look(t, one, secs(5), upJob("a"))
			f.there, f.named, f.full = true, tc.named, tc.full
			for i := 25; i <= 600; i += 5 {
				f.look(t, two, secs(i), down...)
				save(t, two, secs(i))
				for who, s := range map[string]*Sightings{"the process that saw it": two, "the other process": one, "one that starts later": f.process(d.Meta("failover"))} {
					if pos, err := rule(s, secs(i), secs(20), down...); !errors.Is(err, ErrRunsOn) {
						t.Fatalf("%d s, %s: %q, %v", i, who, pos, err)
					}
				}
			}
			// It stops to answer. What it had when it did counts.
			f.there, f.named = false, false
			for i := 605; i < 635; i += 5 {
				f.look(t, two, secs(i), down...)
				save(t, two, secs(i))
				if pos, err := rule(two, secs(i), secs(20), down...); err == nil {
					t.Fatalf("%d s: %q", i, pos)
				}
			}
			for who, s := range map[string]*Sightings{"the process that saw it": two, "the other process": one, "one that starts later": f.process(d.Meta("failover"))} {
				pos, err := rule(s, secs(635), secs(20), down...)
				if tc.full {
					if !errors.Is(err, ErrNoSighting) {
						t.Errorf("its position is ten minutes old, %s: %q, %v", who, pos, err)
					}
				} else if err != nil || pos != "100" {
					t.Errorf("%s: %q, %v", who, pos, err)
				}
			}
		})
	}
}

// The process that reached the primary is gone. What it said last holds for a while.
func TestTheLastWordOfAnotherProcess(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	down := []*ct.Job{lostJob("a", secs(20))}
	f.look(t, two, secs(600), down...)
	save(t, two, secs(600))
	f.there, f.named = false, false
	f.look(t, one, secs(5), down...) // it never got an answer
	save(t, one, secs(600))
	if pos, err := rule(one, secs(719), secs(20), down...); !errors.Is(err, ErrRunsOn) {
		t.Errorf("%q, %v", pos, err)
	}
	if pos, err := rule(one, secs(720), secs(20), down...); err != nil || pos != "100" {
		t.Errorf("%q, %v", pos, err)
	}
}

// Nobody saw a lost host end. Its primary stopped at the first look without an answer.
func TestLastSightingBeforeAHostWasLost(t *testing.T) {
	for name, tc := range map[string]struct {
		looks   []int // the seconds at which a process looked, the primary answers until 0
		restart int   // another process looks from then on, and the first one stored nothing more
		stopped int   // the scheduler gave the host up
		want    bool
	}{
		"at once":                                  {[]int{0, 5, 10}, 0, 15, true},
		"after an ARP timeout":                     {[]int{0, 5, 10}, 0, 43, true},
		"after ten timeouts and an election":       {[]int{0, 5, 10}, 0, 131, true},
		"nobody looked for 30 s":                   {[]int{0, 30}, 0, 43, true},
		"nobody looked for longer":                 {[]int{0, 31}, 0, 43, false},
		"the host answered the scheduler for long": {[]int{0, 5}, 0, 246, false},
		"the API was on that host":                 {[]int{0}, 151, 131, true},
		"the API started long after it":            {[]int{0}, 241, 131, false},
		"no process looked":                        {[]int{0}, 0, 15, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := &pluginkittest.Discoverd{}
			f := &lookFake{named: true, there: true, position: "100"}
			s := f.process(d.Meta("failover"))
			for _, at := range tc.looks {
				f.there = at == 0
				f.look(t, s, secs(at), upJob("a"))
				save(t, s, secs(at))
			}
			f.there = false
			lost := lostJob("a", secs(tc.stopped))
			if tc.restart > 0 {
				s = f.process(d.Meta("failover"))
				f.look(t, s, secs(tc.restart), lost)
			}
			now := secs(max(tc.stopped, tc.restart) + 30)
			if pos, err := rule(s, now, secs(tc.stopped), lost); (err == nil) != tc.want || tc.want && pos != "100" {
				t.Errorf("%q, %v", pos, err)
			}
			if tc.restart > 0 || len(tc.looks) < 2 {
				return
			}
			if pos, err := rule(f.process(d.Meta("failover")), now, secs(tc.stopped), lost); (err == nil) != tc.want {
				t.Errorf("a process that starts later: %q, %v", pos, err)
			}
			// Of a job that the controller saw end it knows when.
			if _, err := rule(s, now, secs(tc.stopped), endedJob("a", secs(tc.stopped))); (err == nil) != (tc.stopped <= 30) {
				t.Errorf("a job that ended: %v", err)
			}
		})
	}
}

// The end of an earlier job says nothing about a primary that answered after it.
func TestTheEndOfAnEarlierJobIsNotTheStop(t *testing.T) {
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process(nil)
	ended := endedJob("a", noon)
	f.look(t, s, secs(600), ended)
	f.there = false
	f.look(t, s, secs(605), ended)
	if pos, err := rule(s, secs(620), noon, ended); !errors.Is(err, ErrRunsOn) {
		t.Errorf("quiet for 15 s: %q, %v", pos, err)
	}
	if pos, err := rule(s, secs(635), noon, ended); err != nil || pos != "100" {
		t.Errorf("quiet for 30 s: %q, %v", pos, err)
	}
}

// One process never reaches the primary. The other did, until both ended with the host.
func TestAProcessThatIsCutOffTakesTheLastSightingOfTheOther(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	f.there = false
	f.look(t, one, secs(-3600), upJob("a"))
	f.there = true
	f.look(t, two, noon, upJob("a"))
	save(t, two, noon)
	f.there = false
	lost := lostJob("a", secs(43))
	f.look(t, one, secs(45), lost)
	if pos, err := rule(one, secs(75), secs(43), lost); err != nil || pos != "100" {
		t.Errorf("%q, %v", pos, err)
	}
}

// The other processes hear at once that a primary runs on. That it is listed again they
// see themselves, so it has time until the next write.
func TestThatAPrimaryRunsOnIsStoredAtOnce(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process(d.Meta("failover"))
	for i, job := range []*ct.Job{upJob("a"), lostJob("a", secs(1)), upJob("a")} {
		f.look(t, s, secs(5*i), job)
		if n := writes(d, func() { save(t, s, secs(5*i)) }); n != []int{1, 1, 0}[i] {
			t.Errorf("look %d: %d writes", i, n)
		}
	}
}

func TestHostErrorIsAnEndThatWasSeen(t *testing.T) {
	msg := "no space left"
	s := &Sightings{}
	s.Record("db", NewSighting("100", noon, []*ct.Job{upJob("a")}))
	job := lostJob("a", secs(10))
	job.HostError = &msg
	if pos, err := rule(s, secs(40), secs(10), job); err != nil || pos != "100" {
		t.Errorf("%q, %v", pos, err)
	}
}

// The primary answers for a while without its position, and then its host is lost.
func TestAPrimaryThatIsFullRunsOn(t *testing.T) {
	for name, tc := range map[string]struct {
		full int
		want bool
	}{"for a moment": {20, true}, "for longer": {25, false}} {
		t.Run(name, func(t *testing.T) {
			f := &lookFake{named: true, there: true, position: "100"}
			s := f.process(nil)
			s.Store = nil
			f.look(t, s, noon, upJob("a"))
			f.full = true
			for i := 5; i <= tc.full; i += 5 {
				f.look(t, s, secs(i), upJob("a"))
			}
			f.there = false
			f.look(t, s, secs(tc.full+10), upJob("a"))
			f.look(t, s, secs(tc.full+15), upJob("a"))
			if pos, err := rule(s, secs(120), secs(90), lostJob("a", secs(90))); (err == nil) != tc.want {
				t.Errorf("%q, %v", pos, err)
			}
		})
	}
}

// Look asks at the address only when the name does not answer and the controller
// says that the primary is down, and only when something listens there.
func TestLookAtTheLastAddress(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process(d.Meta("failover"))
	f.look(t, s, noon, upJob("a"))
	f.named = false
	f.look(t, s, noon.Add(time.Second), upJob("a"))
	if f.dials != 0 || !slices.Equal(f.reads, []string{"", ""}) {
		t.Errorf("listed as up: %d dials, reads %q", f.dials, f.reads)
	}
	f.there, f.reads = false, nil
	f.look(t, s, noon.Add(2*time.Second), endedJob("a", noon.Add(2*time.Second)))
	if f.dials != 1 || !slices.Equal(f.reads, []string{""}) {
		t.Errorf("nothing listens: %d dials, reads %q", f.dials, f.reads)
	}
	// A process that starts now has the address from the stored sighting.
	f.there, f.reads = true, nil
	save(t, s, noon.Add(2*time.Second))
	next := f.process(d.Meta("failover"))
	f.look(t, next, noon.Add(3*time.Second), endedJob("a", noon.Add(2*time.Second)))
	if !slices.Equal(f.reads, []string{"", "10.1.0.7:5432"}) {
		t.Errorf("reads %q", f.reads)
	}

	// A server that is no primary answers there. That proves nothing.
	f.position, f.there = "", true
	last := f.process(d.Meta("failover"))
	f.look(t, last, noon.Add(4*time.Second), endedJob("a", noon.Add(2*time.Second)))
	if _, ok := last.Own("db"); ok || len(last.quiet) != 0 {
		t.Error("it counts as the primary, or as its silence")
	}
}

func TestOldSightingsAreDropped(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	s := &Sightings{Store: d.Meta("failover")}
	seen := func(app string, at time.Time) {
		t.Helper()
		s.Record(app, NewSighting("1", at, []*ct.Job{upJob("a")}))
		save(t, s, at)
	}
	has := func(app string) bool {
		return (&Sightings{Store: d.Meta("failover")}).last(app).Position != ""
	}
	seen("old", noon)
	seen("new", noon.Add(sightingKept))
	if !has("old") {
		t.Fatal("dropped too soon")
	}
	seen("new", noon.Add(sightingKept+sightingEvery))
	if has("old") {
		t.Fatal("the sightings pile up")
	}
	// The process that saw it still runs, and its primary is still down.
	if n := writes(d, func() { save(t, s, noon.Add(sightingKept+sightingEvery)) }); n != 0 || has("old") {
		t.Fatalf("%d writes of an old one", n)
	}
}

func TestLastJob(t *testing.T) {
	if LastJob(nil) != nil || LastJob([]*ct.Job{nil, {UUID: "x", State: ct.JobStateDown}}) != nil {
		t.Error("a job of which nobody knows when it ended")
	}
	last := LastJob([]*ct.Job{endedJob("a", noon), endedJob("b", noon.Add(time.Second)), endedJob("c", noon.Add(-time.Second)), blockedJob(noon.Add(time.Hour))})
	if last == nil || last.UUID != "b" {
		t.Errorf("%+v", last)
	}
}

// Two looks can overlap: one that hangs for long, and the one right before the fence.
// What the older one brings home late does not count any more.
func TestALateLookDoesNotCount(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	down := []*ct.Job{{UUID: "a", HostID: "h", State: ct.JobStateDown, UpdatedAt: &t0}}
	var s Sightings
	s.Look("pg", "", down, t0, func(string) (string, error) {
		s.Look("pg", "", down, t0.Add(20*time.Second), func(string) (string, error) { return "200", nil })
		return "100", nil
	})
	if seen, _ := s.Own("pg"); seen.Position != "200" {
		t.Errorf("an older position: %+v", seen)
	}
	s.Look("pg", "", down, t0.Add(30*time.Second), func(string) (string, error) {
		s.Look("pg", "", down, t0.Add(50*time.Second), func(string) (string, error) { return "300", nil })
		return "", errors.New("timeout")
	})
	if _, err := s.Last("pg", down, t0, t0.Add(65*time.Second), 30*time.Second); !errors.Is(err, ErrRunsOn) {
		t.Errorf("it answered after that look had begun: %v", err)
	}
}
