//go:build !linux

package secretskey

// inMemory: only Linux runs jobs.
func inMemory(string) error { return nil }
