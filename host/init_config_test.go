//go:build linux

package main

import (
	"testing"

	host "github.com/randy-girard/flynn/host/types"
)

// EDGE-126: the init has to know that a stop of a release command is no success.
func TestTheInitKnowsWhichJobRunsToItsEnd(t *testing.T) {
	for typ, want := range map[string]bool{"release": true, "web": false} {
		job := &host.Job{Metadata: map[string]string{host.MetaControllerType: typ}, Config: host.ContainerConfig{Args: []string{"/bin/true"}, Ports: []host.Port{{Port: 80}}}}
		if c := containerInitConfig(job, t.TempDir()); c.RunsToEnd != want || len(c.Args) == 0 || len(c.Ports) != 1 {
			t.Errorf("%s: %+v", typ, c)
		}
	}
}
