package main

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cliutil"
)

func init() {
	register("env", runEnvList, `
usage: flynn env [-t <proc>]

List app environment variables.

Options:
	-t, --process-type=<proc>  read env for specified process type

Examples:

	$ flynn env
	BAZ=foobar
	FOO=bar
`)
	register("env:set", runEnvSet, `
usage: flynn env:set [-t <proc>] <var>=<val>...

Set app environment variables.

Options:
	-t, --process-type=<proc>  set env for specified process type

Examples:

	$ flynn env:set FOO=bar BAZ=foobar
	Created release 5058ae7964f74c399a240bdd6e7d1bcb.

Variables owned by an attached resource, including FLYNN_<RESOURCE>_* keys,
cannot be changed while that resource is attached.

The command returns after the new release is created. If another deploy is
already running, this one is queued and runs next.
`)
	register("env:unset", runEnvUnset, `
usage: flynn env:unset [-t <proc>] <var>...

Unset app environment variables.

Options:
	-t, --process-type=<proc>  unset env for specified process type

Examples:

	$ flynn env:unset FOO
	Created release b1bbd9bc76d6436ea2fd245300bce72e.

Variables owned by an attached resource, including FLYNN_<RESOURCE>_* keys,
cannot be removed while that resource is attached.

The command returns after the new release is created. If another deploy is
already running, this one is queued and runs next.
`)
	register("env:get", runEnvGet, `
usage: flynn env:get [-t <proc>] <var>

Get an app environment variable.

Options:
	-t, --process-type=<proc>  read env for specified process type

Examples:

	$ flynn env:get -t web FOO
	bar
`)
}

var envProc string

func envProcessType(args *docopt.Args) {
	envProc = args.String["--process-type"]
}

func runEnvList(args *docopt.Args, client controller.Client) error {
	envProcessType(args)

	release, err := client.GetAppRelease(mustApp())
	if err == controller.ErrNotFound {
		return nil
	}
	if err != nil {
		return err
	}

	if envProc != "" {
		if release.Env == nil {
			release.Env = make(map[string]string)
		}
		for k, v := range release.Processes[envProc].Env {
			release.Env[k] = v
		}
	}

	vars := make([]string, 0, len(release.Env))
	for k, v := range release.Env {
		vars = append(vars, k+"="+v)
	}
	sort.Strings(vars)

	for _, v := range vars {
		fmt.Println(v)
	}
	return nil
}

func runEnvSet(args *docopt.Args, client controller.Client) error {
	envProcessType(args)
	pairs := cliutil.List(args, "<var>=<val>")
	env := make(map[string]*string, len(pairs))
	for _, s := range pairs {
		v := strings.SplitN(s, "=", 2)
		if len(v) != 2 {
			return fmt.Errorf("invalid var format: %q", s)
		}
		env[v[0]] = &v[1]
	}
	if err := rejectEnvSetAttachedURLs(client, mustApp(), env); err != nil {
		return err
	}
	id, err := setEnv(client, envProc, env)
	if err != nil {
		return err
	}
	log.Printf("Created release %s.", id)
	return nil
}

func runEnvUnset(args *docopt.Args, client controller.Client) error {
	envProcessType(args)
	vars := cliutil.List(args, "<var>")
	env := make(map[string]*string, len(vars))
	for _, s := range vars {
		env[s] = nil
	}
	if err := rejectEnvSetAttachedURLs(client, mustApp(), env); err != nil {
		return err
	}
	id, err := setEnv(client, envProc, env)
	if err != nil {
		return err
	}
	log.Printf("Created release %s.", id)
	return nil
}

func runEnvGet(args *docopt.Args, client controller.Client) error {
	envProcessType(args)
	arg := cliutil.String(args, "<var>")
	if arg == "" {
		return errors.New("missing var")
	}
	release, err := client.GetAppRelease(mustApp())
	if err == controller.ErrNotFound {
		return errors.New("no app release found")
	}
	if err != nil {
		return err
	}

	if _, ok := release.Processes[envProc]; envProc != "" && !ok {
		return fmt.Errorf("process type %q not found in release %s", envProc, release.ID)
	}

	if v, ok := release.Processes[envProc].Env[arg]; ok {
		fmt.Println(v)
		return nil
	}

	if v, ok := release.Env[arg]; ok {
		fmt.Println(v)
		return nil
	}

	return fmt.Errorf("var %q not found in release %q", arg, release.ID)
}

func setEnv(client controller.Client, proc string, env map[string]*string) (string, error) {
	return setAppEnv(client, mustApp(), proc, env)
}

// setAppEnv is setEnv for the app appRef (name or ID) instead of the
// selected app.
func setAppEnv(client controller.Client, appRef, proc string, env map[string]*string) (string, error) {
	app, err := client.GetApp(appRef)
	if err != nil {
		return "", err
	}
	release, err := headReleaseToCopy(client, app)
	if err == controller.ErrNotFound {
		release = &ct.Release{}
		if proc != "" {
			release.Processes = make(map[string]ct.ProcessType)
			release.Processes[proc] = ct.ProcessType{}
		}
	} else if err != nil {
		return "", err
	}

	var dest map[string]string
	if proc != "" {
		if _, ok := release.Processes[proc]; !ok {
			return "", fmt.Errorf("process %q in release %s not found", proc, release.ID)
		}
		if release.Processes[proc].Env == nil {
			p := release.Processes[proc]
			p.Env = make(map[string]string, len(env))
			release.Processes[proc] = p
		}
		dest = release.Processes[proc].Env
	} else {
		if release.Env == nil {
			release.Env = make(map[string]string, len(env))
		}
		dest = release.Env
	}
	for k, v := range env {
		if v == nil {
			delete(dest, k)
		} else {
			dest[k] = *v
		}
	}

	release.ID = ""
	if err := client.CreateRelease(app.ID, release); err != nil {
		return "", err
	}
	d, err := rollOutEnvRelease(client, app.ID, release)
	if err != nil {
		return "", fmt.Errorf("created release %s, but it was not deployed: %w", release.ID, err)
	}
	if d != nil && d.FinishedAt == nil {
		if d.Status == "queued" {
			log.Println("Deploy queued behind the in-progress deploy.")
		} else {
			log.Println("The release is deploying in the background. `flynn deploy` shows whether it failed.")
		}
	}
	return release.ID, nil
}

// headReleaseToCopy is the release that a change of the env or the limits of app starts
// from. That of another app is refused: the copy would give app its image and env.
func headReleaseToCopy(client controller.Client, app *ct.App) (*ct.Release, error) {
	release, err := controller.HeadRelease(client, app.ID)
	if err != nil {
		return nil, err
	}
	return release, refuseReleaseOfAnotherApp(app, release)
}

// refuseReleaseOfAnotherApp is for an app that runs the release of another one since
// before CORE-18. An older controller does not say whose release it is.
func refuseReleaseOfAnotherApp(app *ct.App, release *ct.Release) error {
	if release == nil || release.AppID == "" || release.AppID == app.ID {
		return nil
	}
	return fmt.Errorf("release %s of %s belongs to another app, and this command would copy its image and env. Deploy a release of its own first: `flynn -a %s release:rollback -y <own-release-id>` (`flynn -a %s release` lists them), or push a new build, which starts without that env. A cluster admin finds such apps with `flynn-host cross-app:check`",
		release.ID, app.Name, app.Name, app.Name)
}

// rollOutEnvRelease makes release current. Env-only releases (no image/slug)
// are stored with SetAppRelease so resource:add / env:set work before the first
// git push and do not start tenant jobs. Releases with artifacts deploy.
func rollOutEnvRelease(client controller.Client, appID string, release *ct.Release) (*ct.Deployment, error) {
	if release == nil || release.ID == "" {
		return nil, fmt.Errorf("missing release")
	}
	if len(release.ArtifactIDs) == 0 {
		return nil, client.SetAppRelease(appID, release.ID)
	}
	return client.CreateDeployment(appID, release.ID)
}
