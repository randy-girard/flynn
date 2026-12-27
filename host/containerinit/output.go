//go:build linux

package containerinit

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// noHostWait is how long the output of a job waits for room in the socket while no
// flynn-host is connected. Then it is dropped: a job that waits for a reader who is not
// there does nothing at all, and the leader of discoverd stopped the cluster that way
// (NEW-219).
const noHostWait = 2 * time.Second

const outputChunk = 65535

// connected is whether a flynn-host follows this container. It does from the start of
// the job to its end, and begins again when it was restarted.
func (c *ContainerInit) connected() bool {
	c.streamsMtx.RLock()
	defer c.streamsMtx.RUnlock()
	return len(c.streams) > 0
}

// forwardOutput copies what the job writes to pipe into a socket, and returns the end
// of it that flynn-host reads. The job waits for a flynn-host that is slow, and loses
// output when there is none for longer than noHostWait.
func forwardOutput(pipe *os.File, name string, connected func() bool) (*os.File, error) {
	sockR, sockW, err := newSocketPair(name)
	if err != nil {
		return nil, err
	}
	// A splice that waits for the socket holds the lock of the pipe, and the job then
	// hangs in write(2) where no signal reaches it, also with a non-blocking stdout. So
	// the socket never blocks. flynn-host has the other end, with flags of its own.
	if err := unix.SetNonblock(int(sockW.Fd()), true); err != nil {
		sockR.Close()
		sockW.Close()
		return nil, err
	}
	go func() {
		defer pipe.Close()
		defer sockW.Close()
		copyOutput(int(sockW.Fd()), int(pipe.Fd()), connected)
	}()
	return sockR, nil
}

func copyOutput(sock, pipe int, connected func() bool) {
	for {
		// splice(2) copies from the pipe to the socket without a detour through user
		// space. It waits for the job and fails when the socket is full.
		n, err := unix.Splice(pipe, nil, sock, nil, outputChunk, 0)
		switch {
		case err == unix.EINTR:
		case err == unix.EAGAIN:
			if !ready(sock, unix.POLLOUT, noHostWait) && !dropOutput(sock, pipe, connected) {
				return
			}
		case err != nil || n == 0:
			return
		}
	}
}

// dropOutput reads what the job writes and forgets it until the socket has room or a
// flynn-host is there, which can be at once. It reports whether there is more to copy.
func dropOutput(sock, pipe int, connected func() bool) bool {
	buf := make([]byte, outputChunk)
	dropped := 0
	for {
		// Wait for the job first: the flynn-host that comes back meanwhile gets what the
		// job writes next.
		ready(pipe, unix.POLLIN, -1)
		if ready(sock, unix.POLLOUT, 0) || connected() {
			if dropped == 0 {
				return true
			}
			told, err := writeNote(sock, dropped, connected)
			if told || err != nil {
				return err == nil
			}
			continue // the flynn-host is gone again
		}
		n, err := unix.Read(pipe, buf)
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil || n == 0 {
			return false
		}
		dropped += n
	}
}

// writeNote tells the reader of the socket how much is lost. It is false when nobody is
// connected any more before all of the note is written.
func writeNote(sock, dropped int, connected func() bool) (bool, error) {
	note := []byte(fmt.Sprintf("\n[flynn: flynn-host did not run on this host, %d bytes of output are lost]\n", dropped))
	for len(note) > 0 {
		n, err := unix.Write(sock, note)
		switch {
		case err == unix.EINTR:
		case err == unix.EAGAIN:
			if !ready(sock, unix.POLLOUT, noHostWait) && !connected() {
				return false, nil
			}
		case err != nil:
			return false, err
		default:
			note = note[n:]
		}
	}
	return true, nil
}

// ready waits until fd is ready for event or limit is over (never, when it is below 0).
func ready(fd int, event int16, limit time.Duration) bool {
	end := time.Now().Add(limit)
	for {
		ms := -1
		if limit >= 0 {
			ms = max(0, int(time.Until(end).Milliseconds()))
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: event}}
		n, err := unix.Poll(fds, ms)
		if err == unix.EINTR {
			continue
		}
		return err == nil && n > 0
	}
}
