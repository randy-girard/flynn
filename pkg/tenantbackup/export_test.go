package tenantbackup

import (
	"testing"
	"time"
)

// SetHeartbeatEvery makes this test's backups and restores refresh their
// lock every d.
func SetHeartbeatEvery(t *testing.T, d time.Duration) {
	old := heartbeatEvery
	heartbeatEvery = d
	t.Cleanup(func() { heartbeatEvery = old })
}
