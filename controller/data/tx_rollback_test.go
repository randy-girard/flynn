package data

import (
	"testing"

	"github.com/randy-girard/flynn/pkg/txcheck"
)

// TestTxBeginHasRollbackOnEveryReturn fails when a controller function opens
// a transaction with Begin() and can return without Commit or Rollback on it
// (CORE-22). The checker lives in pkg/txcheck, whose own test walks the whole
// repository; this one keeps the rule in a `go test ./controller/...` run.
func TestTxBeginHasRollbackOnEveryReturn(t *testing.T) {
	problems, err := txcheck.LeaksInTree("..") // controller/
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("transaction may leak: controller/%s", p)
	}
}
