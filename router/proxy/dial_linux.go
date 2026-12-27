package proxy

import (
	"net"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// setTCPUserTimeout fails a connection whose sent data stays unacknowledged
// for d, so requests in flight to a vanished backend error instead of hanging.
// Linux also counts the time the peer's receive window stays closed, even
// while the peer answers every zero-window probe, so d also limits how long a
// live backend may stop reading (EDGE-100). 0 means no limit.
func setTCPUserTimeout(d time.Duration) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		var sockErr error
		err := c.Control(func(fd uintptr) {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
		})
		if err != nil {
			return err
		}
		return sockErr
	}
}

// setConnUserTimeout changes the TCP_USER_TIMEOUT of an open connection. It
// does nothing for connections that are not TCP.
func setConnUserTimeout(c net.Conn, d time.Duration) error {
	sc, ok := c.(syscall.Conn)
	if !ok {
		return nil
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	return setTCPUserTimeout(d)("", "", raw)
}

// watchPeer closes c when its peer has acknowledged nothing for limit, although it was sent
// data or a probe more than once. It calls silent first, and also each time it looks and
// the peer does not answer for backendAckTimeout. It ends when c is closed. The kernel sends
// its probes of a window that stays closed less and less often (up to 2 minutes apart), so
// a peer that goes away after a long pause is noticed later.
func watchPeer(c net.Conn, limit time.Duration, silent func(since time.Duration)) error {
	sc, ok := c.(syscall.Conn)
	if !ok {
		return nil
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	var look func()
	look = func() {
		var info *unix.TCPInfo
		var infoErr error
		if err := raw.Control(func(fd uintptr) {
			info, infoErr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		}); err != nil || infoErr != nil {
			return // closed
		}
		since := time.Duration(info.Last_ack_recv) * time.Millisecond
		// Both count what was sent since the last acknowledgement.
		if since >= backendAckTimeout && (info.Retransmits >= 2 || info.Probes >= 2) {
			silent(since)
			if since >= limit {
				if l, ok := c.(interface{ SetLinger(int) error }); ok {
					l.SetLinger(0) // nobody takes what is not sent yet
				}
				c.Close()
				return
			}
		}
		time.AfterFunc(limit/10, look)
	}
	time.AfterFunc(limit/10, look)
	return nil
}
