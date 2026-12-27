package simulator

import (
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/sirenia/state"
)

// CORE-38-F3: the simulator sent its events with its lock held. A peer that asks for the
// cluster state before it takes the event (Reconfigure does) then waited for ever.
func TestAPeerCanAskForTheStateDuringAnEvent(t *testing.T) {
	inst := func(name string) *discoverd.Instance {
		return &discoverd.Instance{ID: name, Addr: name, Meta: map[string]string{simIdKey: name}}
	}
	for name, change := range map[string]func(*discoverdSimulator){
		"PeerJoined":      func(d *discoverdSimulator) { d.PeerJoined(inst("node3")) },
		"PeerReplaced":    func(d *discoverdSimulator) { d.PeerReplaced("node2", inst("node2b")) },
		"PeerRemoved":     func(d *discoverdSimulator) { d.PeerRemoved("node2") },
		"SetClusterState": func(d *discoverdSimulator) { d.SetClusterState(&state.DiscoverdState{State: &state.State{}}, false) },
	} {
		t.Run(name, func(t *testing.T) {
			log := log15.New()
			log.SetHandler(log15.DiscardHandler())
			d := newDiscoverdSimulator(log, make(chan struct{}))
			d.PeerJoined(inst("node1"))
			d.PeerJoined(inst("node2"))
			c := d.NewClient(inst("node1"))
			c.init = true

			changed := make(chan struct{})
			go func() { change(d); close(changed) }()
			time.Sleep(50 * time.Millisecond) // it waits for the peer to take the event
			asked := make(chan struct{})
			go func() { d.ClusterState(); d.Peers(); close(asked) }()
			select {
			case <-asked:
			case <-time.After(2 * time.Second):
				t.Fatal("the peer waits for the simulator, which waits for the peer")
			}
			<-c.Events()
			select {
			case <-changed:
			case <-time.After(2 * time.Second):
				t.Fatal("the change does not end")
			}
		})
	}
}
