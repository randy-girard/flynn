package deployment

import (
	"errors"
	"reflect"
	"testing"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
)

// The peer after the sync takes its place when the sync stops, and every commit
// waits for it from then on. It was in sync when it started, but the base
// backup of the next peer can take long, so it is checked again.
func TestOldSyncStopsOnceItsSuccessorHasCaughtUp(t *testing.T) {
	sync, next := &discoverd.Instance{Addr: "old-sync"}, &discoverd.Instance{Addr: "new-primary"}
	behind := errors.New("still behind")
	for name, tc := range map[string]struct {
		wait  error
		steps []string
	}{
		"caught up":    {nil, []string{"wait old-sync new-primary", "stop old-sync"}},
		"stays behind": {behind, []string{"wait old-sync new-primary"}},
	} {
		var steps []string
		err := stopOldSync(sync, next, func(up, down *discoverd.Instance) error {
			steps = append(steps, "wait "+up.Addr+" "+down.Addr)
			return tc.wait
		}, func(inst *discoverd.Instance) error {
			steps = append(steps, "stop "+inst.Addr)
			return nil
		})
		if err != tc.wait || !reflect.DeepEqual(steps, tc.steps) {
			t.Errorf("%s: err %v, steps %q, want %v, %q", name, err, steps, tc.wait, tc.steps)
		}
	}
}
