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

// hungHostWait is how long the output waits for a flynn-host that is connected and takes
// nothing at all.
var hungHostWait = time.Minute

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
// output when there is none for longer than noHostWait, or one that hangs for
// hungHostWait.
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
		(&output{sock: int(sockW.Fd()), pipe: int(pipe.Fd()), reader: sockR, connected: connected}).copy()
	}()
	return sockR, nil
}

// output copies from pipe to sock.
type output struct {
	sock, pipe int
	// reader is the end of the socket that flynn-host reads.
	reader    *os.File
	connected func() bool
	// hung is set while the flynn-host that is connected takes nothing.
	hung bool
}

func (o *output) copy() {
	for {
		// splice(2) copies from the pipe to the socket without a detour through user
		// space. It waits for the job and fails when the socket is full.
		n, err := unix.Splice(o.pipe, nil, o.sock, nil, outputChunk, 0)
		switch {
		case err == unix.EINTR:
		case err == unix.EAGAIN:
			if !o.room() && !o.drop() {
				return
			}
		case err != nil || n == 0:
			return
		}
	}
}

// room waits until the socket has room. It is false when nobody makes any: no flynn-host
// for noHostWait, or one that took nothing for hungHostWait.
func (o *output) room() bool {
	left, since := o.unread(), time.Now()
	for !ready(o.sock, unix.POLLOUT, noHostWait) {
		o.hung = false
		if !o.connected() {
			return false
		}
		// The socket has room when most of it was read. A slow flynn-host needs long
		// for that.
		if n := o.unread(); n != left {
			left, since = n, time.Now()
		} else if time.Since(since) >= hungHostWait {
			o.hung = true
			return false
		}
	}
	o.hung = false
	return true
}

// unread is how much of the output flynn-host has not taken yet.
func (o *output) unread() int {
	n := -1
	if c, err := o.reader.SyscallConn(); err == nil {
		c.Control(func(fd uintptr) { n, _ = unix.IoctlGetInt(int(fd), unix.SIOCINQ) })
	}
	return n
}

// drop reads what the job writes and forgets it until the socket has room or a
// flynn-host is there, which can be at once. It reports whether there is more to copy.
func (o *output) drop() bool {
	buf := make([]byte, outputChunk)
	dropped := 0
	for {
		// Wait for the job first: the flynn-host that comes back meanwhile gets what the
		// job writes next.
		ready(o.pipe, unix.POLLIN, -1)
		there := o.connected()
		if !there {
			o.hung = false // the next one is another
		}
		if ready(o.sock, unix.POLLOUT, 0) || there && !o.hung {
			if dropped == 0 {
				return true
			}
			told, err := o.note(dropped)
			if told || err != nil {
				return err == nil
			}
			continue // the flynn-host is gone again, or hangs
		}
		n, err := unix.Read(o.pipe, buf)
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil || n == 0 {
			if dropped > 0 {
				o.lastNote(dropped)
			}
			return false
		}
		dropped += n
	}
}

func lostNote(dropped int) []byte {
	return []byte(fmt.Sprintf("\n[flynn: flynn-host did not read the output on this host, %d bytes of output are lost]\n", dropped))
}

// note tells the reader of the socket how much is lost. It is false when nobody reads
// any more before all of the note is written.
func (o *output) note(dropped int) (bool, error) {
	note := lostNote(dropped)
	for len(note) > 0 {
		n, err := unix.Write(o.sock, note)
		switch {
		case err == unix.EINTR:
		case err == unix.EAGAIN:
			if !o.room() {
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

// lastNote is for a job that ends while its output is dropped. The socket is full, so it
// gets a larger buffer (the kernel doubles the size that it is given). Whoever still
// has the other end reads the note there.
func (o *output) lastNote(dropped int) {
	if size, err := unix.GetsockoptInt(o.sock, unix.SOL_SOCKET, unix.SO_SNDBUF); err == nil {
		unix.SetsockoptInt(o.sock, unix.SOL_SOCKET, unix.SO_SNDBUF, size)
	}
	unix.Write(o.sock, lostNote(dropped))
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
