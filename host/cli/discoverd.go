package cli

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/cluster"
)

func init() {
	Register("promote", runPromote, `
usage: flynn-host promote ADDR

Promotes a Flynn node to a member of the consensus cluster.
`)
	Register("demote", runDemote, `
usage: flynn-host demote [-f|--force] ADDR

Demotes a Flynn node, removing it from the consensus cluster.
`)
	Register("discover:remove", runDiscoverRemove, `
usage: flynn-host discover:remove [--force] <service>

Removes a service from discoverd: its instances, its leader and its metadata.
A service with running instances or with metadata is refused.

Options:
  --force  remove it anyway. Jobs that still run register again after a moment.
           The metadata is lost: for the platform Postgres it is the state that says
           which peer is the primary.
`)
}

func runDiscoverRemove(args *docopt.Args, client *cluster.Client) error {
	return removeDiscoverdService(os.Stdout, discoverd.DefaultClient, args.String["<service>"], args.Bool["--force"])
}

func removeDiscoverdService(w io.Writer, dd *discoverd.Client, name string, force bool) error {
	svc := dd.Service(name)
	instances, err := svc.Instances()
	if discoverd.IsNotFound(err) {
		return fmt.Errorf("discoverd has no service %s", name)
	} else if err != nil {
		return fmt.Errorf("read the instances of %s: %w", name, err)
	}
	meta, err := svc.GetMeta()
	if err != nil && !discoverd.IsNotFound(err) {
		return fmt.Errorf("read the metadata of %s: %w", name, err)
	}
	if !force && len(instances) > 0 {
		return fmt.Errorf("%s has %d running instances (flynn-host discover %s). Stop its jobs, or remove it with --force", name, len(instances), name)
	}
	if !force && err == nil && len(meta.Data) > 0 {
		return fmt.Errorf("%s has metadata, which would be lost (flynn-host discover --json %s). Remove it with --force", name, name)
	}
	if err := dd.RemoveService(name); err != nil {
		return err
	}
	fmt.Fprintf(w, "removed %s from discoverd (%d instances)\n", name, len(instances))
	return nil
}

func runPromote(args *docopt.Args, client *cluster.Client) error {
	addr, err := formatAddr(args.String["ADDR"])
	if err != nil {
		return err
	}
	dd := discoverd.NewClientWithURL(addr)
	if err := dd.Promote(addr); err != nil {
		return err
	}
	log.Println("Promoted peer", addr)
	log.Println("NOTE: If you have made changes to the peer set that you intend to be permanent you should update the discoverd environment variable DISCOVERD_PEERS to reflect this.")
	return nil
}

func runDemote(args *docopt.Args, client *cluster.Client) error {
	addr, err := formatAddr(args.String["ADDR"])
	if err != nil {
		return err
	}
	force := args.Bool["--force"]
	// first try to connect to the peer and gracefully demote it
	dd := discoverd.NewClientWithURL(addr)
	err = dd.Ping(addr)
	if err == nil {
		log.Println("Attempting to gracefully demote peer.")
		err = dd.Demote(addr)
	} else if !force {
		return errors.New("Failed to contact peer to attempt graceful demotion and --force not given.")
	}
	// if that fails and --force is given forcefully remove it
	// by instructing the raft leader to remove it from the raft peers directly
	if err != nil && force {
		leader, err := discoverd.DefaultClient.RaftLeader()
		if err != nil {
			return err
		}
		dd = discoverd.NewClientWithURL(leader.Host)
		if err := dd.RaftRemovePeer(addr); err != nil {
			return err
		}
		log.Println("Forcefully removed peer", addr)
		return nil
	} else if err != nil {
		return err
	}
	log.Println("Demoted peer", addr)
	log.Println("NOTE: If you have made changes to the peer set that you intend to be permanent you should update the discoverd environment variable DISCOVERD_PEERS to reflect this.")
	return nil
}

func formatAddr(addr string) (string, error) {
	if !strings.HasPrefix(addr, "http") {
		addr = "http://" + addr
	}
	parsed, err := url.Parse(addr)
	if err != nil {
		fmt.Println("error in parsing addr err:", err)
		return "", err
	}
	host, port, _ := net.SplitHostPort(parsed.Host)
	if host == "" {
		host = parsed.Host
	}
	if port == "" {
		port = "1111"
	}
	parsed.Host = net.JoinHostPort(host, port)
	return parsed.String(), nil
}
