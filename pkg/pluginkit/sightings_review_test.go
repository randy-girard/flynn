package pluginkit

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

func laterNumber(a, b string) bool {
	x, _ := strconv.Atoi(a)
	y, _ := strconv.Atoi(b)
	return x > y
}

// The primary was full for a while, and then its host took every API process with
// it. The follower can lack all that it wrote while it was full.
func TestAnOldPositionIsNoneWhenEveryProcessEnded(t *testing.T) {
	for full, want := range map[int]bool{25: true, 45: false, 180: false} {
		d := &pluginkittest.Discoverd{}
		f := &lookFake{named: true, there: true, position: "100"}
		s := f.process(d.Meta("failover"))
		f.look(t, s, noon, upJob("a"))
		save(t, s, noon)
		f.full = true
		for i := 5; i <= full; i += 5 {
			f.look(t, s, secs(i), upJob("a"))
			save(t, s, secs(i))
		}
		f.there, f.full = false, false
		next := f.process(d.Meta("failover"))
		lost := lostJob("a", secs(full+20))
		f.look(t, next, secs(full+40), lost)
		if pos, err := rule(next, secs(full+70), secs(full+20), lost); (err == nil) != want {
			t.Errorf("full for %d s: %q, %v", full, pos, err)
		}
	}
}

// What a process stores never takes a later position away, also not when the primary
// only told the other process.
func TestSaveKeepsTheLaterPosition(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	f.look(t, one, noon, upJob("a"))
	f.look(t, two, noon, upJob("a"))
	save(t, two, noon)
	f.position = "200"
	f.look(t, one, secs(20), upJob("a"))
	save(t, one, secs(20))
	f.full = true
	f.look(t, two, secs(40), upJob("a"))
	save(t, two, secs(40))
	started := f.process(d.Meta("failover"))
	f.look(t, started, secs(65), upJob("a"))
	save(t, started, secs(65))
	if got := f.process(d.Meta("failover")).last("db"); got.Position != "200" || !got.At.Equal(secs(20)) || !got.Answered.Equal(secs(65)) || got.Addr == "" {
		t.Errorf("stored %+v", got)
	}

	// The primary started again. A position of its last run says nothing about it.
	f.look(t, started, secs(90), upJob("b"))
	save(t, started, secs(90))
	if got := f.process(d.Meta("failover")).last("db"); got.Job != "b" || got.Position == "200" {
		t.Errorf("after a restart: %+v", got)
	}
}

// The clock of one process is a minute ahead, and it lost the primary first. Its last
// position looks like the newest.
func TestTheClockDoesNotHideALaterPosition(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	const ahead = time.Minute
	one, two := f.process(d.Meta("failover")), f.process(d.Meta("failover"))
	one.Later, two.Later = laterNumber, laterNumber
	f.look(t, one, noon.Add(ahead), upJob("a"))
	f.position = "200"
	f.look(t, two, secs(38), upJob("a"))
	save(t, two, secs(38))
	f.there = false
	f.look(t, one, secs(5).Add(ahead), upJob("a"))
	if pos, err := rule(one, secs(90).Add(ahead), secs(55), lostJob("a", secs(55))); pos == "100" {
		t.Errorf("%q, %v: the other process saw 200", pos, err)
	}
}

// Silence, an answer, and silence for good: only the last silence counts.
func TestAnAnswerEndsTheSilence(t *testing.T) {
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process((&pluginkittest.Discoverd{}).Meta("failover"))
	lost := lostJob("a", secs(8))
	for i, there := range []bool{true, false, false, false, false, false, false, false, true, false} {
		f.there = there
		f.look(t, s, secs(5*i), lost)
	}
	if pos, err := rule(s, secs(80), secs(8), lost); err != nil || pos != "100" {
		t.Errorf("%q, %v", pos, err)
	}
}

// The host that stopped can have run the database of the controller too. Nobody lists
// the jobs for a while then, but the primary is asked all the same.
func TestThePrimaryIsAskedWhileTheControllerIsAway(t *testing.T) {
	defer func(d time.Duration) { listWait = d }(listWait)
	listWait = 10 * time.Millisecond
	hangs := make(chan struct{})
	defer close(hangs)
	for name, away := range map[string]func() ([]*ct.Job, error){
		"it refuses": func() ([]*ct.Job, error) { return nil, errors.New("503") },
		"it hangs":   func() ([]*ct.Job, error) { <-hangs; return nil, errors.New("timeout") },
	} {
		for _, outage := range []int{0, 20, 60, 120} {
			d := &pluginkittest.Discoverd{}
			f := &lookFake{named: true, there: true, position: "100"}
			s := f.process(d.Meta("failover"))
			watch := func(at int, list func() ([]*ct.Job, error)) {
				now := secs(at)
				s.Watch("db", "leader.db.discoverd:5432", list, func() time.Time { return now }, func(addr string) (string, error) {
					if !f.there || addr == "" && !f.named {
						return "", errors.New("no answer")
					}
					return f.position, nil
				})
				save(t, s, now)
			}
			lists := func(jobs ...*ct.Job) func() ([]*ct.Job, error) {
				return func() ([]*ct.Job, error) { return jobs, nil }
			}
			watch(0, lists(upJob("a")))
			f.position = "150"
			watch(5, away) // the primary still answers, and the controller does not
			f.there, f.named = false, false
			for at := 10; at < 10+outage; at += 5 {
				watch(at, away)
			}
			lost := lostJob("a", secs(30))
			end := max(10+outage, 40)
			watch(end, lists(lost))
			for who, p := range map[string]*Sightings{"this process": s, "the next one": f.process(d.Meta("failover"))} {
				if pos, err := rule(p, secs(end+30), secs(30), lost); outage > 0 && (err != nil || pos != "150") {
					t.Errorf("%s for %d s, %s: %q, %v", name, outage, who, pos, err)
				}
			}
		}
	}
}

// A process that has not seen the primary run must not store a sighting without a job.
func TestAnUnknownPrimaryIsNotRecordedWhileTheControllerIsAway(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "100"}
	away := func() ([]*ct.Job, error) { return nil, errors.New("503") }
	watch := func(s *Sightings, at int) {
		s.Watch("db", "leader.db.discoverd:5432", away, func() time.Time { return secs(at) }, func(string) (string, error) { return f.position, nil })
		save(t, s, secs(at))
	}
	s := f.process(d.Meta("failover"))
	watch(s, 0)
	if _, ok := s.Own("db"); ok {
		t.Error("recorded a primary of which no job is known")
	}
	// Another process knows the job.
	f.look(t, s, secs(5), upJob("a"))
	save(t, s, secs(5))
	f.position = "150"
	next := f.process(d.Meta("failover"))
	watch(next, 30)
	if got, _ := next.Own("db"); got.Job != "a" || got.Position != "150" || !got.RunsOn {
		t.Errorf("%+v", got)
	}
}

// The port of a primary that the controller lists as down takes the connection, and
// then nothing comes. Its host lives, so the primary can run there.
func TestAPrimaryThatHangsRunsOn(t *testing.T) {
	f := &lookFake{there: true}
	s := f.process((&pluginkittest.Discoverd{}).Meta("failover"))
	s.Record("db", Sighting{Position: "100", At: noon, Answered: noon, Job: "a", Addr: "10.1.0.7:5432"})
	lost := lostJob("a", secs(5))
	look := func(at int, err error) {
		s.Look("db", "leader.db.discoverd:5432", []*ct.Job{lost}, secs(at), func(string) (string, error) { return "", err })
	}
	look(10, os.ErrDeadlineExceeded)
	if _, err := rule(s, secs(45), secs(5), lost); !errors.Is(err, ErrRunsOn) {
		t.Errorf("it hangs: %v", err)
	}
	// Nothing takes the connection, or it is another server.
	look(15, errors.New("certificate is valid for another name"))
	if pos, err := rule(s, secs(50), secs(5), lost); err != nil || pos != "100" {
		t.Errorf("another server: %q, %v", pos, err)
	}
	f.there = false
	look(20, os.ErrDeadlineExceeded)
	if pos, err := rule(s, secs(55), secs(5), lost); err != nil || pos != "100" {
		t.Errorf("no host: %q, %v", pos, err)
	}
}

// discoverd drops the primary after ten seconds without a heartbeat, so while the
// controller is away it is asked at its last address too.
func TestTheLastAddressIsAskedWhileTheControllerIsAway(t *testing.T) {
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process((&pluginkittest.Discoverd{}).Meta("failover"))
	f.look(t, s, noon, upJob("a"))
	f.named = false
	now := noon
	clock := func() time.Time { now = now.Add(10 * time.Second); return now }
	s.Watch("db", "leader.db.discoverd:5432", func() ([]*ct.Job, error) { return nil, errors.New("503") }, clock, func(addr string) (string, error) {
		if addr == "" {
			return "", errors.New("no such host")
		}
		return "150", nil
	})
	// The clock is read again after the wait for the controller.
	if got, _ := s.Own("db"); got.Position != "150" || !got.At.Equal(secs(20)) || !got.RunsOn {
		t.Errorf("%+v", got)
	}
}

// Two looks in one instant of the clock: the later one has more, and is what gets stored.
func TestTheSecondLookOfOneInstantIsStored(t *testing.T) {
	f := &lookFake{named: true, there: true, position: "100"}
	meta := (&pluginkittest.Discoverd{}).Meta("failover")
	s := f.process(meta)
	s.Later = nil
	look := func(now time.Time) {
		t.Helper()
		f.look(t, s, now, upJob("a"))
		if err := s.Save(now); err != nil {
			t.Fatal(err)
		}
	}
	look(noon)
	f.position = "120"
	look(noon)
	f.named, f.there = false, false
	look(noon.Add(time.Second))
	two := f.process(meta)
	two.Later = nil
	if got := two.last("db"); got.Position != "120" {
		t.Errorf("stored %+v", got)
	}
}

// A primary that answered again and then stopped has been quiet since the second stop.
func TestTheSilenceBeginsAnewAfterAnAnswer(t *testing.T) {
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process((&pluginkittest.Discoverd{}).Meta("failover"))
	for i, there := range []bool{true, false, true, false} {
		f.named, f.there = there, there
		f.look(t, s, noon.Add(time.Duration(i)*time.Minute), upJob("a"))
	}
	if got, _ := s.Own("db"); !got.Quiet.Equal(noon.Add(3 * time.Minute)) {
		t.Errorf("quiet since %v", got.Quiet)
	}
}

// The address stays known when discoverd does not resolve the name for a moment.
func TestTheAddressStaysKnown(t *testing.T) {
	f := &lookFake{named: true, there: true, position: "100"}
	s := f.process((&pluginkittest.Discoverd{}).Meta("failover"))
	f.look(t, s, noon, upJob("a"))
	first, _ := s.Own("db")
	s.Resolve = func(context.Context, string) ([]string, error) { return nil, errors.New("no such host") }
	f.look(t, s, noon.Add(time.Second), upJob("a"))
	if got, _ := s.Own("db"); got.Addr == "" || got.Addr != first.Addr || got.At.Equal(first.At) {
		t.Errorf("%+v, before %+v", got, first)
	}
}

func TestWhatASightingAdds(t *testing.T) {
	quiet := Sighting{Answered: noon, Quiet: noon.Add(time.Second)}
	if (Sighting{Answered: noon, Quiet: noon.Add(2 * time.Second)}).adds(quiet) {
		t.Error("each process would store its own begin of one silence")
	}
	if !quiet.adds(Sighting{Answered: noon}) {
		t.Error("the silence is not stored")
	}
}

// The scheduler makes a blocked job when the host of a database is lost, and the
// controller may not have a time for it. It never ran.
func TestABlockedJobWithoutATimeDoesNotHideTheLastOne(t *testing.T) {
	end := noon
	jobs := []*ct.Job{{UUID: "a", HostID: "h", State: ct.JobStateDown, UpdatedAt: &end}, {UUID: "b", State: ct.JobStateBlocked}}
	if !ranLast(Sighting{Job: "a"}, jobs) {
		t.Error("the sighting of a does not count")
	}
	jobs[1].State, jobs[1].HostID = ct.JobStateDown, "h"
	if ranLast(Sighting{Job: "a"}, jobs) {
		t.Error("b can have run after a")
	}
}

// An older plugin stored sightings without the time of the last answer.
func TestASightingOfAnOlderPluginCounts(t *testing.T) {
	meta := (&pluginkittest.Discoverd{}).Meta("failover")
	at, _ := noon.MarshalText()
	if err := meta.SetMeta(&discoverd.ServiceMeta{Data: []byte(`{"sightings":{"db":{"Position":"100","At":"` + string(at) + `","Job":"a"}}}`)}); err != nil {
		t.Fatal(err)
	}
	s := &Sightings{Store: meta}
	if got := s.last("db"); got.Position != "100" || !got.Answered.Equal(noon) {
		t.Errorf("%+v", got)
	}
}

// A plugin can keep in the position what the primary does not say itself, for example
// that it was started again. A process that is new has it from the stored one.
func TestAPositionIsAmendedWithTheLastOne(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	f := &lookFake{named: true, there: true, position: "a"}
	amend := func(last, next string) string {
		if last == "" || last[:1] == next {
			return next + strings.TrimLeft(last, "ab")
		}
		return next + "<" + last
	}
	one := f.process(d.Meta("failover"))
	one.Amend = amend
	f.look(t, one, noon, upJob("1"))
	save(t, one, noon)
	two := f.process(d.Meta("failover"))
	two.Amend = amend
	f.position = "b"
	for i, s := range []*Sightings{one, two, one, two} {
		f.look(t, s, secs(5+i), upJob("2"))
		if got, _ := s.Own("db"); got.Position != "b<a" {
			t.Errorf("look %d: %q", i, got.Position)
		}
	}
	// An answer without a position leaves the last one as it is.
	one.Look("db", "leader.db.discoverd:5432", []*ct.Job{upJob("2")}, secs(20), func(string) (string, error) { return "", ErrNoPosition })
	if got, _ := one.Own("db"); got.Position != "b<a" || !got.Answered.Equal(secs(20)) {
		t.Errorf("%+v", got)
	}
}

// Only x reads the primary while it has its second history. y, and a process that is new,
// know of that one too when they decide on a failover.
func TestAPositionIsAmendedWithWhatTheOthersSaw(t *testing.T) {
	amend := func(last, next string) string {
		for _, history := range strings.Split(last, "") {
			if !strings.Contains(next, history) {
				next += history
			}
		}
		return next
	}
	for _, ahead := range []int{0, 3600, -3600} { // the clock of x
		d := &pluginkittest.Discoverd{}
		f := &lookFake{named: true, there: true, position: "a"}
		x, y, z := f.process(d.Meta("failover")), f.process(d.Meta("failover")), f.process(d.Meta("failover"))
		x.Amend, y.Amend, z.Amend = amend, amend, amend
		look := func(s *Sightings, at int, job string) {
			if s == x {
				at += ahead
			}
			f.look(t, s, secs(at), upJob(job))
			save(t, s, secs(at))
		}
		look(x, 0, "1")
		look(y, 1, "1")
		f.position = "b"
		look(x, 5, "2")
		look(x, 6, "2") // Before that it takes what y stored for new.
		f.position = "d"
		f.look(t, x, secs(7+ahead), upJob("2")) // It has not stored that.
		save(t, y, secs(8))
		f.position = "c"
		look(y, 10, "3")
		status, stop := int32(1), secs(12)
		ended := []*ct.Job{lostJob("1", secs(4)), lostJob("2", secs(8)), lostJob("3", stop)}
		ended[2].ExitStatus = &status
		want := map[*Sightings]string{y: "ab", z: "ab"}
		if ahead == 0 {
			want[x] = "abd"
		}
		for s, histories := range want {
			got := position(t, s, "db", stop, ended...)
			for _, history := range strings.Split(histories, "") {
				if got == "" || got[:1] != "c" || !strings.Contains(got, history) {
					t.Errorf("x is %d s ahead: %q is without %s", ahead, got, history)
				}
			}
		}
		// The controller keeps no job for ever. y has seen how the clock of x is.
		if got := position(t, y, "db", stop, ended[2]); !strings.Contains(got, "b") {
			t.Errorf("x is %d s ahead, and its job is not listed: %q", ahead, got)
		}
		// The controller did not list the job of the next run yet. That history is no
		// earlier one.
		f.position = "e"
		look(x, 14, "4")
		for _, s := range []*Sightings{y, z} {
			if got := position(t, s, "db", stop, ended...); got == "" || got[:1] != "c" || strings.Contains(got, "e") {
				t.Errorf("x is %d s ahead, after the next run began: %q", ahead, got)
			}
		}
	}
}
