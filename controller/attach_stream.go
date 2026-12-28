package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	"github.com/randy-girard/flynn/controller/utils"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

// attachEndGrace is how long an attached run whose caller lost the access may finish the
// frame that it is in, and how long the last output of a job that takes no more input may take.
var attachEndGrace = 5 * time.Second

// attachStream is the output of an attached run, from flynn-host to the caller. When the
// caller loses the access it ends with an error frame, which says why (CORE-93).
type attachStream struct {
	client utils.HostClient
	jobID  string
	conn   io.Closer     // the connection to flynn-host
	lost   chan struct{} // closed when the caller has lost the access

	mtx     sync.Mutex
	inFrame bool
	reason  error
}

// watchAttach ends the stream of the attached run of ctx when a new run would be refused.
func watchAttach(ctx context.Context, client utils.HostClient, jobID string, conn io.Closer) (s *attachStream, stop func()) {
	s = &attachStream{client: client, jobID: jobID, conn: conn, lost: make(chan struct{})}
	rule := accessRule{outlivesToken: true}
	if authz.TokenFromContext(ctx).HasClusterAdmin() {
		// The job may have got what only an administrator gets.
		rule.also = (*authorizer.Token).HasClusterAdmin
	}
	return s, watchRequest(context.WithValue(ctx, accessRuleKey{}, rule), s.end)
}

func (s *attachStream) end(reason error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.reason = fmt.Errorf("%w; the job is stopped", reason)
	close(s.lost)
	if !s.inFrame {
		s.conn.Close() // copyTo waits for the next frame
	}
}

// at notes whether copyTo is in the middle of a frame, and returns why the stream has to
// end, or nil.
func (s *attachStream) at(inFrame bool) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.inFrame = inFrame && s.reason == nil
	return s.reason
}

// copyTo copies the frames of flynn-host to w until one side closes or the access is lost.
func (s *attachStream) copyTo(conn io.Writer, from io.Reader) {
	r, w := bufio.NewReader(from), bufio.NewWriter(conn)
	defer w.Flush()
	for {
		head, body, err := attachFrame(r)
		if reason := s.at(true); reason != nil {
			writeAttachError(w, reason)
			return
		}
		if _, werr := w.Write(head); werr != nil || err != nil {
			return
		}
		if body < 0 { // a frame that this version does not know
			w.Flush()
			io.Copy(conn, r)
			return
		}
		if _, err := io.CopyN(w, r, body); err != nil {
			return
		}
		if err := w.Flush(); err != nil {
			return
		}
		if reason := s.at(false); reason != nil {
			writeAttachError(w, reason)
			return
		}
	}
}

// attachFrame reads the start of the next frame of flynn-host. body is how many bytes
// follow, or -1 when nobody knows.
func attachFrame(r *bufio.Reader) (head []byte, body int64, err error) {
	typ, err := r.ReadByte()
	if err != nil {
		return nil, 0, err
	}
	size := 5 // the type and a number
	switch typ {
	case host.AttachData: // and the stream before the number
		size = 6
	case host.AttachError, host.AttachExit:
	default:
		return []byte{typ}, -1, nil
	}
	head = make([]byte, size)
	head[0] = typ
	if _, err := io.ReadFull(r, head[1:]); err != nil {
		return nil, 0, err
	}
	if typ != host.AttachExit {
		body = int64(binary.BigEndian.Uint32(head[size-4:]))
	}
	return head, body, nil
}

func writeAttachError(w io.Writer, err error) {
	msg := err.Error()
	w.Write(append(binary.BigEndian.AppendUint32([]byte{host.AttachError}, uint32(len(msg))), msg...))
}

// jobInput is the input of a job. It notes when the job takes no more.
type jobInput struct {
	job     io.Writer
	refused bool
}

func (i *jobInput) Write(p []byte) (int, error) {
	n, err := i.job.Write(p)
	i.refused = i.refused || err != nil
	return n, err
}

// serve connects the caller with the job until one of them ends or the access is lost.
func (s *attachStream) serve(w http.ResponseWriter, job io.ReadWriter) {
	w.Header().Set("Connection", "upgrade")
	w.Header().Set("Upgrade", "flynn-attach/0")
	w.WriteHeader(http.StatusSwitchingProtocols)
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		panic(err)
	}
	defer conn.Close()

	out, in := make(chan struct{}), make(chan struct{})
	input := &jobInput{job: job}
	go func() {
		defer close(out)
		s.copyTo(conn, job)
	}()
	go func() {
		defer close(in)
		// Read through the hijack's bufio.Reader: net/http may already have
		// buffered (or pulled in via its background read) the first stdin bytes
		// a client sent right after the 101, and the raw conn would drop them.
		io.Copy(input, rw.Reader)
	}()

	// Wait for one of the connections to be closed or interrupted. EOF is
	// framed inside the attach protocol, so a read/write error indicates
	// that we're done and should clean up.
	select {
	case <-out:
	case <-in:
		if input.refused {
			// The job has ended, not the caller: its last output and its exit status can
			// still be on their way.
			select {
			case <-out:
			case <-s.lost:
			case <-time.After(attachEndGrace):
			}
		}
	case <-s.lost:
	}
	if !s.stopWithAccess() {
		// Closing the console / attach client must stop the job so a TTY
		// `/bin/sh` does not keep running after the UI disconnects.
		_ = s.client.StopJob(s.jobID)
		return
	}
	// The caller gets the reason.
	select {
	case <-out:
		return
	case <-time.After(attachEndGrace):
	}
	s.conn.Close()
	select {
	case <-out:
	case <-time.After(time.Second): // the caller takes nothing
	}
}

// refused answers a run whose caller lost the access before the job had started. It
// returns false when that is not so.
func (s *attachStream) refused(w http.ResponseWriter) bool {
	if !s.stopWithAccess() {
		return false
	}
	httphelper.Forbidden(w, s.at(false).Error())
	return true
}

// stopWithAccess stops the job when the caller has lost the access, and reports whether
// that is so.
func (s *attachStream) stopWithAccess() bool {
	select {
	case <-s.lost:
	default:
		return false
	}
	if err := stopSurplusJob(s.client, s.jobID); err != nil {
		logger.Error("could not stop the job of a caller who lost the access", "job.id", s.jobID, "err", err)
	}
	return true
}
