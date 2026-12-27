package pluginkit

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strconv"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/pluginkit/pluginkittest"
)

func waits(id string, restarts int32) *ct.Job {
	return &ct.Job{UUID: id, State: ct.JobStatePending, ReleaseID: "rel", Restarts: &restarts}
}

func TestWhatIsACrashLoop(t *testing.T) {
	up := waits("b", 7)
	up.State = ct.JobStateUp
	unknown := waits("b", 7)
	unknown.Restarts = nil
	for name, tc := range map[string]struct {
		jobs []*ct.Job
		want bool
	}{
		"it waits after the third restart":      {[]*ct.Job{endedJob("a", noon), waits("b", 3)}, true},
		"after the second":                      {[]*ct.Job{endedJob("a", noon), waits("b", 2)}, false},
		"it runs":                               {[]*ct.Job{endedJob("a", noon), up}, false},
		"a controller without the number":       {[]*ct.Job{endedJob("a", noon), unknown}, false},
		"a second job":                          {[]*ct.Job{waits("b", 3), upJob("c")}, false},
		"a second job that is listed first":     {[]*ct.Job{upJob("c"), waits("b", 3)}, false},
		"it is down, which is no crash loop":    {[]*ct.Job{endedJob("a", noon)}, false},
		"no job":                                {nil, false},
		"the first job of a restart that waits": {[]*ct.Job{endedJob("a", noon), waits("b", 0)}, false},
	} {
		if got := CrashLoops(tc.jobs); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// loop is a primary that ran as "a" and ended at 60 s. Each later run is shorter, and job
// n waits now.
type loop struct {
	t    *testing.T
	d    *pluginkittest.Discoverd
	x    *Sightings
	jobs []*ct.Job
}

func newLoop(t *testing.T) *loop {
	d := &pluginkittest.Discoverd{}
	return &loop{t: t, d: d, x: &Sightings{Store: d.Meta("failover"), Later: laterNumber}}
}

func (l *loop) look(s *Sightings, n int, position string, err error, jobs ...*ct.Job) {
	l.t.Helper()
	s.Look("db", "x:1", jobs, secs(n), func(string) (string, error) { return position, err })
	save(l.t, s, secs(n))
}

func (l *loop) ask(s *Sightings, n int, jobs ...*ct.Job) string {
	seen, err := s.CrashLoop("db", jobs, secs(n), 30*time.Second)
	if err != nil {
		return err.Error()
	}
	return seen.Position
}

func TestThePositionBeforeACrashLoop(t *testing.T) {
	gone := errors.New("connection refused")
	starting := fmt.Errorf("%w: the database system is starting up", ErrStarting)
	full := fmt.Errorf("%w: too many connections", ErrNoPosition)
	chain := func(n int32) []*ct.Job {
		jobs := []*ct.Job{endedJob("a", secs(60))}
		for i := range n - 1 {
			jobs = append(jobs, endedJob(fmt.Sprint("run", i), secs(70+10*int(i))))
		}
		return append(jobs, waits("next", n))
	}
	type step struct {
		at       int
		position string
		err      error
	}
	silent := []step{{58, "100", nil}, {65, "", gone}}
	for name, tc := range map[string]struct {
		steps []step
		job   func(at int) string // the job that runs at a step
		jobs  []*ct.Job
		at    int
		want  string
	}{
		"nothing for two minutes":           {steps: silent, jobs: chain(4), at: 186, want: "100"},
		"not for two minutes yet":           {steps: silent, jobs: chain(4), at: 180, want: ErrAnswered.Error()},
		"it says that it starts, each time": {steps: append(slices.Clone(silent), step{75, "", starting}, step{150, "", starting}), jobs: chain(4), at: 186, want: "100"},
		"it took writes in a later run and did not say its position": {
			steps: append(slices.Clone(silent), step{75, "", full}), jobs: chain(4), at: 210, want: ErrNoSighting.Error()},
		"it was full in the run that gave the position": {
			steps: []step{{50, "100", nil}, {55, "", full}, {65, "", gone}}, jobs: chain(4), at: 186, want: "100"},
		"and starting in the next one": {
			steps: []step{{50, "100", nil}, {55, "", full}, {75, "", starting}}, jobs: chain(4), at: 210, want: "100"},
		"it answered before its job was up": {
			steps: append(slices.Clone(silent), step{-75, "130", nil}, step{81, "", gone}), jobs: chain(4), at: 210, want: ErrNoSighting.Error()},
		"a run in between gave a position": {steps: append(slices.Clone(silent), step{75, "130", nil}, step{81, "", gone}), jobs: chain(4), at: 190, want: ErrAnswered.Error()},
		"and that one counts":              {steps: append(slices.Clone(silent), step{75, "130", nil}, step{81, "", gone}), jobs: chain(4), at: 202, want: "130"},
		"read long before the end of its run": {
			steps: []step{{20, "100", nil}, {25, "", gone}}, jobs: chain(4), at: 186, want: ErrNoSighting.Error()},
		"a longer run came after it, which nobody read": {
			steps: silent, jobs: append(chain(4), endedJob("long", secs(500))), at: 700, want: ErrNoSighting.Error()},
		"nobody read it": {steps: []step{{5, "", gone}}, jobs: chain(4), at: 186, want: ErrNoSighting.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLoop(t)
			for _, s := range tc.steps {
				job := "a"
				if s.at > 60 {
					job = "run0"
				}
				if s.at < 0 {
					l.look(l.x, -s.at, s.position, s.err, waits("run0", 1))
					continue
				}
				l.look(l.x, s.at, s.position, s.err, upJob(job))
			}
			_ = l.ask(l.x, tc.at-10, tc.jobs...)
			if got := l.ask(l.x, tc.at, tc.jobs...); got != tc.want {
				t.Errorf("%q, want %q", got, tc.want)
			}
		})
	}
}

// The clock of the process and the one of the controller's database have to agree: with
// another one nobody knows how old the position was when its run ended.
func TestTheClocksBeforeACrashLoop(t *testing.T) {
	for end, want := range map[int]string{45: ErrNoSighting.Error(), 54: "100", 88: "100", 89: ErrNoSighting.Error()} {
		l := newLoop(t)
		l.look(l.x, 58, "100", nil, upJob("a"))
		l.look(l.x, 65, "", errors.New("refused"), upJob("b"))
		jobs := []*ct.Job{endedJob("a", secs(end)), endedJob("b", secs(end+10)), endedJob("c", secs(end+20)), waits("d", 3)}
		_ = l.ask(l.x, 190, jobs...)
		if got := l.ask(l.x, 200, jobs...); got != want {
			t.Errorf("its run ended at %d s: %q, want %q", end, got, want)
		}
	}
}

// ends is the primary of a crash loop whose runs a, b and c ended.
func ends() []*ct.Job {
	return []*ct.Job{endedJob("a", secs(60)), endedJob("b", secs(70)), endedJob("c", secs(80)), waits("d", 4)}
}

func TestWhatOneProcessDoesNotKnowBeforeACrashLoop(t *testing.T) {
	gone := errors.New("refused")
	starting := fmt.Errorf("%w: it recovers", ErrStarting)
	full := fmt.Errorf("%w: too many connections", ErrNoPosition)
	for name, tc := range map[string]struct {
		looks func(l *loop, y *Sightings)
		want  string
	}{
		"only one": {func(l *loop, y *Sightings) {
			l.look(l.x, 58, "100", nil, upJob("a"))
		}, "100"},
		"y read a later run, whose job was not up yet": {func(l *loop, y *Sightings) {
			l.look(l.x, 58, "100", nil, upJob("a"))
			l.look(y, 63, "130", nil, waits("b", 1))
		}, ErrNoSighting.Error()},
		"and then that one started once more": {func(l *loop, y *Sightings) {
			l.look(l.x, 58, "100", nil, upJob("a"))
			l.look(y, 63, "130", nil, waits("b", 1))
			l.look(y, 75, "", starting, upJob("c"))
		}, ErrNoSighting.Error()},
		"y read it a moment before x, and the clocks can differ by that": {func(l *loop, y *Sightings) {
			l.look(y, 55, "110", nil, waits("a", 1))
			l.look(l.x, 58, "100", nil, upJob("a"))
		}, ErrNoSighting.Error()},
		"x read a later run than the one of which y knows no job": {func(l *loop, y *Sightings) {
			l.look(y, 50, "90", nil, waits("a", 1))
			l.look(l.x, 58, "100", nil, upJob("a"))
		}, "100"},
		"both read later runs whose job was not up yet": {func(l *loop, y *Sightings) {
			l.look(y, 20, "80", nil, waits("a", 1))
			l.look(l.x, 58, "100", nil, upJob("a"))
			l.look(l.x, 63, "130", nil, waits("b", 1))
		}, ErrNoSighting.Error()},
		"y found it full in a later run": {func(l *loop, y *Sightings) {
			l.look(l.x, 58, "100", nil, upJob("a"))
			l.look(y, 65, "", full, upJob("b"))
		}, ErrNoSighting.Error()},
		"and starting in the one after it": {func(l *loop, y *Sightings) {
			l.look(l.x, 58, "100", nil, upJob("a"))
			l.look(y, 58, "100", nil, upJob("a"))
			l.look(y, 65, "", full, upJob("b"))
			l.look(y, 75, "", starting, upJob("c"))
		}, ErrNoSighting.Error()},
		"y found it full before x got its position": {func(l *loop, y *Sightings) {
			l.look(y, 65, "", full, upJob("b"))
			l.look(l.x, 76, "120", nil, upJob("c"))
		}, "120"},
	} {
		l := newLoop(t)
		y := &Sightings{Store: l.d.Meta("failover"), Later: laterNumber}
		tc.looks(l, y)
		l.look(y, 82, "", gone, waits("d", 4))
		l.look(l.x, 84, "", gone, waits("d", 4))
		_ = l.ask(l.x, 210, ends()...)
		if got := l.ask(l.x, 220, ends()...); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestAProcessThatDidNotAskBeforeACrashLoop(t *testing.T) {
	l := newLoop(t)
	l.look(l.x, 58, "100", nil, upJob("a"))
	z := &Sightings{Store: l.d.Meta("failover"), Later: laterNumber}
	for _, at := range []int{200, 330} {
		if got := l.ask(z, at, ends()...); got != ErrAnswered.Error() {
			t.Errorf("it never asked, at %d s: %q", at, got)
		}
	}
	// All that it hears is that the primary starts. That is no position either.
	l.look(z, 340, "", fmt.Errorf("%w: it recovers", ErrStarting), upJob("c"))
	_ = l.ask(z, 450, ends()...)
	if got := l.ask(z, 460, ends()...); got != "100" {
		t.Errorf("after two minutes: %q", got)
	}
	// One of the jobs does not say when it ended: it can be the last one.
	jobs := append(ends(), &ct.Job{UUID: "e", State: ct.JobStateDown})
	if got := l.ask(z, 470, jobs...); got != ErrNoSighting.Error() {
		t.Errorf("a job without an end: %q", got)
	}
}

// The clock of y is 40 s ahead.
func TestAClockThatIsAheadBeforeACrashLoop(t *testing.T) {
	l := newLoop(t)
	y := &Sightings{Store: l.d.Meta("failover"), Later: laterNumber}
	for n := 20; n <= 58; n += 5 {
		y.Look("db", "x:1", []*ct.Job{upJob("a")}, secs(n+40), func(string) (string, error) { return strconv.Itoa(n), nil })
		save(t, y, secs(n+40))
		l.look(l.x, n+1, "", errors.New("no route"), upJob("a"))
	}
	_ = l.ask(l.x, 210, ends()...)
	if got := l.ask(l.x, 220, ends()...); got != "40" && got != "45" && got != "50" && got != "55" {
		t.Errorf("%q", got)
	}
}

// The clock of the process is set back by 40 s. Nobody knows which of the two was right, so
// the position counts as older.
func TestAClockThatIsSetBeforeACrashLoop(t *testing.T) {
	for set, want := range map[time.Duration]string{0: "100", -40 * time.Second: ErrNoSighting.Error()} {
		l := newLoop(t)
		base := time.Now()
		at := func(n int, off time.Duration) time.Time { return offBy(base.Add(time.Duration(n)*time.Second), off) }
		read := func(position string, err error) Read { return func(string) (string, error) { return position, err } }
		l.x.Look("db", "x:1", []*ct.Job{upJob("a")}, at(58, 0), read("100", nil))
		l.x.Look("db", "x:1", []*ct.Job{upJob("b")}, at(65, 0), read("", errors.New("refused")))
		var jobs []*ct.Job
		for i, id := range []string{"a", "b", "c"} {
			jobs = append(jobs, endedJob(id, at(60+10*i, 0).Round(0)))
		}
		jobs = append(jobs, waits("d", 3))
		_, _ = l.x.CrashLoop("db", jobs, at(210, set), 30*time.Second)
		seen, err := l.x.CrashLoop("db", jobs, at(220, set), 30*time.Second)
		got := seen.Position
		if err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("set by %v: %q, want %q", set, got, want)
		}
	}
}

// Another process stores what it read a moment later. So the job has to wait for a while,
// and each run has a new job.
func TestAJobThatHasJustEnded(t *testing.T) {
	l := newLoop(t)
	l.look(l.x, 58, "100", nil, upJob("a"))
	l.look(l.x, 65, "", errors.New("refused"), upJob("b"))
	jobs := []*ct.Job{endedJob("a", secs(60)), endedJob("b", secs(70)), waits("c", 3)}
	if got := l.ask(l.x, 200, jobs...); got != ErrAnswered.Error() {
		t.Errorf("at once: %q", got)
	}
	if got := l.ask(l.x, 205, jobs...); got != ErrAnswered.Error() {
		t.Errorf("after 5 s: %q", got)
	}
	if got := l.ask(l.x, 210, jobs...); got != "100" {
		t.Errorf("after 10 s: %q", got)
	}
	next := []*ct.Job{endedJob("a", secs(60)), endedJob("b", secs(70)), endedJob("c", secs(212)), waits("d", 4)}
	if got := l.ask(l.x, 215, next...); got != ErrAnswered.Error() {
		t.Errorf("after another run: %q", got)
	}
}

func TestAnotherProcessAndACrashLoop(t *testing.T) {
	gone := errors.New("refused")
	jobs := ends()
	ask := func(l *loop, s *Sightings, n int) string {
		_ = l.ask(s, n-10, jobs...)
		return l.ask(s, n, jobs...)
	}
	// y read the primary last, also in a run that x did not reach.
	l := newLoop(t)
	y := &Sightings{Store: l.d.Meta("failover"), Later: laterNumber}
	l.look(l.x, 50, "90", nil, upJob("a"))
	l.look(y, 58, "100", nil, upJob("a"))
	l.look(l.x, 62, "", gone, upJob("b"))
	l.look(y, 63, "", gone, upJob("b"))
	l.look(y, 75, "120", nil, upJob("c"))
	l.look(y, 82, "", gone, upJob("c"))
	l.look(l.x, 84, "", gone, upJob("c"))
	if got := ask(l, l.x, 190); got != ErrAnswered.Error() {
		t.Errorf("110 s after y read it: %q", got)
	}
	if got := ask(l, l.x, 206); got != "120" {
		t.Errorf("x takes %q, and y read 120", got)
	}
	// A process that has just started waits for two minutes: it can have missed a run.
	z := &Sightings{Store: l.d.Meta("failover"), Later: laterNumber}
	l.look(z, 210, "", gone, jobs...)
	if got := ask(l, z, 300); got != ErrAnswered.Error() {
		t.Errorf("90 s after its start: %q", got)
	}
	if got := ask(l, z, 332); got != "120" {
		t.Errorf("a new process takes %q", got)
	}
	// It cannot hear the others.
	l.d.SetDown(true)
	if seen, err := l.x.CrashLoop("db", jobs, secs(340), 30*time.Second); err == nil {
		t.Errorf("without discoverd: %+v", seen)
	}
	l.d.SetDown(false)
	if seen, err := l.x.CrashLoop("db", jobs, secs(345), 30*time.Second); err == nil {
		t.Errorf("right after that: %+v", seen)
	}
	// y still reaches the server of the job that the controller lists as down.
	l.look(y, 400, "150", nil, endedJob("c", secs(80)))
	if got := ask(l, l.x, 410); got != ErrRunsOn.Error() {
		t.Errorf("y reads it: %q", got)
	}
	if got := ask(l, y, 410); got != ErrRunsOn.Error() {
		t.Errorf("y itself: %q", got)
	}
}

// crashes is a primary that starts again and again. A run can be short or long, can answer
// after some time or never, and says before that that it starts.
type crashes struct {
	r        *rand.Rand
	base     time.Time
	jobs     []*ct.Job
	listed   [][]*ct.Job // what the controller listed at each second
	ready    int         // when this run gives its position, or never
	ends     int
	starts   int
	restarts int32
	dbClock  time.Duration
	last     int // when a process read a position last
	position int
	read     int // the greatest position that a process has read
	readBy   int // the process that did
	forgot   bool
}

const never = 1 << 30

func (c *crashes) at(n int, off time.Duration) time.Time {
	return offBy(c.base.Add(time.Duration(n)*time.Second), off)
}

func (c *crashes) present() *ct.Job { return c.jobs[len(c.jobs)-1] }

func (c *crashes) step(n int) {
	db := c.at(n, c.dbClock).Round(0)
	job := c.present()
	switch {
	case job.State == ct.JobStateUp && n >= c.ends:
		status := int32(1)
		job.State, job.UpdatedAt, job.ExitStatus = ct.JobStateDown, &db, &status
		if n-c.starts >= 300 {
			c.restarts = 0
		}
		wait := 0
		if c.restarts >= 5 {
			wait = min(10<<(c.restarts-5), 300)
			wait = wait/2 + c.r.Intn(wait/2+1)
		}
		c.restarts++
		c.starts = n + wait
		next := waits(fmt.Sprint("job", len(c.jobs)), c.restarts)
		next.UpdatedAt = &db
		c.jobs = append(c.jobs, next)
	case job.State == ct.JobStatePending && n >= c.starts:
		job.State, job.UpdatedAt = ct.JobStateUp, &db
		c.ends = n + 1 + c.r.Intn(25)
		if c.r.Intn(12) == 0 {
			c.ends += c.r.Intn(700)
		}
		if c.ready = never; c.r.Intn(4) == 0 {
			c.ready = n + c.r.Intn(20)
		}
	}
	if job := c.present(); job.State == ct.JobStateUp && n >= c.ready {
		c.position++
	}
	now := make([]*ct.Job, len(c.jobs))
	for i, j := range c.jobs {
		was := *j
		now[i] = &was
	}
	c.listed = append(c.listed, now)
}

// list is what the controller lists at n: it hears of a job up to two seconds later.
func (c *crashes) list(n int) []*ct.Job { return c.listed[max(0, n-c.r.Intn(3))] }

func (c *crashes) reads(n, process int) Read {
	return func(string) (string, error) {
		switch job := c.present(); {
		case job.State != ct.JobStateUp:
			return "", errors.New("refused")
		case n >= c.ready:
			if c.last = n; c.position > c.read {
				c.read, c.readBy, c.forgot = c.position, process, false
			}
			return strconv.Itoa(c.position), nil
		case c.r.Intn(2) == 0:
			return "", fmt.Errorf("%w: the database system is starting up", ErrStarting)
		}
		return "", errors.New("refused")
	}
}

// Whatever the clocks of the processes and of the controller's database say, and whenever a
// process starts again: x says that the primary is in a crash loop only while no job of it
// runs and nobody has read it for almost two minutes, and with the last position that a
// process read or stored.
func TestCrashLoopsOfManyKinds(t *testing.T) {
	promotes := make([]int, 3)
	for seed := range int64(300) {
		r := rand.New(rand.NewSource(seed))
		d := &pluginkittest.Discoverd{}
		c := &crashes{r: r, base: time.Now(), jobs: []*ct.Job{{UUID: "job0", State: ct.JobStateUp, ReleaseID: "rel"}}, ends: 60 + r.Intn(60), last: -never}
		off := []time.Duration{0, 0}
		if far := []int{0, 3, 600}[seed%3]; far > 0 {
			skew := func(most int) time.Duration { return time.Duration(r.Intn(2*most+1)-most) * time.Second }
			c.dbClock, off = skew(min(far, 10)), []time.Duration{skew(far), skew(far)}
		}
		process := func() *Sightings { return &Sightings{Store: d.Meta("failover"), Later: laterNumber} }
		all := []*Sightings{process(), process()}
		for n := range 1500 {
			c.step(n)
			for i, s := range all {
				if n%5 != i*2 {
					continue
				}
				if r.Intn(150) == 0 {
					all[i] = process()
					c.forgot = c.forgot || c.readBy == i
					continue
				}
				now := c.at(n, off[i])
				jobs := c.list(n)
				s.Look("db", "x:1", jobs, now, c.reads(n, i))
				_ = s.Save(now)
				if i > 0 || !CrashLoops(jobs) {
					continue
				}
				seen, err := s.CrashLoop("db", jobs, now, 30*time.Second)
				if err != nil {
					continue
				}
				promotes[seed%3]++
				if n-c.last < 110 {
					t.Fatalf("seed %d: at %d s, and a process read it at %d s", seed, n, c.last)
				}
				// The process that read it can have ended before it stored that: see sightingEvery.
				if got, _ := strconv.Atoi(seen.Position); got != c.read && (!c.forgot || c.read-got > 30) {
					t.Fatalf("seed %d: at %d s with position %d, and a process read %d", seed, n, got, c.read)
				}
			}
		}
	}
	t.Log("ticks in which the follower may take over:", promotes)
	if promotes[0] < 100 || promotes[1] < 50 {
		t.Error("too few")
	}
}

// NEW-197: a primary that is killed every minute gives its position in each run. The pauses
// between its runs grow, and the first one of over two minutes is long enough. One planned
// restart is no crash loop.
func TestAPrimaryThatAnswersInEachShortRun(t *testing.T) {
	for _, jitter := range []float64{0.5, 1} {
		c := &crashes{r: rand.New(rand.NewSource(1)), base: noon, jobs: []*ct.Job{upJob("job0")}, ends: 60, last: -never}
		s := &Sightings{Store: (&pluginkittest.Discoverd{}).Meta("failover"), Later: laterNumber}
		promoted := 0
		for n := 0; n < 3600 && promoted == 0; n += 5 {
			for i := range 5 {
				before := len(c.jobs)
				c.step(n + i)
				if len(c.jobs) > before { // the scheduler's pause: backoffDuration
					wait := 0.0
					if c.restarts > 5 {
						wait = jitter * float64(min(10<<(c.restarts-6), 300))
					}
					c.starts = n + i + int(wait)
				}
				if c.present().State == ct.JobStateUp {
					c.ready, c.ends = c.starts+5, c.starts+60
				}
			}
			now, jobs := c.at(n, 0), c.listed[n]
			s.Look("db", "x:1", jobs, now, c.reads(n, 0))
			if !CrashLoops(jobs) {
				continue
			}
			if _, err := s.CrashLoop("db", jobs, now, 30*time.Second); err == nil {
				promoted = n
			}
		}
		if promoted == 0 || promoted > 25*60 {
			t.Errorf("jitter %v: promoted after %d s", jitter, promoted)
		}
		t.Logf("jitter %v: after %d s and %d restarts", jitter, promoted, c.restarts)
	}
}

// The API processes can end too, for example in an update of the plugin. What the primary
// wrote meanwhile in a run that nobody asked is not in the position from before.
func TestARunBeforeACrashLoopThatNobodyWatched(t *testing.T) {
	gone := errors.New("refused")
	for name, tc := range map[string]struct {
		b     [2]int // when run b was planned and when it ended
		watch int    // since when the next process asks
		want  string
	}{
		"it took writes for four minutes":             {[2]int{62, 300}, 310, ErrNoSighting.Error()},
		"most of it":                                  {[2]int{62, 300}, 100, ErrNoSighting.Error()},
		"the process asked all the time":              {[2]int{62, 300}, 66, "100"},
		"it was short":                                {[2]int{62, 70}, 310, "100"},
		"it waited for its start for nearly the time": {[2]int{280, 300}, 310, "100"},
	} {
		l := newLoop(t)
		l.look(l.x, 58, "100", nil, upJob("a"))
		run := func(id string, from, to int) *ct.Job {
			j := endedJob(id, secs(to))
			created, planned := secs(61), secs(from)
			j.CreatedAt, j.RunAt = &created, &planned
			return j
		}
		jobs := []*ct.Job{endedJob("a", secs(60)), run("b", tc.b[0], tc.b[1]), run("c", 301, 302), run("d", 303, 304), waits("e", 4)}
		y := &Sightings{Store: l.d.Meta("failover"), Later: laterNumber}
		for at := tc.watch; at < 450; at += 5 {
			l.look(y, at, "", gone, upJob("b"))
		}
		_ = l.ask(y, 440, jobs...)
		if got := l.ask(y, 450, jobs...); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
		if seen, err := y.CrashStopped("db", jobs, append(slices.Clone(jobs[:4]), endedJob("e", secs(451))), secs(452), 30*time.Second); err == nil != (tc.want == "100") {
			t.Errorf("%s: once it is stopped: %q, %v", name, seen.Position, err)
		}
	}
}

// A process that never asked the primary does not know that it was silent. So each run that
// nobody read counts with all its time.
func TestAProcessThatNeverAskedThePrimary(t *testing.T) {
	for long, want := range map[int]bool{70: true, 95: false, 500: false} {
		l := newLoop(t)
		l.look(l.x, 58, "100", nil, upJob("a"))
		y := &Sightings{Store: l.d.Meta("failover"), Later: laterNumber}
		// The controller does not say when a job began.
		jobs := []*ct.Job{endedJob("a", secs(60)), endedJob("b", secs(long)), endedJob("c", secs(long+2))}
		before := append(slices.Clone(jobs), waits("d", 3))
		seen, err := y.CrashStopped("db", before, jobs, secs(long+10), 30*time.Second)
		if got := err == nil && seen.Position == "100"; got != want || err != nil && !errors.Is(err, ErrNoSighting) {
			t.Errorf("a run ended at %d s: %+v %v", long, seen, err)
		}
	}
}
