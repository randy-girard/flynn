package pluginkit

import (
	"context"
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
	// Addr is the address (ip:port) that the primary had. Look uses it when
	// discoverd does not have the primary any more.
	Addr string `json:"addr,omitempty"`
	// RunsOn is set when the primary answered while the controller listed no job of
	// it. The scheduler lists the jobs of a host that it cannot reach as down, and
	// the primary can run on there.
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
// In each tick every API process calls Look for each primary that has a failover
// target, and then Save. The one with the failover lease asks Last before it
// promotes, and once more after another Look right before it stops the primary.
//
// Each process keeps its own sightings in memory and stores them for the others
// (Save), because the processes can all end before a failover: with the host of the
// primary, or in an update of the plugin (NEW-62).
type Sightings struct {
	Store SightingStore // nil keeps them in memory only
	// Resolve finds the address of a primary, as net.DefaultResolver.LookupHost
	// does. With nil Look asks only by name.
	Resolve func(ctx context.Context, host string) ([]string, error)
	// Later is whether position a is after b, both of one run of a primary. With nil
	// the time of the reads decides, and the clocks of two hosts can differ.
	Later func(a, b string) bool
	// Dial is a net.Dialer's DialContext. Tests replace it.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)

	mu    sync.Mutex
	own   map[string]Sighting
	wrote map[string]Sighting  // the last that this process stored
	quiet map[string]time.Time // since when this process gets no answer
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
	if seen, ok := s.own[app]; ok {
		seen.Quiet = now
		s.record(app, seen)
	}
}

// lookTimeout is how long Look waits for an address, and for a connection to it.
// The host of a primary that is really gone does not answer at all.
const lookTimeout = 2 * time.Second

// ErrNoPosition is what a read for Look returns when the primary answers without
// its position, for example because the tenants use every connection.
var ErrNoPosition = errors.New("the primary runs, but does not say its position")

// Read asks the primary for its position, at addr (ip:port) or, when that is empty,
// by its name. An empty position is the answer of a server that is no primary now, and
// proves nothing. ErrNoPosition is the one of a primary that runs but does not say its
// position. Any other error is no answer, but see Look for a timeout.
type Read func(addr string) (position string, err error)

// listWait is how long Watch waits for the jobs of a primary.
var listWait = 5 * time.Second

// Watch is the Look of a failover watch. list gives the jobs of app, and clock the
// time. When the controller does not list them in time, the primary is asked all the
// same: the host that stopped can have run the database of the controller too, and
// what the watch knows would be too old once the controller is back.
func (s *Sightings) Watch(app, endpoint string, list func() ([]*ct.Job, error), clock func() time.Time, read Read) {
	type answer struct {
		jobs []*ct.Job
		err  error
	}
	now, listed := clock(), make(chan answer, 1)
	go func() {
		jobs, err := list()
		listed <- answer{jobs, err}
	}()
	timer := time.NewTimer(listWait)
	defer timer.Stop()
	select {
	case a := <-listed:
		if a.err == nil {
			s.Look(app, endpoint, a.jobs, now, read)
			return
		}
	case <-timer.C:
	}
	// The job that was seen last still counts.
	last := s.last(app)
	now = clock()
	s.look(app, endpoint, Sighting{At: now, Answered: now, Job: last.Job, RunsOn: last.RunsOn}, false, read)
}

// Look is one look at the primary app, which has jobs and serves at endpoint
// (host:port, a discoverd name). now is from before jobs was read.
//
// When the controller lists no job of the primary, Look asks too, and also at the
// address that the primary had: discoverd drops it after ten seconds without a
// heartbeat. A primary that takes the connection there and then does not answer in
// time (an error with a timeout) runs too: at least its host does.
func (s *Sightings) Look(app, endpoint string, jobs []*ct.Job, now time.Time, read Read) {
	s.look(app, endpoint, NewSighting("", now, jobs), true, read)
}

// look is the Look for seen, which has no position yet. listed is whether the
// controller gave the jobs.
func (s *Sightings) look(app, endpoint string, seen Sighting, listed bool, read Read) {
	now := seen.Answered
	var err error
	if seen.Position, err = read(""); answered(err) {
		seen.Addr = s.addrOf(endpoint)
	} else if seen.RunsOn || !listed {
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
	case seen.Position == "":
		return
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
	stored, _, _ := s.stored()
	return stored[app]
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

// Save stores what this process saw and the stored sightings do not have. Every
// process calls it once in each tick. It reads the stored ones, and writes when the
// one of a primary that answers is older than sightingEvery, when a primary does not
// answer any more, and when one answers that the controller lists as down. In an
// outage each process writes at most once, and once more when it finds a sighting from
// the future. After an error the next tick tries again: another process may have
// written at the same time.
func (s *Sightings) Save(now time.Time) error {
	s.mu.Lock()
	own, wrote := maps.Clone(s.own), maps.Clone(s.wrote)
	s.mu.Unlock()
	old := func(_ string, seen Sighting) bool { return now.Sub(seen.Answered) > sightingKept }
	maps.DeleteFunc(own, old)
	if s.Store == nil || len(own) == 0 {
		return nil
	}
	stored, index, err := s.stored()
	if err != nil {
		return err
	}
	due := false
	for app, seen := range own {
		have, ok := stored[app]
		if ok && !fromTheFuture(have, now) && !seen.adds(have) {
			delete(own, app)
			continue
		}
		due = due || seen.due(have, ok, wrote[app], now)
	}
	if !due {
		return nil
	}
	for app, seen := range own {
		if have, ok := stored[app]; ok && have.Job == seen.Job && !fromTheFuture(have, now) {
			seen = s.latest(have, seen)
		}
		stored[app] = seen
	}
	maps.DeleteFunc(stored, old)
	data, err := json.Marshal(storedSightings{stored})
	if err != nil {
		return err
	}
	if err := s.Store.SetMeta(&discoverd.ServiceMeta{Data: data, Index: index}); err != nil {
		return fmt.Errorf("store the last sightings of the primaries: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wrote == nil {
		s.wrote = map[string]Sighting{}
	}
	maps.Copy(s.wrote, own)
	return nil
}

// adds is whether seen says more than have, which is of the same primary.
func (seen Sighting) adds(have Sighting) bool {
	return seen.Answered.After(have.Answered) || seen.Answered.Equal(have.Answered) && have.Quiet.IsZero() && !seen.Quiet.IsZero()
}

// due is whether seen has to be stored now. have is what is stored, if ok, and wrote
// what this process stored last.
func (seen Sighting) due(have Sighting, ok bool, wrote Sighting, now time.Time) bool {
	future := ok && fromTheFuture(have, now)
	if seen == wrote {
		return !ok || future
	}
	last := wrote.Answered
	if ok && !future && have.Answered.After(last) {
		last = have.Answered
	}
	return !ok || !seen.Quiet.IsZero() || seen.RunsOn != have.RunsOn || seen.Answered.Sub(last) >= sightingEvery
}

// fromTheFuture is whether the clock of the host that stored seen was wrong.
func fromTheFuture(seen Sighting, now time.Time) bool {
	return seen.Answered.Sub(now) > clockSkew
}

type storedSightings struct {
	Sightings map[string]Sighting `json:"sightings"`
}

func (s *Sightings) stored() (map[string]Sighting, uint64, error) {
	none := map[string]Sighting{}
	meta, err := s.Store.GetMeta()
	if httphelper.IsObjectNotFoundError(err) {
		return none, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read the stored sightings of the primaries: %w", err)
	}
	var data storedSightings
	if json.Unmarshal(meta.Data, &data) != nil || data.Sightings == nil {
		return none, meta.Index, nil // It proves nothing, and the next write replaces it.
	}
	for app, seen := range data.Sightings {
		if seen.Answered.IsZero() { // from before the field
			seen.Answered = seen.At
			data.Sightings[app] = seen
		}
	}
	return data.Sightings, meta.Index, nil
}

// ErrRunsOn is the answer of Last when the primary answers while the controller lists
// its job as down. A second primary must not start then.
var ErrRunsOn = errors.New("the primary answers while the controller lists its job as down")

// ErrNoSighting is the answer of Last when nothing shows what the primary had.
var ErrNoSighting = errors.New("no API process is known to have seen the primary run shortly before it stopped")

const (
	// clockSkew is how much later than the stop of its primary a stored sighting can
	// be. More says that the clock of its host was wrong, and then nobody knows how
	// old it is.
	clockSkew = 5 * time.Second

	// hostGivenUp is how long after the end of a host the last of it can happen: the
	// scheduler lists its jobs as down after 15 s to 131 s, and starts the API process
	// that ran there on another host. The clocks can differ by a minute.
	hostGivenUp = 4 * time.Minute

	// lastWord is how long a process waits after another one said that the primary
	// answers and nothing since. That one says it again every sightingEvery.
	lastWord = 2 * time.Minute
)

// Last is the last sighting of the primary app, for a failover at now. jobs are the
// jobs of app, and none of them runs. stopped is when the last one ended.
//
// The Position has to be at most maxAge older than the moment at which the primary
// stopped: a follower can have stopped replicating long before the primary did. The
// controller knows that moment when it saw the job end. It does not when it gave up
// the host, which it does up to hostGivenUp later. Then it is the first look that got
// no answer; see lost.
//
// A stored sighting counts only when the job that was seen is the last one of jobs
// that ran. So app is still the same instance and not the copy that an upgrade gave
// its name, and it did not run again, and take writes, after the sighting.
func (s *Sightings) Last(app string, jobs []*ct.Job, stopped, now time.Time, maxAge time.Duration) (Sighting, error) {
	s.mu.Lock()
	last, quiet := s.own[app], s.quiet[app]
	s.mu.Unlock()
	if last.RunsOn && last.Quiet.IsZero() {
		return Sighting{}, ErrRunsOn
	}
	if s.Store != nil {
		stored, _, err := s.stored()
		if err != nil {
			// Another process can reach the primary.
			return Sighting{}, err
		}
		if seen, ok := stored[app]; ok && ranLast(seen, jobs) && (seen.RunsOn || seen.At.Sub(stopped) <= clockSkew) {
			if seen.RunsOn && seen.Quiet.IsZero() && now.Sub(seen.Answered) < lastWord {
				return Sighting{}, ErrRunsOn
			}
			last = s.latest(seen, last)
		}
	}
	if last.At.IsZero() {
		return Sighting{}, ErrNoSighting
	}
	if gaveUp(jobs) || last.RunsOn {
		if err := last.lost(quiet, stopped, now, maxAge); err != nil {
			return Sighting{}, err
		}
	} else if stopped.Sub(last.At) > maxAge {
		return Sighting{}, ErrNoSighting
	}
	return last, nil
}

// latest has the later position of a and b and the later answer. Of two positions of
// one instant it takes the one of b.
func (s *Sightings) latest(a, b Sighting) Sighting {
	later := !b.At.Before(a.At)
	if s.Later != nil && a.Job == b.Job && a.Position != "" && b.Position != "" && a.Position != b.Position {
		later = s.Later(b.Position, a.Position)
	}
	if later {
		a, b = b, a
	}
	if b.adds(a) {
		a.Answered, a.Quiet, a.RunsOn = b.Answered, b.Quiet, b.RunsOn
	}
	if a.Addr == "" {
		a.Addr = b.Addr
	}
	return a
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
