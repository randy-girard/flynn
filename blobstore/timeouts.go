package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"

	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/uploadlimit"
)

// EDGE-33: a client that stops sending a PUT body is cut off instead of
// keeping its request (and, before the upload rework, a database transaction
// and row lock) open for as long as the TCP connection lives.
const (
	// defaultUploadIdleTimeout is how long a PUT body may send nothing.
	// It is generous: a build that pauses between writes, or a slow link,
	// keeps going. Operators change it with `flynn -a blobstore env:set
	// UPLOAD_IDLE_TIMEOUT=<duration>`; 0 or off turns it off.
	defaultUploadIdleTimeout = uploadlimit.DefaultIdleTimeout

	// abandonedUploadAge is how long an upload may make no progress before
	// the sweep deletes its object. It is far longer than the idle timeout,
	// so only uploads whose blobstore instance stopped, or whose idle
	// timeout is off, are swept.
	abandonedUploadAge = time.Hour

	// sweepInterval is how often the server sweeps abandoned uploads.
	sweepInterval = 10 * time.Minute
)

// EDGE-71: a client that stops reading a GET is cut off, and the large
// object of a replaced or deleted Postgres-backed blob outlives the change
// for a while so a download that is still reading it can finish.
const (
	// defaultDownloadIdleTimeout is how long a GET may write nothing to
	// its client. It is not a limit on the whole download: a slow client
	// that keeps reading is served to the end. Operators change it with
	// `flynn -a blobstore env:set DOWNLOAD_IDLE_TIMEOUT=<duration>`; 0 or
	// off turns it off.
	defaultDownloadIdleTimeout = uploadlimit.DefaultIdleTimeout

	// defaultDeletedObjectGrace is how long the large object of a deleted
	// or overwritten Postgres-backed blob is kept before the sweep unlinks
	// it. A download that started before the change reads it until then.
	// `flynn -a blobstore env:set DELETED_OBJECT_GRACE=<duration>`; 0
	// unlinks at the next sweep.
	defaultDeletedObjectGrace = time.Hour
)

// downloadIdleTimeoutFromEnv reads DOWNLOAD_IDLE_TIMEOUT.
func downloadIdleTimeoutFromEnv() (time.Duration, error) {
	return uploadlimit.DurationFromEnv("DOWNLOAD_IDLE_TIMEOUT", defaultDownloadIdleTimeout)
}

// deletedObjectGraceFromEnv reads DELETED_OBJECT_GRACE.
func deletedObjectGraceFromEnv() (time.Duration, error) {
	return uploadlimit.DurationFromEnv("DELETED_OBJECT_GRACE", defaultDeletedObjectGrace)
}

// uploadIdleTimeoutFromEnv reads UPLOAD_IDLE_TIMEOUT.
func uploadIdleTimeoutFromEnv() (time.Duration, error) {
	return uploadlimit.DurationFromEnv("UPLOAD_IDLE_TIMEOUT", defaultUploadIdleTimeout)
}

// parseIdleTimeout reads a duration ("90s", "2m") or a number of seconds.
// An empty s is def; "0" and "off" are 0 (no timeout).
func parseIdleTimeout(s string, def time.Duration) (time.Duration, error) {
	return uploadlimit.ParseDuration(s, def)
}

// applyServerTimeouts sets the server-wide limits shared with tarreceive and
// gitreceive (uploadlimit.ApplyServerTimeouts).
func applyServerTimeouts(s *http.Server) {
	uploadlimit.ApplyServerTimeouts(s)
}

// wrapHandler is the middleware every blobstore request goes through.
func wrapHandler(h http.Handler) http.Handler {
	return httphelper.ContextInjector("blobstore", httphelper.NewRequestLogger(h))
}

// errBodyIdle is returned by a body that saw no data for its timeout.
var errBodyIdle = uploadlimit.ErrIdle

// downloadUnsentLimit is how much data not yet sent the kernel takes for a
// connection that serves a download with an idle timeout
// (TCP_NOTSENT_LOWAT). The timeout runs per write, and a blocked write is
// woken only when room for it appears; with the default, megabytes are
// queued and the writer sees no progress for as long as the client takes
// to drain them. The limit bounds unsent data only, so it does not cap what
// is in flight and costs no throughput (a small send buffer would).
//
// What the server cannot see is a client that reads less than its own
// receive window reopens for: Linux announces more window only when about
// 1/16 of the receive buffer is free, so a client that reads steadily, but
// less than that within the timeout, looks stalled and is cut off.
const downloadUnsentLimit = 64 << 10

type connKey struct{}

// connContext is the server's ConnContext: it lets a handler reach its
// connection (limitUnsent).
func connContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, c)
}

// newServer is the blobstore's HTTP server for h.
func newServer(addr string, h http.Handler) *http.Server {
	srv := &http.Server{Addr: addr, Handler: wrapHandler(h), ConnContext: connContext}
	applyServerTimeouts(srv)
	return srv
}

// limitUnsent sets downloadUnsentLimit on the request's connection.
func limitUnsent(req *http.Request) {
	if c, ok := req.Context().Value(connKey{}).(syscall.Conn); ok {
		_ = setUnsentLimit(c, downloadUnsentLimit)
	}
}

// idleWriter is a response writer for a download whose client may stop
// reading. Before every write it moves the connection's write deadline
// idle into the future, so a write that is not taken within that time
// fails and the handler returns. Writes are at most idleWriteSize, so a
// client that keeps taking data (see downloadUnsentLimit for how slowly)
// does not meet the deadline.
type idleWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	idle    time.Duration
	written int64
	// timedOut is set when a write failed on the deadline.
	timedOut bool
}

const idleWriteSize = 16 << 10

func newIdleWriter(w http.ResponseWriter, idle time.Duration) *idleWriter {
	return &idleWriter{ResponseWriter: w, rc: http.NewResponseController(w), idle: idle}
}

func (i *idleWriter) Write(p []byte) (int, error) {
	var total int
	for len(p) > 0 {
		piece := p
		if len(piece) > idleWriteSize {
			piece = piece[:idleWriteSize]
		}
		// a writer that cannot set deadlines (a test recorder) is written
		// to without one
		_ = i.rc.SetWriteDeadline(time.Now().Add(i.idle))
		n, err := i.ResponseWriter.Write(piece)
		total += n
		i.written += int64(n)
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				i.timedOut = true
			}
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}

// Unwrap lets http.ResponseController reach the connection.
func (i *idleWriter) Unwrap() http.ResponseWriter { return i.ResponseWriter }

// done ends the download: it reports whether the client was cut off.
// Otherwise it sends what the server still buffers, under the deadline (a
// small body is only written to the connection here), and then clears the
// deadline so the connection can serve its next request.
func (i *idleWriter) done() bool {
	if i.timedOut {
		return true
	}
	_ = i.rc.SetWriteDeadline(time.Now().Add(i.idle))
	if err := i.rc.Flush(); err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		i.timedOut = true
		return true
	}
	_ = i.rc.SetWriteDeadline(time.Time{})
	return false
}
