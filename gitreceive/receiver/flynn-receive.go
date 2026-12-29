package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/controller/buildadmit"
	"github.com/randy-girard/flynn/controller/buildtoken"
	controller "github.com/randy-girard/flynn/controller/client"
	"github.com/randy-girard/flynn/controller/tokensigner"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/appmanifest"
	"github.com/randy-girard/flynn/pkg/blobstoreauth"
	"github.com/randy-girard/flynn/pkg/buildlock"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/dockerimage"
	"github.com/randy-girard/flynn/pkg/githubapp"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/shutdown"
	"github.com/randy-girard/flynn/pkg/version"
	router "github.com/randy-girard/flynn/router/types"
)

func init() {
	log.SetFlags(0)
}

const qemuTranslationNotice = "-----> Notice: qemu-user is translating x86_64 Heroku buildpack/Node binaries on this arm64 host (slower than native amd64)\n"

func printQemuTranslationNotice(w io.Writer) {
	if runtime.GOARCH != "arm64" {
		return
	}
	fmt.Fprint(w, qemuTranslationNotice)
}

type appBuildingStore interface {
	GetApp(string) (*ct.App, error)
	UpdateAppMeta(*ct.App) error
}

// watchGitHangup ends the receive process when the git client's session
// drops. sshd delivers SIGHUP; the default action skips defers and would
// leave the app marked building until the meta TTL.
func watchGitHangup() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	go func() {
		<-ch
		fmt.Println("-----> Build cancelled")
		shutdown.Exit()
	}()
}

// metaAppBuildFailed is set when a git push ends without a deploy and cleared
// when the next push starts or succeeds. The pipeline card reads it because
// slugbuilder jobs started on the host are not stored in the controller.
const metaAppBuildFailed = "flynn-controller.build-failed"

func markAppBuilding(store appBuildingStore, app *ct.App) error {
	if store == nil || app == nil {
		return nil
	}
	// The update replaces all meta, and app can be from before a long wait.
	current, err := store.GetApp(app.ID)
	if err != nil {
		return err
	}
	app.Meta = current.Meta
	app.Meta = ct.MarkAppBuildingMeta(app.Meta)
	delete(app.Meta, metaAppBuildFailed)
	return store.UpdateAppMeta(app)
}

// buildStore is the controller for one build: app meta and the build lease, and
// what a build that waited for the lease has to know.
type buildStore interface {
	appBuildingStore
	buildlock.Store
	GetAppRelease(appID string) (*ct.Release, error)
	GetJob(appID, jobID string) (*ct.Job, error)
}

// errOvertaken ends a GitHub deploy when a newer one was deployed before it.
var errOvertaken = errors.New("a newer commit is deployed already")

// beginBuild takes the app's build lease, unless gitreceive holds it for
// this push (buildlock.HolderEnv), then marks the app building (EDGE-09). A
// preview push while another build runs is refused before it touches the app, so
// it cannot clear that build's marker or race its release. A GitHub deploy waits
// for that build, because nobody would start it again. finish clears the marker
// and then drops the lease; it runs once.
func beginBuild(store buildStore, app *ct.App, meta map[string]string) (finish func(failed bool), err error) {
	var lease *buildlock.Lease
	if strings.TrimSpace(os.Getenv(buildlock.HolderEnv)) == "" {
		var held *ct.BuildLockHeldError
		lease, err = buildlock.Acquire(store, app.ID, buildDescription(meta), buildlock.DefaultTTL)
		if errors.As(err, &held) && isGitHubDeploy(meta) {
			fmt.Printf("-----> Waiting: %s\n", held)
			lease, err = waitForLease(store, app, meta)
		}
		switch {
		case err == nil:
			if isGitHubDeploy(meta) && overtaken(store, app, meta) {
				lease.Release()
				return nil, errOvertaken
			}
		case errors.As(err, &held):
			return nil, fmt.Errorf("%s. Wait for it to finish, then deploy again", held)
		case noLeaseHere(err):
			fmt.Printf("-----> WARN: building without the app's build lock: %s\n", err)
		default:
			return nil, fmt.Errorf("could not take the build lock for %s: %s", app.Name, err)
		}
	}
	if err := markAppBuilding(store, app); err != nil {
		fmt.Printf("-----> WARN: could not mark app as building: %s\n", err)
	}
	var once sync.Once
	return func(failed bool) {
		once.Do(func() {
			if err := finishAppBuild(store, app, failed); err != nil {
				fmt.Printf("-----> WARN: could not update build status: %s\n", err)
			}
			lease.Release()
		})
	}, nil
}

// noLeaseHere says that err comes from an older controller, or from a credential
// that may not take the lease.
func noLeaseHere(err error) bool {
	var jsonErr httphelper.JSONError
	return errors.Is(err, buildlock.ErrUnsupported) || errors.As(err, &jsonErr) && jsonErr.Code == httphelper.ForbiddenErrorCode
}

// waitForLease asks for the build lease until it is free. The controller can be
// away for a part of the wait.
func waitForLease(store buildStore, app *ct.App, meta map[string]string) (*buildlock.Lease, error) {
	for end := time.Now().Add(buildLockWait); ; {
		time.Sleep(buildLockPoll)
		lease, err := buildlock.Acquire(store, app.ID, buildDescription(meta), buildlock.DefaultTTL)
		if err == nil || noLeaseHere(err) || time.Now().After(end) {
			return lease, err
		}
	}
}

// overtaken says whether the app runs a deploy of the same branch that was
// started after this one. Jobs do not get the lease in the order they were
// started. When that order is not known (a job of an older controller), a deploy
// goes on: an old commit is better than a new one that is lost.
func overtaken(store buildStore, app *ct.App, meta map[string]string) bool {
	release, err := store.GetAppRelease(app.ID)
	if err != nil || release.Meta["taffy_job"] == "" || release.Meta["branch"] != meta["branch"] {
		return false
	}
	live, ok := launchedAt(store, release.Meta["taffy_job"])
	if !ok {
		return false
	}
	mine, ok := launchedAt(store, meta["taffy_job"])
	return ok && mine.Before(live)
}

func launchedAt(store buildStore, taffyJob string) (time.Time, bool) {
	job, err := store.GetJob("taffy", taffyJob)
	if err != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, job.Meta[ct.MetaJobLaunchedAt])
	return at, err == nil
}

// buildLockWait is how long a GitHub deploy waits for another build of the app:
// a build can wait for a slot and then run, each for maxBuildTimeout at most.
var (
	buildLockWait = 2 * maxBuildTimeout
	buildLockPoll = 5 * time.Second
)

// isGitHubDeploy says whether taffy started this build for a GitHub repository.
func isGitHubDeploy(meta map[string]string) bool {
	return meta["github"] == "true" || meta["taffy_job"] != ""
}

// buildDescription names a build in the message a refused push prints.
func buildDescription(meta map[string]string) string {
	switch {
	case isGitHubDeploy(meta):
		return "a GitHub deploy"
	case meta["flynn-preview"] == "true":
		return "a preview deploy"
	case meta["git"] == "true":
		return "a git push"
	default:
		return "a deploy"
	}
}

func clearAppBuilding(store appBuildingStore, app *ct.App) error {
	return finishAppBuild(store, app, false)
}

func finishAppBuild(store appBuildingStore, app *ct.App, failed bool) error {
	if store == nil || app == nil || app.ID == "" {
		return nil
	}
	current, err := store.GetApp(app.ID)
	if err != nil || current == nil {
		current = app
	}
	if current.Meta == nil {
		current.Meta = map[string]string{}
	}
	delete(current.Meta, ct.MetaAppBuilding)
	if failed {
		if strings.TrimSpace(current.Meta[metaAppBuildFailed]) == "" {
			current.Meta[metaAppBuildFailed] = time.Now().UTC().Format(time.RFC3339)
		}
	} else {
		delete(current.Meta, metaAppBuildFailed)
	}
	return store.UpdateAppMeta(current)
}

const (
	stackHeroku24  = "heroku-24"
	stackContainer = "container"

	blobstoreURL = "http://blobstore.discoverd"

	// buildTokenPath is where the minted, app-scoped build token is mounted
	// (root-only, read-only) inside slug/dockerbuilder jobs. create-artifact
	// reads it and authenticates to the controller/tarreceive with a bearer
	// token instead of the cluster-wide CONTROLLER_KEY.
	buildTokenPath = buildadmit.TokenPath

	// defaultBuildTimeout is the build timeout used when no override is
	// configured. It bounds how long a single build may run and also the
	// lifetime of the minted build token (a token only needs to outlive the
	// build that uses it).
	defaultBuildTimeout = 15 * time.Minute

	// maxBuildTimeout is the cluster-wide ceiling for a build. An operator
	// override (FLYNN_BUILD_TIMEOUT) is clamped to this. Because the token TTL
	// is derived from the same value, the authorizer's ACCESS_TOKEN_MAX_VALIDITY
	// applies independently on top, so a misconfigured or malicious override can
	// never produce a longer-lived token than policy allows.
	maxBuildTimeout = buildadmit.MaxPendingWait

	// buildTimeoutEnv lets an operator adjust the build timeout per app
	// (e.g. `flynn -a gitreceive env set FLYNN_BUILD_TIMEOUT=25m` for a
	// cluster-wide default, or on the app being built). The value is a Go
	// duration string; it is clamped to maxBuildTimeout. This single knob drives
	// both the build kill-timeout and the minted build-token TTL.
	buildTimeoutEnv = "FLYNN_BUILD_TIMEOUT"
)

// resolveBuildTimeout determines the build timeout, preferring the
// FLYNN_BUILD_TIMEOUT override from the app's release env, then the receiver's
// own process env (a gitreceive app-level default), then the built-in default.
// The result is always clamped to (0, maxBuildTimeout]. The same value bounds
// build execution and the minted token's TTL.
func resolveBuildTimeout(releaseEnv map[string]string) time.Duration {
	raw := releaseEnv[buildTimeoutEnv]
	if raw == "" {
		raw = os.Getenv(buildTimeoutEnv)
	}
	timeout := defaultBuildTimeout
	if raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			timeout = d
		} else {
			fmt.Printf("-----> WARN: ignoring invalid %s=%q, using default %s\n", buildTimeoutEnv, raw, defaultBuildTimeout)
		}
	}
	if timeout > maxBuildTimeout {
		timeout = maxBuildTimeout
	}
	return timeout
}

// buildSigner returns the token signer configured via ACCESS_TOKEN_SIGNING_KEY,
// or nil (no error) when scoped build tokens are not fully configured.
// applyBuildCredential then fails the build; CONTROLLER_KEY is never copied
// into slugbuilder/dockerbuilder env. Both the signing key and the matching
// public verify key (ACCESS_TOKEN_KEY, which controller and tarreceive need)
// must be present and form a valid keypair before minting tokens; a mismatched
// pair (e.g. after a partial cluster update) would otherwise produce bearer
// tokens the controller rejects with 401.
func buildSigner() (*tokensigner.Signer, error) {
	publicKey := os.Getenv("ACCESS_TOKEN_KEY")
	if publicKey == "" {
		return nil, nil
	}
	signer, err := tokensigner.ParseSigningKey(os.Getenv("ACCESS_TOKEN_SIGNING_KEY"))
	if err != nil || signer == nil {
		return nil, err
	}
	if !tokensigner.KeyPairValid(publicKey, os.Getenv("ACCESS_TOKEN_SIGNING_KEY")) {
		return nil, nil
	}
	return signer, nil
}

// buildTokenUserID is the rate-limit identity a build credential carries in
// UserId: "build:" plus the owner (see buildtoken.RateLimitID). It is not a
// user id.
func buildTokenUserID(app *ct.App) string {
	return buildtoken.RateLimitID(app)
}

// mintBuildToken signs a short-lived AccessToken scoped to a single app and the
// build:artifacts action. The controller calls the same helper when a compile
// is about to start. gitreceive keeps this wrapper for the credential tests.
func mintBuildToken(signer *tokensigner.Signer, app *ct.App, ttl time.Duration) (string, error) {
	return buildtoken.Mint(signer, app, ttl)
}

// applyBuildCredential delivers the build credential to a job. It mints an
// app-scoped token and mounts it at a root-only secret path, then removes
// CONTROLLER_KEY from the job env if a caller still set it. The scoped token
// authenticates to the controller, tarreceive, and blobstore slug/tarreceive
// paths. A missing signing key fails the build; cluster-admin CONTROLLER_KEY
// is never left in build job environment.
func applyBuildCredential(signer *tokensigner.Signer, job *host.Job, app *ct.App, releaseEnv map[string]string) error {
	if job != nil && job.Config.Env != nil {
		delete(job.Config.Env, "CONTROLLER_KEY")
		delete(job.Config.Env, "AUTH_KEY")
		delete(job.Config.Env, "FLYNN_RECEIVE_TOKEN")
		delete(job.Config.Env, "ACCESS_TOKEN_SIGNING_KEY")
		delete(job.Config.Env, "ACCESS_TOKEN_PRIVATE_KEY")
	}
	if signer == nil {
		return fmt.Errorf("ACCESS_TOKEN_SIGNING_KEY is required to mint a scoped build token; CONTROLLER_KEY is no longer placed in build job environment")
	}
	token, err := mintBuildToken(signer, app, resolveBuildTimeout(releaseEnv))
	if err != nil {
		return err
	}
	job.Config.Secrets = append(job.Config.Secrets, host.ContainerSecret{
		Path: buildTokenPath,
		Data: []byte(token),
	})
	return nil
}

// addBuildCacheEnv sets BUILD_CACHE_URL (read-only) and BUILD_CACHE_PUT_URL
// (write-only) for the app's cache object (name is "cache" or "docker-cache").
// Both are signed with a key derived from the cluster key, scoped to the app,
// object and operation, and expire after blobstoreauth.CacheTokenTTL. The
// builders keep them away from buildpack code.
func addBuildCacheEnv(env map[string]string, appID, key, name string, now time.Time) {
	exp := now.Add(blobstoreauth.CacheTokenTTL)
	env["BUILD_CACHE_URL"] = blobstoreauth.SignedCacheURL(blobstoreURL, appID, name, blobstoreauth.CacheRead, exp, key)
	env["BUILD_CACHE_PUT_URL"] = blobstoreauth.SignedCacheURL(blobstoreURL, appID, name, blobstoreauth.CacheWrite, exp, key)
}

func parsePairs(args *docopt.Args, str string) (map[string]string, error) {
	pairs := args.All[str].([]string)
	item := make(map[string]string, len(pairs))
	for _, s := range pairs {
		v := strings.SplitN(s, "=", 2)
		if len(v) != 2 {
			return nil, fmt.Errorf("invalid var format: %q", s)
		}
		item[v[0]] = v[1]
	}
	return item, nil
}

func main() {
	if err := run(); err != nil {
		if msg := exitMessage(err); msg != "" {
			log.Println(msg)
		}
		os.Exit(1)
	}
}

// errNoArchive says that nothing was sent to build: the pre-receive hook refused the push
// while it made the archive, and has printed why.
var errNoArchive = errors.New("no archive to build")

// exitMessage is what main prints before it exits, if anything.
func exitMessage(err error) string {
	if errors.Is(err, errNoArchive) {
		return ""
	}
	return "ERROR: " + err.Error()
}

func controllerClient() (controller.Client, error) {
	if tok := strings.TrimSpace(os.Getenv("FLYNN_RECEIVE_TOKEN")); tok != "" {
		return controller.NewClientWithToken("", tok)
	}
	return controller.NewClient("", os.Getenv("CONTROLLER_KEY"))
}

// manifestControllerClient is the credential the flynn-app.json applier calls
// the controller with. It starts by reading GET /plugin-catalog and reads
// GET /acme/config: user-session routes that only a user token or the cluster
// key may reach. A gitreceive:build token is never user-bound, so an applier
// on the receive token is refused with 403 and the push dies before the build
// (TestBuildCredentialIsNotUserSession in controller keeps that invariant).
// gitreceive already holds CONTROLLER_KEY for its cluster-level work, so the
// applier uses it; every other receiver call stays on the scoped token.
// With no key (a gitreceive release that did not export one) fall back to the
// receive token.
func manifestControllerClient(uri string) (controller.Client, error) {
	if key := strings.TrimSpace(os.Getenv("CONTROLLER_KEY")); key != "" {
		return controller.NewClient(uri, key)
	}
	if tok := strings.TrimSpace(os.Getenv("FLYNN_RECEIVE_TOKEN")); tok != "" {
		return controller.NewClientWithToken(uri, tok)
	}
	return controller.NewClient(uri, os.Getenv("CONTROLLER_KEY"))
}

func run() error {
	client, err := controllerClient()
	if err != nil {
		return fmt.Errorf("Unable to connect to controller: %s", err)
	}

	usage := `
Usage: flynn-receiver <app> <rev> [-e <var>=<val>]... [-m <key>=<val>]...

Options:
	-e,--env <var>=<val>
	-m,--meta <key>=<val>
`[1:]
	args, _ := docopt.Parse(usage, nil, true, version.String(), false)

	appName := args.String["<app>"]
	env, err := parsePairs(args, "--env")
	if err != nil {
		return err
	}
	meta, err := parsePairs(args, "--meta")
	if err != nil {
		return err
	}

	app, err := client.GetApp(appName)
	if err == controller.ErrNotFound {
		return fmt.Errorf("Unknown app %q", appName)
	} else if err != nil {
		return fmt.Errorf("Error retrieving app: %s", err)
	}
	// os.Exit from a signal skips defers. BeforeExit still runs, including when
	// the git client hangs up (Ctrl+C), so the dashboard drops "compiling".
	// A push that does not deploy leaves a failed timestamp for the card.
	buildOK := false
	finish, err := beginBuild(client, app, meta)
	if errors.Is(err, errOvertaken) {
		fmt.Printf("-----> Not deployed: %s\n", err)
		return nil
	}
	if err != nil {
		return err
	}
	finishBuild := func() { finish(!buildOK) }
	shutdown.BeforeExit(finishBuild)
	watchGitHangup()
	defer finishBuild()
	progress := openAppProgressLog(app.ID, os.Stdout)
	defer progress.Close()
	prevOut := receiveOut
	receiveOut = progress
	defer func() { receiveOut = prevOut }()
	base, err := pushBase(client, app, env)
	if err != nil {
		return err
	}
	if base.foreign != "" {
		receivePrintf("-----> %s\n", controller.ForeignReleaseNote(app.Name, base.foreign))
	}
	prevRelease, releaseEnv := base.release, base.env

	buildInput = nil
	resetFlynnTree()
	skipDefaultScale = false
	afterDeploy = nil
	if err := prepareReceiveManifest(app, releaseEnv, args.String["<rev>"], meta); err != nil {
		cleanupBuildInput()
		return err
	}
	defer cleanupBuildInput()
	if skipDefaultScale || afterDeploy != nil {
		// prepareReceiveManifest may have written a release. Rebuild the env
		// the slug will copy so add-on URLs and generated secrets are present,
		// then re-apply -e from this push.
		if next, err := pushBase(client, app, env); err == nil {
			prevRelease, releaseEnv = next.release, next.env
		}
	}
	if base.keepsScale(client, app) {
		skipDefaultScale = true
	}

	stack, err := resolveStack(releaseEnv)
	if err != nil {
		return err
	}
	tree, err := flynnTree()
	if err != nil {
		return err
	}
	if err := rejectFlynnYml(stack, flynnYmlPresent(tree)); err != nil {
		return err
	}

	var deployErr error
	switch stack {
	case stackContainer:
		deployErr = deployContainer(client, app, prevRelease, args, releaseEnv, meta, env)
	default:
		deployErr = deployBuildpack(client, app, prevRelease, args, releaseEnv, meta, stack)
	}
	if deployErr == nil {
		buildOK = true
	}
	return deployErr
}

// resolveStack returns the build stack for a release, defaulting to heroku-24
// when FLYNN_STACK is unset. It errors on unknown stack values.
func resolveStack(releaseEnv map[string]string) (string, error) {
	stack := stackHeroku24
	if s := releaseEnv["FLYNN_STACK"]; s != "" {
		stack = s
	}
	switch stack {
	case stackHeroku24, stackContainer:
		return stack, nil
	default:
		return "", fmt.Errorf("Unknown FLYNN_STACK: %q", stack)
	}
}

type clusterPolicyStore interface {
	GetClusterPolicy() (*ct.ClusterPolicy, error)
}

// allowedBuildpacks returns the cluster policy's buildpack allowlist as the
// space-separated FLYNN_ALLOWED_BUILDPACKS value for slugbuilder. It is empty
// (no restriction) for system apps or when the policy is not enforced.
func allowedBuildpacks(store clusterPolicyStore, app *ct.App) (string, error) {
	if app == nil || app.System() {
		return "", nil
	}
	pol, err := store.GetClusterPolicy()
	if err != nil {
		return "", err
	}
	if !pol.Enforced {
		return "", nil
	}
	return strings.Join(pol.AllowedBuildpacks, " "), nil
}

// processCommandsFromMeta reads Procfile commands stored on the slug artifact.
// Older slugs only have process type names; those get empty command strings.
func processCommandsFromMeta(meta map[string]string) map[string]string {
	cmds := map[string]string{}
	if meta == nil {
		return cmds
	}
	if raw := strings.TrimSpace(meta["slugbuilder.process_commands"]); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cmds); err != nil {
			cmds = map[string]string{}
		}
	}
	if cmds == nil {
		cmds = map[string]string{}
	}
	if types := meta["slugbuilder.process_types"]; types != "" {
		for _, t := range strings.Split(types, ",") {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if _, ok := cmds[t]; !ok {
				cmds[t] = ""
			}
		}
	}
	return cmds
}

// slugReleaseProcesses copies existing process types from the previous release
// and stamps first-seen types with the small runtime. They run the slug, not the
// image that a flynn.yml with several images gave them (CORE-90).
func slugReleaseProcesses(commands map[string]string, prev *ct.Release, appName string) map[string]ct.ProcessType {
	var prevProcs map[string]ct.ProcessType
	if prev != nil {
		prevProcs = prev.Processes
	}
	procs := make(map[string]ct.ProcessType)
	for t, cmd := range commands {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		proc, existed := prevProcs[t]
		proc.Artifact = ""
		proc.Args = []string{"/runner/init", "start", t}
		if c := strings.TrimSpace(cmd); c != "" {
			proc.Command = c
		}
		if !existed {
			proc.RuntimeProfile = resource.ProfileSmall
		}
		if (t == "web" || strings.HasSuffix(t, "-web")) && proc.Service == "" {
			proc.Service = appName + "-" + t
			proc.Ports = []ct.Port{{
				Port:  8080,
				Proto: "tcp",
				Service: &host.Service{
					Name:   proc.Service,
					Create: true,
					Check:  &host.HealthCheck{Type: "tcp"},
				},
			}}
		}
		procs[t] = proc
	}
	if sb, ok := prevProcs["slugbuilder"]; ok {
		sb.Artifact = ""
		procs["slugbuilder"] = sb
	}
	return procs
}

// scrubReleaseEnv removes cluster-root credentials before they are copied
// onto a user release or into the slug. The receiver process may still hold
// CONTROLLER_KEY for the build-cache HMAC. That value must not land in the
// release the slug runs with.
func scrubReleaseEnv(env map[string]string) {
	if env == nil {
		return
	}
	for _, k := range []string{
		"CONTROLLER_KEY",
		"AUTH_KEY",
		"FLYNN_RECEIVE_TOKEN",
		"ACCESS_TOKEN_SIGNING_KEY",
		"ACCESS_TOKEN_PRIVATE_KEY",
	} {
		delete(env, k)
	}
}

// addSSHClientEnv forwards the cluster SSH client key to the build job only for
// apps the operator opted in (BUILD-08). SSH_CLIENT_KEY_APPS is "*" (every app,
// i.e. single-tenant mode) or a comma-separated list of app names or IDs. With
// it unset no app, whatever its buildpack, sees the cluster key.
func addSSHClientEnv(jobEnv map[string]string, app *ct.App, getenv func(string) string) {
	if !sshClientKeyAllowed(getenv("SSH_CLIENT_KEY_APPS"), app) {
		return
	}
	for _, k := range []string{"SSH_CLIENT_KEY", "SSH_CLIENT_HOSTS"} {
		if v := getenv(k); v != "" {
			jobEnv[k] = v
		}
	}
}

func sshClientKeyAllowed(apps string, app *ct.App) bool {
	for _, a := range strings.Split(apps, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if a == "*" || a == app.ID || a == app.Name {
			return true
		}
	}
	return false
}

// pushStart is what a push starts from.
type pushStart struct {
	release *ct.Release       // empty when the app has none of its own
	env     map[string]string // of release, with that of the push
	foreign string            // the release of another app that the app runs
}

// keepsScale is true when the deploy takes the scale over from the release of
// another app. finishDeploy knows only releases of the app itself.
func (p pushStart) keepsScale(client controller.Client, app *ct.App) bool {
	if p.foreign == "" {
		return false
	}
	_, err := client.GetFormation(app.ID, p.foreign)
	return err != controller.ErrNotFound
}

func pushBase(client controller.Client, app *ct.App, pushEnv map[string]string) (pushStart, error) {
	release, foreign, err := controller.OwnHeadRelease(client, app.ID)
	if err == controller.ErrNotFound || err == nil && release == nil {
		release = &ct.Release{}
	} else if err != nil {
		return pushStart{}, fmt.Errorf("Error getting current app release: %s", err)
	}
	env := make(map[string]string, len(release.Env)+len(pushEnv))
	for k, v := range release.Env {
		env[k] = v
	}
	for k, v := range pushEnv {
		env[k] = v
	}
	return pushStart{release, env, foreign}, nil
}

func deployBuildpack(client controller.Client, app *ct.App, prevRelease *ct.Release, args *docopt.Args, releaseEnv map[string]string, meta map[string]string, stackName string) error {
	scrubReleaseEnv(releaseEnv)
	slugbuilderImageID := os.Getenv("SLUGBUILDER_24_IMAGE_ID")
	slugrunnerImageID := os.Getenv("SLUGRUNNER_24_IMAGE_ID")
	cfStackName := "cflinuxfs4"

	slugBuilder, err := client.GetArtifact(slugbuilderImageID)
	if err != nil {
		return fmt.Errorf("Error getting slugbuilder image: %s", err)
	}

	slugRunnerID := slugrunnerImageID
	if _, err := client.GetArtifact(slugRunnerID); err != nil {
		return fmt.Errorf("Error getting slugrunner image: %s", err)
	}

	fmt.Printf("-----> Building %s...\n", app.Name)
	printQemuTranslationNotice(os.Stdout)

	slugImageID := random.UUID()
	jobEnv := map[string]string{
		"SLUG_IMAGE_ID":  slugImageID,
		"SOURCE_VERSION": args.String["<rev>"],
		"STACK":          stackName,
		"CF_STACK":       cfStackName,
	}
	addBuildCacheEnv(jobEnv, app.ID, os.Getenv("CONTROLLER_KEY"), "cache", time.Now())
	if buildpackURL, ok := releaseEnv["BUILDPACK_URL"]; ok {
		jobEnv["BUILDPACK_URL"] = buildpackURL
	}
	allowed, err := allowedBuildpacks(client, app)
	if err != nil {
		return fmt.Errorf("Error getting cluster policy: %s", err)
	}
	if allowed != "" {
		jobEnv["FLYNN_ALLOWED_BUILDPACKS"] = allowed
	}
	addSSHClientEnv(jobEnv, app, os.Getenv)

	resources := resource.Defaults()
	if sb, ok := prevRelease.Processes["slugbuilder"]; ok && sb.Resources != nil {
		resources = sb.Resources
	} else if rawLimit := os.Getenv("SLUGBUILDER_DEFAULT_MEMORY_LIMIT"); rawLimit != "" {
		if limit, err := resource.ParseLimit(resource.TypeMemory, rawLimit); err == nil {
			resources[resource.TypeMemory] = resource.Spec{Limit: &limit, Request: &limit}
		}
	}

	gitOut := newGitPushFilter(syncStdout(os.Stdout))
	placeholderID, err := runScheduledBuild(client, app, prevRelease, slugBuilder, jobEnv, "slugbuilder", []string{"/builder/build.sh"}, resources, releaseEnv, gitOut, gitOut)
	if err != nil {
		gitOut.flush()
		return fmt.Errorf("Build failed: %s", err)
	}
	gitOut.flush()

	artifact, err := client.GetArtifact(slugImageID)
	if err != nil {
		return fmt.Errorf("Error getting slug image: %s", err)
	}
	receivePrintf("-----> Creating release...\n")

	release := slugRelease(app.Name, prevRelease, slugRunnerID, slugImageID, releaseEnv, meta, stackName, artifact.Meta)
	return finishDeploy(client, app, prevRelease, release, release.Processes, placeholderID)
}

// stripCloneURL takes credentials out of the clone_url of a release. It covers
// what an older taffy or GitHub plugin passes in, and what an older release
// still carries (PLAT-01).
func stripCloneURL(meta map[string]string) {
	if u, ok := meta["clone_url"]; ok {
		meta["clone_url"] = githubapp.StripCredentials(u)
	}
}

// slugRelease is the release of a buildpack build: the slugrunner and slug
// artifacts, the previous release's meta (copied, never written into) with
// the push meta and the stack on top, and the processes the slug declares.
func slugRelease(appName string, prev *ct.Release, slugRunnerID, slugImageID string, releaseEnv, meta map[string]string, stackName string, artifactMeta map[string]string) *ct.Release {
	releaseMeta := make(map[string]string, len(prev.Meta)+len(meta)+1)
	for k, v := range prev.Meta {
		releaseMeta[k] = v
	}
	for k, v := range meta {
		releaseMeta[k] = v
	}
	stripCloneURL(releaseMeta)
	releaseMeta["slugrunner.stack"] = stackName
	return &ct.Release{
		ArtifactIDs: []string{slugRunnerID, slugImageID},
		Env:         releaseEnv,
		Meta:        releaseMeta,
		Processes:   slugReleaseProcesses(processCommandsFromMeta(artifactMeta), prev, appName),
	}
}

func deployContainer(client controller.Client, app *ct.App, prevRelease *ct.Release, args *docopt.Args, releaseEnv map[string]string, meta map[string]string, pushEnv map[string]string) error {
	scrubReleaseEnv(releaseEnv)
	tree, err := flynnTree()
	if err != nil {
		return err
	}
	if flynnYmlPresent(tree) {
		return deployContainerManifest(client, app, prevRelease, args, releaseEnv, meta, pushEnv, tree)
	}
	dockerbuilderImageID := os.Getenv("DOCKERBUILDER_24_IMAGE_ID")
	if dockerbuilderImageID == "" {
		return fmt.Errorf("DOCKERBUILDER_24_IMAGE_ID not configured on gitreceive")
	}

	dockerBuilder, err := client.GetArtifact(dockerbuilderImageID)
	if err != nil {
		return fmt.Errorf("Error getting dockerbuilder image: %s", err)
	}

	fmt.Printf("-----> Building %s from Dockerfile...\n", app.Name)
	printQemuTranslationNotice(os.Stdout)

	imageArtifactID := random.UUID()
	jobEnv := dockerBuildJobEnv(os.Getenv("CONTROLLER_KEY"), imageArtifactID, args.String["<rev>"], releaseEnv, app.ID)

	// Build-job capabilities (CAP_SYS_ADMIN/NET_ADMIN/NET_RAW etc.) are applied
	// centrally by flynn-host for dockerbuilder jobs; see netpolicy.Trust
	// (pkg/netpolicy/trust.go) and host/libcontainer_backend.go.
	resources := containerBuildResources(prevRelease)

	// Build-job capabilities are applied by flynn-host for dockerbuilder jobs.
	// Merge stderr into stdout so build output goes through the git hook pipe.
	gitOut := newGitPushFilter(syncStdout(os.Stdout))
	placeholderID, err := runScheduledBuild(client, app, prevRelease, dockerBuilder, jobEnv, "dockerbuilder", []string{"/builder/build.sh"}, resources, releaseEnv, gitOut, gitOut)
	if err != nil {
		gitOut.flush()
		return fmt.Errorf("Build failed: %s", err)
	}
	gitOut.flush()

	artifact, err := client.GetArtifact(imageArtifactID)
	if err != nil {
		return fmt.Errorf("Error getting image artifact: %s", err)
	}

	receivePrintf("-----> Creating release...\n")

	prevImage, err := dockerimage.LastImage(client, prevRelease)
	if err != nil {
		receivePrintf("-----> WARNING: cannot read the last image of the app, so the app keeps what its ENV set: %s\n", err)
	}
	release := dockerfileRelease(app.Name, prevRelease, prevImage, artifact, releaseEnv, meta)
	return finishDeploy(client, app, prevRelease, release, release.Processes, placeholderID)
}

// dockerfileRelease is the release of a Dockerfile build (no flynn.yml). Its
// meta and extra processes come from the helpers the flynn.yml path uses
// (BUILD-15), so the previous release's meta is copied, not written into.
func dockerfileRelease(appName string, prev *ct.Release, prevImage, artifact *ct.Artifact, releaseEnv, meta map[string]string) *ct.Release {
	return dockerimage.NewAppReleaseFromArtifact(appName, prev, artifact, dockerimage.ReleaseOptions{
		Env:                releaseEnv,
		Meta:               containerReleaseMeta(prev, meta),
		ProcessName:        dockerimage.GitProcessName(prev),
		ServiceHealthCheck: true,
		ExtraProcesses:     containerExtraProcesses(prev),
		PrevImage:          prevImage,
	})
}

func localHostID() string {
	jobID := os.Getenv("FLYNN_JOB_ID")
	if i := strings.IndexByte(jobID, '-'); i > 0 {
		return jobID[:i]
	}
	return ""
}

// dockerBuildJobEnv builds the environment for a dockerbuilder job. The
// DOCKERFILE override is copied from the release env when present.
func dockerBuildJobEnv(controllerKey, imageArtifactID, sourceVersion string, releaseEnv map[string]string, appID string) map[string]string {
	jobEnv := map[string]string{
		"IMAGE_ARTIFACT_ID": imageArtifactID,
		"SOURCE_VERSION":    sourceVersion,
		"BUILDKITD_FLAGS":   "--root=/tmp/buildkitd --oci-worker-snapshotter=native",
		"CI":                "true",
		"BUILDKIT_PROGRESS": "plain",
	}
	if appID != "" {
		addBuildCacheEnv(jobEnv, appID, controllerKey, "docker-cache", time.Now())
	}
	if dockerfile, ok := releaseEnv["DOCKERFILE"]; ok {
		jobEnv["DOCKERFILE"] = dockerfile
	}
	return jobEnv
}

func buildJob(artifact *ct.Artifact, app *ct.App, prevRelease *ct.Release, jobEnv map[string]string, jobType, script string) *host.Job {
	return &host.Job{
		Config: host.ContainerConfig{
			Args:  []string{script},
			Env:   jobEnv,
			Stdin: true,
			// Logs stay on so the dashboard deploy page can stream the same
			// lines the git client sees. Attach reads them back from the log
			// mux when DisableLog is false.
		},
		Partition: "background",
		Metadata: map[string]string{
			"flynn-controller.app":      app.ID,
			"flynn-controller.app_name": app.Name,
			"flynn-controller.release":  prevRelease.ID,
			"flynn-controller.type":     jobType,
		},
		Resources: resource.Defaults(),
	}
}

// Tests replace runScheduledBuild.
var runScheduledBuild = scheduleBuild

// scheduleBuild asks the controller for a pending compile and waits until
// the scheduler places it. git push stays attached for that wait and for the
// compile. A full cap returns immediately. Receiver exit stops the job,
// including one that is still pending.
func scheduleBuild(client controller.Client, app *ct.App, prevRelease *ct.Release, artifact *ct.Artifact, jobEnv map[string]string, jobType string, args []string, resources resource.Resources, releaseEnv map[string]string, stdout, stderr io.Writer) (placeholderID string, err error) {
	placeholderID, err = ensureBuildRelease(client, app, prevRelease, artifact)
	if err != nil {
		return "", err
	}
	timeout := resolveBuildTimeout(releaseEnv)
	job, err := client.CreateBuild(app.ID, &ct.BuildRequest{
		Type:           jobType,
		ReleaseID:      prevRelease.ID,
		Env:            jobEnv,
		Artifact:       artifact,
		Args:           args,
		Resources:      resources,
		TimeoutSeconds: int(timeout / time.Second),
	})
	if err != nil {
		if dropErr := dropBuildPlaceholder(client, app, placeholderID); dropErr != nil {
			log.Println("ERROR:", dropErr)
		}
		return "", err
	}
	defer func() {
		if err != nil {
			client.DeleteJob(app.ID, job.UUID)
			if dropErr := dropBuildPlaceholder(client, app, placeholderID); dropErr != nil {
				log.Println("ERROR:", dropErr)
			}
		}
	}()
	shutdown.BeforeExit(func() {
		client.DeleteJob(app.ID, job.UUID)
		if dropErr := dropBuildPlaceholder(client, app, placeholderID); dropErr != nil {
			log.Println("ERROR:", dropErr)
		}
	})

	deadline := time.Now().Add(buildadmit.MaxPendingWait)
	placed, err := buildadmit.WaitForPlacement(func() (buildadmit.PlacementJob, error) {
		current, err := client.GetJob(app.ID, job.UUID)
		if err != nil {
			return buildadmit.PlacementJob{}, err
		}
		return buildadmit.PlacementJob{
			ID:     current.ID,
			HostID: current.HostID,
			State:  string(current.State),
			Type:   current.Type,
		}, nil
	}, deadline, nil, nil)
	if err != nil {
		return placeholderID, err
	}
	h, err := cluster.NewClient().Host(placed.HostID)
	if err != nil {
		return placeholderID, err
	}
	attach, err := h.Attach(&host.AttachReq{
		JobID: placed.ID,
		Flags: host.AttachFlagStdin | host.AttachFlagStdout | host.AttachFlagStderr | host.AttachFlagStream,
	}, true)
	if err != nil {
		return placeholderID, err
	}
	defer attach.Close()

	go func() {
		stdin := attachStdin{AttachClient: attach}
		if len(releaseEnv) > 0 {
			if copyErr := appendEnvDir(archiveReader(), stdin, releaseEnv); copyErr != nil {
				log.Println("ERROR:", copyErr)
			}
			return
		}
		if _, copyErr := io.Copy(attach, archiveReader()); copyErr != nil {
			log.Println("ERROR:", copyErr)
			return
		}
		if copyErr := attach.CloseWrite(); copyErr != nil {
			log.Println("ERROR:", copyErr)
		}
	}()

	done := make(chan error, 1)
	go func() {
		code, recvErr := attach.Receive(stdout, stderr)
		if recvErr != nil {
			done <- recvErr
			return
		}
		if code != 0 {
			done <- fmt.Errorf("build exited %d", code)
			return
		}
		done <- nil
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err = <-done:
		return placeholderID, err
	case <-timer.C:
		err = fmt.Errorf("build exceeded timeout of %s (set %s to change, cluster max %s)", timeout, buildTimeoutEnv, maxBuildTimeout)
		return placeholderID, err
	}
}

type attachStdin struct {
	cluster.AttachClient
}

func (a attachStdin) Close() error { return a.CloseWrite() }

type releaseCreator interface {
	CreateRelease(appID string, release *ct.Release) error
}

type releaseDropper interface {
	DeleteRelease(appID, releaseID string) (*ct.ReleaseDeletion, error)
}

// ensureBuildRelease creates a release row when this app has never had one.
// job_cache.release_id is NOT NULL. The row is not deployed. The builder
// image is not attached, so deleting the row cannot garbage-collect it.
// The marker stays off prev so the deployed release, which copies prev.Meta,
// is not hidden as a placeholder. The returned id is deleted after deploy.
func ensureBuildRelease(client releaseCreator, app *ct.App, prev *ct.Release, artifact *ct.Artifact) (string, error) {
	if prev == nil || prev.ID != "" || client == nil || app == nil {
		return "", nil
	}
	_ = artifact
	rel := &ct.Release{
		Processes: map[string]ct.ProcessType{},
		Meta:      map[string]string{ct.MetaBuildPlaceholder: "true"},
	}
	if err := client.CreateRelease(app.ID, rel); err != nil {
		return "", fmt.Errorf("Error creating release for build: %s", err)
	}
	prev.ID = rel.ID
	return rel.ID, nil
}

func dropBuildPlaceholder(client releaseDropper, app *ct.App, id string) error {
	if client == nil || app == nil || id == "" {
		return nil
	}
	if _, err := client.DeleteRelease(app.ID, id); err != nil {
		return fmt.Errorf("Error removing build release: %s", err)
	}
	return nil
}

func finishDeploy(client controller.Client, app *ct.App, prevRelease *ct.Release, release *ct.Release, procs map[string]ct.ProcessType, placeholderID string) error {
	defer saveReleaseProgress(client, app, release)
	if release != nil && len(receiveManifestBody) > 0 && len(receiveManifestBody) <= 1<<20 {
		if release.Meta == nil {
			release.Meta = map[string]string{}
		}
		release.Meta[appmanifest.MetaFile] = string(receiveManifestBody)
	}
	if err := client.CreateRelease(app.ID, release); err != nil {
		return fmt.Errorf("Error creating release: %s", err)
	}
	byDeploy, err := runReleasePhase(client, app, release)
	if err != nil {
		return err
	}
	if err := client.DeployAppRelease(app.ID, release.ID, nil); err != nil {
		return fmt.Errorf("Error deploying app release: %s", err)
	}
	if byDeploy {
		jobs, err := client.JobList(app.ID)
		if err != nil {
			receivePrintf("-----> WARN: could not check that the release command was run: %s\n", err)
		} else if !ct.ReleasePhaseCompleted(jobs, release.ID) {
			return errors.New("the release was deployed without its release command, because no process of the app ran any more; run the command with `flynn run`")
		} else {
			receivePrintln("-----> Release command complete")
		}
	}
	if err := dropBuildPlaceholder(client, app, placeholderID); err != nil {
		return err
	}

	if !skipDefaultScale && needsDefaultScale(app.ID, prevRelease.ID, procs, client) {
		procName := defaultScaleProcess(procs)
		receivePrintf("=====> Scaling initial release to %s=1\n", procName)

		timeout := time.Duration(app.DeployTimeout) * time.Second
		opts := ct.ScaleOptions{
			Processes:        map[string]int{procName: 1},
			Timeout:          &timeout,
			JobEventCallback: watchInitialScale(procName),
		}
		receivePrintf("-----> Waiting for initial %s job to start...\n", procName)
		if err := client.ScaleAppRelease(app.ID, release.ID, opts); err != nil {
			fmt.Printf("-----> WARN: scaling initial release down to %s=0 due to error\n", procName)
			if err := client.DeleteFormation(app.ID, release.ID); err != nil {
				fmt.Println("-----> WARN: could not scale the initial release down (it may continue to run):", err)
			}
			return err
		}
	}
	if afterDeploy != nil {
		if err := afterDeploy(release, procs); err != nil {
			return err
		}
	}

	receivePrintln("=====> Application deployed")
	printDeployURLs(client, app)
	return nil
}

// saveReleaseProgress stores the git-push transcript on the release after
// finishDeploy returns, including a failure once the release exists. A
// failed store does not fail the push.
func saveReleaseProgress(client controller.Client, app *ct.App, release *ct.Release) {
	if client == nil || app == nil || release == nil || release.ID == "" {
		return
	}
	text := progressText()
	if strings.TrimSpace(text) == "" {
		return
	}
	if err := client.PutReleaseOutput(app.ID, release.ID, []byte(text)); err != nil {
		fmt.Fprintf(os.Stderr, "-----> WARN: could not store deploy output: %s\n", err)
	}
}

// runReleasePhase runs the release command of release. byDeploy says that the deployment has to run it:
// the account has no room for it beside the processes of the app, and a deployment has.
func runReleasePhase(client controller.Client, app *ct.App, release *ct.Release) (byDeploy bool, err error) {
	req := ct.ReleasePhaseNewJob(release)
	if req == nil {
		return false, nil
	}
	proc := release.Processes[ct.ProcessTypeRelease]
	receivePrintln("-----> Running release command")
	if cmd := ct.ProcessDisplayCommand(proc); cmd != "" {
		receivePrintf("       %s\n", cmd)
	}
	rwc, err := client.RunJobAttached(app.ID, req)
	if err != nil {
		if strings.Contains(err.Error(), ct.AccountQuotaExceeded) && runsSomething(client, app) {
			receivePrintln("       The account has no room for it beside the processes of the app, so the")
			receivePrintln("       deploy runs it. Its output is in the log of the app.")
			return true, nil
		}
		return false, fmt.Errorf("Error running release command: %s", err)
	}
	defer rwc.Close()
	attachClient := cluster.NewAttachClient(rwc)
	_ = attachClient.CloseWrite()
	// pre-receive only pipes flynn-receiver stdout to `git push`.
	gitOut := newGitPushFilter(syncStdout(receiveWriter()))
	exitStatus, err := attachClient.Receive(gitOut, gitOut)
	gitOut.flush()
	if err != nil {
		return false, fmt.Errorf("Error running release command: %s", err)
	}
	if exitStatus != 0 {
		return false, ct.ReleasePhaseExitError(exitStatus)
	}
	receivePrintln("-----> Release command complete")
	waitReleaseCommandEnd(client, app, release)
	return false, nil
}

// runsSomething reports whether the next deployment of the app has processes to move: those of its
// release, or of a deployment that is not done yet. Without any it is done at once and does not run a
// release command.
func runsSomething(client controller.Client, app *ct.App) bool {
	some := func(procs map[string]int) bool {
		for _, n := range ct.WithoutReleaseProcessCounts(procs) {
			if n > 0 {
				return true
			}
		}
		return false
	}
	deployments, err := client.DeploymentList(app.ID)
	if err != nil {
		return false
	}
	for _, d := range deployments {
		if d.FinishedAt == nil && some(d.Processes) {
			return true
		}
	}
	release, err := client.GetAppRelease(app.ID)
	if err != nil {
		return false
	}
	f, err := client.GetFormation(app.ID, release.ID)
	return err == nil && some(f.Processes)
}

// releaseCommandEndWait is how long a deploy waits until the controller knows that the release command
// has ended. The scheduler normally writes it within a second.
var releaseCommandEndWait = 15 * time.Second

// waitReleaseCommandEnd waits for that. Before, the command still counts as a process of the account.
func waitReleaseCommandEnd(client controller.Client, app *ct.App, release *ct.Release) {
	for end := time.Now().Add(releaseCommandEndWait); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		if jobs, err := client.JobList(app.ID); err != nil || ct.ReleasePhaseCompleted(jobs, release.ID) {
			return
		}
	}
}

func printDeployURLs(client controller.Client, app *ct.App) {
	if client == nil || app == nil {
		return
	}
	id := app.ID
	if id == "" {
		id = app.Name
	}
	routes, err := client.AppRouteList(id)
	if err != nil {
		fmt.Println("-----> WARN: could not list app URLs:", err)
		return
	}
	printRouteURLs(receiveWriter(), routes, os.Getenv("DEFAULT_ROUTE_DOMAIN"))
}

func printRouteURLs(w io.Writer, routes []*router.Route, clusterDomain string) {
	var urls []string
	seen := map[string]struct{}{}
	for _, r := range routes {
		for _, u := range r.PublicURLs(clusterDomain) {
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return
	}
	fmt.Fprintln(w, "=====> URLs")
	for _, u := range urls {
		fmt.Fprintf(w, "       %s\n", u)
	}
}

// initialJobDownThreshold matches controller deploy scale-up: a first web
// job can exit once (host restart, brief overlay blip) and still come up.
const initialJobDownThreshold = 5

func watchInitialScale(procName string) func(*ct.Job) error {
	downs := 0
	return func(job *ct.Job) error {
		if job == nil {
			return nil
		}
		switch job.State {
		case ct.JobStateUp:
			fmt.Printf("=====> Initial %s job started\n", procName)
		case ct.JobStateDown:
			downs++
			if downs <= initialJobDownThreshold {
				fmt.Printf("-----> WARN: initial %s job exited (attempt %d/%d); waiting for a replacement\n", procName, downs, initialJobDownThreshold)
				return nil
			}
			return fmt.Errorf("Initial %s job failed to start", procName)
		}
		return nil
	}
}

// defaultScaleProcess is the process type gitreceive scales to 1 on a first
// deploy. Prefer "web" (buildpack + Dockerfile git push); fall back to "app"
// for historical docker-push releases.
func defaultScaleProcess(procs map[string]ct.ProcessType) string {
	if _, ok := procs["web"]; ok {
		return "web"
	}
	if _, ok := procs["app"]; ok {
		return "app"
	}
	return ""
}

// needsDefaultScale indicates whether a release needs a default scale based on
// whether it has a web (or app) process type and either has no previous
// release or no previous scale.
func needsDefaultScale(appID, prevReleaseID string, procs map[string]ct.ProcessType, client controller.Client) bool {
	if defaultScaleProcess(procs) == "" {
		return false
	}
	if prevReleaseID == "" {
		return true
	}
	_, err := client.GetFormation(appID, prevReleaseID)
	return err == controller.ErrNotFound
}

func appendEnvDir(stdin io.Reader, pipe io.WriteCloser, env map[string]string) error {
	defer pipe.Close()
	tr := tar.NewReader(stdin)
	tw := tar.NewWriter(pipe)
	defer tw.Close()
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
	for key, value := range env {
		hdr := &tar.Header{
			Name:    path.Join(".ENV_DIR_bdca46b87df0537eaefe79bb632d37709ff1df18", key),
			Mode:    0644,
			ModTime: time.Now(),
			Size:    int64(len(value)),
		}

		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write([]byte(value)); err != nil {
			return err
		}
	}
	return nil
}

// syncStdout wraps stdout so each write is flushed when attached to a pipe
// (e.g. git pre-receive), giving live build output during git push.
func syncStdout(w io.Writer) io.Writer {
	if f, ok := w.(*os.File); ok {
		return &flushWriter{f: f}
	}
	return w
}

type flushWriter struct {
	mu sync.Mutex
	f  *os.File
}

func (w *flushWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.f.Write(p)
	if err == nil {
		_ = w.f.Sync()
	}
	return n, err
}

// gitPushFilter drops host minute metrics lines from the git client stream.
// The same lines stay in the job log, so `flynn log` and the logs tab still
// show them.
type gitPushFilter struct {
	mu  sync.Mutex
	dst io.Writer
	buf []byte
}

func newGitPushFilter(dst io.Writer) *gitPushFilter {
	return &gitPushFilter{dst: dst}
}

func (w *gitPushFilter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			if len(w.buf) > 64*1024 {
				if err := w.writeRaw(w.buf); err != nil {
					return len(p), err
				}
				w.buf = nil
			}
			return len(p), nil
		}
		line := w.buf[:i+1]
		rest := append([]byte(nil), w.buf[i+1:]...)
		if !gitPushDropLine(line) {
			if err := w.writeRaw(line); err != nil {
				return len(p), err
			}
		}
		w.buf = rest
	}
}

func (w *gitPushFilter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return
	}
	if !gitPushDropLine(w.buf) {
		_ = w.writeRaw(w.buf)
	}
	w.buf = nil
}

func (w *gitPushFilter) writeRaw(p []byte) error {
	_, err := w.dst.Write(p)
	return err
}

func gitPushMetricsLine(line []byte) bool {
	s := bytes.TrimSpace(line)
	return bytes.HasPrefix(s, []byte("metrics ")) && bytes.Contains(s, []byte("cpu_percent="))
}

// gitPushDropLine hides host noise from the git client. Metrics stay in the
// job log. Builder start lines only repeat `/builder/build.sh`.
func gitPushDropLine(line []byte) bool {
	if gitPushMetricsLine(line) {
		return true
	}
	return gitPushBuilderStart(bytes.TrimSpace(line))
}

func gitPushBuilderStart(s []byte) bool {
	for _, kind := range [][]byte{[]byte("slugbuilder"), []byte("dockerbuilder")} {
		if bytes.HasPrefix(s, append(append([]byte("Starting "), kind...), ' ')) {
			return true
		}
		if !bytes.HasPrefix(s, kind) {
			continue
		}
		rest := s[len(kind):]
		if bytes.HasPrefix(rest, []byte(" process started")) {
			return true
		}
		if len(rest) > 0 && rest[0] == '-' && bytes.Contains(rest, []byte(" process started")) {
			return true
		}
	}
	return false
}
