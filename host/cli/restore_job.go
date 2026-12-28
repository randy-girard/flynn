package cli

import (
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/exec"
	"github.com/randy-girard/flynn/pkg/netpolicy"
)

// restoreJob is a job of a restore, which loads data into the database that env names. The
// controller does not start it, so it is said here that it may open that database: a host
// gives a job without that none.
func restoreJob(h *cluster.Host, image *ct.Artifact, env map[string]string, args ...string) *exec.Cmd {
	cmd := exec.CommandUsingHost(h, image, args...)
	cmd.Env = env
	cmd.Meta = map[string]string{}
	netpolicy.StampDiscoverdAllow(cmd.Meta, netpolicy.DiscoverdServicesFromEnv(env), nil)
	return cmd
}
