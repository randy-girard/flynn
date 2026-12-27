package data

import "testing"

// CORE-22-F2: the web and worker processes end a transaction that was forgotten.
func TestTheControllerLimitsIdleTransactions(t *testing.T) {
	if got := Conf().IdleTxTimeout; got != idleTxTimeout || got <= 0 {
		t.Errorf("the limit is %s", got)
	}
}
