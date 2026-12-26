package cli

import (
	"errors"
	"fmt"

	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/pkg/cliutil"
	"github.com/randy-girard/flynn/pkg/cluster"
)

func init() {
	Register("stop", runStop, `
usage: flynn-host stop ID...

Stop running jobs. ID is a job ID or process name (web.5154).`)
}

func runStop(args *docopt.Args, client *cluster.Client) error {
	success := true
	clients := make(map[string]*cluster.Host)
	for _, id := range cliutil.List(args, "ID") {
		job, err := resolveOneJob(client, id, false)
		if err != nil {
			fmt.Printf("could not find %s: %s\n", id, err)
			success = false
			continue
		}
		if job == nil || job.Job == nil {
			fmt.Printf("could not find %s: no job\n", id)
			success = false
			continue
		}
		id = job.Job.ID
		hostID, err := cluster.ExtractHostID(id)
		if err != nil {
			fmt.Printf("could not parse %s: %s", id, err)
			success = false
			continue
		}
		hostClient, ok := clients[hostID]
		if !ok {
			var err error
			hostClient, err = client.Host(hostID)
			if err != nil {
				fmt.Printf("could not connect to host %s: %s\n", hostID, err)
				success = false
				continue
			}
			clients[hostID] = hostClient
		}
		if err := hostClient.StopJobAndWait(id); err != nil {
			fmt.Printf("could not stop job %s: %s\n", id, err)
			success = false
			continue
		}
		fmt.Println(id, "stopped")
	}
	if !success {
		return errors.New("could not stop all jobs")
	}
	return nil
}
