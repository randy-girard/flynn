package pluginkit

import "time"

// Backoff says when to try again what failed: after First, then after twice as long
// each time, up to Max. Only one goroutine at a time may use it.
type Backoff struct {
	First, Max time.Duration

	failed map[string]failedTry
}

type failedTry struct {
	next time.Time
	wait time.Duration
}

// Due is whether to try key now.
func (b *Backoff) Due(key string, now time.Time) bool { return !now.Before(b.failed[key].next) }

// Tried records how a try of key at now went, and returns the time to the next one.
func (b *Backoff) Tried(key string, now time.Time, err error) time.Duration {
	if err == nil {
		delete(b.failed, key)
		return 0
	}
	if b.failed == nil {
		b.failed = map[string]failedTry{}
	}
	wait := min(max(2*b.failed[key].wait, b.First), b.Max)
	b.failed[key] = failedTry{next: now.Add(wait), wait: wait}
	return wait
}
