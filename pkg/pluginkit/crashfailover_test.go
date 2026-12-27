package pluginkit

import (
	"errors"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// crashApps is a controller with the apps of a primary (db) and its follower (copy).
type crashApps map[string]*ct.App

func (c crashApps) GetApp(name string) (*ct.App, error) {
	if app := c[name]; app != nil {
		return app, nil
	}
	return nil, errors.New("the controller does not answer")
}

func (c crashApps) UpdateAppMeta(app *ct.App) error {
	if c[app.Name] == nil {
		return errors.New("the controller does not answer")
	}
	c[app.Name] = app
	return nil
}

func newCrashApps() crashApps {
	return crashApps{"db": {Name: "db", ReleaseID: "rel"}, "copy": {Name: "copy", ReleaseID: "other"}}
}

func uses(releases ...string) func(string) (map[string]struct{}, error) {
	ids := map[string]struct{}{}
	for _, id := range releases {
		ids[id] = struct{}{}
	}
	return func(app string) (map[string]struct{}, error) {
		if app != "db" {
			return nil, errors.New("asked for " + app)
		}
		return ids, nil
	}
}

func TestAFailoverFromACrashLoop(t *testing.T) {
	stamp := func(name string, at time.Time) func(crashApps) {
		return func(c crashApps) {
			if err := MarkCrashFailover(c, name, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		change func(crashApps)
		inUse  func(string) (map[string]struct{}, error)
		jobs   []*ct.Job
		want   string
	}{
		"nothing else goes on":                     {want: "100"},
		"it runs":                                  {jobs: []*ct.Job{endedJob("a", secs(60)), upJob("b")}, want: ErrNoCrashLoop.Error()},
		"a deploy of another release":              {inUse: uses("rel", "next"), want: ErrNoCrashLoop.Error()},
		"a release that the app does not have yet": {inUse: uses("next"), want: ErrNoCrashLoop.Error()},
		"its releases cannot be read":              {inUse: func(string) (map[string]struct{}, error) { return nil, errors.New("down") }, want: "down"},
		"the primary cannot be read":               {change: func(c crashApps) { delete(c, "db") }, want: "read db: the controller does not answer"},
		"the follower cannot be read":              {change: func(c crashApps) { delete(c, "copy") }, want: "read copy: the controller does not answer"},
		"the primary got its place like that":      {change: stamp("db", secs(210-59*60)), want: ErrCrashedAgain.Error()},
		"an hour ago":                              {change: stamp("db", secs(210-60*60)), want: "100"},
		"by a clock that is ahead":                 {change: stamp("db", secs(300)), want: ErrCrashedAgain.Error()},
		"a try with this follower failed":          {change: stamp("copy", secs(200)), want: ErrCrashedAgain.Error()},
		"a time that is none":                      {change: func(c crashApps) { c["db"].Meta = map[string]string{MetaCrashFailover: "soon"} }, want: ErrCrashedAgain.Error()},
		"nobody knows the position":                {jobs: []*ct.Job{endedJob("x", secs(60)), waits("d", 4)}, want: ErrNoSighting.Error()},
	} {
		l := newLoop(t)
		l.look(l.x, 58, "100", nil, upJob("a"))
		l.look(l.x, 65, "", errors.New("refused"), upJob("b"))
		c := newCrashApps()
		if tc.change != nil {
			tc.change(c)
		}
		if tc.inUse == nil {
			tc.inUse = uses("rel")
		}
		if tc.jobs == nil {
			tc.jobs = ends()
		}
		_ = l.ask(l.x, 200, tc.jobs...)
		seen, err := l.x.CrashFailover(c, "db", "copy", tc.jobs, tc.inUse, secs(210), 30*time.Second)
		got := seen.Position
		if err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestMarkCrashFailoverKeepsTheOtherMeta(t *testing.T) {
	c := newCrashApps()
	was := map[string]string{"flynn-system-app": "true"}
	c["copy"].Meta = was
	if err := MarkCrashFailover(c, "copy", noon); err != nil {
		t.Fatal(err)
	}
	if meta := c["copy"].Meta; meta["flynn-system-app"] != "true" || len(meta) != 2 || len(was) != 1 {
		t.Errorf("%v, was %v", meta, was)
	}
	if err := MarkCrashFailover(c, "gone", noon); err == nil {
		t.Error("no error for an app that cannot be read")
	}
}

// The follower or the primary can be replaced within the hour. The other one still says that
// there was a try.
func TestBeginCrashFailoverMarksBoth(t *testing.T) {
	for _, gone := range []string{"copy", "db", ""} {
		c := newCrashApps()
		if err := BeginCrashFailover(c, "db", "copy", noon); err != nil {
			t.Fatal(err)
		}
		if gone != "" {
			c[gone] = &ct.App{Name: gone, ReleaseID: c[gone].ReleaseID}
		}
		if _, err := (&Sightings{}).CrashFailover(c, "db", "copy", ends(), uses("rel"), noon.Add(30*time.Minute), 30*time.Second); !errors.Is(err, ErrCrashedAgain) {
			t.Errorf("%q is new: %v", gone, err)
		}
	}
	c := newCrashApps()
	delete(c, "db")
	if err := BeginCrashFailover(c, "db", "copy", noon); err != nil {
		t.Errorf("the mark on the follower counts: %v", err)
	}
	if err := BeginCrashFailover(c, "db", "gone", noon); err == nil {
		t.Error("no error without a mark on the follower")
	}
}

// deployed is a controller that also lists the deployments of the primary.
type deployed struct {
	crashApps
	list []*ct.Deployment
	err  error
}

func (d deployed) DeploymentList(app string) ([]*ct.Deployment, error) {
	if app != "db" {
		return nil, errors.New("asked for " + app)
	}
	return d.list, d.err
}

// A promote changes the release of the app without a restart, so the job stays on an older
// one. In a deploy it can be on one that the app does not have yet.
func TestACrashLoopOnAnotherReleaseThanTheAppHas(t *testing.T) {
	done := secs(0)
	for name, tc := range map[string]struct {
		list  []*ct.Deployment
		err   error
		inUse []string
		want  error
	}{
		"never deployed":                    {inUse: []string{"old"}},
		"all deploys ended":                 {list: []*ct.Deployment{{Status: "failed"}, {Status: "complete"}, {FinishedAt: &done}}, inUse: []string{"old"}},
		"a deploy runs":                     {list: []*ct.Deployment{{Status: "complete"}, {Status: "running"}}, inUse: []string{"next"}, want: ErrNoCrashLoop},
		"a deploy waits":                    {list: []*ct.Deployment{{Status: "pending"}}, inUse: []string{"next"}, want: ErrNoCrashLoop},
		"the deployments cannot be read":    {err: ErrAnswered, inUse: []string{"old"}, want: ErrAnswered},
		"two releases, and no open deploy":  {inUse: []string{"old", "next"}, want: ErrNoCrashLoop},
		"no release has a job or formation": {want: ErrNoCrashLoop},
	} {
		l := newLoop(t)
		l.look(l.x, 58, "100", nil, upJob("a"))
		l.look(l.x, 65, "", errors.New("refused"), upJob("b"))
		jobs := ends()
		_ = l.ask(l.x, 200, jobs...)
		_, err := l.x.CrashFailover(deployed{newCrashApps(), tc.list, tc.err}, "db", "copy", jobs, uses(tc.inUse...), secs(210), 30*time.Second)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// The next run can begin while the failover stops the primary.
func TestAPrimaryOfACrashLoopThatIsStopped(t *testing.T) {
	gone, full := errors.New("refused"), ErrNoPosition
	late := append(ends()[:3], endedJob("d", secs(214)))
	for name, tc := range map[string]struct {
		looks func(l *loop, y *Sightings)
		jobs  []*ct.Job
		want  string
	}{
		"it did not run again":         {func(l *loop, y *Sightings) {}, append(ends()[:3], endedJob("d", secs(211))), "100"},
		"this process read it":         {func(l *loop, y *Sightings) { l.look(l.x, 212, "120", nil, upJob("d")) }, late, "120"},
		"the other one did":            {func(l *loop, y *Sightings) { l.look(y, 212, "130", nil, upJob("d")) }, late, "130"},
		"it was full":                  {func(l *loop, y *Sightings) { l.look(y, 212, "", full, upJob("d")) }, late, ErrNoSighting.Error()},
		"the other one still reads it": {func(l *loop, y *Sightings) { l.look(y, 216, "130", nil, late...) }, late, ErrRunsOn.Error()},
		"it was not stopped":           {func(l *loop, y *Sightings) {}, ends(), ErrNoCrashLoop.Error()},
		"discoverd is away":            {func(l *loop, y *Sightings) { l.d.SetDown(true) }, late, "read the stored sightings of the primaries"},
	} {
		l := newLoop(t)
		y := &Sightings{Store: l.d.Meta("failover"), Later: laterNumber}
		l.look(l.x, 58, "100", nil, upJob("a"))
		l.look(l.x, 65, "", gone, upJob("b"))
		_ = l.ask(l.x, 200, ends()...)
		if got := l.ask(l.x, 210, ends()...); got != "100" {
			t.Fatalf("before: %q", got)
		}
		tc.looks(l, y)
		seen, err := l.x.CrashStopped("db", ends(), tc.jobs, secs(217), 30*time.Second)
		got := seen.Position
		if err != nil {
			got = err.Error()
		}
		if !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestCrashNote(t *testing.T) {
	c := newCrashApps()
	up := waits("d", 4)
	up.State = ct.JobStateUp
	for _, jobs := range [][]*ct.Job{ends(), {up}} {
		if got := CrashNote(c["db"], jobs, noon); got != "restarted 4 times in a row" {
			t.Errorf("%q", got)
		}
	}
	for _, jobs := range [][]*ct.Job{nil, {upJob("a")}, {waits("b", 2)}} {
		if got := CrashNote(c["db"], jobs, noon); got != "" {
			t.Errorf("%q", got)
		}
	}
	if err := MarkCrashFailover(c, "db", noon); err != nil {
		t.Fatal(err)
	}
	if got := CrashNote(c["db"], ends(), secs(60)); !strings.Contains(got, "4 times") || !strings.Contains(got, "before 2026-12-26 13:00 UTC") {
		t.Errorf("%q", got)
	}
	if got := CrashNote(c["db"], ends(), secs(3600)); got != "restarted 4 times in a row" {
		t.Errorf("an hour later: %q", got)
	}
}
