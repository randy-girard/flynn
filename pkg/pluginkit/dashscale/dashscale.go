// Package dashscale is the scale.path of a datastore plugin's dashboard: the
// dashboard posts the new count there and follows how the scale goes.
//
//	POST {"<field>": 3, "force": false}
//	  202 {"state": "running", "<field>": 3, "previous": 1, "warning": "..."}
//	  4xx {"error": "...", "can_force": true}
//	GET
//	  200 {"state": "" | "running" | "done" | "failed", "<field>": 3, "previous": 1, "warning": "...", "error": "..."}
//
// The answer to POST comes before the scale ends: the dashboard's proxy waits 30
// seconds, and a scale takes minutes.
package dashscale

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/pluginkit"
)

// Scale answers the requests of one session. The plugin checks the session before
// it calls Post (write access) or Get (read access).
type Scale struct {
	// Field is scale.field of flynn-plugin.json.
	Field string
	Runs  *pluginkit.Runs
	// Owned returns the app of the instance when it is attached to the app of the
	// session, or "".
	Owned func(instance string) (string, error)
	// Start refuses what cannot be done (Refused), or takes the lock of app and
	// returns the work. Run gives the lock back.
	Start func(app string, n int, force bool) (Started, error)
	// Ended is called after a run, with its error.
	Ended func(app string, n int, err error)
}

// Lister is the part of the controller client that Attached uses.
type Lister interface {
	AppResourceList(appID string) ([]*ct.Resource, error)
}

// Attached is an Owned for the instances that the controller has attached to
// appID: those whose name is in envKey of the resource. An app can have several.
// The env of the app's release is never asked, because the tenant can set it.
func Attached(l Lister, appID, envKey string) func(instance string) (string, error) {
	return func(instance string) (string, error) {
		if l == nil {
			return "", errors.New("the controller is not configured")
		}
		list, err := l.AppResourceList(appID)
		if err != nil {
			return "", err
		}
		for _, r := range list {
			if r == nil {
				continue
			}
			if name := strings.TrimSpace(r.Env[envKey]); name != "" && name == instance {
				return name, nil
			}
		}
		return "", nil
	}
}

// Started is a scale that holds its lock and has not done anything yet.
type Started struct {
	Previous int
	Warning  string
	// Run does the work. The note is for the user, also when all went well.
	Run func() (note string, err error)
}

// Refused is an error with the status of its answer.
type Refused struct {
	Status  int
	Message string
	// CanForce is set when the same request with force would be done.
	CanForce bool
}

func (e *Refused) Error() string { return e.Message }

// Refuse is a Refused that force does not change.
func Refuse(status int, message string) *Refused { return &Refused{Status: status, Message: message} }

// owned answers the request itself when it returns "". A foreign instance and an
// unknown one get the same answer.
func (s *Scale) owned(w http.ResponseWriter, instance string) string {
	app, err := s.Owned(instance)
	switch {
	case err != nil:
		reply(w, http.StatusServiceUnavailable, map[string]any{"error": "cannot read the add-ons of this app now, try again"})
	case app == "":
		reply(w, http.StatusNotFound, map[string]any{"error": "not found"})
	default:
		return app
	}
	return ""
}

// Post starts a scale.
func (s *Scale) Post(w http.ResponseWriter, req *http.Request, instance string) {
	app := s.owned(w, instance)
	if app == "" {
		return
	}
	var body map[string]json.RawMessage
	var n int
	var force bool
	err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&body)
	if err == nil {
		err = json.Unmarshal(body[s.Field], &n)
	}
	if raw, ok := body["force"]; ok && err == nil {
		err = json.Unmarshal(raw, &force)
	}
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf(`the body must be {"%s": <n>}`, s.Field)})
		return
	}
	run, err := s.Begin(app, n, force)
	if err != nil {
		var refused *Refused
		out := map[string]any{"error": err.Error()}
		if errors.As(err, &refused) && refused.CanForce {
			out["can_force"] = true
		}
		reply(w, Status(err), out)
		return
	}
	reply(w, http.StatusAccepted, s.show(run))
}

// startWait is how long Begin waits for Start. The dashboard's proxy waits 30
// seconds for the answer.
var startWait = 20 * time.Second

var errNoRuns = Refuse(http.StatusServiceUnavailable, "this plugin cannot scale from the dashboard now")

// Begin starts a scale of app and does not wait for its end. A plugin's own page
// calls it for an instance that it has checked. When Start takes long, what it
// refuses is the end of the run and not an error of Begin.
func (s *Scale) Begin(app string, n int, force bool) (pluginkit.Run, error) {
	if s.Runs == nil {
		return pluginkit.Run{}, errNoRuns
	}
	var work Started
	started := make(chan error, 1)
	go func() {
		_, err := safely(func() (_ string, err error) {
			work, err = s.Start(app, n, force)
			return "", err
		})
		started <- err
	}()
	run := pluginkit.Run{State: pluginkit.RunRunning, Target: n}
	slow := false
	select {
	case err := <-started:
		if err != nil {
			return pluginkit.Run{}, err
		}
		run.Previous, run.Message = work.Previous, work.Warning
	case <-time.After(startWait):
		slow = true
	}
	end := s.Runs.Start(app, run)
	go func() {
		var note string
		var err error
		if slow {
			err = <-started
		}
		if err == nil {
			note, err = safely(work.Run)
		}
		if note == run.Message {
			note = "" // The answer to POST had it.
		}
		if err != nil {
			end(pluginkit.RunFailed, err.Error())
		} else {
			end(pluginkit.RunDone, note)
		}
		if s.Ended != nil {
			s.Ended(app, n, err)
		}
	}()
	return run, nil
}

// Status is the status of the answer to an error of Begin.
func Status(err error) int {
	var refused *Refused
	if errors.As(err, &refused) {
		return refused.Status
	}
	return http.StatusInternalServerError
}

// Get tells how the last scale goes.
func (s *Scale) Get(w http.ResponseWriter, instance string) {
	app := s.owned(w, instance)
	if app == "" {
		return
	}
	if s.Runs == nil {
		reply(w, errNoRuns.Status, map[string]any{"error": errNoRuns.Message})
		return
	}
	run, err := s.Runs.Get(app)
	if err != nil {
		reply(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	reply(w, http.StatusOK, s.show(run))
}

func (s *Scale) show(run pluginkit.Run) map[string]any {
	out := map[string]any{"state": run.State}
	if run.State == "" {
		return out
	}
	out[s.Field] = run.Target
	if run.Previous > 0 {
		out["previous"] = run.Previous
	}
	if run.Message != "" {
		if run.State == pluginkit.RunFailed {
			out["error"] = run.Message
		} else {
			out["warning"] = run.Message
		}
	}
	return out
}

func safely(run func() (string, error)) (note string, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the scale stopped: %v", p)
		}
	}()
	return run()
}

func reply(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
