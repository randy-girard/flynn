package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"text/tabwriter"

	"github.com/flynn/go-docopt"
	ct "github.com/randy-girard/flynn/controller/types"
	router "github.com/randy-girard/flynn/router/types"
)

func init() {
	Register("route:orphans", runRouteOrphans, `
usage: flynn-host route:orphans

List routes that no app has: they name no app, or one that is deleted.

The router still serves them, but flynn route does not show them, and they
stay when an app is deleted. Controllers before CORE-27 could leave such a
route when an update of a route left out its app.

Remove one with flynn-host route:remove <id>. Look first who uses its
hostname or port: from then on the router no longer answers there.
`)
	Register("route:remove", runRouteRemove, `
usage: flynn-host route:remove <id>

Remove a route that no app has. <id> is the ID that flynn-host route:orphans
prints, such as http/1468a1d5-....

The controller refuses a route of an app that exists. Use
flynn -a <app> route:remove <id> for it.
`)
}

// orphanRouteAPI is what the commands need of the controller.
type orphanRouteAPI interface {
	Get(path string, out interface{}) error
	Delete(path string, out interface{}) error
}

const orphanRoutesPath = "/cluster/orphan-routes"

func runRouteOrphans(_ *docopt.Args) error {
	api, err := hostV1()
	if err != nil {
		return err
	}
	return listOrphanRoutes(os.Stdout, api)
}

func runRouteRemove(args *docopt.Args) error {
	api, err := hostV1()
	if err != nil {
		return err
	}
	return removeOrphanRoute(os.Stdout, api, args.String["<id>"])
}

func listOrphanRoutes(w io.Writer, api orphanRouteAPI) error {
	var routes []*router.Route
	if err := api.Get(orphanRoutesPath, &routes); err != nil {
		return fmt.Errorf("list the routes without an app: %w", err)
	}
	if len(routes) == 0 {
		fmt.Fprintln(w, "Every route belongs to an app.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 2, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tROUTE\tSERVICE\tAPP")
	for _, r := range routes {
		where := r.Domain + r.Path
		if r.Type == "tcp" {
			where = fmt.Sprintf("tcp:%d", r.Port)
		}
		app := "none"
		if r.ParentRef != "" {
			app = strings.TrimPrefix(r.ParentRef, ct.RouteParentRefPrefix) + " (deleted)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.FormattedID(), where, r.Service, app)
	}
	tw.Flush()
	fmt.Fprintln(w, "\nRemove one with flynn-host route:remove <id>.")
	return nil
}

var routeIDPattern = regexp.MustCompile(`^(http|tcp)/[0-9a-zA-Z-]+$`)

func removeOrphanRoute(w io.Writer, api orphanRouteAPI, id string) error {
	if !routeIDPattern.MatchString(id) {
		return errors.New("a route ID starts with http/ or tcp/: see flynn-host route:orphans")
	}
	if err := api.Delete("/routes/"+id, nil); err != nil {
		return err
	}
	fmt.Fprintf(w, "Route %s removed.\n", id)
	return nil
}
