package secretskey

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// fakeHost is the API of a host with a store of its own.
type fakeHost struct {
	id    string
	store *Store
	err   error // of every call
	lost  error // of a call that gives a key
	puts  int
	gets  int

	beforeGet, afterPut func()
}

func (h *fakeHost) ID() string { return h.id }

func (h *fakeHost) GetSecretsKey() (*host.SecretsKeyInfo, error) {
	h.gets++
	if h.err != nil {
		return nil, h.err
	}
	if h.beforeGet != nil {
		h.beforeGet()
	}
	set, err := h.store.Load()
	if err != nil {
		return &host.SecretsKeyInfo{Error: err.Error()}, nil
	}
	return set.Info(), nil
}

func (h *fakeHost) PutSecretsKey(in *host.SecretsKeyFile) (*host.SecretsKeyInfo, error) {
	if h.err != nil {
		return nil, h.err
	}
	if h.lost != nil {
		return nil, h.lost
	}
	h.puts++
	set, err := Parse([]byte(in.File))
	if err != nil {
		return nil, err
	}
	if err := h.store.Put(set, in.Replace...); err != nil {
		return nil, err
	}
	if h.afterPut != nil {
		h.afterPut()
	}
	return set.Info(), nil
}

// fakeController refuses what the real one refuses. Its jobs run on the hosts.
type fakeController struct {
	t         *testing.T
	hosts     []*fakeHost
	st        ct.SecretsStatus
	err       error
	calls     []string
	rewrite   float64 // the part that each look at the state finds rewritten
	refuse    map[string]error
	afterCall func(call string)
	old       bool // a controller that an older flynn-host started
	silent    int  // so many looks at the state get no answer
	lost      bool // the answers of changes get lost
	checks    int  // so many looks at the state find the last check of the values
	dataKeys  int
}

func (c *fakeController) call(name string) error {
	c.calls = append(c.calls, name)
	if c.afterCall != nil {
		defer c.afterCall(name)
	}
	return c.refuse[name]
}

func (c *fakeController) GetSecrets() (*ct.SecretsStatus, error) {
	if c.err != nil {
		return nil, c.err
	}
	if c.silent > 0 {
		c.silent--
		return nil, errors.New("no answer in time")
	}
	st := c.st
	st.Tables = slices.Clone(st.Tables)
	for _, h := range c.hosts {
		if h.store.JobDir() != "" {
			st.Controllers = append(st.Controllers, &ct.SecretsController{Name: "web", MasterKeyIDs: jobKeys(c.t, h.store)})
		}
	}
	if c.old {
		st.Controllers = append(st.Controllers, &ct.SecretsController{Name: "worker"})
	}
	if done := c.st.Tables[0].Progress; done < 1 {
		t := *c.st.Tables[0]
		t.Progress = min(1, done+c.rewrite)
		c.st.Tables[0] = &t
	} else if c.checks > 0 {
		c.checks--
		st.Checking = true
	} else {
		c.st.State = map[string]string{ct.SecretsEnabling: ct.SecretsOn, ct.SecretsRotating: ct.SecretsOn, ct.SecretsDisabling: ct.SecretsOff}[c.st.State]
		if c.st.State == "" {
			c.st.State = st.State
		}
	}
	return &st, nil
}

func (c *fakeController) CountSecrets() (*ct.SecretsStatus, error) {
	st, err := c.GetSecrets()
	if err == nil {
		st.Tables[0] = &ct.SecretsTable{Table: "releases", Count: &ct.SecretsCount{Values: 7}}
	}
	return st, err
}

func (c *fakeController) everyoneHas(keyID string) error {
	for _, h := range c.hosts {
		if !slices.Contains(jobKeys(c.t, h.store), keyID) {
			c.t.Errorf("the controller was asked to use %s before host %s had it", keyID, h.id)
		}
	}
	return nil
}

func (c *fakeController) start(state, keyID string) (*ct.SecretsStatus, error) {
	c.st.State, c.st.MasterKeyID = state, keyID
	c.st.KeySaved = false
	c.dataKeys++
	c.st.DataKeyID = fmt.Sprintf("data%d", c.dataKeys)
	c.st.Tables[0] = &ct.SecretsTable{Table: "releases"}
	return c.answer()
}

func (c *fakeController) answer() (*ct.SecretsStatus, error) {
	if c.lost {
		return nil, errors.New("the answer got lost")
	}
	return &c.st, nil
}

func (c *fakeController) EnableSecrets(keyID string) (*ct.SecretsStatus, error) {
	if err := c.call("enable"); err != nil {
		return nil, err
	}
	c.everyoneHas(keyID)
	return c.start(ct.SecretsEnabling, keyID)
}

func (c *fakeController) DisableSecrets() (*ct.SecretsStatus, error) {
	if err := c.call("disable"); err != nil {
		return nil, err
	}
	return c.start(ct.SecretsDisabling, "")
}

func (c *fakeController) RotateSecrets(keyID string, data bool) (*ct.SecretsStatus, error) {
	if err := c.call(fmt.Sprintf("rotate %v", data)); err != nil {
		return nil, err
	}
	c.everyoneHas(keyID)
	c.everyoneHas(c.st.MasterKeyID)
	if !data {
		c.st.MasterKeyID, c.st.KeySaved = keyID, false
		return c.answer()
	}
	return c.start(ct.SecretsRotating, keyID)
}

func (c *fakeController) SecretsKeySaved(keyID string) (*ct.SecretsStatus, error) {
	if err := c.call("saved"); err != nil {
		return nil, err
	}
	if keyID != c.st.MasterKeyID {
		c.t.Errorf("saved %s, and the key in use is %s", keyID, c.st.MasterKeyID)
	}
	c.st.KeySaved, c.st.SavedKeyID = true, keyID
	return &c.st, nil
}

type fakeCluster struct {
	*Admin
	hosts      []*fakeHost
	controller *fakeController
	out        *bytes.Buffer
}

func newCluster(t *testing.T, n int) *fakeCluster {
	t.Helper()
	c := &fakeCluster{out: &bytes.Buffer{}}
	for i := 0; i < n; i++ {
		h := &fakeHost{id: fmt.Sprintf("node%d", i+1), store: newStore(t)}
		must(t, h.store.Publish())
		c.hosts = append(c.hosts, h)
	}
	c.controller = &fakeController{t: t, hosts: c.hosts, rewrite: 0.4, refuse: map[string]error{}, st: ct.SecretsStatus{State: ct.SecretsOff, Tables: []*ct.SecretsTable{{Table: "releases", Progress: 1}}}}
	c.Admin = &Admin{Store: c.hosts[0].store, HostID: "node1", Controller: c.controller, Out: c.out, Poll: time.Millisecond, Wait: 50 * time.Millisecond}
	c.Hosts = func() ([]Host, error) {
		var all []Host
		for _, h := range c.hosts {
			all = append(all, h)
		}
		return all, nil
	}
	return c
}

func enabledCluster(t *testing.T, n int) (*fakeCluster, string) {
	t.Helper()
	c := newCluster(t, n)
	id, _, err := c.Prepare(true)
	must(t, err)
	must(t, c.Enable(id, true))
	c.controller.calls = nil
	c.out.Reset()
	return c, id
}

// same fails unless every host has these keys, in the file and for its jobs.
func (c *fakeCluster) same(t *testing.T, ids ...string) {
	t.Helper()
	for _, h := range c.hosts {
		if got := load(t, h.store).KeyIDs(); !reflect.DeepEqual(got, ids) || !reflect.DeepEqual(jobKeys(t, h.store), ids) {
			t.Errorf("%s has the keys %v, and its jobs %v, want %v", h.id, got, jobKeys(t, h.store), ids)
		}
	}
}

func wantErr(t *testing.T, err error, text string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), text) {
		t.Errorf("got %v, want %q", err, text)
	}
}

func TestEnable(t *testing.T) {
	c := newCluster(t, 3)
	id, ready, err := c.Prepare(true)
	must(t, err)
	c.same(t, id)
	if len(c.controller.calls) > 0 {
		t.Errorf("it is encrypted before the key is saved: %v", c.controller.calls)
	}
	// Somebody saves the key, and runs the command again.
	again, readyAgain, err := c.Prepare(true)
	if err != nil || again != id {
		t.Fatalf("the second run made another key: %s, %v", again, err)
	}
	// Nobody can have saved a key that the first run made.
	if _, unsaved, err := c.Prepare(false); err != nil || ready || !readyAgain || unsaved {
		t.Errorf("ready: %v, %v in the second run, %v when it is not saved, %v", ready, readyAgain, unsaved, err)
	}
	c.controller.checks = 2
	must(t, c.Enable(id, true))
	if _, on, err := c.Prepare(false); err != nil || !on {
		t.Errorf("in use: %v, %v", on, err)
	}
	if want := []string{"enable", "saved"}; !reflect.DeepEqual(c.controller.calls, want) {
		t.Errorf("calls %v, want %v", c.controller.calls, want)
	}
	if got := c.out.String(); !strings.Contains(got, "enabling: 0% done\nenabling: 40% done\nenabling: 80% done\nenabling: looking at every value once more\n") {
		t.Errorf("the progress is %q", got)
	}
	if c.controller.st.State != ct.SecretsOn {
		t.Errorf("it returned in the state %s", c.controller.st.State)
	}

	// The bootstrap does not wait for somebody who saves the key.
	c = newCluster(t, 1)
	id, _, err = c.Prepare(true)
	must(t, err)
	must(t, c.Enable(id, false))
	if c.controller.st.State != ct.SecretsOn || c.controller.st.KeySaved {
		t.Errorf("after a bootstrap: %+v", c.controller.st)
	}
}

func TestPrepareStops(t *testing.T) {
	c := newCluster(t, 3)
	c.controller.err = ct.ErrNotFound
	_, _, err := c.Prepare(true)
	wantErr(t, err, "older version of Flynn")
	c.controller.err = nil

	// An old host: nobody gets a key.
	c.hosts[2].err = cluster.ErrNotFound
	_, _, err = c.Prepare(true)
	wantErr(t, err, "host node3: it runs an older version of Flynn")
	c.hosts[2].err = nil
	for _, h := range c.hosts {
		if set := load(t, h.store); set != nil {
			t.Errorf("%s got %v", h.id, set)
		}
	}

	// A host that another run has reached already.
	must(t, c.hosts[1].store.Put(NewSet(newKey(t))))
	_, _, err = c.Prepare(true)
	wantErr(t, err, "host node2 has a newer secrets key")
	must(t, os.WriteFile(c.hosts[1].store.path, []byte("x"), 0600))
	_, _, err = c.Prepare(true)
	wantErr(t, err, "host node2 cannot read its secrets key")
	if load(t, c.Store) != nil {
		t.Error("this host has made a second key")
	}

	// A host that does not answer: this one keeps the key for the next run.
	c = newCluster(t, 3)
	c.hosts[1].lost = errors.New("no answer")
	_, _, err = c.Prepare(true)
	wantErr(t, err, "host node2: no answer")
	id := load(t, c.Store).KeyIDs()[0]
	c.hosts[1].lost = nil
	if got, _, err := c.Prepare(true); err != nil || got != id {
		t.Errorf("the next run has the key %s, %v, want %s", got, err, id)
	}
	c.same(t, id)

	// Not on a host of the cluster.
	c = newCluster(t, 2)
	c.HostID = "laptop"
	_, _, err = c.Prepare(true)
	wantErr(t, err, "not a host of the cluster")
}

func TestEnableWaitsForTheControllers(t *testing.T) {
	c := newCluster(t, 2)
	id, _, err := c.Prepare(true)
	must(t, err)
	// A controller that an older flynn-host started has no keys.
	file := filepath.Join(c.hosts[1].store.memoryDir, "keys")
	must(t, os.Remove(file))
	wantErr(t, c.Enable(id, true), "Run flynn-host update")
	if len(c.controller.calls) > 0 {
		t.Errorf("calls %v", c.controller.calls)
	}
	time.AfterFunc(5*time.Millisecond, func() { c.hosts[1].store.Publish() })
	must(t, c.Enable(id, true))
}

func TestRotateWaitsForTheControllers(t *testing.T) {
	c, id := enabledCluster(t, 2)
	c.controller.old = true
	_, err := c.Rotate(false, false)
	wantErr(t, err, "a controller (worker) does not have the secrets key")
	if len(c.controller.calls) > 0 || c.controller.st.MasterKeyID != id {
		t.Errorf("calls %v", c.controller.calls)
	}
	// The secrets have the old key still, so that is the one to save.
	if got, _, err := c.Prepare(true); err != nil || got != id {
		t.Errorf("the key in use is %s, %v, want %s", got, err, id)
	}
}

// The wait is for a controller that does nothing, and not for a big database.
func TestALongProgress(t *testing.T) {
	c := newCluster(t, 1)
	c.controller.st.State = ct.SecretsEnabling
	c.controller.st.Tables[0].Progress = 0
	c.controller.rewrite = 0.004 // less than one percent each time
	must(t, c.waitFor(ct.SecretsOn))
	if n := strings.Count(c.out.String(), "\n"); n < 90 || n > 101 {
		t.Errorf("%d lines for 101 percents", n)
	}
	// The last look at every value has no progress to show.
	c.controller.st.State = ct.SecretsEnabling
	c.controller.checks = 200
	must(t, c.waitFor(ct.SecretsOn))
}

// A controller that is busy, or that is started again, does not answer for a while.
func TestAnswersThatDoNotCome(t *testing.T) {
	c := newCluster(t, 2)
	id, _, err := c.Prepare(true)
	must(t, err)
	c.controller.silent = 3
	must(t, c.controllersHave(id))
	must(t, c.Enable(id, true))
	c.controller.st.State, c.controller.silent = ct.SecretsEnabling, 3
	must(t, c.waitFor(ct.SecretsOn))

	// The change was made, and its answer got lost.
	c.controller.lost = true
	next, err := c.Rotate(false, false)
	must(t, err)
	c.same(t, next)
	_, err = c.KeySaved("")
	must(t, err)
	next, err = c.Rotate(true, false)
	must(t, err)
	must(t, c.Disable())
	must(t, c.Enable(next, true))
	if c.controller.st.State != ct.SecretsOn || c.controller.st.MasterKeyID != next {
		t.Errorf("%+v", c.controller.st)
	}
	// The change was not made.
	c.controller.lost = false
	for _, call := range []string{"enable", "disable", "rotate false", "rotate true"} {
		c.controller.refuse[call] = errors.New("the controller is busy")
	}
	_, err = c.Rotate(false, false)
	wantErr(t, err, "the controller is busy")
	// Now the controller has the first key of the hosts, but no new data key.
	c.controller.st.MasterKeyID = load(t, c.Store).KeyIDs()[0]
	_, err = c.Rotate(true, false)
	wantErr(t, err, "the controller is busy")
	c.controller.st.MasterKeyID = next
	wantErr(t, c.Disable(), "the controller is busy")
	c.controller.st.MasterKeyID = ""
	wantErr(t, c.Enable(next, true), "the controller is busy")

	// It never comes, and an older controller cannot learn it.
	c.controller.silent = 1 << 30
	wantErr(t, c.controllersHave(next), "no answer in time")
	c.controller.silent = 0
	c.Wait = time.Hour
	c.controller.err = ct.ErrNotFound
	wantErr(t, c.waitFor(ct.SecretsOn), "older version of Flynn")
}

func TestAProgressThatStops(t *testing.T) {
	c := newCluster(t, 1)
	id, _, err := c.Prepare(true)
	must(t, err)
	c.controller.rewrite = 0
	wantErr(t, c.Enable(id, true), "0% is done")
	c.controller.afterCall = func(string) {}
	c.controller.st.Tables[0] = &ct.SecretsTable{Table: "sinks", Failed: 1, Error: "cannot decrypt"}
	wantErr(t, c.waitFor(ct.SecretsOn), "1 values of the table sinks could not be read")
}

func TestDisableKeepsTheKey(t *testing.T) {
	c, id := enabledCluster(t, 2)
	must(t, c.Disable())
	if c.controller.st.State != ct.SecretsOff {
		t.Errorf("it returned in the state %s", c.controller.st.State)
	}
	c.same(t, id)
	// The same key again: it is saved, and older backups need it.
	if again, _, err := c.Prepare(true); err != nil || again != id {
		t.Errorf("enabled again with the key %s, %v", again, err)
	}
}

func TestRotate(t *testing.T) {
	for _, data := range []bool{false, true} {
		c, old := enabledCluster(t, 3)
		id, err := c.Rotate(data, false)
		must(t, err)
		if id == old || c.controller.st.MasterKeyID != id || c.controller.st.State != ct.SecretsOn {
			t.Errorf("rotated from %s to %s, %+v", old, id, c.controller.st)
		}
		c.same(t, id)
		if want := []string{fmt.Sprintf("rotate %v", data)}; !reflect.DeepEqual(c.controller.calls, want) {
			t.Errorf("calls %v, want %v", c.controller.calls, want)
		}
		if c.controller.st.KeySaved {
			t.Error("the new key counts as saved")
		}
	}
}

func TestRotateNeedsASavedKey(t *testing.T) {
	c, id := enabledCluster(t, 2)
	c.controller.st.KeySaved, c.controller.st.SavedKeyID = false, ""
	_, err := c.Rotate(false, false)
	wantErr(t, err, "deletes the secrets key "+id+" from the hosts, and nobody has confirmed")
	wantErr(t, err, "flynn-host secrets:rotate --key-saved ")
	_, err = c.Rotate(true, false)
	wantErr(t, err, "flynn-host secrets:rotate --data --key-saved ")
	if len(c.controller.calls) > 0 {
		t.Errorf("calls %v", c.controller.calls)
	}
	c.same(t, id)

	// With a yes. A run after a stop knows of it.
	c.hosts[1].lost = errors.New("no answer")
	_, err = c.Rotate(false, true)
	wantErr(t, err, "host node2: no answer")
	c.hosts[1].lost = nil
	next, err := c.Rotate(false, false)
	must(t, err)
	c.same(t, next)
	if want := []string{"saved", "rotate false"}; !reflect.DeepEqual(c.controller.calls, want) {
		t.Errorf("calls %v, want %v", c.controller.calls, want)
	}
	// The yes was for the old key.
	if c.controller.st.KeySaved || c.controller.st.SavedKeyID != id {
		t.Errorf("%+v", c.controller.st)
	}
	c.controller.refuse["saved"] = errors.New("no")
	_, err = c.Rotate(false, true)
	wantErr(t, err, "no")
	c.same(t, next)

	c = newCluster(t, 2)
	_, err = c.Rotate(false, true)
	wantErr(t, err, "not encrypted")
}

// After a restore of an older backup the hosts have the key of the backup, and after it the
// newer one that they had. That looks like the end of a rotation, and is none.
func TestRotateAfterARestore(t *testing.T) {
	for _, data := range []bool{false, true} {
		c, id := enabledCluster(t, 2)
		newer := newKey(t)
		restored, err := ForBackup(id, load(t, c.Store), load(t, c.Store).Next(newer))
		must(t, err)
		for _, h := range c.hosts {
			must(t, h.store.Put(restored))
		}
		_, err = c.Rotate(data, false)
		wantErr(t, err, "deletes the secrets key "+newer.ID()+" from the hosts")
		c.same(t, id, newer.ID())
		if len(c.controller.calls) > 0 {
			t.Errorf("calls %v", c.controller.calls)
		}

		next, err := c.Rotate(data, true)
		must(t, err)
		if next == id || next == newer.ID() || c.controller.st.MasterKeyID != next {
			t.Errorf("rotated from %s to %s", id, next)
		}
		c.same(t, next)
		if want := []string{fmt.Sprintf("rotate %v", data)}; !reflect.DeepEqual(c.controller.calls, want) {
			t.Errorf("calls %v, want %v", c.controller.calls, want)
		}
	}
}

// The controller has the new key already, and the hosts the old one too.
func TestRotateAtTheEnd(t *testing.T) {
	for _, c := range []struct {
		name  string
		data  bool
		state string
		calls []string
	}{
		{"the key", false, ct.SecretsOn, nil},
		{"the values too", true, ct.SecretsOn, []string{"rotate true"}},
		{"the values, which the first run has begun", true, ct.SecretsRotating, nil},
		{"before the end, while the values are rewritten for an earlier rotation", true, "earlier", []string{"rotate true"}},
	} {
		f, old := enabledCluster(t, 2)
		set := load(t, f.Store)
		next := set.Next(newKey(t), set.Keys[0])
		for _, h := range f.hosts {
			must(t, h.store.Put(next))
		}
		st := &f.controller.st
		if c.state == "earlier" {
			st.State = ct.SecretsRotating
		} else {
			st.State, st.MasterKeyID, st.KeySaved = c.state, next.KeyIDs()[0], false
		}
		if st.State == ct.SecretsRotating {
			st.Tables[0] = &ct.SecretsTable{Table: "releases"}
		}
		id, err := f.Rotate(c.data, false)
		must(t, err)
		if id == old || id != next.KeyIDs()[0] || st.State != ct.SecretsOn || !reflect.DeepEqual(f.controller.calls, c.calls) {
			t.Errorf("%s: %s, state %s, calls %v", c.name, id, st.State, f.controller.calls)
		}
		f.same(t, id)
	}
}

// A stop at each call to a host or to the controller, and then a second run.
func TestRotateGoesOnAfterAStop(t *testing.T) {
	for stop := 0; ; stop++ {
		c, old := enabledCluster(t, 3)
		n, stopped := 0, false
		step := func() error {
			if n++; n-1 == stop {
				stopped = true
				return errors.New("stopped here")
			}
			return nil
		}
		c.Hosts = func() ([]Host, error) {
			var all []Host
			for _, h := range c.hosts {
				all = append(all, &stoppingHost{h, step})
			}
			return all, nil
		}
		c.Controller = &stoppingController{c.controller, step}
		_, err := c.Rotate(false, false)
		if !stopped {
			must(t, err)
			if stop != 8 {
				t.Fatalf("%d steps, want 8", stop)
			}
			return
		}
		// Whatever was reached, the controller and all hosts can go on.
		for _, h := range c.hosts {
			if !slices.Contains(jobKeys(t, h.store), c.controller.st.MasterKeyID) {
				t.Errorf("stop %d: %s has no key for the controller", stop, h.id)
			}
		}
		if stop == 4 {
			// The controller made the change, and only its answer was lost: nothing stops.
			must(t, err)
			c.same(t, c.controller.st.MasterKeyID)
			continue
		}
		if err == nil {
			// The key is changed, and only the old one was left on a host.
			if !strings.Contains(c.out.String(), "Some hosts have the old one too") || !strings.Contains(c.out.String(), "stopped here") {
				t.Errorf("stop %d: no error, and %q", stop, c.out)
			}
			s := &Syncer{Store: c.Store, Log: log15.New(), Hosts: c.Hosts}
			s.Log.SetHandler(log15.DiscardHandler())
			s.Sync()
			c.same(t, c.controller.st.MasterKeyID)
			continue
		}
		id, err := c.Rotate(false, false)
		if err != nil {
			t.Errorf("stop %d: the second run: %v", stop, err)
			continue
		}
		if id == old || c.controller.st.MasterKeyID != id {
			t.Errorf("stop %d: the key is %s, and the controller uses %s", stop, id, c.controller.st.MasterKeyID)
		}
		c.same(t, id)
	}
}

type stoppingHost struct {
	*fakeHost
	step func() error
}

func (h *stoppingHost) PutSecretsKey(in *host.SecretsKeyFile) (*host.SecretsKeyInfo, error) {
	if err := h.step(); err != nil {
		return nil, err
	}
	return h.fakeHost.PutSecretsKey(in)
}

type stoppingController struct {
	*fakeController
	step func() error
}

func (c *stoppingController) RotateSecrets(keyID string, data bool) (*ct.SecretsStatus, error) {
	if err := c.step(); err != nil { // it did not come through
		return nil, err
	}
	st, _ := c.fakeController.RotateSecrets(keyID, data)
	if err := c.step(); err != nil { // the answer was lost
		return nil, err
	}
	return st, nil
}

func TestRotateFromAHostThatIsBehind(t *testing.T) {
	c, _ := enabledCluster(t, 2)
	behind := newStore(t)
	must(t, behind.Put(load(t, c.Store)))
	id, err := c.Rotate(false, false)
	must(t, err)
	c.Store = behind
	_, err = c.Rotate(false, false)
	wantErr(t, err, "this host does not have the secrets key "+id)
	_, _, err = c.Prepare(true)
	wantErr(t, err, "this host does not have it")
	c.Store = newStore(t)
	_, err = c.Rotate(false, false)
	wantErr(t, err, "this host does not have the secrets key "+id)

	// Another rotation has reached the other host, and not the controller.
	c, _ = enabledCluster(t, 2)
	set := load(t, c.Store)
	must(t, c.hosts[1].store.Put(set.Next(newKey(t), set.Keys[0])))
	_, err = c.Rotate(false, false)
	wantErr(t, err, "host node2 has a newer secrets key")
	_, _, err = c.Prepare(true)
	wantErr(t, err, "host node2 has a newer secrets key")
	if !load(t, c.Store).equal(set) {
		t.Error("this host has made another key")
	}
}

func TestKeySaved(t *testing.T) {
	c, id := enabledCluster(t, 1)
	c.controller.st.KeySaved = false
	file := filepath.Join(t.TempDir(), "saved")
	must(t, os.WriteFile(file, NewSet(newKey(t)).Encode(), 0600))
	_, err := c.KeySaved(file)
	wantErr(t, err, "the cluster uses "+id)
	must(t, os.WriteFile(file, []byte("x"), 0600))
	_, err = c.KeySaved(file)
	wantErr(t, err, file)
	if c.controller.st.KeySaved {
		t.Error("a wrong copy counts as saved")
	}
	must(t, os.WriteFile(file, load(t, c.Store).Encode(), 0600))
	for _, f := range []string{file, ""} {
		c.controller.st.KeySaved = false
		if got, err := c.KeySaved(f); err != nil || got != id || !c.controller.st.KeySaved {
			t.Errorf("%q: %s, %v", f, got, err)
		}
	}
	_, err = newCluster(t, 1).KeySaved("")
	wantErr(t, err, "not encrypted")
}

func TestStatus(t *testing.T) {
	c, id := enabledCluster(t, 3)
	c.hosts[1].err = cluster.ErrNotFound
	must(t, os.WriteFile(c.hosts[2].store.path, []byte("x"), 0600))
	st, hosts, err := c.Status(false)
	must(t, err)
	if counted, _, err := c.Status(true); err != nil || st.Tables[0].Count != nil || counted.Tables[0].Count == nil {
		t.Errorf("the values are counted: %+v and %+v, %v", st.Tables[0], counted.Tables[0], err)
	}
	if st.MasterKeyID != id || len(hosts) != 3 || hosts[0].ID != "node1" || !reflect.DeepEqual(hosts[0].KeyIDs, []string{id}) || hosts[0].Error != "" {
		t.Errorf("%+v, %+v", st, hosts)
	}
	if !strings.Contains(hosts[1].Error, "older version") || !strings.Contains(hosts[2].Error, "line 1") {
		t.Errorf("%+v, %+v", hosts[1], hosts[2])
	}
}

func TestForBackup(t *testing.T) {
	a, b, x := newKey(t), newKey(t), newKey(t)
	set := func(cluster string, generation int64, keys ...*secretbox.MasterKey) *Set {
		return &Set{Cluster: cluster, Generation: generation, Keys: keys}
	}
	onlyKey := set("", 0, a) // somebody saved the line with the key
	for _, c := range []struct {
		name         string
		needed       string
		given, local *Set
		want         *Set // Cluster "" is any new one
	}{
		{"the saved file on new hosts", a.ID(), set("c", 3, a), nil, set("c", 3, a)},
		{"the hosts have it still", a.ID(), nil, set("c", 3, a), set("c", 3, a)},
		{"both", a.ID(), set("c", 1, a), set("c", 3, a), set("c", 3, a)},
		{"only the line with the key", a.ID(), onlyKey, nil, set("", 1, a)},
		{"the same, and the hosts have it", a.ID(), onlyKey, set("c", 3, a), set("c", 3, a)},
		{"an old backup, and the hosts have a newer key", a.ID(), set("c", 1, a), set("c", 3, b), set("c", 4, a, b)},
		{"saved while it was rotated", a.ID(), set("c", 2, b, a), nil, set("c", 3, a)},
		{"the hosts stopped in a rotation", a.ID(), nil, set("c", 2, b, a), set("c", 3, a, b)},
		{"a clear backup on new hosts", "", nil, nil, set("", 1, nil)},
		{"a clear backup and a file", "", set("c", 3, a), nil, set("c", 3, a)},
		{"a clear backup, and the hosts have a key", "", nil, set("c", 3, a), set("c", 3, a)},
	} {
		got, err := ForBackup(c.needed, c.given, c.local)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.want.Cluster == "" {
			if got.Cluster == "" || got.Generation != 1 || len(got.Keys) != 1 || c.want.Keys[0] != nil && !got.Has(c.want.KeyIDs()[0]) {
				t.Errorf("%s: %v", c.name, got)
			}
		} else if !got.equal(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		name         string
		needed       string
		given, local *Set
		want         string
	}{
		{"no key", a.ID(), nil, nil, "the backup needs the secrets key " + a.ID()},
		{"another key", a.ID(), set("x", 1, x), nil, "the key file has only " + x.ID()},
		{"the hosts have another key", a.ID(), nil, set("c", 3, b), "--secrets-key-file"},
		{"the hosts are of another cluster", a.ID(), set("c", 3, a), set("x", 1, x), "another cluster"},
	} {
		if got, err := ForBackup(c.needed, c.given, c.local); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, %v, want %q", c.name, got, err, c.want)
		}
	}
}

func TestSync(t *testing.T) {
	c, id := enabledCluster(t, 3)
	joined := &fakeHost{id: "node4", store: newStore(t)}
	s := &Syncer{Store: c.Store, Log: log15.New()}
	s.Log.SetHandler(log15.DiscardHandler())
	others := append(c.hosts[1:], joined)
	s.Hosts = func() (all []Host, err error) {
		for _, h := range others {
			all = append(all, h)
		}
		return all, nil
	}
	puts := func() (n int) {
		for _, h := range others {
			n += h.puts
		}
		return n
	}
	before := puts()
	s.Sync()
	if got := load(t, joined.store); got == nil || !got.Has(id) {
		t.Fatalf("the new host has %v", got)
	}
	s.Sync()
	if puts() != before+1 || joined.gets != 1 {
		t.Errorf("it sent the key %d times, and asked %d times, want once", puts()-before, joined.gets)
	}

	// A host that was down while the key was rotated.
	c.hosts[2].err = errors.New("down")
	set := load(t, c.Store)
	next := set.Next(newKey(t))
	next = next.Next(next.Keys...)
	must(t, c.Store.Put(next))
	s.Sync()
	if load(t, c.hosts[2].store).equal(next) || !load(t, joined.store).equal(next) {
		t.Error("only the hosts that are up can have the new set")
	}
	c.hosts[2].err = nil
	s.Sync()
	if !load(t, c.hosts[2].store).equal(next) {
		t.Error("the host that was down did not get the new set")
	}

	// A host of another cluster, one with a broken file, and one that is ahead keep theirs.
	stranger := NewSet(newKey(t))
	other := &fakeHost{id: "node5", store: newStore(t)}
	must(t, other.store.Put(stranger))
	broken := &fakeHost{id: "node6", store: newStore(t)}
	must(t, os.Mkdir(filepath.Dir(broken.store.path), 0700))
	must(t, os.WriteFile(broken.store.path, []byte("x"), 0600))
	ahead := &fakeHost{id: "node7", store: newStore(t)}
	newest := next.Next(newKey(t))
	must(t, ahead.store.Put(newest))
	others = []*fakeHost{other, broken, ahead}
	other.puts, broken.puts, ahead.puts = 0, 0, 0
	var logged []string
	s.Log.SetHandler(log15.FuncHandler(func(r *log15.Record) error {
		logged = append(logged, fmt.Sprint(r.Msg, r.Ctx))
		return nil
	}))
	s.Sync()
	s.Sync()
	if puts() != 0 {
		t.Errorf("%d sets were sent", puts())
	}
	if len(logged) != 2 || !strings.Contains(logged[0], "another cluster") || !strings.Contains(logged[1], "line 1") {
		t.Errorf("want one line for each host with a problem, got %q", logged)
	}

	// The host list and the own file are problems that the log has once, too.
	logged = nil
	good := s.Hosts
	s.Hosts = func() ([]Host, error) { return nil, errors.New("no discoverd") }
	s.Sync()
	s.Sync()
	s.Hosts, s.Store = good, broken.store
	s.Sync()
	if len(logged) != 2 || !strings.Contains(logged[0], "no discoverd") || !strings.Contains(logged[1], "this one") {
		t.Errorf("logged %q", logged)
	}

	// And a host without a key sends nothing.
	s.Store = newStore(t)
	others = []*fakeHost{{id: "node8", store: newStore(t)}}
	s.Sync()
	if others[0].puts != 0 {
		t.Error("a host without a key sent one")
	}

	// A host that was away and came back without its file is asked again.
	s.Store = c.Store
	back := &fakeHost{id: "node9", store: newStore(t)}
	others = []*fakeHost{back}
	s.Sync()
	others = nil
	s.Sync()
	back.store = newStore(t)
	others = []*fakeHost{back}
	s.Sync()
	if load(t, back.store) == nil {
		t.Error("a host that was installed again did not get the key")
	}
}

func TestNoTextHasAKey(t *testing.T) {
	c, _ := enabledCluster(t, 2)
	id, err := c.Rotate(true, false)
	must(t, err)
	text := c.out.String() + SaveText(id, KeySavedCommand)
	for _, k := range load(t, c.Store).Keys {
		enc := k.Encode()
		if strings.Contains(text, enc[strings.LastIndex(enc, ":")+1:]) {
			t.Error("the output has the key")
		}
	}
	if !strings.Contains(text, id) {
		t.Error("the output does not name the key")
	}
}

// The values cannot be compressed after it, so the tables grow: somebody has to look for the
// room before it starts.
func TestEnableSaysHowMuchTheTablesHold(t *testing.T) {
	c := newCluster(t, 1)
	c.controller.st.Tables = []*ct.SecretsTable{{Table: "releases", Bytes: 1 << 20, Progress: 1}, {Table: "events", Bytes: 9 << 20, Progress: 1}}
	for _, saved := range []bool{false, true} {
		c.out.Reset()
		id, _, err := c.Prepare(saved)
		must(t, err)
		for _, want := range []string{"hold 10 MiB, and events has 9 MiB of that", "about three times as large, 30 MiB", "flynn-host event-retention"} {
			if !strings.Contains(c.out.String(), want) {
				t.Errorf("it says %q, want %q", c.out, want)
			}
		}
		if len(c.controller.calls) > 0 {
			t.Errorf("calls %v before the text", c.controller.calls)
		}
		if saved {
			must(t, c.Enable(id, true))
		}
	}
	c.out.Reset()
	_, _, err := c.Prepare(true)
	must(t, err)
	if c.out.Len() > 0 {
		t.Errorf("it says %q while everything is encrypted", c.out)
	}
}
