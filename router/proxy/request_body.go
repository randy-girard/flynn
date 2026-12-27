package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// earlyAnswerWait is how long the router waits, in total, for the rest of a body after the
// backend answered without it (a refused upload). Then the client gets the answer, and its
// connection is closed at the end of that (EDGE-105).
var earlyAnswerWait = 5 * time.Second

// smallRest is how much of such a rest the router reads to use the client's connection
// again. It is the limit of net/http.
const smallRest = 256 << 10

var errBodyStopped = errors.New("router: the backend answered before the end of the body")

// requestBody is the body of a client's request for http.Transport. The owner calls stop
// when the backend has answered, and end when the client has the answer.
type requestBody struct {
	client io.ReadCloser
	rw     http.ResponseWriter
	http2  bool

	mtx     sync.Mutex  // held for a read of client
	asked   atomic.Bool // somebody has read it
	ended   atomic.Bool // the client has sent all of it
	stopped atomic.Bool
	over    chan struct{}
	drained chan struct{} // closed when the rest was read; nil if nobody reads it

	// For a client that waits for "100 Continue", which the first read sends.
	expects bool
	cut     atomic.Bool // the client can be there although a read failed
	cancel  func()      // ends the request
}

// newRequestBody replaces the body of out, which is req as a backend gets it. The answer
// goes to rw.
func newRequestBody(rw http.ResponseWriter, req, out *http.Request) (*requestBody, *http.Request) {
	b := &requestBody{client: out.Body, rw: rw, http2: req.ProtoMajor >= 2, over: make(chan struct{}), cancel: func() {}}
	if b.client == nil {
		b.client = http.NoBody
	}
	b.ended.Store(req.ContentLength == 0 && len(req.TransferEncoding) == 0)
	if b.expects = !b.http2 && req.Header.Get("Expect") != ""; b.expects {
		// net/http ends the context of a client that it cannot read, also for a time limit.
		client := out.Context()
		ctx, cancel := context.WithCancel(context.WithoutCancel(client))
		unhook := context.AfterFunc(client, func() {
			if !b.cut.Load() {
				cancel()
			}
		})
		b.cancel = func() { unhook(); cancel() }
		out = out.WithContext(ctx)
	}
	out.Body = b
	return b, out
}

func (b *requestBody) Read(p []byte) (int, error) {
	n, err := b.read(p)
	if err != nil && err != io.EOF && b.stopped.Load() {
		// http.Transport closes the backend's connection when the body fails, and the
		// answer can still be on it.
		<-b.over
	}
	return n, err
}

func (b *requestBody) read(p []byte) (int, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	b.asked.Store(true) // before the check, so that stop knows of each read
	if b.stopped.Load() {
		return 0, errBodyStopped
	}
	n, err := b.client.Read(p)
	if err == io.EOF {
		b.ended.Store(true)
	}
	return n, err
}

// Close does nothing: http.Transport closes the body on a failed dial, issue #875.
func (b *requestBody) Close() error {
	return nil
}

// stop ends the copy of the body to the backend. If the client has not sent all of it, stop
// waits for a small rest, so that the client's connection can be used again.
//
// HTTP/1 tells of a client that goes away only while somebody reads it, so the rest is read
// and dropped until the answer ends. Without that a request whose backend is silent would
// stay after its client. HTTP/2 always tells, and does not need the rest.
//
// A client that asked for a "100 Continue" is the exception. net/http (Go 1.27) writes no
// answer to it while its body is read, so that ends here, and if the client goes away the
// router sees it with the next byte of the answer.
func (b *requestBody) stop() {
	b.stopped.Store(true)
	switch {
	case b.http2 || b.ended.Load():
		b.client.Close()
		return
	case b.expects && !b.asked.Load(): // No backend took the request.
		closeAfterAnswer(b.rw)
		// net/http waits for the body before it closes the connection (Go 1.24).
		http.NewResponseController(b.rw).SetReadDeadline(time.Now().Add(earlyAnswerWait))
		return
	}
	large := make(chan struct{})
	b.drained = make(chan struct{})
	go func() {
		defer close(b.drained)
		b.mtx.Lock() // after the read that http.Transport is in
		defer b.mtx.Unlock()
		if _, err := io.CopyN(io.Discard, b.client, smallRest); err == nil {
			close(large)
			io.Copy(io.Discard, b.client)
		}
	}()
	limit := time.NewTimer(earlyAnswerWait)
	defer limit.Stop()
	select {
	case <-b.drained: // to its end, or the client is gone
		return
	case <-large:
	case <-limit.C:
	}
	closeAfterAnswer(b.rw)
	if b.expects {
		b.cut.Store(true)
		b.leave()
	}
}

// end is for after the answer: nothing reads the client any more when it returns.
func (b *requestBody) end() {
	close(b.over)
	if b.drained != nil {
		b.leave()
	}
	b.cancel()
}

// leave stops the read of the rest. The connection is closed after the answer, so the time
// limit does not matter to a next request.
func (b *requestBody) leave() {
	select {
	case <-b.drained:
	default:
		if http.NewResponseController(b.rw).SetReadDeadline(time.Unix(1, 0)) == nil {
			<-b.drained
		}
	}
}

// closeAfterAnswer has net/http close the connection of rw after the answer, but only a
// moment later: a client that still sends would lose the answer with the connection. It
// does that for a body above the limit of http.MaxBytesReader, and there is no other way to
// ask for it.
func closeAfterAnswer(rw http.ResponseWriter) {
	for {
		w, ok := rw.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		rw = w.Unwrap()
	}
	http.MaxBytesReader(rw, io.NopCloser(strings.NewReader("x")), 0).Read(make([]byte, 1))
}
