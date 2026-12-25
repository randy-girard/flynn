package tenantbackup

import (
	"testing"
	"time"
)

// SetLockTimes makes this test's backups and restores refresh their lock
// every d, and a backup stop when no refresh worked for lease.
func SetLockTimes(t *testing.T, every, lease time.Duration) {
	oldEvery, oldLease := heartbeatEvery, lockLease
	heartbeatEvery, lockLease = every, lease
	t.Cleanup(func() { heartbeatEvery, lockLease = oldEvery, oldLease })
}
