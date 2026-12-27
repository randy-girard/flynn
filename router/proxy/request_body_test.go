package proxy

import (
	"io"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type countedBody struct{ reads atomic.Int32 }

func (b *countedBody) Read([]byte) (int, error) { b.reads.Add(1); return 0, io.ErrUnexpectedEOF }
func (b *countedBody) Close() error             { return nil }

// TestNobodyReadsABodyThatStopLeftAlone: a backend can answer in the moment in which
// http.Transport begins to read the body of a client that waits for "100 Continue". Either
// stop knows of the read, or there is none: net/http writes no answer during it.
func TestNobodyReadsABodyThatStopLeftAlone(t *testing.T) {
	for i := 0; i < 200000; i++ {
		client := &countedBody{}
		b := &requestBody{client: client, rw: httptest.NewRecorder(), expects: true, over: make(chan struct{}), cancel: func() {}}
		begin, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			<-begin
			b.Read(nil)
		}()
		close(begin)
		for j := i % 6000; j > 0; j-- { // the read is at another point each time
			b.stopped.Load()
		}
		b.stop()
		left := b.drained == nil
		b.end()
		<-done
		if left && client.reads.Load() > 0 {
			t.Fatalf("run %d: the body is read, and stop did not know", i)
		}
	}
}
