package pluginkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// Sighting is what a failover watch read from a primary that ran.
type Sighting struct {
	// Position is how far the primary had written, in the engine's own words.
	Position string `json:"position"`
	// At is when the watch began to read Position.
	At time.Time `json:"at"`
	// Job is the job of the primary that was up then.
	Job string `json:"job,omitempty"`
}

// NewSighting is a Sighting of the primary that has jobs.
func NewSighting(position string, at time.Time, jobs []*ct.Job) Sighting {
	seen := Sighting{Position: position, At: at}
	if i := slices.IndexFunc(jobs, func(j *ct.Job) bool { return j != nil && j.State == ct.JobStateUp }); i >= 0 {
		seen.Job = jobRef(jobs[i])
	}
	return seen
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
// Each API process keeps its own in memory. When a primary does not answer any
// more it stores the last one (Save): the processes can all end before a
// failover, for example in an update of the plugin, and the next one has seen
// nothing (NEW-62). So a stored one is as good as the one in memory, and nothing
// is written while the primaries run. When all processes end together with the
// primary nothing is stored, and there is no failover.
type Sightings struct {
	Store SightingStore // nil keeps them in memory only

	mu  sync.Mutex
	own map[string]Sighting
}

// Record keeps seen as the last sighting of the primary app.
func (s *Sightings) Record(app string, seen Sighting) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.own == nil {
		s.own = map[string]Sighting{}
	}
	s.own[app] = seen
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

// Save stores the last sighting of app, which does not answer now, unless another
// process stored a newer one. Every process calls it in each tick of the outage;
// it writes once. After an error the next tick tries again: another process may
// have written at the same time.
func (s *Sightings) Save(app string, now time.Time) error {
	seen, ok := s.Own(app)
	if s.Store == nil || !ok || now.Sub(seen.At) > sightingKept {
		return nil
	}
	stored, index, err := s.stored()
	if err != nil {
		return err
	}
	// One from the future is from a host whose clock was wrong.
	if have, ok := stored[app]; ok && !seen.At.After(have.At) && !have.At.After(now) {
		return nil
	}
	stored[app] = seen
	maps.DeleteFunc(stored, func(_ string, old Sighting) bool { return now.Sub(old.At) > sightingKept })
	data, err := json.Marshal(storedSightings{stored})
	if err != nil {
		return err
	}
	if err := s.Store.SetMeta(&discoverd.ServiceMeta{Data: data, Index: index}); err != nil {
		return fmt.Errorf("store the last sighting of %s: %w", app, err)
	}
	return nil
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
	return data.Sightings, meta.Index, nil
}

// ErrNoSighting is the answer of Last when nothing shows what the primary had.
var ErrNoSighting = errors.New("no API process is known to have seen the primary run shortly before it stopped")

// Last is the last sighting of the primary app, which stopped at stopped. It has
// to be at most maxAge older than that: a follower can have stopped replicating
// long before the primary did. A stored one counts under two more conditions,
// because nobody may have looked since. The job that was seen is one of jobs, the
// jobs of app, so app is still the same instance and not the copy that an upgrade
// gave its name. And no other of jobs ended later, so the primary did not run
// again, and take writes, after it.
func (s *Sightings) Last(app string, stopped time.Time, maxAge time.Duration, jobs []*ct.Job) (Sighting, error) {
	last, ok := s.Own(app)
	ok = ok && stopped.Sub(last.At) <= maxAge
	if s.Store != nil {
		stored, _, err := s.stored()
		if err != nil && !ok {
			return Sighting{}, err
		}
		if seen, found := stored[app]; found && stopped.Sub(seen.At) <= maxAge && seen.At.Sub(stopped) <= clockSkew && ranLast(seen, jobs) && (!ok || seen.At.After(last.At)) {
			last, ok = seen, true
		}
	}
	if !ok {
		return Sighting{}, ErrNoSighting
	}
	return last, nil
}

// clockSkew is how much later than the stop of its primary a stored sighting can
// be. More says that the clock of its host was wrong, and then nobody knows how
// old it is.
const clockSkew = 5 * time.Second

// ranLast is whether the job of seen is one of jobs and the last one that ran.
func ranLast(seen Sighting, jobs []*ct.Job) bool {
	found := false
	for _, j := range jobs {
		if j == nil || j.State == ct.JobStateBlocked {
			continue
		}
		if jobRef(j) == seen.Job {
			found = seen.Job != ""
		} else if j.UpdatedAt == nil || j.UpdatedAt.After(seen.At) {
			return false
		}
	}
	return found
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
