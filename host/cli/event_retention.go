package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
)

func init() {
	Register("event-retention", runEventRetention, `
usage: flynn-host event-retention [<days>]

Show or set how many days the controller keeps its events, with the local cluster
key. The default is 90. 0 keeps all.

Once a day the controller deletes the events that are older. It keeps the last
event of each deployment, which has its status, and the events of deployments and
jobs that are not finished. Deleted events do not come back.

Examples:

    $ flynn-host event-retention
    $ flynn-host event-retention 365
    $ flynn-host event-retention 0
`)
}

func parseRetentionDays(s string) (int, error) {
	days, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || days < 0 || days > ct.MaxEventRetentionDays {
		return 0, fmt.Errorf("%q is not a number of days from 0 (keep all) to %d", s, ct.MaxEventRetentionDays)
	}
	return days, nil
}

func retentionText(days int) string {
	if days == 0 {
		return "events: all are kept"
	}
	return fmt.Sprintf("events: kept for %d days", days)
}

func runEventRetention(args *docopt.Args) error {
	var s ct.EventRetention
	arg := args.String["<days>"]
	days := 0
	if arg != "" {
		var err error
		if days, err = parseRetentionDays(arg); err != nil {
			return err
		}
	}
	v, err := hostV1()
	if err != nil {
		return err
	}
	if arg == "" {
		err = v.Get("/cluster/event-retention", &s)
	} else {
		err = v.Put("/cluster/event-retention", ct.EventRetention{Days: days}, &s)
	}
	if err != nil {
		return err
	}
	fmt.Println(retentionText(s.Days))
	return nil
}
