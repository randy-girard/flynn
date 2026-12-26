//go:build !race

package pluginkit

import (
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// The meta stays when every API process is gone, and Save works with the index
// checks of the real discoverd.
func TestSightingsWithDiscoverd(t *testing.T) {
	client := realDiscoverd(t)
	hb, err := client.AddServiceAndRegister("db-failover", "10.1.0.1:3000")
	if err != nil {
		t.Fatal(err)
	}
	s := &Sightings{Store: client.Service("db-failover")}
	for i, at := range []time.Time{noon, noon.Add(sightingEvery)} {
		s.Record("db", NewSighting([]string{"100", "105"}[i], at, []*ct.Job{upJob("a")}))
		if err := s.Save(at); err != nil {
			t.Fatal(err)
		}
	}
	if err := hb.Close(); err != nil {
		t.Fatal(err)
	}
	if insts, err := client.Service("db-failover").Instances(); !httphelper.IsObjectNotFoundError(err) {
		t.Fatalf("instances %v: %v", insts, err)
	}
	hb, err = client.AddServiceAndRegister("db-failover", "10.1.0.2:3000")
	if err != nil {
		t.Fatal(err)
	}
	defer hb.Close()
	stop := noon.Add(sightingEvery + 3*time.Second)
	if got := position(t, &Sightings{Store: client.Service("db-failover")}, "db", stop, endedJob("a", stop)); got != "105" {
		t.Errorf("after all processes were gone: %q", got)
	}
}
