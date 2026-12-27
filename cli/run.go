package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/cliutil"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/shutdown"
	"github.com/randy-girard/flynn/pkg/term"
)

func init() {
	runUsage := func(cmd string) string {
		return `usage: flynn ` + cmd + ` [-d] [-r <release>] [-e <entrypoint>] [-l] [--limits <limits>] [--profiles <profiles>] [--mounts-from <proc>] [--] <command> [<argument>...]

Run a job.

Options:
	-d, --detached        run job without connecting io streams (implies --enable-log)
	-r <release>          id of release to run (defaults to current app release)
	-e <entrypoint>       [DEPRECATED] overwrite the default entrypoint of the release's image
	-l, --enable-log      send output to log streams
	--limits <limits>     comma separated limits for the run job (see "flynn limit -h" for format)
	--profiles=<profiles> job profiles (comma separated)
	--mounts-from <proc>  process type to copy mounts from
`
	}
	register("ps:run", runRun, runUsage("ps:run")).optsFirst = true
	register("run", runRun, runUsage("run")).optsFirst = true
}

// Declared here for Windows portability
const SIGWINCH syscall.Signal = 28

func runRun(args *docopt.Args, client controller.Client) error {
	config := runConfig{
		App:        mustApp(),
		Detached:   args.Bool["--detached"],
		Release:    args.String["-r"],
		Args:       append([]string{args.String["<command>"]}, cliutil.List(args, "<argument>")...),
		ReleaseEnv: true,
		Exit:       true,
		DisableLog: !args.Bool["--detached"] && !args.Bool["--enable-log"],
		MountsFrom: args.String["--mounts-from"],
	}
	if config.Release == "" {
		release, err := client.GetAppRelease(config.App)
		if err == controller.ErrNotFound {
			return errors.New("No app release, specify a release with -release")
		}
		if err != nil {
			return err
		}
		if len(release.ArtifactIDs) == 0 {
			return errors.New("App release has no image, push a release first")
		}
		config.Release = release.ID
	}
	if e := args.String["-e"]; e != "" {
		fmt.Fprintln(os.Stderr, "WARN: The -e flag is deprecated and will be removed in future versions, use <command> as the entrypoint")
		config.Args = append([]string{e}, config.Args...)
	}
	if limits := args.String["--limits"]; limits != "" {
		config.Resources = resource.Defaults()
		resources, err := resource.ParseCSV(limits)
		if err != nil {
			return err
		}
		for typ, limit := range resources {
			config.Resources[typ] = limit
		}
	}
	if profiles := args.String["--profiles"]; profiles != "" {
		s := strings.Split(profiles, ",")
		config.Profiles = make([]host.JobProfile, len(s))
		for i, profile := range s {
			config.Profiles[i] = host.JobProfile(profile)
		}
	}
	return runJob(client, config)
}

type runConfig struct {
	App        string
	Detached   bool
	Release    string
	ReleaseEnv bool
	Artifacts  []string
	Args       []string
	Env        map[string]string
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	DisableLog bool
	Exit       bool
	Data       bool
	Resources  resource.Resources
	MountsFrom string
	Profiles   []host.JobProfile
	Partition  ct.PartitionType
	// Plugin is a plugin CLI job: the controller picks the release (Release
	// stays empty) and, for a plugin API task, mints the job's token.
	Plugin *ct.PluginJobRequest

	// DeprecatedArtifact is to support using an explicit artifact
	// with old clusters which don't accept multiple artifacts
	DeprecatedArtifact string
}

func refuseDatastoreAppJob(client controller.Client, appID string) error {
	if client == nil || appID == "" {
		return nil
	}
	app, err := client.GetApp(appID)
	if err != nil {
		return nil
	}
	return errIfDatastoreApp(app)
}

func errIfDatastoreApp(app *ct.App) error {
	if app != nil && app.Datastore() {
		return errors.New(ct.DatastoreJobExecMessage)
	}
	return nil
}

func runJob(client controller.Client, config runConfig) error {
	if err := refuseDatastoreAppJob(client, config.App); err != nil {
		return err
	}
	req := &ct.NewJob{
		Args:               config.Args,
		TTY:                config.Stdin == nil && config.Stdout == nil && term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd()) && !config.Detached,
		ReleaseID:          config.Release,
		ArtifactIDs:        config.Artifacts,
		DeprecatedArtifact: config.DeprecatedArtifact,
		Env:                config.Env,
		ReleaseEnv:         config.ReleaseEnv,
		DisableLog:         config.DisableLog,
		Data:               config.Data,
		Resources:          config.Resources,
		MountsFrom:         config.MountsFrom,
		Profiles:           config.Profiles,
		Partition:          config.Partition,
		Plugin:             config.Plugin,
	}

	// ensure slug apps from old clusters use /runner/init. A plugin job
	// names no release: the controller picks a plugin or resource image,
	// never a slug.
	if req.Plugin == nil {
		release, err := controller.ReleaseOfApp(client, config.App, req.ReleaseID)
		if err != nil {
			return err
		}
		req.Args = runJobArgs(release, req.Args)
	}

	// set deprecated Entrypoint and Cmd for old clusters
	if len(req.Args) > 0 {
		req.DeprecatedEntrypoint = []string{req.Args[0]}
	}
	if len(req.Args) > 1 {
		req.DeprecatedCmd = req.Args[1:]
	}

	if config.Stdin == nil {
		config.Stdin = os.Stdin
	}
	if config.Stdout == nil {
		config.Stdout = os.Stdout
	}
	if config.Stderr == nil {
		config.Stderr = os.Stderr
	}
	if req.TTY {
		if req.Env == nil {
			req.Env = make(map[string]string)
		}
		ws, err := term.GetWinsize(os.Stdin.Fd())
		if err != nil {
			return err
		}
		req.Columns = int(ws.Width)
		req.Lines = int(ws.Height)
		req.Env["COLUMNS"] = strconv.Itoa(int(ws.Width))
		req.Env["LINES"] = strconv.Itoa(int(ws.Height))
		req.Env["TERM"] = os.Getenv("TERM")
	}

	if config.Detached {
		job, err := client.RunJobDetached(config.App, req)
		if err != nil {
			return err
		}
		log.Println(job.ID)
		return nil
	}

	rwc, err := client.RunJobAttached(config.App, req)
	if err != nil {
		return err
	}
	defer rwc.Close()
	attachClient := cluster.NewAttachClient(rwc)

	var termState *term.State
	if req.TTY {
		termState, err = term.MakeRaw(os.Stdin.Fd())
		if err != nil {
			return err
		}
		// Restore the terminal if we return without calling os.Exit
		defer term.RestoreTerminal(os.Stdin.Fd(), termState)
		go func() {
			ch := make(chan os.Signal, 1)
			signal.Notify(ch, SIGWINCH)
			for range ch {
				ws, err := term.GetWinsize(os.Stdin.Fd())
				if err != nil {
					return
				}
				attachClient.ResizeTTY(ws.Height, ws.Width)
				attachClient.Signal(int(SIGWINCH))
			}
		}()
	}

	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		sig := <-ch
		attachClient.Signal(int(sig.(syscall.Signal)))
		time.Sleep(10 * time.Second)
		attachClient.Signal(int(syscall.SIGKILL))
	}()

	go func() {
		io.Copy(attachClient, config.Stdin)
		attachClient.CloseWrite()
	}()

	childDone := make(chan struct{})
	shutdown.BeforeExit(func() {
		<-childDone
	})
	exitStatus, err := attachClient.Receive(config.Stdout, config.Stderr)
	close(childDone)
	if err != nil {
		return err
	}
	if req.TTY {
		term.RestoreTerminal(os.Stdin.Fd(), termState)
	}
	if config.Exit {
		shutdown.ExitWithCode(exitStatus)
	}
	if exitStatus != 0 {
		return RunExitError(exitStatus)
	}
	return nil
}

// runJobArgs prepends /runner/init for slugrunner git deploys. Container-stack
// and docker-receive releases already run the image entrypoint as-is.
func runJobArgs(release *ct.Release, args []string) []string {
	if release == nil {
		return args
	}
	return release.RunJobArgs(args)
}

type RunExitError int

func (e RunExitError) Error() string {
	return fmt.Sprintf("remote job exited with status %d", e)
}
