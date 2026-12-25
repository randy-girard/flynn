package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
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

// downloadSendBuffer is the socket send buffer of a connection that serves
// a download with an idle timeout. A blocked write is woken only when a
// good part of the send buffer has drained (a third, on Linux), and the
// timeout runs per write; with the default buffer, which grows to
// megabytes, a client that reads steadily but slowly would not drain that
// much within the timeout and would be cut off. With this buffer a client
// passes the timeout if it takes in about 45 KiB within it (under 1 KiB/s
// at the default 60 s).
const downloadSendBuffer = 64 << 10

type connKey struct{}

// connContext is the server's ConnContext: it lets a handler reach its
// connection (limitSendBuffer).
func connContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, c)
}

// limitSendBuffer sets downloadSendBuffer on the request's connection.
func limitSendBuffer(req *http.Request) {
	type sendBuffer interface{ SetWriteBuffer(int) error }
	if c, ok := req.Context().Value(connKey{}).(sendBuffer); ok {
		_ = c.SetWriteBuffer(downloadSendBuffer)
	}
}

// idleWriter is a response writer for a download whose client may stop
// reading. Before every write it moves the connection's write deadline
// idle into the future, so a write that is not taken within that time
// fails and the handler returns. Writes are at most idleWriteSize, well
// under what the send buffer hands on when it wakes a blocked write, so a
// client that keeps reading (see downloadSendBuffer for how slowly) does
// not meet the deadline.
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
