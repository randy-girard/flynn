package proxy

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/inconshreveable/log15"
	router "github.com/randy-girard/flynn/router/types"
)

// EDGE-111: after a backend that does not answer, the next one is on another host, and the
// next requests go to neither of that host's until there is nothing else.
func TestBackendsOfAHostThatDoesNotAnswer(t *testing.T) {
	timeout := dialErr{&net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}}
	refused := dialErr{errors.New("connection refused")}
	tr := &transport{inFlightRequests: map[string]int64{}}
	for range 200 {
		for name, tc := range map[string]struct {
			err error
			max int // backends that a request tries
		}{
			"no answer": {timeout, 2},
			"refused":   {refused, 3},
		} {
			backends := []*router.Backend{{Addr: "a1", JobID: "a-1"}, {Addr: "a2", JobID: "a-2"}, {Addr: "b1", JobID: "b-1"}}
			var tried []string
			if err := tr.eachBackend("", backends, log15.New(), func(b *router.Backend, another bool) error {
				tried = append(tried, b.Addr)
				if another != (len(tried) < 3) {
					t.Fatalf("%s: %v: another one %v", name, tried, another)
				}
				if strings.HasPrefix(b.Addr, "a") {
					return tc.err
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(tried) > tc.max {
				t.Fatalf("%s: tried %v", name, tried)
			}
			if first := tried[0]; first != "b1" && suspects.has(first) != (name == "no answer") {
				t.Fatalf("%s: %s is a suspect: %v", name, first, suspects.has(first))
			}
			suspects.clear("a1")
			suspects.clear("a2")
		}
	}
	suspects.add("a1")
	suspects.add("b1")
	defer suspects.clear("a1")
	defer suspects.clear("b1")
	only := []*router.Backend{{Addr: "a1"}, {Addr: "b1"}}
	if n := likelyFirst(only, nil); n != 2 {
		t.Fatalf("only suspects are left, and %d of 2 can be picked", n)
	}
}
