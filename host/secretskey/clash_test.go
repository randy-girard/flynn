package secretskey

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
)

// on is the command on another host.
func (c *fakeCluster) on(i int) *Admin {
	a := *c.Admin
	a.Store, a.HostID = c.hosts[i].store, c.hosts[i].id
	return &a
}

// Two admins turn the encryption on at the same time, on two hosts. Both runs stop, and the
// next one on any host goes through.
func TestTwoFirstRuns(t *testing.T) {
	for i := 0; i < 3; i++ {
		c := newCluster(t, 3)
		one, err := c.on(0).OwnSet()
		must(t, err)
		two, err := c.on(1).OwnSet()
		must(t, err)
		must(t, c.hosts[1].store.Put(two)) // both are at the same point
		wantErr(t, c.on(0).Send(one), "host node2: this host has the secrets key "+two.KeyIDs()[0]+" of another cluster")
		wantErr(t, c.on(1).Send(two), "host node1: this host has the secrets key "+one.KeyIDs()[0]+" of another cluster")

		a := c.on(i)
		own := load(t, a.Store)
		id, ready, err := a.Prepare(true)
		must(t, err)
		if id != own.KeyIDs()[0] || ready {
			t.Errorf("the run on host %d has the key %s, ready %v: which key was saved?", i, id, ready)
		}
		c.same(t, id)
		// The key of the others is not lost: who knows what it opens.
		lost := map[string]string{one.KeyIDs()[0]: two.KeyIDs()[0], two.KeyIDs()[0]: one.KeyIDs()[0]}[id]
		n := 0
		for _, h := range c.hosts {
			old, err := ReadFile(h.store.path + ".old-" + lost)
			if err == nil && old.Has(lost) {
				n++
			} else if !os.IsNotExist(err) {
				t.Error(old, err)
			}
		}
		if n == 0 || !strings.Contains(c.out.String(), DefaultPath+".old-"+lost) {
			t.Errorf("%d hosts keep the key %s, and the output is %q", n, lost, c.out)
		}
		again, ready, err := a.Prepare(true)
		if err != nil || again != id || !ready {
			t.Errorf("the next run has the key %s, ready %v, %v", again, ready, err)
		}
		must(t, a.Enable(id, true))
	}
}

// The key that the database needs counts, and not the host of the command.
func TestTheDatabaseSaysWhichKeyCounts(t *testing.T) {
	c := newCluster(t, 2)
	one, two := NewSet(newKey(t)), NewSet(newKey(t))
	must(t, c.hosts[0].store.Put(one))
	must(t, c.hosts[1].store.Put(two))
	c.controller.st.State, c.controller.st.MasterKeyID = ct.SecretsOn, two.KeyIDs()[0]
	_, _, err := c.on(0).Prepare(true)
	wantErr(t, err, "this host does not have it")
	_, err = c.on(0).Rotate(false, true)
	wantErr(t, err, "this host does not have the secrets key")

	// No new value is encrypted, and older ones are still.
	c.controller.st.State, c.controller.st.MasterKeyID = ct.SecretsDisabling, ""
	c.controller.st.KnownKeyIDs = two.KeyIDs()
	c.controller.rewrite = 0
	_, _, err = c.on(0).Prepare(true)
	wantErr(t, err, "run the command on host node2")
	if !load(t, c.hosts[0].store).equal(one) || !load(t, c.hosts[1].store).equal(two) {
		t.Error("a host has other keys now")
	}
	id, _, err := c.on(1).Prepare(true)
	must(t, err)
	c.same(t, id)
	if id != two.KeyIDs()[0] {
		t.Error("the key that the values need is gone")
	}

	// A data key that no value needs is no reason: its secrets key can be gone everywhere else.
	c, id = enabledCluster(t, 2)
	must(t, os.Remove(c.hosts[1].store.path))
	must(t, c.hosts[1].store.Put(one))
	c.controller.st.KnownKeyIDs = []string{id, one.KeyIDs()[0]}
	got, _, err := c.Prepare(true)
	must(t, err)
	c.same(t, got)

	// A host that is a step behind is no clash, also when the values need its key.
	must(t, c.Disable())
	c.controller.st.KnownKeyIDs = []string{id}
	set := load(t, c.Store)
	set = set.Next(set.Keys...)
	must(t, c.Store.Put(set))
	_, _, err = c.Prepare(true)
	must(t, err)
	if !load(t, c.hosts[1].store).equal(set) {
		t.Errorf("the other host has %v, want %v", load(t, c.hosts[1].store), set)
	}
}

// Two rotations at the same time: each host has the new key that came first.
func TestTwoRotations(t *testing.T) {
	for i := 0; i < 3; i++ {
		for _, data := range []bool{false, true} {
			c, old := enabledCluster(t, 3)
			set := load(t, c.Store)
			one, two := set.Next(newKey(t), set.Keys[0]), set.Next(newKey(t), set.Keys[0])
			must(t, c.hosts[0].store.Put(one))
			wantErr(t, c.on(1).Send(two), "other secrets keys, which are as new or newer")
			a := c.on(i)
			want := load(t, a.Store).KeyIDs()[0]

			// Another command does not stop at it, and changes no key in use.
			id, ready, err := a.Prepare(false)
			if err != nil || id != old || !ready {
				t.Errorf("enable: %s, %v, %v", id, ready, err)
			}
			if got := load(t, c.hosts[(i+1)%3].store).KeyIDs(); !reflect.DeepEqual(got, []string{want, old}) {
				t.Errorf("another host has %v", got)
			}

			// And the rotation goes on.
			id, err = a.Rotate(data, false)
			must(t, err)
			if id != want || c.controller.st.MasterKeyID != id || c.controller.st.State != ct.SecretsOn {
				t.Errorf("rotated to %s, want %s, %+v", id, want, c.controller.st)
			}
			c.same(t, id)
		}
	}
}

func mustFail(_ string, err error) error { return err }

// A rotation that was stopped at its end, or before it, and a host that brought a key along.
func TestRotateWithAHostOfAnotherCluster(t *testing.T) {
	for _, inUse := range []int{0, 1} {
		c, _ := enabledCluster(t, 3)
		set := load(t, c.Store)
		next := set.Next(newKey(t), set.Keys[0])
		must(t, c.hosts[0].store.Put(next))
		must(t, c.hosts[1].store.Put(next))
		stranger := newStore(t)
		must(t, stranger.Publish())
		must(t, stranger.Put(NewSet(newKey(t))))
		stranger.path, c.hosts[2].store.path = c.hosts[2].store.path, stranger.path
		must(t, c.hosts[2].store.Publish())
		c.controller.st.MasterKeyID = next.KeyIDs()[inUse]
		id, err := c.Rotate(false, false)
		must(t, err)
		if id != next.KeyIDs()[0] {
			t.Errorf("rotated to %s", id)
		}
		c.same(t, id)
	}
	// It is no newer key of this cluster, and it does not stop a new rotation.
	c, _ := enabledCluster(t, 2)
	other := NewSet(newKey(t))
	other.Generation = 9
	must(t, os.Remove(c.hosts[1].store.path))
	must(t, c.hosts[1].store.Put(other))
	id, err := c.Rotate(false, false)
	must(t, err)
	c.same(t, id)
}

// Two runs that both end a clash. None of them goes on when a host has other keys at the end.
func TestTwoRunsEndAClash(t *testing.T) {
	c := newCluster(t, 2)
	one, two := NewSet(newKey(t)), NewSet(newKey(t))
	must(t, c.hosts[0].store.Put(one))
	must(t, c.hosts[1].store.Put(two))
	// The other run read the keys before, and is as far as this one now.
	c.hosts[1].afterPut = func() { must(t, c.hosts[0].store.Put(two, one.KeyIDs()...)) }
	_, _, err := c.Prepare(true)
	wantErr(t, err, "host node1 has other secrets keys now")
	c.hosts[1].afterPut = nil
	id, _, err := c.on(1).Prepare(true)
	must(t, err)
	c.same(t, id)

	// The other run was first, between two looks of this one.
	own, three := load(t, c.Store), NewSet(newKey(t))
	c.hosts[0].beforeGet = func() {
		c.hosts[0].beforeGet = nil
		must(t, c.hosts[0].store.Put(three, own.KeyIDs()...))
	}
	_, _, err = c.Prepare(true)
	wantErr(t, err, "host node1 has other secrets keys now")
	if !load(t, c.Store).equal(three) {
		t.Error("this run has taken the key of the other one away")
	}

	// A host that joined and has no key yet, and one that is a step behind, get it later.
	c, _ = enabledCluster(t, 2)
	set := load(t, c.Store)
	must(t, os.Remove(c.hosts[1].store.path))
	must(t, c.agree(set))
	must(t, c.hosts[1].store.Put(set))
	must(t, c.agree(set.Next(set.Keys...)))
	must(t, c.hosts[1].store.Put(set.Next(newKey(t))))
	wantErr(t, c.agree(set.Next(set.Keys...)), "host node2 has other secrets keys now")
	c.hosts[1].err = errors.New("down")
	wantErr(t, c.agree(set), "host node2: down")
}

func TestPutInstead(t *testing.T) {
	s := newStore(t)
	mine, other := NewSet(newKey(t)), NewSet(newKey(t))
	mine = mine.Next(newKey(t), mine.Keys[0])
	must(t, s.Put(mine))
	var conflict *ConflictError
	for _, replace := range [][]string{nil, other.KeyIDs(), mine.KeyIDs()[:1], {mine.KeyIDs()[1], mine.KeyIDs()[0]}} {
		if err := s.Put(other, replace...); !errors.As(err, &conflict) || !load(t, s).equal(mine) {
			t.Errorf("instead of %v: %v", replace, err)
		}
	}
	must(t, s.Put(other, mine.KeyIDs()...))
	if !load(t, s).equal(other) || !reflect.DeepEqual(jobKeys(t, s), other.KeyIDs()) {
		t.Errorf("the host has %v, and its jobs %v", load(t, s), jobKeys(t, s))
	}
	kept := s.path + ".old-" + strings.Join(mine.KeyIDs(), "-")
	if old, err := ReadFile(kept); err != nil || !old.equal(mine) {
		t.Errorf("kept %v, %v", old, err)
	}
	if fi, err := os.Stat(kept); err != nil || fi.Mode() != 0600 {
		t.Errorf("%v, %v", fi, err)
	}
	// Without a copy nothing is replaced.
	must(t, os.Mkdir(s.path+".old-"+other.KeyIDs()[0], 0700))
	if err := s.Put(mine, other.KeyIDs()...); err == nil || !load(t, s).equal(other) {
		t.Errorf("the only copy of a key was replaced: %v", err)
	}
}

// Two hosts with other keys of the same age: nobody can say which are right without a look
// into the database, so it is in the log until somebody runs the command again.
func TestSyncFindsAClash(t *testing.T) {
	c, _ := enabledCluster(t, 2)
	set := load(t, c.Store)
	must(t, c.hosts[0].store.Put(set.Next(newKey(t), set.Keys[0])))
	must(t, c.hosts[1].store.Put(set.Next(newKey(t), set.Keys[0])))
	var logged []string
	s := &Syncer{Store: c.Store, Log: log15.New(), Hosts: func() ([]Host, error) { return []Host{c.hosts[1]}, nil }}
	s.Log.SetHandler(log15.FuncHandler(func(r *log15.Record) error {
		logged = append(logged, fmt.Sprint(r.Msg, r.Ctx))
		return nil
	}))
	puts := c.hosts[1].puts
	s.Sync()
	s.Sync()
	if len(logged) != 1 || !strings.Contains(logged[0], "secrets:rotate") || c.hosts[1].puts != puts {
		t.Errorf("logged %q", logged)
	}
	must(t, mustFail(c.Rotate(false, false)))
	logged = nil
	s.Sync()
	if len(logged) > 0 || !slices.Equal(load(t, c.hosts[1].store).KeyIDs(), load(t, c.Store).KeyIDs()) {
		t.Errorf("logged %q", logged)
	}
}
