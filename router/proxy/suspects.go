package proxy

import (
	"errors"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	router "github.com/randy-girard/flynn/router/types"
)

// suspectTime is how long a backend that did not answer is tried only after the others.
// discoverd drops the jobs of a host that is powered off after about 10 s, and until then
// each request to one of them would wait. It is short because a dial also times out when a
// live backend has too many connections waiting.
const suspectTime = 5 * time.Second

// suspects holds the addresses of these backends, for all routes, with the end of that time.
var suspects suspectList

type suspectList struct{ until sync.Map }

func (s *suspectList) add(addr string) {
	now := time.Now()
	s.until.Range(func(k, v any) bool {
		if now.After(v.(time.Time)) {
			s.until.CompareAndDelete(k, v)
		}
		return true
	})
	s.until.Store(addr, now.Add(suspectTime))
}

func (s *suspectList) has(addr string) bool {
	v, ok := s.until.Load(addr)
	return ok && time.Now().Before(v.(time.Time))
}

// clear is for a backend that answered.
func (s *suspectList) clear(addr string) { s.until.Delete(addr) }

// noAnswer reports whether err means that nothing came back from the backend's host. A
// refused or reset connection is an answer.
func noAnswer(err error) bool {
	var ne net.Error
	if d, ok := err.(dialErr); ok && errors.As(d.error, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, syscall.ETIMEDOUT) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)
}

// jobHost is the host of a backend, or "" if it is not known.
func jobHost(b *router.Backend) string {
	host, _, _ := strings.Cut(b.JobID, "-")
	return host
}

// likelyFirst moves the backends that likely answer to the front and returns their number,
// or the number of all when there is none. A host in gone did not answer this request.
func likelyFirst(backends []*router.Backend, gone map[string]bool) int {
	n := 0
	for i, b := range backends {
		if !suspects.has(b.Addr) && !gone[jobHost(b)] {
			backends[n], backends[i] = b, backends[n]
			n++
		}
	}
	if n == 0 {
		return len(backends)
	}
	return n
}
