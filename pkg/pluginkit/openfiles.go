//go:build !windows

package pluginkit

import "syscall"

// RaiseOpenFilesLimit sets this process's soft limit of open files to the hard one,
// for the engine that it starts to inherit. A job has 10000, but sudo (pam_limits)
// in a start script lowers the soft limit to 1024. The Go runtime raises the limit
// for itself only; after an explicit Setrlimit it leaves it to child processes too.
func RaiseOpenFilesLimit() error {
	var l syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l); err != nil {
		return err
	}
	l.Cur = l.Max
	return syscall.Setrlimit(syscall.RLIMIT_NOFILE, &l)
}
