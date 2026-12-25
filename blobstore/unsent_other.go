//go:build !linux

package main

import "syscall"

// setUnsentLimit does nothing where the blobstore server does not run.
func setUnsentLimit(syscall.Conn, int) error { return nil }
