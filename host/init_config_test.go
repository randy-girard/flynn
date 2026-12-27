//go:build linux

package main

import (
	"testing"

	"github.com/randy-girard/flynn/host/resource"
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
	uid, gid := uint32(7), uint32(8)
	job := &host.Job{Resources: resource.Defaults(), Config: host.ContainerConfig{TTY: true, Stdin: true, WorkingDir: "/srv", Uid: &uid, Gid: &gid}}
	c := containerInitConfig(job, t.TempDir())
	if !c.TTY || !c.OpenStdin || c.WorkDir != "/srv" || c.Uid != &uid || c.Gid != &gid || len(c.Resources) == 0 || c.RunsToEnd {
		t.Errorf("%+v", c)
	}
}
