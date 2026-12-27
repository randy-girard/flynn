package pluginkit

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// Sighting is what the failover watches know about a primary that ran.
type Sighting struct {
	// Position is how far the primary had written, in the engine's own words, and At
	// is when the watch began to read it.
	Position string    `json:"position"`
	At       time.Time `json:"at"`
	// Answered is when the primary was last asked and answered. It is after At when it
	// did not say its position then, for example because the tenants use every
	// connection.
	Answered time.Time `json:"answered"`
	// Quiet is the first look after Answered that got no answer.
	Quiet time.Time `json:"quiet,omitzero"`
	// Job is the job of the primary that was up then, or the last one that had
	// ended when RunsOn is set.
	Job string `json:"job,omitempty"`
	// PositionJob is the job of the run that Position is from, when the primary answered
	// without its position since. Unsaid is set when it took writes then, in a later run.
	PositionJob string `json:"position_job,omitempty"`
	Unsaid      bool   `json:"unsaid,omitempty"`
	// Addr is the address (ip:port) that the primary had. Look uses it when
	// discoverd does not have the primary any more.
	Addr string `json:"addr,omitempty"`
	// RunsOn is set when the primary answered while the controller listed no job of
	// it, or did not answer. The scheduler lists the jobs of a host that it cannot
	// reach as down, and the primary can run on there.
	RunsOn bool `json:"runs_on,omitempty"`
}

// NewSighting is a Sighting of the primary that has jobs.
func NewSighting(position string, at time.Time, jobs []*ct.Job) Sighting {
	seen := Sighting{Position: position, At: at, Answered: at, RunsOn: !slices.ContainsFunc(jobs, runs)}
	if i := slices.IndexFunc(jobs, func(j *ct.Job) bool { return j != nil && j.State == ct.JobStateUp }); i >= 0 {
		seen.Job = jobRef(jobs[i])
	} else if last := LastJob(jobs); last != nil && seen.RunsOn {
		seen.Job = jobRef(last)
	}
	return seen
}

// runs is whether j runs, or is about to start or to stop.
func runs(j *ct.Job) bool {
	if j == nil {
		return false
	}
	switch j.State {
	case ct.JobStateUp, ct.JobStateStarting, ct.JobStatePending, ct.JobStateStopping:
		return true
	}
	return false
}

// SightingStore is the meta of one discoverd service that nothing else has meta
// on, for example the one with the failover lease. A discoverd.Service is one.
type SightingStore interface {
	GetMeta() (*discoverd.ServiceMeta, error)
	SetMeta(*discoverd.ServiceMeta) error
}

// Sightings is the last Sighting of each primary. A failover watch promotes a
// follower of a dead primary only when it has the Position of the last one, so
// what can get lost is what the primary acknowledged after At.
//
// Every API process samples each primary that has a failover target (SampleEvery).
// The one with the failover lease asks Last before it promotes, and once more after
// another Look right before it stops the primary.
//
// Each process keeps its own sightings in memory and stores them for the others
// (Save), because the processes can all end before a failover: with the host of the
// primary, or in an update of the plugin (NEW-62). It stores them in a record of its
// own, so none of them takes away what another one saw. The clocks of their hosts can
// differ: a process converts the times of the others to its own clock (hear).
type Sightings struct {
	Store SightingStore // nil keeps them in memory only
	// Resolve finds the address of a primary, as net.DefaultResolver.LookupHost
	// does. With nil Look asks only by name.
	Resolve func(ctx context.Context, host string) ([]string, error)
	// Later is whether position a is after b, both of one run of a primary. With nil
	// the time of the reads decides, and the clocks of two hosts can differ. When the
	// two do not compare, for example because they are of two histories, it is false
	// both ways.
	Later func(a, b string) bool
	// Amend gives the position to keep for next, which was read after last. It can add
	// what the primary does not say itself, for example that it began another history
	// since. With nil next stays as it is. last is "" when no process has seen the
	// primary. next can have such additions already: each process adds what it saw, and
	// Last those of all processes.
	Amend func(last, next string) string
	// Dial is a net.Dialer's DialContext. Tests replace it.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Parallel is how many primaries are read at a time, and of how many the jobs are
	// listed. With 0 it is 16: each one of a lost host waits for a timeout.
	Parallel int

	saving sync.Mutex // held by the Save that runs

	mu       sync.Mutex
	id       string // of the record of this process
	own      map[string]Sighting
	quiet    map[string]time.Time // since when this process gets no answer
	silent   map[string]time.Time // since when it gets no position
	waits    map[string]waiting   // the primaries whose job waits for its next start
	lists    map[string]time.Time // the primaries whose jobs are listed now, and since when
	listed   map[string]*listing  // the last one of each primary that Jobs has not taken
	watching map[string]bool      // the primaries that a sample reads now
	reads    chan struct{}
	listing  chan struct{}
	known    []Primary // what the last sample had
	asking   bool      // it asks for the primaries

	clocks     map[string]heard // of the other processes
	heardAt    time.Time        // when this process read the records last
	heardIndex uint64
	away       time.Time // when Store failed last
}

// Record keeps seen as the last sighting of the primary app, which answered. A look
// that began before the last one that got an answer does not count.
func (s *Sightings) Record(app string, seen Sighting) {
	if seen.Answered.IsZero() {
		seen.Answered = seen.At
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if seen.Answered.Before(s.own[app].Answered) {
		return
	}
	s.record(app, seen)
	delete(s.quiet, app)
	if seen.Position != "" && seen.At.Equal(seen.Answered) {
		delete(s.silent, app)
	} else {
		s.noPosition(app, seen.Answered)
	}
}

func (s *Sightings) record(app string, seen Sighting) {
	if s.own == nil {
		s.own = map[string]Sighting{}
	}
	s.own[app] = seen
}

// noAnswer records a look at now that got no answer.
func (s *Sightings) noAnswer(app string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.quiet[app]; ok || now.Before(s.own[app].Answered) {
		return
	}
	if s.quiet == nil {
		s.quiet = map[string]time.Time{}
	}
	s.quiet[app] = now
	s.noPosition(app, now)
	if seen, ok := s.own[app]; ok {
		seen.Quiet = now
		s.record(app, seen)
	}
}

// noPosition records a look at now that got no position. s.mu is held.
func (s *Sightings) noPosition(app string, now time.Time) {
	if s.silent == nil {
		s.silent = map[string]time.Time{}
	}
	if _, ok := s.silent[app]; !ok {
		s.silent[app] = now
	}
}

// lookTimeout is how long Look waits for an address, and for a connection to it.
// The host of a primary that is really gone does not answer at all.
const lookTimeout = 2 * time.Second

// ErrNoPosition is what a read for Look returns when the primary answers without
// its position, for example because the tenants use every connection.
var ErrNoPosition = errors.New("the primary runs, but does not say its position")

// ErrStarting is the ErrNoPosition of a primary that takes no writes yet, for example
// because it recovers from a crash.
var ErrStarting = fmt.Errorf("%w: it starts", ErrNoPosition)

// Read asks the primary for its position, at addr (ip:port) or, when that is empty,
// by its name. An empty position is the answer of a server that is no primary now, and
// proves nothing. ErrNoPosition is the one of a primary that runs but does not say its
// position. Any other error is no answer, but see Look for a timeout.
type Read func(addr string) (position string, err error)

// listWait is how long Watch waits for the jobs of a primary, and listForgotten how
// long it does not ask for them again while an answer is due.
var (
	listWait      = 5 * time.Second
	listForgotten = time.Minute
)

// Watch is the Look of a failover watch. list gives the jobs of app, and clock the
// time. When the controller does not list them in time, the primary is asked all the
// same: the host that stopped can have run the database of the controller too, and
// what the watch knows would be too old once the controller is back.
func (s *Sightings) Watch(app, endpoint string, list func() ([]*ct.Job, error), clock func() time.Time, read Read) {
	now := clock()
	jobs, ok := s.jobs(app, list)
	defer s.slot()()
	if ok {
		s.Look(app, endpoint, jobs, now, read)
		return
	}
	// The job that was seen last still counts. If the controller lists it as down
	// later, or did already for another process, then the primary runs on.
	last := s.last(app)
	now = clock()
	s.look(app, endpoint, Sighting{At: now, Answered: now, Job: last.Job, RunsOn: true}, false, read)
}

// slot waits until less than Parallel other primaries are read. The func it returns ends
// the read. Only Watch waits: Look is also the last look before a failover.
func (s *Sightings) slot() func() {
	s.mu.Lock()
	if s.reads == nil {
		s.reads = s.slots()
	}
	slots := s.reads
	s.mu.Unlock()
	slots <- struct{}{}
	return func() { <-slots }
}

// jobs is the answer of list when it comes in time. While one for app hangs it asks for
// no other, and while Parallel of them hang for none at all: neither the next ticks nor
// the controller are held up by them.
func (s *Sightings) jobs(app string, list func() ([]*ct.Job, error)) (jobs []*ct.Job, ok bool) {
	start := time.Now()
	s.mu.Lock()
	since, hangs := s.lists[app]
	if hangs && start.Sub(since) < listForgotten {
		s.mu.Unlock()
		return nil, false
	}
	if s.lists == nil {
		s.lists = map[string]time.Time{}
	}
	s.lists[app] = start
	if s.listing == nil {
		s.listing = s.slots()
	}
	slots := s.listing
	s.mu.Unlock()

	ended := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.lists[app].Equal(start) {
			delete(s.lists, app)
		}
	}
	timer := time.NewTimer(listWait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
	case <-timer.C:
		ended()
		return nil, false
	}
	l := &listing{began: time.Now(), done: make(chan struct{})}
	s.mu.Lock()
	if s.listed == nil {
		s.listed = map[string]*listing{}
	}
	s.listed[app] = l
	s.mu.Unlock()
	listed := make(chan []*ct.Job, 1)
	go func() {
		defer close(listed)
		l.jobs, l.err = list()
		<-slots
		ended() // before the answer: the next look can come at once
		close(l.done)
		if l.err == nil {
			listed <- l.jobs
		}
	}()
	select {
	case jobs, ok = <-listed:
	case <-timer.C:
	}
	return jobs, ok
}

// listing is what the controller answered a sample, once done is closed.
type listing struct {
	began time.Time
	done  chan struct{}
	jobs  []*ct.Job
	err   error
}

// jobsShared is how old an answer may be that Jobs takes, and how long it waits for one.
var jobsShared = time.Second

// Jobs is the jobs of the primary app for the watch that decides on a failover. The
// sampler of the same process has just asked for them, when both tick at the same time,
// so Jobs takes that answer instead of asking once more (NEW-210). It takes each answer
// once and no old one, and asks with list when there is none. The caller must not change
// the jobs. Right before a primary is stopped ask the controller itself.
func (s *Sightings) Jobs(app string, list func() ([]*ct.Job, error)) ([]*ct.Job, error) {
	s.mu.Lock()
	l := s.listed[app]
	delete(s.listed, app)
	s.mu.Unlock()
	if l == nil || time.Since(l.began) > jobsShared {
		return list()
	}
	timer := time.NewTimer(jobsShared)
	defer timer.Stop()
	select {
	case <-l.done:
		if l.err == nil {
			return l.jobs, nil
		}
	case <-timer.C:
	}
	return list()
}

func (s *Sightings) slots() chan struct{} {
	n := s.Parallel
	if n <= 0 {
		n = 16
	}
	return make(chan struct{}, n)
}

// Primary is one that a failover watch samples: the arguments of Watch.
type Primary struct {
	App, Endpoint string
	Jobs          func() ([]*ct.Job, error)
	Read          Read
}

// sampleWait is how long Sample waits for the primaries before it stores what it has,
// and primariesWait how long it waits for the list of them.
var (
	sampleWait    = 4 * time.Second
	primariesWait = time.Second
)

// SampleEvery samples the primaries until ctx ends. It is a loop of its own: the rest of
// a failover watch asks the controller, which can hang for longer than a position may be
// old when a host is lost. failed hears that nothing was stored; the next sample tries
// again.
func (s *Sightings) SampleEvery(ctx context.Context, every time.Duration, primaries func() []Primary, clock func() time.Time, failed func(error)) {
	var samples sync.WaitGroup
	defer samples.Wait()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		samples.Add(1)
		go func() {
			defer samples.Done()
			if err := s.Sample(primaries, clock); err != nil {
				failed(err)
			}
		}()
	}
}

// Sample watches each of primaries once, next to each other, and stores what is new. It
// leaves out one that an earlier sample still reads. When primaries does not answer,
// for example because the plugin's store waits for the controller, it takes those of
// the last sample.
func (s *Sightings) Sample(primaries func() []Primary, clock func() time.Time) error {
	s.mu.Lock()
	maps.DeleteFunc(s.listed, func(_ string, l *listing) bool { return time.Since(l.began) > jobsShared })
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, p := range s.primaries(primaries) {
		s.mu.Lock()
		reads := s.watching[p.App]
		if !reads {
			if s.watching == nil {
				s.watching = map[string]bool{}
			}
			s.watching[p.App] = true
		}
		s.mu.Unlock()
		if reads {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				delete(s.watching, p.App)
			}()
			s.Watch(p.App, p.Endpoint, p.Jobs, clock, p.Read)
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	timer := time.NewTimer(sampleWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	if !s.saving.TryLock() {
		return nil // The one that runs waits for discoverd.
	}
	defer s.saving.Unlock()
	return s.Save(clock())
}

func (s *Sightings) primaries(list func() []Primary) []Primary {
	s.mu.Lock()
	known, asks := s.known, s.asking
	s.asking = true
	s.mu.Unlock()
	if asks {
		return known
	}
	listed := make(chan []Primary, 1)
	go func() {
		now := list()
		s.mu.Lock()
		s.known, s.asking = now, false
		s.mu.Unlock()
		listed <- now
	}()
	timer := time.NewTimer(primariesWait)
	defer timer.Stop()
	select {
	case now := <-listed:
		return now
	case <-timer.C:
		return known
	}
}

// Look is one look at the primary app, which has jobs and serves at endpoint
// (host:port, a discoverd name). now is from before jobs was read.
//
// When the controller lists no job of the primary, Look asks too, and also at the
// address that the primary had: discoverd drops it after ten seconds without a
// heartbeat. A primary that takes the connection there and then does not answer in
// time (an error with a timeout) runs too: at least its host does.
//
// A primary with a job runs as well when it takes connections and no read gets an answer,
// for example because it is overloaded. It can take writes then, so the last position is not
// its last one (NEW-150).
func (s *Sightings) Look(app, endpoint string, jobs []*ct.Job, now time.Time, read Read) {
	s.look(app, endpoint, NewSighting("", now, jobs), true, read)
}

// look is the Look for seen, which has no position yet. listed is whether the
// controller gave the jobs.
func (s *Sightings) look(app, endpoint string, seen Sighting, listed bool, read Read) {
	now, began := seen.Answered, time.Now()
	var err error
	if seen.Position, err = read(""); answered(err) {
		seen.Addr = s.addrOf(endpoint)
	} else if !seen.RunsOn {
		seen.Addr = s.addrOf(endpoint)
		if s.listens(seen.Addr) {
			// It can have begun to listen since. Not every driver says that it was a timeout.
			if !timedOut(err) && time.Since(began) < lookTimeout {
				seen.Position, err = read(seen.Addr)
			}
			if !answered(err) {
				err = fmt.Errorf("%w: %w", ErrNoPosition, err)
			}
		}
	} else {
		if seen.Addr = s.last(app).Addr; s.listens(seen.Addr) {
			if seen.Position, err = read(seen.Addr); timedOut(err) {
				err = fmt.Errorf("%w: %w", ErrNoPosition, err)
			}
		}
	}
	switch {
	case !answered(err):
		s.noAnswer(app, now)
		return
	case err != nil:
		last, _ := s.Own(app)
		seen.Position, seen.At = last.Position, last.At
		seen.PositionJob = last.positionJob()
		seen.Unsaid = last.Unsaid || seen.PositionJob != seen.Job && !errors.Is(err, ErrStarting)
	case seen.Position == "":
		return
	case s.Amend != nil:
		seen.Position = s.Amend(s.last(app).Position, seen.Position)
	}
	if !listed && seen.Job == "" {
		return // Nobody can tell later which run this was.
	}
	if seen.Addr == "" {
		seen.Addr = s.last(app).Addr
	}
	s.Record(app, seen)
}

func answered(err error) bool { return err == nil || errors.Is(err, ErrNoPosition) }

func timedOut(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

func (s *Sightings) addrOf(endpoint string) string {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || s.Resolve == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookTimeout)
	defer cancel()
	ips, err := s.Resolve(ctx, host)
	if err != nil || len(ips) == 0 {
		return ""
	}
	return net.JoinHostPort(ips[0], port)
}

// last is the last sighting of the primary app, in this process or in the one that
// stored it.
func (s *Sightings) last(app string) Sighting {
	if seen, ok := s.Own(app); ok || s.Store == nil {
		return seen
	}
	records, _, _ := s.stored()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.view(records)[app]
}

func (s *Sightings) listens(addr string) bool {
	if addr == "" {
		return false
	}
	dial := s.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookTimeout)
	defer cancel()
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Own is the last sighting of app in this process.
func (s *Sightings) Own(app string) (Sighting, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen, ok := s.own[app]
	return seen, ok
}

// sightingKept is how long a sighting stays stored. A primary that is down for
// longer needs a forced promote once all API processes have restarted.
const sightingKept = 7 * 24 * time.Hour

// sightingEvery is how old the stored sighting of a primary that answers gets before
// a process stores a newer one. All primaries are in one write, and the processes
// share it: each of them writes only what the others have not. With two ticks of 5 s
// until it is written, a stored one is at most 30 s old when all processes end.
const sightingEvery = 20 * time.Second

// sightingOutdated is how much later the primary has to have answered another process
// before a sighting is of no use any more. Every update of a plugin leaves the records
// of the processes that it ended. A process deletes only what it knows for that long: when
// its clock is set, those of the others say nothing about the age.
const sightingOutdated = 10 * time.Minute

// record is what one process stored. Clock is the time of its clock then.
type record struct {
	Clock     time.Time           `json:"clock"`
	Sightings map[string]Sighting `json:"sightings"`
}

// oldRecord is the one that a plugin without records left.
const oldRecord = "old"

type storedSightings struct {
	// Sightings is from a plugin that had no records. It is read as one.
	Sightings map[string]Sighting `json:"sightings,omitempty"`
	Processes map[string]record   `json:"processes,omitempty"`
}

// Save stores what this process saw and the stored sightings do not have. Every
// process calls it once in each tick, or Sample does. It reads the records of all, and
// writes its own when the sighting of a primary that answers is older than
// sightingEvery, when a primary runs as another job, and when it does not answer any
// more. In an outage each process writes at most once.
//
// While a primary answers of which the controller lists no job, each process that gets
// the answer writes it every sightingEvery, and once more when it gets none, whatever
// the others wrote: any of them can lose the primary next, and then only the others can
// say that it runs.
//
// After an error the next tick tries again: another process may have written at the same
// time.
func (s *Sightings) Save(now time.Time) error {
	s.mu.Lock()
	own := maps.Clone(s.own)
	if s.id == "" {
		id := make([]byte, 8)
		_, _ = rand.Read(id)
		s.id = hex.EncodeToString(id)
	}
	id, asked := s.id, len(s.own)+len(s.quiet) > 0
	s.mu.Unlock()
	maps.DeleteFunc(own, func(_ string, seen Sighting) bool { return now.Sub(seen.Answered) > sightingKept })
	for app, seen := range own {
		own[app] = seen.by(now)
	}
	if s.Store == nil || !asked {
		return nil
	}
	records, index, err := s.stored()
	if err != nil {
		s.failed(now)
		return err
	}
	s.hear(records, index, now) // also when this process never got an answer
	if len(own) == 0 {
		return nil
	}
	s.mu.Lock()
	have := s.view(records)
	s.mu.Unlock()
	due := false
	for app, seen := range own {
		last, ok := have[app]
		mine := records[id].Sightings[app]
		due = due || !ok || (seen.adds(last) || s.ahead(seen, last)) && seen.due(last) ||
			seen.adds(last) && seen.Job != last.Job && seen.Job != mine.Job ||
			seen.runsOn() && (!mine.runsOn() || seen.Answered.Sub(mine.Answered) >= sightingEvery) ||
			mine.runsOn() && !seen.Quiet.IsZero()
	}
	if !due {
		return nil
	}
	records[id] = record{Clock: now, Sightings: own}
	s.mu.Lock()
	s.clocks[id] = heard{clock: now} // Not what its clock was at the last write.
	have = s.view(records)
	for id, r := range records {
		maps.DeleteFunc(r.Sightings, func(app string, seen Sighting) bool {
			if now.Sub(s.clocks[id].answers[app].heard) <= sightingOutdated {
				return false
			}
			seen = seen.shifted(s.clocks[id].shift)
			return now.Sub(seen.Answered) > sightingKept || have[app].Answered.Sub(seen.Answered) > sightingOutdated
		})
	}
	maps.DeleteFunc(records, func(_ string, r record) bool { return len(r.Sightings) == 0 })
	says := map[string]int{} // what is lost with a record
	for id, r := range records {
		for app, seen := range r.Sightings {
			switch {
			case seen.runsOn() && now.Sub(s.clocks[id].answers[app].heard) < lastWord:
				says[id] = 2 // Last must hear of it, however slow its clock is.
			case !have[app].Answered.After(seen.shifted(s.clocks[id].shift).Answered):
				says[id] = max(says[id], 1)
			}
		}
	}
	s.mu.Unlock()
	others := slices.DeleteFunc(slices.Collect(maps.Keys(records)), func(other string) bool { return other == id })
	slices.SortFunc(others, func(a, b string) int {
		return cmp.Or(says[a]-says[b], records[a].Clock.Compare(records[b].Clock))
	})
	for _, old := range others[:max(0, len(records)-mostRecords)] {
		delete(records, old)
	}
	data, err := json.Marshal(storedSightings{Processes: records})
	if err != nil {
		return err
	}
	if err := s.Store.SetMeta(&discoverd.ServiceMeta{Data: data, Index: index}); err != nil {
		if !httphelper.IsPreconditionFailedError(err) && !httphelper.IsObjectExistsError(err) { // Those are of another write.
			s.failed(now)
		}
		return fmt.Errorf("store the last sightings of the primaries: %w", err)
	}
	return nil
}

// adds is whether seen says more than have, which is of the same primary.
func (seen Sighting) adds(have Sighting) bool {
	return seen.Answered.After(have.Answered) || seen.Answered.Equal(have.Answered) && have.Quiet.IsZero() && !seen.Quiet.IsZero()
}

// runsOn is whether the primary answered last, and the controller listed no job of it.
func (seen Sighting) runsOn() bool { return seen.RunsOn && seen.Quiet.IsZero() }

// ahead is whether the position of a is after the one of b, both of one run.
func (s *Sightings) ahead(a, b Sighting) bool {
	return s.Later != nil && a.Job == b.Job && a.Position != "" && b.Position != "" && a.Position != b.Position && s.Later(a.Position, b.Position)
}

// due is whether seen, which adds to have, has to be stored now.
func (seen Sighting) due(have Sighting) bool {
	return !seen.Quiet.IsZero() || seen.Answered.Sub(have.Answered) >= sightingEvery
}

// shifted is seen with its times moved to another clock.
func (seen Sighting) shifted(by time.Duration) Sighting {
	for _, t := range []*time.Time{&seen.At, &seen.Answered, &seen.Quiet} {
		if !t.IsZero() {
			*t = t.Add(by)
		}
	}
	return seen
}

// by is seen with the times that the clock which shows now has for them: that is what
// others read. A clock that is set back takes them along. One that jumps ahead was set, or
// the machine was paused, and then nobody here knows how long. So an answer is as old as
// it can be, and a silence as short.
func (seen Sighting) by(now time.Time) Sighting {
	seen.At, seen.Answered, seen.Quiet = older(seen.At, now), older(seen.Answered, now), by(seen.Quiet, now)
	return seen
}

// by is t, which is of this process, as the clock that shows now has it. It keeps its
// distance to now when the clock is set.
func by(t, now time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return now.Add(t.Sub(now))
}

// older is by, or what the clock showed at t when that is longer ago.
func older(t, now time.Time) time.Time {
	if was := t.Round(0); was.Before(by(t, now)) {
		return was
	}
	return by(t, now)
}

// failed records that Store failed at now.
func (s *Sightings) failed(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.away = now
}

// stored are the records of all processes, with the times of their own clocks.
func (s *Sightings) stored() (map[string]record, uint64, error) {
	none := map[string]record{}
	meta, err := s.Store.GetMeta()
	if httphelper.IsObjectNotFoundError(err) {
		return none, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read the stored sightings of the primaries: %w", err)
	}
	var data storedSightings
	if json.Unmarshal(meta.Data, &data) != nil {
		return none, meta.Index, nil // It proves nothing, and the next write replaces it.
	}
	if data.Processes == nil {
		data.Processes = none
	}
	if len(data.Sightings) > 0 {
		old := record{Sightings: data.Sightings}
		for app, seen := range old.Sightings {
			if seen.Answered.IsZero() { // from before the field
				seen.Answered = seen.At
				old.Sightings[app] = seen
			}
			if seen.Answered.After(old.Clock) {
				old.Clock = seen.Answered
			}
		}
		data.Processes[oldRecord] = old
	}
	return data.Processes, meta.Index, nil
}

// heard is what this process knows of the clock of another one.
type heard struct {
	clock   time.Time     // what it showed in the last record
	shift   time.Duration // added to its times they are those of this process
	answers map[string]answer
}

// answer is the last one that another process got from a primary: when by its clock, and
// when by the clock of this process it was in the records first. saidPosition and position
// are the same for the last one with a position.
type answer struct{ said, heard, saidPosition, position time.Time }

// hear compares the clocks of the processes with the one of this process, which read
// their records at now. A process wrote its record before that, and one that is new
// after the read before. The shift changes only as much as it has to for that, so it is
// none while the clocks agree, and wrong by at most the time between two reads.
//
// The first read says only that a record is not from the future. The process that wrote
// it can be gone, and then its clock is taken as it is.
//
// When the clock of this process was set back since the read before, so are the times of
// the others. One that jumps ahead can have been set too, and then it is right now: a clock
// that seemed to be ahead of it no longer is. Or the machine was paused, and then what the
// others stored is really that old. A process that writes afterwards shows which it was.
//
// It is false for an answer from before the last one.
func (s *Sightings) hear(records map[string]record, index uint64, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < s.heardIndex && now.Sub(s.heardAt) < lastWord {
		return false
	}
	jump := by(s.heardAt, now).Round(0).Sub(s.heardAt.Round(0))
	s.heardAt = older(s.heardAt, now)
	clocks := make(map[string]heard, len(records))
	for id, r := range records {
		h, ok := s.clocks[id]
		h.shift = min(h.shift+jump, max(h.shift, 0))
		if !ok || !h.clock.Equal(r.Clock) {
			h.clock, h.shift = r.Clock, min(h.shift, now.Sub(r.Clock))
			if !s.heardAt.IsZero() {
				h.shift = max(h.shift, s.heardAt.Sub(r.Clock))
			}
		}
		answers := make(map[string]answer, len(r.Sightings))
		for app, seen := range r.Sightings {
			a, ok := h.answers[app]
			if !ok || !a.said.Equal(seen.Answered) {
				a.said, a.heard = seen.Answered, now
			}
			if !ok || !a.saidPosition.Equal(seen.At) {
				a.saidPosition, a.position = seen.At, now
			}
			answers[app] = a
		}
		h.answers = answers
		clocks[id] = h
	}
	s.clocks, s.heardIndex = clocks, index
	if now.After(s.heardAt) {
		s.heardAt = now
	}
	return true
}

// view is what records say of each primary, in the clock of this process. s.mu is held.
func (s *Sightings) view(records map[string]record) map[string]Sighting {
	all := map[string]Sighting{}
	for _, id := range slices.Sorted(maps.Keys(records)) {
		for app, seen := range records[id].Sightings {
			all[app] = s.latest(all[app], seen.shifted(s.clocks[id].shift))
		}
	}
	return all
}

// ErrRunsOn is the answer of Last when the primary answers while the controller lists
// its job as down. A second primary must not start then.
var ErrRunsOn = errors.New("the primary answers while the controller lists its job as down")

// ErrNoSighting is the answer of Last when nothing shows what the primary had.
var ErrNoSighting = errors.New("no API process is known to have seen the primary run shortly before it stopped")

const (
	// clockSkew is how much later than the stop of its primary a stored sighting can
	// be. More says that the clock of its host was wrong, and then nobody knows how
	// old it is. Its position still says how far the primary had written.
	clockSkew = 5 * time.Second

	// hostGivenUp is how long after the end of a host the last of it can happen: the
	// scheduler lists its jobs as down after 15 s to 131 s, and starts the API process
	// that ran there on another host. The clocks can differ by a minute.
	hostGivenUp = 4 * time.Minute

	// lastWord is how long a process waits after another one said that the primary
	// answers and nothing since. That one says it again every sightingEvery. The time
	// counts from when this process heard it: a clock can be set at any time.
	lastWord = 2 * time.Minute

	// storeBack is how long after an error of the store the others have to say that the
	// primary runs. They try it in each tick.
	storeBack = 15 * time.Second

	// mostRecords is how many processes can have a record. A process that ends before it
	// is sightingOutdated old removes none of those that ended before it. The first to go
	// are the oldest that say nothing that no later one says.
	mostRecords = 40
)

// Last is the last sighting of the primary app, for a failover at now. jobs are the
// jobs of app, and none of them runs. stopped is when the last one ended.
//
// Ask only when app has been down for 30 s. Another process that still reads it needs a
// tick to see that the controller lists it as down, and to say that it runs.
//
// The Position has to be at most maxAge older than the moment at which the primary
// stopped: a follower can have stopped replicating long before the primary did. The
// controller knows that moment when it saw the job end. It does not when it gave up
// the host, which it does up to hostGivenUp later. Then it is the first look that got
// no answer; see lost.
//
// A stored sighting counts only when the job that was seen is the last one of jobs
// that ran. So app is still the same instance and not the copy that an upgrade gave
// its name, and it did not run again, and take writes, after the sighting. An answer
// that another process got shortly before now counts whatever job it names: that
// process may not have heard of the last one. For the same reason an answer that the
// primary gave while the controller listed no job of it is one of the last run, when
// some process had seen that run before.
func (s *Sightings) Last(app string, jobs []*ct.Job, stopped, now time.Time, maxAge time.Duration) (Sighting, error) {
	s.mu.Lock()
	last, asked, quiet := s.own[app].by(now), s.own[app].Answered, by(s.quiet[app], now)
	s.mu.Unlock()
	saw := []Sighting{last}
	if last.runsOn() && now.Sub(asked) < lastWord {
		return Sighting{}, ErrRunsOn
	}
	if s.Store != nil {
		records, err := s.heardFrom(now)
		if err != nil {
			return Sighting{}, err
		}
		theirs, unlisted, err := s.theirs(app, records, jobs, stopped, now)
		if err != nil {
			return Sighting{}, err
		}
		saw = append(saw, s.all(app, records)...)
		if last.Job != "" && theirs.Job != "" && last.Job != theirs.Job {
			if last.RunsOn {
				unlisted = append(unlisted, last)
			}
			last = Sighting{} // of a run before the last one
		}
		last = s.latest(theirs, last)
		known := last.Answered
		for _, seen := range unlisted {
			if last.Job != "" && seen.Answered.After(known) {
				seen.Job = last.Job
				last = s.latest(last, seen)
			}
		}
	}
	if last.At.IsZero() {
		return Sighting{}, ErrNoSighting
	}
	if gaveUp(jobs) || last.RunsOn {
		if err := last.lost(quiet, stopped, now, maxAge); err != nil {
			return Sighting{}, err
		}
	}
	if !gaveUp(jobs) && stopped.Sub(last.At) > maxAge {
		return Sighting{}, ErrNoSighting
	}
	if s.Amend != nil {
		for _, seen := range saw {
			// The controller can still have to list the run after the last one. By the
			// time alone an earlier run can look like that: the clock of a process that
			// ended is not known.
			listed := slices.ContainsFunc(jobs, func(j *ct.Job) bool { return j != nil && jobRef(j) == seen.Job })
			if listed || !seen.Answered.After(last.Answered) {
				last.Position = s.Amend(seen.Position, last.Position)
			}
		}
	}
	return last, nil
}

// heardFrom are the records of all processes, for a failover at now. It fails when one of
// them may not have been able to say that a primary runs.
func (s *Sightings) heardFrom(now time.Time) (map[string]record, error) {
	records, index, err := s.stored()
	if err != nil {
		s.failed(now) // Another process can reach the primary, and cannot say so.
		return nil, err
	}
	if !s.hear(records, index, now) {
		return nil, errors.New("discoverd gave an answer from before the last one")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.away.IsZero() && now.Sub(s.away) < storeBack {
		return nil, errors.New("discoverd failed a moment ago, so another process may not have said yet that the primary runs")
	}
	return records, nil
}

// all is each stored sighting of app, also those of earlier runs, in the clock of this
// process.
func (s *Sightings) all(app string, records map[string]record) (all []Sighting) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(records)) {
		if seen, ok := records[id].Sightings[app]; ok {
			all = append(all, seen.shifted(s.clocks[id].shift))
		}
	}
	return all
}

// theirs is what the other processes know of the last run of app, or ErrRunsOn when it
// answered one of them shortly before now. unlisted are the answers of which they knew
// no job, and that name one of a run before.
func (s *Sightings) theirs(app string, records map[string]record, jobs []*ct.Job, stopped, now time.Time) (last Sighting, unlisted []Sighting, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(records)) {
		seen, ok := records[id].Sightings[app]
		if !ok || id == s.id {
			continue
		}
		seen = seen.shifted(s.clocks[id].shift)
		if seen.runsOn() && now.Sub(s.clocks[id].answers[app].heard) < lastWord {
			return Sighting{}, nil, ErrRunsOn
		}
		if !ranLast(seen, jobs) {
			if seen.RunsOn {
				unlisted = append(unlisted, seen)
			}
			continue
		}
		if !seen.RunsOn && seen.At.Sub(stopped) > clockSkew {
			seen.At, seen.Answered, seen.Quiet = time.Time{}, time.Time{}, time.Time{}
		}
		last = s.latest(last, seen)
	}
	return last, unlisted, nil
}

// latest is what a and b say together, both of one primary in the clock of this process.
// The position is the later one, which Later tells. The times are those of the later
// answer: the clocks of the processes can differ, and an answer of one of them minus
// a position of the other would be no age. At is the later one of both, because the
// position that belongs to it is not after the one that counts.
//
// Of two runs it is the sighting with the later answer.
func (s *Sightings) latest(a, b Sighting) Sighting {
	out, other := b, a
	if !b.adds(a) && a != (Sighting{}) {
		out, other = a, b
	}
	if out.Job != "" && other.Job != "" && out.Job != other.Job {
		return out
	}
	if out.Position == "" || s.ahead(other, out) || other.At.After(out.At) && !s.ahead(out, other) {
		out.Position = other.Position
	}
	if other.At.After(out.At) {
		out.At = other.At
	}
	if out.Addr == "" {
		out.Addr = other.Addr
	}
	return out
}

// lost is whether seen is good for a primary of which nobody saw the end. quiet is
// since when this process gets no answer.
//
// The process that had the answers then saw them stop. When it ended before, with the
// host for example, the first look of this process has to be soon enough for that. A
// primary that ran on after the controller had given it up has to be quiet for maxAge.
func (seen Sighting) lost(quiet, stopped, now time.Time, maxAge time.Duration) error {
	limit := maxAge
	if !seen.Quiet.IsZero() {
		quiet = seen.Quiet
	} else if limit = hostGivenUp; !quiet.IsZero() && quiet.Before(seen.Answered) {
		quiet = seen.Answered // another process reached it for longer
	}
	switch {
	case quiet.IsZero() || quiet.Sub(seen.At) > limit:
		return ErrNoSighting
	case seen.Answered.Sub(seen.At) > maxAge:
		return ErrNoSighting // it answered without its position for longer
	case stopped.Sub(quiet) > hostGivenUp:
		return ErrNoSighting // the scheduler reached its host for longer
	case seen.RunsOn && now.Sub(quiet) < maxAge:
		return ErrRunsOn
	}
	return nil
}

// gaveUp is whether the scheduler listed the last job as down without having seen its
// end, as it does with those of a host that it cannot reach.
func gaveUp(jobs []*ct.Job) bool {
	last := LastJob(jobs)
	return last != nil && last.ExitStatus == nil && last.HostError == nil
}

// ranLast is whether the job of seen is the last one of jobs that ran. Only the times
// of the controller are compared: the clock of the API can differ.
func ranLast(seen Sighting, jobs []*ct.Job) bool {
	unknown := func(j *ct.Job) bool {
		return j != nil && j.State != ct.JobStateBlocked && j.UpdatedAt == nil
	}
	last := LastJob(jobs)
	return seen.Job != "" && last != nil && jobRef(last) == seen.Job && !slices.ContainsFunc(jobs, unknown)
}

func jobRef(j *ct.Job) string {
	if uuid := strings.TrimSpace(j.UUID); uuid != "" {
		return uuid
	}
	return strings.TrimSpace(j.ID)
}

// LastJob is the job of jobs that ended last, nil when none has. A blocked job
// has never run: the scheduler makes one when the host of a database is lost.
func LastJob(jobs []*ct.Job) (last *ct.Job) {
	for _, j := range jobs {
		if j == nil || j.State == ct.JobStateBlocked || j.UpdatedAt == nil {
			continue
		}
		if last == nil || j.UpdatedAt.After(*last.UpdatedAt) {
			last = j
		}
	}
	return last
}
