package pluginkit

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

var noon = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func endedJob(id string, at time.Time) *ct.Job {
	return &ct.Job{UUID: id, State: ct.JobStateDown, UpdatedAt: &at}
}

func blockedJob(at time.Time) *ct.Job {
	return &ct.Job{UUID: "blocked", State: ct.JobStateBlocked, UpdatedAt: &at}
}

func upJob(id string) *ct.Job { return &ct.Job{UUID: id, State: ct.JobStateUp} }

func position(t *testing.T, s *Sightings, app string, stopped time.Time, jobs ...*ct.Job) string {
	t.Helper()
	seen, err := s.Last(app, stopped, 30*time.Second, jobs)
	if err != nil && !errors.Is(err, ErrNoSighting) {
		t.Fatal(err)
	}
	return seen.Position
}

func TestSightingsAreStoredForTheNextProcess(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	one := &Sightings{Store: d.Meta("failover")}
	one.Record("db-1", NewSighting("100", noon, []*ct.Job{{State: ct.JobStateBlocked, UUID: "b"}, upJob("a")}))
	one.Record("db-2", NewSighting("200", noon, []*ct.Job{upJob("c")}))
	stop := noon.Add(20 * time.Second)
	save := func(s *Sightings, app string, now time.Time, writes int) {
		t.Helper()
		before := d.MetaWrites()
		if err := s.Save(app, now); err != nil {
			t.Fatal(err)
		}
		if n := d.MetaWrites() - before; n != writes {
			t.Fatalf("%d writes, want %d", n, writes)
		}
	}
	save(one, "db-1", stop, 1)
	save(one, "db-1", stop, 0)
	save(one, "db-2", stop, 1)
	next := &Sightings{Store: d.Meta("failover")}
	if a, b := position(t, next, "db-1", stop, endedJob("a", stop)), position(t, next, "db-2", stop, endedJob("c", stop)); a != "100" || b != "200" {
		t.Errorf("the next process has %q and %q", a, b)
	}
	save(next, "db-1", stop, 0) // it has seen nothing

	// Another outage: the one that saw the primary later has the last word.
	next.Record("db-2", NewSighting("210", stop, []*ct.Job{upJob("c")}))
	save(next, "db-2", stop, 1)
	one.Record("db-2", NewSighting("205", noon.Add(time.Second), []*ct.Job{upJob("c")}))
	save(one, "db-2", stop, 0)
	third := &Sightings{Store: d.Meta("failover")}
	if a, b := position(t, third, "db-1", stop, endedJob("a", stop)), position(t, third, "db-2", stop, endedJob("c", stop)); a != "100" || b != "210" {
		t.Errorf("after the second process: %q and %q", a, b)
	}

	// One from the future proves nothing and is replaced.
	one.Record("db-2", NewSighting("206", noon.Add(2*time.Second), []*ct.Job{upJob("c")}))
	save(one, "db-2", noon.Add(3*time.Second), 1)
	if got := position(t, third, "db-2", stop, endedJob("c", stop)); got != "206" {
		t.Errorf("a sighting from the future stayed: %q", got)
	}
}

func TestStoredSightingOfAnotherRunDoesNotCount(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	s := &Sightings{Store: d.Meta("failover")}
	s.Record("db", NewSighting("100", noon, []*ct.Job{upJob("a")}))
	s.Record("no-job", NewSighting("100", noon, nil))
	for _, app := range []string{"db", "no-job"} {
		if err := s.Save(app, noon); err != nil {
			t.Fatal(err)
		}
	}
	next := &Sightings{Store: d.Meta("failover")}
	at := func(s int) time.Time { return noon.Add(time.Duration(s) * time.Second) }
	noID := endedJob("", at(20))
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
		"nobody knows when another job ran":     {"db", at(20), []*ct.Job{endedJob("a", at(20)), {UUID: "b", State: ct.JobStateDown}}, ""},
		"the jobs are of another instance":      {"db", at(20), []*ct.Job{endedJob("copy", at(-1))}, ""},
		"there are no jobs":                     {"db", at(20), nil, ""},
		"the clock of its host was wrong":       {"db", at(-6), []*ct.Job{endedJob("a", at(-6))}, ""},
		"the clocks differ a little":            {"db", at(-5), []*ct.Job{endedJob("a", at(-5))}, "100"},
		"no job was up when it was read":        {"no-job", at(20), []*ct.Job{noID}, ""},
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
	if err := two.Save("db", noon.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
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
	if _, err := s.Last("db", stop, time.Minute, jobs); err == nil || errors.Is(err, ErrNoSighting) {
		t.Errorf("nobody knows whether there is one: %v", err)
	}
	s.Record("db", NewSighting("100", noon, []*ct.Job{upJob("a")}))
	if err := s.Save("db", noon); err == nil {
		t.Error("Save hides that nothing was stored")
	}
	if got := position(t, s, "db", stop, jobs...); got != "100" {
		t.Errorf("its own sighting needs no discoverd: %q", got)
	}
	d.SetDown(false)
	if err := s.Save("db", noon); err != nil {
		t.Error(err)
	}
	if err := (&Sightings{}).Save("db", noon); err != nil {
		t.Errorf("in memory only: %v", err)
	}
	if _, err := (&Sightings{}).Last("db", stop, time.Minute, jobs); !errors.Is(err, ErrNoSighting) {
		t.Errorf("in memory only: %v", err)
	}

	// What is no sighting proves nothing, and goes with the next write.
	meta, _ := s.Store.GetMeta()
	if err := s.Store.SetMeta(&discoverd.ServiceMeta{Data: json.RawMessage(`"?"`), Index: meta.Index}); err != nil {
		t.Fatal(err)
	}
	next := &Sightings{Store: s.Store}
	if _, err := next.Last("db", stop, time.Minute, jobs); !errors.Is(err, ErrNoSighting) {
		t.Error(err)
	}
	s.Record("db", NewSighting("101", stop, []*ct.Job{upJob("a")}))
	if err := s.Save("db", stop); err != nil {
		t.Fatal(err)
	}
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
		if err := other.Save("db-2", noon); err != nil {
			t.Error(err)
		}
	}}}
	s.Record("db-1", NewSighting("100", noon, jobs))
	if err := s.Save("db-1", noon); err == nil {
		t.Error("the write was based on an old answer")
	}
	if err := s.Save("db-1", noon); err != nil {
		t.Fatal(err)
	}
	for app, want := range map[string]string{"db-1": "100", "db-2": "200"} {
		if got := position(t, &Sightings{Store: d.Meta("failover")}, app, noon, endedJob("a", noon)); got != want {
			t.Errorf("%s: %q, want %s", app, got, want)
		}
	}
}

func TestOldSightingsAreDropped(t *testing.T) {
	d := &pluginkittest.Discoverd{}
	s := &Sightings{Store: d.Meta("failover")}
	save := func(app string, at time.Time) {
		t.Helper()
		s.Record(app, NewSighting("1", at, []*ct.Job{upJob("a")}))
		if err := s.Save(app, at); err != nil {
			t.Fatal(err)
		}
	}
	has := func(app string) bool {
		return position(t, &Sightings{Store: d.Meta("failover")}, app, noon, endedJob("a", noon)) != ""
	}
	save("old", noon)
	save("new", noon.Add(sightingKept))
	if !has("old") {
		t.Fatal("dropped too soon")
	}
	save("new", noon.Add(sightingKept+time.Second))
	if has("old") {
		t.Fatal("the sightings pile up")
	}
	// The process that saw it still runs, and its primary is still down.
	before := d.MetaWrites()
	s.Record("old", NewSighting("1", noon, []*ct.Job{upJob("a")}))
	if err := s.Save("old", noon.Add(sightingKept+time.Second)); err != nil || d.MetaWrites() != before {
		t.Fatalf("%d writes of an old one: %v", d.MetaWrites()-before, err)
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
