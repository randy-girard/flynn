package main

import "syscall"

// tcpNotsentLowat is TCP_NOTSENT_LOWAT (linux/tcp.h).
const tcpNotsentLowat = 25

func setUnsentLimit(c syscall.Conn, n int) error {
	rc, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpNotsentLowat, n)
	}); err != nil {
		return err
	}
	return serr
}
