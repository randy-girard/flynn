package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// CORE-82: whoever keeps failing for an account from a few addresses must not keep its
// owner out for good, who signs in from an address that is not known yet.
func TestAFewAddressesDoNotLockTheOwnerOut(t *testing.T) {
	address := func(remote string) string {
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", nil)
		r.Header.Set("X-Forwarded-For", remote)
		return loginClientIP(r, false)
	}
	for _, tc := range []struct {
		name string
		from func(try int) string
		free int // from this hour on the owner gets in
	}{
		{"one address", func(int) string { return "198.51.100.7" }, 0},
		{"one IPv6 network", func(try int) string { return fmt.Sprintf("2001:db8:1:2::%x", try+1) }, 0},
		{"four addresses", func(try int) string { return fmt.Sprintf("198.51.100.%d", try%4+1) }, 4},
	} {
		clk := &fakeClock{t: time.Unix(1700000000, 0)}
		l := newTestLoginLimiter(clk)
		out := 0
		for try := 0; try < 24*3600/5; try++ {
			if r, _, ok := l.reserve("owner@example.com", address(tc.from(try))); ok {
				r.failure()
			}
			if hour := try * 5 / 3600; try*5%3600 == 1800 && hour >= tc.free {
				r, _, ok := l.reserve("owner@example.com", fmt.Sprintf("203.0.113.%d", hour))
				if !ok {
					out++
				} else {
					r.cancel()
				}
			}
			clk.add(5 * time.Second)
		}
		if out > 0 {
			t.Errorf("%s: the owner was kept out at %d of %d times", tc.name, out, 24-tc.free)
		}
	}
}
