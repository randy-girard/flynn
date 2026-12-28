package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/cheggaaa/pb"
	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/cliutil"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/plugin"
	"github.com/randy-girard/flynn/pkg/resname"
	"github.com/randy-girard/flynn/pkg/term"
)

// runPluginCommand handles flynn <name> when <name> is not compiled into the
// CLI. Syntax comes from the cluster catalog (plugin app meta). Cluster-job
// actions run in the plugin image. Flynn-delegated actions run a built-in
// laptop command against the plugin app (flynn -a <app> route …).
func runPluginCommand(name string, args []string) error {
	client, err := getClusterClient()
	if err != nil {
		return err
	}
	cat, err := clusterPluginCatalog()
	if err != nil {
		return err
	}
	spec := cat.Lookup(name)
	if spec == nil {
		return fmt.Errorf("%s is not a flynn command. See 'flynn help'", name)
	}
	if !spec.Runnable() {
		return fmt.Errorf("%s is installed but does not define CLI actions; upgrade the plugin with flynn-host plugin:install %s", name, name)
	}

	args = pluginDefaultArgs(spec, args)
	if pluginWantsResourceList(spec, args) {
		return listPluginResources(client, spec)
	}

	if action, rest, ok := spec.MatchFlynnDelegate(args); ok {
		if err := checkPluginActionScope(spec, action); err != nil {
			return err
		}
		return runPluginFlynnCommand(client, spec, action, rest)
	}

	parsed, args, err := parsePluginArgs(spec, name, args, true)
	if err != nil {
		return err
	}
	return executePluginCLI(client, spec, parsed, args)
}

// parsePluginArgs parses a plugin command's argv (space form, after
// pg:psql became ["psql", ...]) against the plugin's cli.doc. It returns the
// parsed args and the argv left after peeling a resource name. exit is
// docopt's exit-on-usage-error switch (tests pass false).
func parsePluginArgs(spec *plugin.CLI, name string, args []string, exit bool) (*docopt.Args, []string, error) {
	// DocoptUsageFor resolves an option the doc declares both as a flag and
	// with a value (github:connect --auto-deploy, github:set
	// --auto-deploy=<on|off>) for the verb in args.
	usage := spec.DocoptUsageFor(args)
	// pg:psql pg-harbor-kxmnpq selects that instance. The token is not part of
	// the docopt usage, so redis-cli PING stays a redis argument.
	resourceName, args := peelResourceNameFor(usage, name, args)

	// DocoptUsage lists colon form first (canonical) and space form as a
	// fallback. Flynn still passes argv as ["pg", "psql"] after expanding
	// pg:psql; both patterns must parse.
	argv := make([]string, 1, 1+len(args))
	argv[0] = name
	argv = append(argv, args...)
	parsed, err := docopt.Parse(usage, argv, true, "", false, exit)
	if err != nil {
		return nil, nil, err
	}
	plugin.FoldColonBools(spec, parsed.Bool)
	if len(args) > 0 && slices.ContainsFunc(usageOperands(usage, name, args[0]), func(operands []string) bool { return slices.Contains(operands, "<timestamp>") }) {
		moveBackupTimestamp(parsed)
	}
	if resourceName == "" {
		resourceName = takePluginInstanceArg(name, parsed)
	}
	if resourceName != "" {
		if parsed.String == nil {
			parsed.String = map[string]string{}
		}
		parsed.String["<name>"] = resourceName
	}
	return parsed, args, nil
}

// backupTimestamp is the name of a tenant backup (tenantbackup.Timestamp).
var backupTimestamp = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z$`)

// moveBackupTimestamp reads "restore [<resource>] [<timestamp>]" with a
// timestamp only: docopt gives the one operand to <resource>.
func moveBackupTimestamp(parsed *docopt.Args) {
	first := strings.TrimSpace(parsed.String["<resource>"])
	if _, takes := parsed.All["<timestamp>"]; !takes || parsed.String["<timestamp>"] != "" || !backupTimestamp.MatchString(first) {
		return
	}
	parsed.String["<timestamp>"], parsed.All["<timestamp>"] = first, first
	parsed.String["<resource>"], parsed.All["<resource>"] = "", nil
}

// peelResourceNameFor is peelResourceName unless the plugin's usage gives
// the verb a leading resource operand (mysql:follow <resource>, mongodb:restore
// [<resource>] [<timestamp>]): docopt then needs the token and the action reads
// it from <resource>.
func peelResourceNameFor(usage, command string, args []string) (string, []string) {
	if len(args) > 0 && usageTakesResourceOperand(usage, command, args[0]) {
		return "", args
	}
	return peelResourceName(command, args)
}

// usageTakesResourceOperand is true when a usage line for <command>:<verb>
// starts with <resource>, <follower> or <primary>, also as an optional one.
func usageTakesResourceOperand(usage, command, verb string) bool {
	return slices.ContainsFunc(usageOperands(usage, command, verb), func(operands []string) bool {
		return slices.Contains([]string{"<resource>", "<follower>", "<primary>"}, operands[0])
	})
}

// usageOperands has what follows <command>:<verb> in each of its usage lines
// (not in an example), without the brackets of optional words.
func usageOperands(usage, command, verb string) (lines [][]string) {
	command = strings.ToLower(strings.TrimSpace(command))
	verb = strings.ToLower(strings.TrimSpace(verb))
	if command == "" || verb == "" || strings.HasPrefix(verb, "-") {
		return nil
	}
	for _, line := range strings.Split(usage, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && strings.EqualFold(fields[0], "usage:") {
			fields = fields[1:]
		}
		if len(fields) < 3 || fields[0] != "flynn" {
			continue
		}
		rest := fields[1:]
		switch {
		case strings.EqualFold(rest[0], command+":"+verb):
			rest = rest[1:]
		case len(rest) > 2 && strings.EqualFold(rest[0], command) && strings.EqualFold(rest[1], verb):
			rest = rest[2:]
		default:
			continue
		}
		for i := range rest {
			rest[i] = strings.Trim(rest[i], "[]")
		}
		lines = append(lines, rest)
	}
	return lines
}

// peelResourceName removes one full resource app name (redis-kelp-20218,
// postgresql-concave-48291, or the older prefix-word-xxxxxx form) from the
// plugin argv. A token that is not that shape is left alone.
func peelResourceName(command string, args []string) (string, []string) {
	command = strings.ToLower(strings.TrimSpace(command))
	if command == "" || len(args) == 0 {
		return "", args
	}
	// Usage already has <resource>/<follower>. Peeling pg-word-xxxxxx out
	// leaves `pg wait` with no operand, so docopt prints usage and exits 1.
	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "wait", "promote", "unfollow":
		return "", args
	}
	for i, arg := range args {
		if arg == "--" {
			return "", args
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		token := strings.ToLower(arg)
		if !pluginInstanceToken(command, token) {
			continue
		}
		rest := make([]string, 0, len(args)-1)
		rest = append(rest, args[:i]...)
		rest = append(rest, args[i+1:]...)
		return token, rest
	}
	return "", args
}

// takePluginInstanceArg pulls redis-kelp-20218 out of redis:cli's leftover
// <argument> list when peel missed it. Without this, the name is a legal
// redis-cli argument and multiple attached instances look unspecified.
func takePluginInstanceArg(command string, parsed *docopt.Args) string {
	if parsed == nil {
		return ""
	}
	list := cliutil.List(parsed, "<argument>")
	for i, a := range list {
		token := strings.ToLower(strings.TrimSpace(a))
		if !pluginInstanceToken(command, token) {
			continue
		}
		rest := make([]string, 0, len(list)-1)
		rest = append(rest, list[:i]...)
		rest = append(rest, list[i+1:]...)
		if parsed.All == nil {
			parsed.All = map[string]interface{}{}
		}
		parsed.All["<argument>"] = rest
		return token
	}
	return ""
}

// newInstanceName is what follows the command in the name of an instance.
var newInstanceName = regexp.MustCompile(`^(?:[a-z0-9]+(?:-[a-z0-9]+)*-[0-9]{5,8}|[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$`)

func pluginInstanceToken(command, token string) bool {
	token = strings.ToLower(strings.TrimSpace(token))
	command = strings.ToLower(strings.TrimSpace(command))
	if token == "" {
		return false
	}
	if instanceNameRe(command).MatchString(token) {
		return true
	}
	if !resname.IsolatedService(token) {
		// flynn does not know every engine: rabbitmq-harbor-48291, rabbitmq-<uuid>.
		rest, ok := strings.CutPrefix(token, command+"-")
		return ok && newInstanceName.MatchString(rest) && instanceByManifest(command)
	}
	switch command {
	case "pg", "postgres":
		return strings.HasPrefix(token, "pg-") || strings.HasPrefix(token, "postgresql-")
	case "redis":
		return strings.HasPrefix(token, "redis-")
	case "":
		return true
	default:
		return strings.HasPrefix(token, command+"-")
	}
}

func instanceNamePattern(command string) string {
	switch command {
	case "pg", "postgres":
		return `postgresql-[a-z0-9]+(?:-[a-z0-9]+)*-[0-9]{5,8}|pg-[a-z]+-[a-z]{6,8}`
	case "redis":
		return `redis-[a-z0-9]+(?:-[a-z0-9]+)*-[0-9]{5,8}|redis-[a-z]+-[a-z]{6,8}`
	case "mysql":
		return `mysql-[a-z0-9]+(?:-[a-z0-9]+)*-[0-9]{5,8}|mysql-[a-z]+-[a-z]{6,8}`
	case "":
		return `[a-z]+-[a-z]+-[a-z]{6,8}|postgresql-[a-z0-9]+(?:-[a-z0-9]+)*-[0-9]{5,8}|redis-[a-z0-9]+(?:-[a-z0-9]+)*-[0-9]{5,8}|mysql-[a-z0-9]+(?:-[a-z0-9]+)*-[0-9]{5,8}`
	default:
		return regexp.QuoteMeta(command) + `-[a-z]+-[a-z]{6,8}`
	}
}

func instanceNameRe(command string) *regexp.Regexp {
	return regexp.MustCompile(`^(?:` + instanceNamePattern(command) + `)$`)
}

func runPluginFlynnCommand(client controller.Client, spec *plugin.CLI, action *plugin.CLIAction, extra []string) error {
	if spec == nil || action == nil {
		return fmt.Errorf("missing plugin CLI action")
	}
	flynnCmd := strings.TrimSpace(action.Flynn)
	if flynnCmd == "" {
		return fmt.Errorf("%s: missing flynn command", spec.Command)
	}
	appName := strings.TrimSpace(spec.App)
	if appName == "" {
		return fmt.Errorf("%s plugin CLI is missing the plugin app name", spec.Command)
	}
	rest := extra
	name := strings.TrimSpace(action.Name)
	if name == "" {
		name = flynnCmd
	}
	parts := strings.Fields(name)
	if len(parts) > 0 && len(rest) >= len(parts) {
		match := true
		for i, p := range parts {
			if rest[i] != p {
				match = false
				break
			}
		}
		if match {
			rest = rest[len(parts):]
		}
	}
	fields := strings.Fields(flynnCmd)
	resolved, rest, _ := resolveCommand(fields[0], append(fields[1:], rest...))
	cmd, ok := commands[resolved]
	if !ok {
		return fmt.Errorf("%s: flynn %s is not a built-in CLI command", spec.Command, flynnCmd)
	}
	argv := make([]string, 1, 1+len(rest))
	argv[0] = resolved
	argv = append(argv, rest...)
	parsed, err := docopt.Parse(cmd.usage, argv, true, "", cmd.optsFirst)
	if err != nil {
		return err
	}
	prev := flagApp
	flagApp = appName
	defer func() { flagApp = prev }()
	switch f := cmd.f.(type) {
	case func(*docopt.Args, controller.Client) error:
		return f(parsed, client)
	case func(*docopt.Args) error:
		return f(parsed)
	case func() error:
		return f()
	case func():
		f()
		return nil
	default:
		return fmt.Errorf("unexpected command type %T", cmd.f)
	}
}

type appReleaseGetter interface {
	GetAppRelease(appID string) (*ct.Release, error)
}

type pluginJobClient interface {
	GetAppRelease(appID string) (*ct.Release, error)
	AppResourceList(appID string) ([]*ct.Resource, error)
}

func executePluginCLI(client controller.Client, spec *plugin.CLI, args *docopt.Args, extra []string) error {
	action := spec.MatchScopedAction(args.Bool, plugin.CLIScopeApp, plugin.CLIScopeAccount)
	if action == nil {
		return fmt.Errorf("%s: no matching plugin CLI action", spec.Command)
	}
	if err := checkPluginActionScope(spec, action); err != nil {
		return err
	}
	if strings.TrimSpace(action.Flynn) != "" {
		return runPluginFlynnCommand(client, spec, action, extra)
	}
	if spec.RunsInAPI(action) {
		return runPluginAccountCommand(client, spec, extra)
	}

	config, err := pluginJobConfig(client, spec, action, args)
	if err != nil {
		return err
	}
	if action.Passthrough {
		config.Args = append(config.Args, extra...)
	}
	config.ReleaseEnv = pluginJobReleaseEnv(config, action)
	config.Data = action.Data
	cleanup, err := pluginJobIO(config, action, args)
	if err != nil {
		return err
	}
	defer cleanup()
	return explainImageTooOld(spec, action, config.App, runJob(client, *config))
}

// runPluginAccountCommand has the plugin's API run an account command as the
// caller (NEW-92). No app is involved, so there is none to run a job on.
func runPluginAccountCommand(client controller.Client, spec *plugin.CLI, argv []string) error {
	c, ok := client.(interface {
		RunPluginCommand(plugin string, cmd *ct.PluginCommand) (*ct.PluginCommandResult, error)
	})
	if !ok {
		return fmt.Errorf("%s: this controller client cannot run account commands", spec.Command)
	}
	res, err := c.RunPluginCommand(spec.App, &ct.PluginCommand{Args: argv})
	if err != nil {
		return err
	}
	fmt.Print(res.Output)
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

// checkPluginActionScope enforces global -a / -r against the action's scope.
// Cluster-wide actions have moved to flynn-host (no aliases). Account-scoped
// actions reject -a / -r so nobody thinks they selected an app.
func checkPluginActionScope(spec *plugin.CLI, action *plugin.CLIAction) error {
	if spec == nil || action == nil {
		return nil
	}
	switch action.EffectiveScope() {
	case plugin.CLIScopeCluster:
		return fmt.Errorf("%s is a flynn-host command; run `%s`", plugin.ColonName(spec.Command, action.Name), spec.HostRedirect(action))
	case plugin.CLIScopeAccount:
		if strings.TrimSpace(flagApp) != "" || strings.TrimSpace(flagRemote) != "" {
			return fmt.Errorf("%s does not use an app", spec.Command)
		}
	}
	return nil
}

func pluginDefaultArgs(spec *plugin.CLI, args []string) []string {
	if spec == nil || len(args) > 0 {
		return args
	}
	if spec.Action("list") != nil {
		return []string{"list"}
	}
	return args
}

func pluginWantsResourceList(spec *plugin.CLI, args []string) bool {
	if spec == nil || strings.TrimSpace(spec.ResourceEnv) == "" {
		return false
	}
	if spec.Action("list") != nil {
		return false
	}
	if len(args) == 0 {
		return true
	}
	return len(args) == 1 && args[0] == "list"
}

func listPluginResources(client controller.Client, spec *plugin.CLI) error {
	if spec == nil {
		return fmt.Errorf("missing plugin CLI")
	}
	resources, err := client.AppResourceList(mustApp())
	if err != nil {
		return err
	}
	w := tabWriter()
	defer w.Flush()
	listRec(w, "NAME", "PROVIDER", "ID", "ROLE")
	for _, r := range resources {
		if r == nil || !pluginResourceMatches(spec, r) {
			continue
		}
		providerName := r.ProviderID
		if p, err := client.GetProvider(r.ProviderID); err == nil && p != nil && p.Name != "" {
			providerName = p.Name
		}
		role := strings.TrimSpace(r.Env["FLYNN_POSTGRES_ROLE"])
		if role == "" {
			role = strings.TrimSpace(r.Env["POSTGRES_ROLE"])
		}
		if role == "" {
			role = strings.TrimSpace(r.Env["FLYNN_MYSQL_ROLE"])
		}
		if role == "" {
			role = strings.TrimSpace(r.Env["FLYNN_REDIS_ROLE"])
		}
		if role == "" {
			role = strings.TrimSpace(r.Env["CLICKHOUSE_ROLE"])
		}
		if role == "" {
			role = "-"
		}
		listRec(w, resourceDisplayName(r), providerName, r.ID, role)
	}
	return nil
}

func pluginResourceMatches(spec *plugin.CLI, res *ct.Resource) bool {
	if spec == nil || res == nil {
		return false
	}
	key := strings.TrimSpace(spec.ResourceEnv)
	if key != "" && res.Env != nil && strings.TrimSpace(res.Env[key]) != "" {
		return true
	}
	cmd := strings.ToLower(strings.TrimSpace(spec.Command))
	switch cmd {
	case "pg":
		cmd = "postgres"
	}
	if p, ok := res.Env["FLYNN_POSTGRES"]; ok && cmd == "postgres" && strings.TrimSpace(p) != "" {
		return true
	}
	return false
}

// pluginCommandApp is the app a plugin one-off runs on. The resource name
// already selects the database. -a names a user app when one command must
// pick among several attachments. Passing the database app as -a is refused,
// so that case uses the user app that owns the resource.
func pluginCommandApp(client pluginJobClient, resourceName string) (string, error) {
	resourceName = strings.TrimSpace(resourceName)
	explicit := strings.TrimSpace(flagApp)
	if explicit != "" && !strings.EqualFold(explicit, resourceName) {
		return explicit, nil
	}
	if explicit == "" {
		current, err := app()
		if err == nil {
			current = strings.TrimSpace(current)
		}
		if current != "" && !strings.EqualFold(current, resourceName) {
			return current, nil
		}
		if resourceName == "" {
			if err != nil {
				return "", err
			}
			if current == "" {
				return "", errors.New("no app found, run from a repo with a flynn remote or specify one with -a")
			}
			return current, nil
		}
	}
	return attachedUserApp(client, resourceName)
}

type resourceCatalog interface {
	ResourceListAll() ([]*ct.Resource, error)
	GetApp(appID string) (*ct.App, error)
}

func attachedUserApp(client pluginJobClient, resourceName string) (string, error) {
	cat, ok := client.(resourceCatalog)
	if !ok {
		return "", fmt.Errorf("pass -a <app> that %s is attached to", resourceName)
	}
	list, err := cat.ResourceListAll()
	if err != nil {
		return "", err
	}
	var matches []*ct.Resource
	for _, r := range list {
		if resourceMatchesRef(r, resourceName) {
			matches = append(matches, r)
		}
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no resource named %s", resourceName)
	}
	seen := map[string]struct{}{}
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		key := strings.ToLower(id)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		ids = append(ids, id)
	}
	var owners []string
	for _, r := range matches {
		owner := strings.TrimSpace(r.OwnerApp)
		if owner == "" && len(r.Apps) > 0 {
			owner = strings.TrimSpace(r.Apps[len(r.Apps)-1])
		}
		if owner != "" {
			owners = append(owners, owner)
		}
		for _, id := range r.Apps {
			add(id)
		}
		add(r.OwnerApp)
	}
	nameOf := func(id string) (string, bool) {
		app, err := cat.GetApp(id)
		if err != nil || app == nil || app.Datastore() {
			return "", false
		}
		name := strings.TrimSpace(app.Name)
		if name == "" {
			name = strings.TrimSpace(app.ID)
		}
		if name == "" {
			name = strings.TrimSpace(id)
		}
		if name == "" || strings.EqualFold(name, resourceName) || strings.EqualFold(strings.TrimSpace(app.ID), resourceName) {
			return "", false
		}
		return name, true
	}
	for _, id := range owners {
		if name, ok := nameOf(id); ok {
			return name, nil
		}
	}
	var users []string
	have := map[string]struct{}{}
	for _, id := range ids {
		name, ok := nameOf(id)
		if !ok {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := have[key]; dup {
			continue
		}
		have[key] = struct{}{}
		users = append(users, name)
	}
	sort.Strings(users)
	switch len(users) {
	case 0:
		return "", fmt.Errorf("%s is not attached to an app. Attach it with flynn -a <app> addons:attach %s", resourceName, resourceName)
	case 1:
		return users[0], nil
	default:
		return "", fmt.Errorf("%s is attached to %s. Pass -a to choose the app", resourceName, strings.Join(users, ", "))
	}
}

func pluginJobConfig(client pluginJobClient, spec *plugin.CLI, action *plugin.CLIAction, args *docopt.Args) (*runConfig, error) {
	if action != nil && action.Owned {
		if !spec.JobToken {
			return legacyOwnedPluginJobConfig(client, spec, action, args)
		}
		return ownedPluginJobConfig(client, spec, action, args)
	}
	if action != nil && !action.UsesSystemApp() && strings.TrimSpace(spec.ResourceEnv) == "" && spec.JobToken {
		return appPluginJobConfig(client, spec, action, args)
	}
	if action == nil || action.UsesSystemApp() || strings.TrimSpace(spec.ResourceEnv) == "" || actionUsesResourceEnv(action) {
		return legacyPluginJobConfig(client, spec, action, args)
	}
	if pluginAPITask(action.Args) && !spec.JobToken {
		return legacyPluginJobConfig(client, spec, action, args)
	}
	resourceName := resourceNameArg(args)
	pluginApp := strings.TrimSpace(spec.App)
	if pluginApp == "" {
		return nil, fmt.Errorf("%s plugin CLI is missing the plugin app name", spec.Command)
	}
	appName, err := pluginCommandApp(client, resourceName)
	if err != nil {
		return nil, err
	}
	appRelease, err := client.GetAppRelease(appName)
	if err != nil {
		if !isReleaseMissing(err) {
			return nil, fmt.Errorf("error getting app release: %s", err)
		}
		appRelease = &ct.Release{}
	}
	var resources []*ct.Resource
	if list, lerr := client.AppResourceList(appName); lerr == nil {
		resources = list
	}
	in, err := pluginJobInterp(client, spec, appRelease, resources, resourceName)
	if err != nil {
		return nil, err
	}
	in.AppName = appName
	jobArgs, env, err := pluginJobArgsEnv(spec, action, args, in)
	if err != nil {
		return nil, err
	}
	// NEW-44: the job names the plugin; the controller picks the release,
	// so no caller reads a system app's release. A plugin API task runs in
	// the plugin's current image and gets a token for that one job; a
	// client tool (redis-cli, psql, a dump) runs in the attached resource's
	// image. No plugin key is copied into the job.
	req := &ct.PluginJobRequest{Plugin: pluginApp}
	if pluginAPITask(jobArgs) {
		req.API = true
	} else {
		req.Resource = in.Resource
		// NEW-54: the controller refuses an image older than the action
		// needs; the CLI cannot read a tenant's resource image. The name
		// tells it which action of the stored manifest this is (NEW-97).
		req.Action = action.Name
		req.MinImageVersion = action.MinImageVersion
	}
	return &runConfig{
		App:        appName,
		Plugin:     req,
		Env:        env,
		Args:       jobArgs,
		DisableLog: true,
		Exit:       true,
	}, nil
}

// appPluginJobConfig is an app command of a plugin without resources
// (scheduler:list, autoscale:set, github:connect, pipeline:promote) whose API
// takes plugin job tokens (NEW-89). It runs the plugin's CLI on the user's
// app in the plugin's current image, with a token for that one job that the
// controller mints. The plugin API applies the caller's own permissions on
// that app. No release is read and no plugin key or env is copied.
func appPluginJobConfig(client pluginJobClient, spec *plugin.CLI, action *plugin.CLIAction, args *docopt.Args) (*runConfig, error) {
	pluginApp := strings.TrimSpace(spec.App)
	if pluginApp == "" {
		return nil, fmt.Errorf("%s plugin CLI is missing the plugin app name", spec.Command)
	}
	appName, err := pluginCommandApp(client, "")
	if err != nil {
		return nil, err
	}
	in := plugin.Interp{App: map[string]string{}, AppName: appName}
	jobArgs, err := plugin.InterpolateAll(action.Args, in)
	if err != nil {
		return nil, err
	}
	jobArgs = compactPluginArgs(jobArgs)
	if action.Append != "" {
		jobArgs = append(jobArgs, cliutil.List(args, action.Append)...)
	}
	env := make(map[string]string, len(action.Env))
	for k, v := range action.Env {
		s, err := plugin.Interpolate(v, in)
		if err != nil {
			return nil, err
		}
		env[k] = s
	}
	return &runConfig{
		App:        appName,
		Plugin:     &ct.PluginJobRequest{Plugin: pluginApp, API: true},
		Env:        env,
		Args:       jobArgs,
		DisableLog: true,
		Exit:       true,
	}, nil
}

// actionUsesResourceEnv is an action that reads the resource app's own env
// (${resource.APPLIANCE_KEY} for a restore through the appliance admin API).
// Only an operator can read that release, and the admin API is not open to
// a user job, so it stays on the legacy path.
func actionUsesResourceEnv(action *plugin.CLIAction) bool {
	has := func(v string) bool { return strings.Contains(v, "${resource.") }
	for _, a := range action.Args {
		if has(a) {
			return true
		}
	}
	for _, v := range action.Env {
		if has(v) {
			return true
		}
	}
	return false
}

// appendPluginOptions adds what the user gave to the arguments of a job: the
// action's append, --auto-failover and --force.
//
// A follow action takes --runtime with "append": "--runtime" (NEW-192). An older
// plugin has it in its usage and gives the follower the size of its leader, so
// that the option is refused here.
func appendPluginOptions(jobArgs []string, spec *plugin.CLI, action *plugin.CLIAction, args *docopt.Args, resource string) ([]string, error) {
	const runtimeOption = "--runtime"
	if name := cliutil.String(args, runtimeOption); strings.HasPrefix(name, "-") {
		// The parser took the next option for the name that is missing.
		return nil, fmt.Errorf("give the name of a database runtime after --runtime, not %s", name)
	}
	if name := cliutil.String(args, runtimeOption); name != "" && action.Name == "follow" && action.Append != runtimeOption {
		typ := strings.TrimSuffix(spec.App, "-plugin")
		if args.Bool["--auto-failover"] {
			name += " --auto-failover"
		}
		return nil, fmt.Errorf("%s ignores --runtime in the installed version of the %s plugin: the follower would get the size of %s. Use flynn addons:create %s --follow %s --runtime %s, or ask an operator to run flynn-host plugin:update %s",
			pluginActionName(spec, action), typ, resource, typ, resource, name, typ)
	}
	if action.Append != "" {
		jobArgs = append(jobArgs, cliutil.List(args, action.Append)...)
	}
	if args != nil && args.Bool["--auto-failover"] {
		jobArgs = append(jobArgs, "--auto-failover")
	}
	// pg:promote / mysql:promote --force: promote although the primary
	// cannot be read. The plugin task warns and decides.
	if args != nil && args.Bool["--force"] {
		jobArgs = append(jobArgs, "--force")
	}
	return jobArgs, nil
}

// pluginJobArgsEnv interpolates an action's argv and env for one job.
func pluginJobArgsEnv(spec *plugin.CLI, action *plugin.CLIAction, args *docopt.Args, in plugin.Interp) ([]string, map[string]string, error) {
	jobArgs, err := plugin.InterpolateAll(action.Args, in)
	if err != nil {
		return nil, nil, err
	}
	jobArgs, err = appendPluginOptions(compactPluginArgs(jobArgs), spec, action, args, in.Resource)
	if err != nil {
		return nil, nil, err
	}

	env := make(map[string]string, len(action.Env)+6)
	for k, v := range action.Env {
		s, err := plugin.Interpolate(v, in)
		if err != nil {
			return nil, nil, err
		}
		env[k] = s
	}
	copyAppPGEnv(env, in.App)
	if env["REDISCLI_AUTH"] == "" && in.App["REDIS_PASSWORD"] != "" {
		env["REDISCLI_AUTH"] = in.App["REDIS_PASSWORD"]
	}
	jobArgs, env = quietRedisCLIAuth(jobArgs, env)
	jobArgs, env = quietPsqlPassword(jobArgs, env)
	return jobArgs, env, nil
}

// pluginJobInterp is pluginInterp for a plugin job: the resource's own
// release is read only when this credential may (it fills ${resource.*}
// for an operator); a tenant's 403 leaves it empty. The plugin app's release
// is never read.
func pluginJobInterp(client appReleaseGetter, spec *plugin.CLI, appRelease *ct.Release, resources []*ct.Resource, resourceName string) (plugin.Interp, error) {
	in := plugin.Interp{App: map[string]string{}}
	if appRelease != nil && appRelease.Env != nil {
		in.App = cloneEnv(appRelease.Env)
	}
	if spec.ResourceEnv == "" {
		return in, fmt.Errorf("%s plugin CLI does not declare a resource", spec.Command)
	}
	name, selected, err := resolvePluginInstance(spec, in.App, resources, resourceName)
	if err != nil {
		return in, err
	}
	in.Resource = name
	instanceRelease, err := client.GetAppRelease(in.Resource)
	if err != nil {
		if !isReleaseMissing(err) && !isForbidden(err) {
			return in, fmt.Errorf("error getting %s release: %s", spec.Command, err)
		}
		instanceRelease = nil
	}
	if instanceRelease != nil {
		in.ResourceEnv = instanceRelease.Env
	}
	src := connectionEnvForInstance(in.App, in.Resource, selected, instanceRelease)
	if selected == nil && strings.TrimSpace(resourceName) != "" && instanceRelease == nil && len(src) == 0 {
		return in, fmt.Errorf("no %s resource named %s", spec.Command, in.Resource)
	}
	if selected != nil && selected.Env != nil {
		applyNamedResource(in.App, in.Resource, selected.Env)
	} else if strings.TrimSpace(resourceName) != "" && len(src) > 0 {
		applyNamedResource(in.App, in.Resource, src)
	}
	return in, nil
}

// isForbidden is the controller's 403: this credential may not read it.
func isForbidden(err error) bool {
	var jsonErr httphelper.JSONError
	return errors.As(err, &jsonErr) && jsonErr.Code == httphelper.ForbiddenErrorCode
}

// legacyPluginJobConfig is a plugin job the CLI builds from the releases it
// reads: an action of a plugin without resources (scheduler, autoscale,
// github), an action that needs the resource's own env (${resource.X}, the
// appliance key), and a plugin API task of a plugin whose API does not take
// job tokens yet (no job_token in its manifest). It needs an operator's
// credential: a tenant gets 403 reading those system releases.
func legacyPluginJobConfig(client pluginJobClient, spec *plugin.CLI, action *plugin.CLIAction, args *docopt.Args) (*runConfig, error) {
	resourceName := resourceNameArg(args)
	appName := strings.TrimSpace(spec.App)
	system := action != nil && action.UsesSystemApp()
	if !system || appName == "" {
		resolved, err := pluginCommandApp(client, resourceName)
		if err != nil {
			return nil, err
		}
		appName = resolved
	}
	appRelease, err := client.GetAppRelease(appName)
	if err != nil {
		if system && isForbidden(err) {
			// An account or cluster command runs on the plugin's own app;
			// there is no user app to give a job token for (NEW-89).
			return nil, fmt.Errorf("%s runs on the %s plugin app, which needs a cluster admin login; use the plugin's dashboard page or ask an operator", pluginActionName(spec, action), appName)
		}
		if system {
			return nil, fmt.Errorf("error getting app release: %s", err)
		}
		if !isReleaseMissing(err) {
			return nil, fmt.Errorf("error getting app release: %s", err)
		}
		appRelease = &ct.Release{}
	}

	var resources []*ct.Resource
	if !system {
		if list, lerr := client.AppResourceList(appName); lerr == nil {
			resources = list
		}
	}

	in, resourceRelease, err := pluginInterp(client, spec, appRelease, resources, resourceName)
	if err != nil {
		if strings.TrimSpace(spec.ResourceEnv) == "" && isForbidden(err) {
			return nil, fmt.Errorf("%s reads the %s plugin release, which needs a cluster admin login: this plugin's API does not take plugin job tokens yet (no job_token in its manifest); ask an operator to update the plugin", pluginActionName(spec, action), spec.App)
		}
		return nil, err
	}
	in.AppName = appName
	if resourceRelease == nil || resourceRelease.ID == "" {
		return nil, fmt.Errorf("error getting %s release", spec.Command)
	}
	if err := checkLegacyResourceImage(client, spec, action, in.Resource, resourceRelease); err != nil {
		return nil, explainImageTooOld(spec, action, appName, err)
	}

	jobArgs, err := plugin.InterpolateAll(action.Args, in)
	if err != nil {
		return nil, err
	}
	jobArgs, err = appendPluginOptions(compactPluginArgs(jobArgs), spec, action, args, in.Resource)
	if err != nil {
		return nil, err
	}

	env := make(map[string]string, len(action.Env)+6)
	for k, v := range action.Env {
		s, err := plugin.Interpolate(v, in)
		if err != nil {
			return nil, err
		}
		env[k] = s
	}
	copyAppPGEnv(env, in.App)
	if env["REDISCLI_AUTH"] == "" && in.App["REDIS_PASSWORD"] != "" {
		env["REDISCLI_AUTH"] = in.App["REDIS_PASSWORD"]
	}
	jobArgs, env = quietRedisCLIAuth(jobArgs, env)
	jobArgs, env = quietPsqlPassword(jobArgs, env)
	// Appliance admin routes require CONTROLLER_KEY. Isolated database
	// releases deliberately do not have it, and the task job runs on the
	// user app (a shell on the plugin app is refused). Copy the plugin
	// app's key into this one task so pg:wait and the other API tasks
	// can authenticate. redis-cli and psql do not.
	copyPluginAPIAuth(client, spec, jobArgs, env)

	return &runConfig{
		App:        appName,
		Release:    resourceRelease.ID,
		Env:        env,
		Args:       jobArgs,
		DisableLog: true,
		Exit:       true,
		// Plugin CLIs talk to plugin APIs (scheduler.discoverd, etc.).
		// User-partition jobs only resolve leader.<datastore>.discoverd.
		Partition: ct.PartitionTypeSystem,
	}, nil
}

// pluginAPITask is a job whose argv is `/bin/flynn-*-api task ...`.
func pluginAPITask(args []string) bool {
	for i, arg := range args {
		base := path.Base(arg)
		if strings.HasPrefix(base, "flynn-") && strings.HasSuffix(base, "-api") {
			return i+1 < len(args) && args[i+1] == "task"
		}
	}
	return false
}

// copyPluginAPIAuth adds the plugin release's controller key to an API
// task job. Missing plugin env is left alone; the task then fails closed.
func copyPluginAPIAuth(client pluginJobClient, spec *plugin.CLI, args []string, env map[string]string) {
	if client == nil || spec == nil || env == nil || !pluginAPITask(args) {
		return
	}
	if strings.TrimSpace(env["CONTROLLER_KEY"]) != "" || strings.TrimSpace(env["AUTH_KEY"]) != "" {
		return
	}
	app := strings.TrimSpace(spec.App)
	if app == "" {
		return
	}
	rel, err := client.GetAppRelease(app)
	if err != nil {
		return
	}
	for k, v := range plugin.APIAuthEnv(rel) {
		env[k] = v
	}
}

func compactPluginArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a != "" {
			out = append(out, a)
		}
	}
	return out
}

// quietRedisCLIAuth moves redis-cli -a/--pass off argv onto REDISCLI_AUTH.
// redis-cli prints "Using a password with '-a' or '-u' may not be safe" when
// the password is a flag; the env var is the supported quiet path.
func quietRedisCLIAuth(args []string, env map[string]string) ([]string, map[string]string) {
	if env == nil {
		env = map[string]string{}
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch {
		case (args[i] == "-a" || args[i] == "--pass") && i+1 < len(args):
			if env["REDISCLI_AUTH"] == "" {
				env["REDISCLI_AUTH"] = args[i+1]
			}
			i++
		case strings.HasPrefix(args[i], "--pass="):
			if env["REDISCLI_AUTH"] == "" {
				env["REDISCLI_AUTH"] = strings.TrimPrefix(args[i], "--pass=")
			}
		default:
			out = append(out, args[i])
		}
	}
	if env["REDISCLI_AUTH"] == "" && env["REDIS_PASSWORD"] != "" {
		env["REDISCLI_AUTH"] = env["REDIS_PASSWORD"]
	}
	return out, env
}

// quietPsqlPassword moves the password of a postgres:// URL on a psql argv
// into PGPASSWORD. The job argv is logged by flynn-host ("started with
// command ...") and readable by every process on the host (NEW-67).
func quietPsqlPassword(args []string, env map[string]string) ([]string, map[string]string) {
	if len(args) == 0 || path.Base(args[0]) != "psql" {
		return args, env
	}
	if env == nil {
		env = map[string]string{}
	}
	out := append([]string(nil), args...)
	for i := 1; i < len(out); i++ {
		u, err := url.Parse(out[i])
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.User == nil {
			continue
		}
		pw, ok := u.User.Password()
		if !ok {
			continue
		}
		if cur := env["PGPASSWORD"]; cur != "" && cur != pw {
			continue
		}
		env["PGPASSWORD"] = pw
		u.User = url.User(u.User.Username())
		out[i] = u.String()
	}
	return out, env
}

func copyAppPGEnv(env, app map[string]string) {
	if env == nil || app == nil {
		return
	}
	for _, k := range []string{"PGHOST", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSSLMODE", "PGPORT"} {
		if env[k] == "" && app[k] != "" {
			env[k] = app[k]
		}
	}
}

func ownedPluginJobConfig(client pluginJobClient, spec *plugin.CLI, action *plugin.CLIAction, args *docopt.Args) (*runConfig, error) {
	if spec == nil || action == nil {
		return nil, fmt.Errorf("missing plugin CLI action")
	}
	pluginApp := strings.TrimSpace(spec.App)
	if pluginApp == "" {
		return nil, fmt.Errorf("%s plugin CLI is missing the plugin app name", spec.Command)
	}
	appName, err := pluginCommandApp(client, resourceNameArg(args))
	if err != nil {
		return nil, err
	}
	appRelease, err := client.GetAppRelease(appName)
	if err != nil && !isReleaseMissing(err) {
		return nil, fmt.Errorf("error getting app release: %s", err)
	}
	var resources []*ct.Resource
	if list, lerr := client.AppResourceList(appName); lerr == nil {
		resources = list
	}
	names, err := ownedInstanceNames(spec, appRelease, resources, args)
	if err != nil {
		return nil, err
	}
	jobArgs, err := plugin.InterpolateAll(action.Args, plugin.Interp{AppName: pluginApp})
	if err != nil {
		return nil, err
	}
	jobArgs = compactPluginArgs(jobArgs)
	jobArgs = append(jobArgs, strings.Join(names, ","))
	// The plugin app is a datastore app: the CLI and the controller refuse
	// a job on it (NEW-11, DATA-69). An owned action is a call to the plugin
	// API, so it runs on the user app in the plugin's current image with a
	// token for this one job, like the other plugin API tasks (NEW-44).
	return &runConfig{
		App:        appName,
		Plugin:     &ct.PluginJobRequest{Plugin: pluginApp, API: true},
		Args:       jobArgs,
		DisableLog: true,
		Exit:       true,
	}, nil
}

// legacyOwnedPluginJobConfig is an owned action of a plugin whose API does
// not take job tokens: it copies the plugin's key, so it needs an operator.
func legacyOwnedPluginJobConfig(client pluginJobClient, spec *plugin.CLI, action *plugin.CLIAction, args *docopt.Args) (*runConfig, error) {
	if spec == nil || action == nil {
		return nil, fmt.Errorf("missing plugin CLI action")
	}
	pluginApp := strings.TrimSpace(spec.App)
	if pluginApp == "" {
		return nil, fmt.Errorf("%s plugin CLI is missing the plugin app name", spec.Command)
	}
	appName, err := pluginCommandApp(client, resourceNameArg(args))
	if err != nil {
		return nil, err
	}
	appRelease, err := client.GetAppRelease(appName)
	if err != nil && !isReleaseMissing(err) {
		return nil, fmt.Errorf("error getting app release: %s", err)
	}
	var resources []*ct.Resource
	if list, lerr := client.AppResourceList(appName); lerr == nil {
		resources = list
	}
	names, err := ownedInstanceNames(spec, appRelease, resources, args)
	if err != nil {
		return nil, err
	}
	cmd := plugin.ColonName(spec.Command, action.Name)
	pluginRel, err := client.GetAppRelease(pluginApp)
	if err != nil || pluginRel == nil || pluginRel.ID == "" {
		reason := "no release"
		if err != nil {
			reason = err.Error()
		}
		return nil, fmt.Errorf("%s reads the %s release, which needs a cluster admin login (%s); an operator can run flynn-host %s %s", cmd, pluginApp, reason, cmd, strings.Join(names, ","))
	}
	jobArgs, err := plugin.InterpolateAll(action.Args, plugin.Interp{AppName: pluginApp})
	if err != nil {
		return nil, err
	}
	jobArgs = compactPluginArgs(jobArgs)
	jobArgs = append(jobArgs, strings.Join(names, ","))
	// The plugin app is a datastore app: the CLI and the controller refuse
	// a job on it (NEW-11, DATA-69). An owned action is a call to the plugin
	// API, so it runs on the user app in the plugin's current image (not
	// the resource's possibly older one) with only the plugin's API key,
	// like the other plugin API tasks.
	env := plugin.APIAuthEnv(pluginRel)
	if len(env) == 0 {
		return nil, fmt.Errorf("%s: the %s release has no API key; an operator can run flynn-host %s %s", cmd, pluginApp, cmd, strings.Join(names, ","))
	}
	return &runConfig{
		App:        appName,
		Release:    pluginRel.ID,
		Env:        env,
		Args:       jobArgs,
		DisableLog: true,
		Exit:       true,
		Partition:  ct.PartitionTypeSystem,
	}, nil
}

// ownedInstanceNames is the resource apps attached to the current app.
// --all means every one of those. A name or comma-separated list must be
// among them. One attached resource is the default.
func ownedInstanceNames(spec *plugin.CLI, appRelease *ct.Release, resources []*ct.Resource, args *docopt.Args) ([]string, error) {
	env := map[string]string{}
	if appRelease != nil && appRelease.Env != nil {
		env = appRelease.Env
	}
	matched := pluginMatchingResources(spec, resources)
	named := pluginInstanceNames(spec, env, matched)
	if len(named) == 0 {
		return nil, pluginResourceMissingErr(spec)
	}
	// After a failover the URLs still have the name of the first primary, which is
	// stopped. The resource names the instance that serves it.
	owned := pluginInstanceNames(spec, nil, matched)
	if len(owned) == 0 {
		owned = named
	}
	if args != nil && args.Bool["--all"] {
		return owned, nil
	}
	var requested []string
	if name := resourceNameArg(args); name != "" {
		requested = append(requested, name)
	}
	if raw := maintenanceInstancesArg(args); raw != "" {
		requested = append(requested, splitInstanceList(raw)...)
	}
	if len(requested) == 0 {
		if len(owned) == 1 {
			return owned, nil
		}
		return nil, fmt.Errorf("%w\nOr pass --all to maintain every %s resource on this app", pluginMultipleInstances(spec, owned), spec.Command)
	}
	have := map[string]string{}
	for _, n := range named {
		have[strings.ToLower(n)] = n
	}
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range requested {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		canon := raw
		if spec != nil {
			canon = resname.Canonical(spec.Command, raw)
		}
		name, ok := have[strings.ToLower(canon)]
		if !ok {
			name, ok = have[strings.ToLower(raw)]
		}
		if !ok {
			return nil, fmt.Errorf("%s is not attached to this app", raw)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("pass a resource attached to this app, a comma-separated list, or --all")
	}
	return out, nil
}

func maintenanceInstancesArg(args *docopt.Args) string {
	if args == nil {
		return ""
	}
	if args.String != nil {
		if v := strings.TrimSpace(args.String["<instances>"]); v != "" {
			return v
		}
	}
	if args.All == nil {
		return ""
	}
	switch v := args.All["<instances>"].(type) {
	case string:
		return strings.TrimSpace(v)
	case []string:
		return strings.Join(v, ",")
	default:
		return ""
	}
}

func splitInstanceList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func resourceNameArg(args *docopt.Args) string {
	if args == nil || args.String == nil {
		return ""
	}
	for _, k := range []string{"<name>", "<resource>", "<follower>"} {
		if v := strings.TrimSpace(args.String[k]); v != "" {
			return v
		}
	}
	return ""
}

func pluginInterp(client appReleaseGetter, spec *plugin.CLI, appRelease *ct.Release, resources []*ct.Resource, resourceName string) (plugin.Interp, *ct.Release, error) {
	in := plugin.Interp{App: map[string]string{}}
	if appRelease != nil && appRelease.Env != nil {
		in.App = cloneEnv(appRelease.Env)
	}

	var selected *ct.Resource
	switch {
	case spec.ResourceEnv != "":
		name, res, err := resolvePluginInstance(spec, in.App, resources, resourceName)
		if err != nil {
			return in, nil, err
		}
		in.Resource = name
		selected = res
	case spec.App != "":
		in.Resource = spec.App
	default:
		return in, nil, fmt.Errorf("%s plugin CLI does not declare a resource", spec.Command)
	}

	instanceRelease, err := client.GetAppRelease(in.Resource)
	if err != nil {
		if spec.ResourceEnv == "" || !isReleaseMissing(err) {
			return in, nil, fmt.Errorf("error getting %s release: %w", spec.Command, err)
		}
		instanceRelease = nil
	}
	resRelease := instanceRelease
	if resRelease != nil {
		in.ResourceEnv = resRelease.Env
	}

	src := connectionEnvForInstance(in.App, in.Resource, selected, instanceRelease)
	if selected == nil && strings.TrimSpace(resourceName) != "" && instanceRelease == nil && len(src) == 0 {
		return in, nil, fmt.Errorf("no %s resource named %s", spec.Command, in.Resource)
	}
	if selected != nil && selected.Env != nil {
		applyNamedResource(in.App, in.Resource, selected.Env)
	} else if strings.TrimSpace(resourceName) != "" && len(src) > 0 {
		applyNamedResource(in.App, in.Resource, src)
	}

	if (resRelease == nil || resRelease.ID == "") && spec.App != "" && spec.App != in.Resource {
		pluginRel, perr := client.GetAppRelease(spec.App)
		if perr == nil && pluginRel != nil && pluginRel.ID != "" {
			resRelease = pluginRel
		}
	}
	if resRelease == nil || resRelease.ID == "" {
		if err != nil {
			return in, nil, fmt.Errorf("error getting %s release: %s", spec.Command, err)
		}
		return in, nil, fmt.Errorf("error getting %s release", spec.Command)
	}
	return in, resRelease, nil
}

func resolvePluginInstance(spec *plugin.CLI, env map[string]string, resources []*ct.Resource, resourceName string) (string, *ct.Resource, error) {
	matched := pluginMatchingResources(spec, resources)
	names := pluginInstanceNames(spec, env, matched)
	want := strings.TrimSpace(resourceName)
	if want != "" {
		want = resname.Canonical(spec.Command, want)
		if res := lookupPluginResource(matched, want, resourceName); res != nil {
			if name := resourceDisplayName(res); name != "" {
				return name, res, nil
			}
			return want, res, nil
		}
		for _, n := range names {
			if strings.EqualFold(n, want) || strings.EqualFold(n, strings.TrimSpace(resourceName)) {
				return n, lookupPluginResource(matched, n, ""), nil
			}
		}
		return want, nil, nil
	}
	if len(matched) == 1 {
		if name := resourceDisplayName(matched[0]); name != "" {
			return name, matched[0], nil
		}
	}
	if len(matched) > 1 {
		all := pluginInstanceNames(spec, nil, matched)
		if len(all) != 1 {
			return "", nil, pluginMultipleInstances(spec, all)
		}
		// After a promote two add-ons are on the promoted instance (NEW-65).
		return all[0], matched[0], nil
	}
	if len(names) == 1 {
		return names[0], lookupPluginResource(matched, names[0], ""), nil
	}
	if len(names) > 1 {
		return "", nil, pluginMultipleInstances(spec, names)
	}
	return "", nil, pluginResourceMissingErr(spec)
}

func pluginMatchingResources(spec *plugin.CLI, list []*ct.Resource) []*ct.Resource {
	var out []*ct.Resource
	for _, r := range list {
		if pluginResourceMatches(spec, r) {
			out = append(out, r)
		}
	}
	return out
}

func lookupPluginResource(list []*ct.Resource, names ...string) *ct.Resource {
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		for _, r := range list {
			if resourceMatchesRef(r, name) {
				return r
			}
		}
	}
	return nil
}

func pluginInstanceNames(spec *plugin.CLI, env map[string]string, resources []*ct.Resource) []string {
	seen := map[string]struct{}{}
	var names []string
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" {
			return
		}
		if spec != nil && spec.ResourceEnv != "" {
			n = resname.Canonical(spec.Command, n)
		}
		if _, ok := seen[n]; ok {
			return
		}
		seen[n] = struct{}{}
		names = append(names, n)
	}
	for _, r := range resources {
		add(resourceDisplayName(r))
	}
	if spec != nil && spec.ResourceEnv != "" && env != nil {
		add(env[spec.ResourceEnv])
	}
	for _, n := range instanceNamesFromEnv(spec, env) {
		add(n)
	}
	sort.Strings(names)
	return names
}

func instanceNamesFromEnv(spec *plugin.CLI, env map[string]string) []string {
	if env == nil {
		return nil
	}
	cmd := ""
	if spec != nil {
		cmd = strings.ToLower(strings.TrimSpace(spec.Command))
	}
	re := instanceDiscoverdRe(cmd)
	var names []string
	for _, v := range env {
		for _, m := range re.FindAllStringSubmatch(v, -1) {
			if len(m) > 1 {
				names = append(names, m[1])
			}
		}
	}
	return names
}

func instanceDiscoverdRe(command string) *regexp.Regexp {
	return regexp.MustCompile(`(?:leader\.)?(` + instanceNamePattern(command) + `)\.discoverd`)
}

func pluginResourceMissingErr(spec *plugin.CLI) error {
	msg := ""
	if spec != nil {
		msg = spec.ResourceMissing
		if msg == "" {
			msg = fmt.Sprintf("No %s add-on found. Provision one with `flynn addons:create %s`", spec.Command, spec.Command)
		}
	}
	return fmt.Errorf("%s", msg)
}

func pluginMultipleInstances(spec *plugin.CLI, names []string) error {
	cmd := "resource"
	if spec != nil && spec.Command != "" {
		cmd = spec.Command
	}
	var b strings.Builder
	fmt.Fprintf(&b, "multiple %s resources; specify the name:\n", cmd)
	for _, n := range names {
		fmt.Fprintf(&b, "  %s\n", n)
	}
	return fmt.Errorf("%s", strings.TrimRight(b.String(), "\n"))
}

func connectionEnvForInstance(app map[string]string, name string, res *ct.Resource, release *ct.Release) map[string]string {
	if res != nil && res.Env != nil {
		return res.Env
	}
	if release != nil && release.Env != nil {
		return release.Env
	}
	return envForNamedInstance(app, name)
}

func envForNamedInstance(env map[string]string, name string) map[string]string {
	out := map[string]string{}
	if name == "" || env == nil {
		return out
	}
	prefix := resname.EnvPrefix(name)
	pick := func(v string) bool {
		return v != "" && strings.Contains(v, name)
	}
	keys := []string{}
	for k := range env {
		if resname.PostgresColorURLKey(k) || resname.RedisColorURLKey(k) ||
			resname.MySQLColorURLKey(k) || resname.MongoDBColorURLKey(k) ||
			resname.ClickHouseColorURLKey(k) || resname.KafkaColorURLKey(k) {
			keys = append(keys, k)
		}
	}
	keys = append(keys, prefix+"_DATABASE_URL", prefix+"_POSTGRES_URL", "POSTGRES_URL", "DATABASE_URL", "REDIS_URL")
	for _, k := range keys {
		if pick(env[k]) {
			setConnectionURLs(out, env[k])
			break
		}
	}
	if out["POSTGRES_URL"] == "" {
		for _, v := range env {
			if strings.Contains(v, "://") && strings.Contains(v, name) {
				setConnectionURLs(out, v)
				break
			}
		}
	}
	if prefix != "" {
		for _, k := range []string{"PGHOST", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGPORT", "PGSSLMODE", "POSTGRES_PASSWORD"} {
			if v := env[prefix+"_"+k]; v != "" {
				out[k] = v
			}
		}
	}
	return out
}

// setConnectionURLs files one connection URL under every alias a console
// manifest might read. POSTGRES_URL/DATABASE_URL stay the generic slots (that
// is what the postgres console and the fallbacks in applyNamedResource look
// at); the scheme-specific alias is what the newer engine consoles read.
func setConnectionURLs(out map[string]string, v string) {
	out["POSTGRES_URL"] = v
	out["DATABASE_URL"] = v
	lower := strings.ToLower(v)
	switch {
	case strings.HasPrefix(lower, "redis"):
		out["REDIS_URL"] = v
	case strings.HasPrefix(lower, "mysql"), strings.HasPrefix(lower, "mariadb"):
		out["MYSQL_URL"] = v
	case strings.HasPrefix(lower, "mongodb"):
		out["MONGO_URL"] = v
	case strings.HasPrefix(lower, "clickhouse"):
		out["CLICKHOUSE_URL"] = v
	case strings.HasPrefix(lower, "kafka"):
		out["KAFKA_URL"] = v
	}
}

func cloneEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

func isReleaseMissing(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, controller.ErrNotFound) || errors.Is(err, ct.ErrNotFound) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "resource not found") || strings.Contains(s, "no release for")
}

// applyNamedResource points console placeholders at the instance named on the
// command line. Host keys from the app's default attachment are dropped so
// manifests fall back to leader.<name>.discoverd, then the instance release
// env (password, URL) is copied in. MYSQL_PWD on a live mysql job is the
// superuser; MYSQL_APP_PASSWORD is the resource:add user console needs.
func applyNamedResource(app map[string]string, resource string, env map[string]string) {
	if app == nil {
		return
	}
	for _, key := range []string{
		"REDIS_HOST", "POSTGRES_URL", "DATABASE_URL", "MYSQL_HOST", "MYSQL_URL", "MONGO_HOST",
		"MONGO_URL", "CLICKHOUSE_HOST", "CLICKHOUSE_URL", "CLICKHOUSE_HTTP_URL",
		"CLICKHOUSE_USER", "CLICKHOUSE_PASSWORD",
		"KAFKA_HOST", "KAFKA_URL", "FLYNN_KAFKA_BOOTSTRAP_SERVERS",
		"KAFKA_BROKER_URLS", "FLYNN_KAFKA_CLIENT_CERT",
		"FLYNN_KAFKA_CLIENT_CERT_KEY", "FLYNN_KAFKA_SASL_USERNAME", "FLYNN_KAFKA_SASL_PASSWORD",
		"FLYNN_KAFKA_SASL_MECHANISM", "FLYNN_KAFKA_TOPIC_PREFIX",
	} {
		delete(app, key)
	}
	for key := range app {
		if strings.HasSuffix(key, "_TRUSTED_CERT") { // each instance has its own CA
			delete(app, key)
		}
	}
	for key, val := range env {
		if val != "" {
			app[key] = val
		}
	}
	if resource != "" {
		named := envForNamedInstance(app, resource)
		if app["DATABASE_URL"] == "" && named["DATABASE_URL"] != "" {
			app["DATABASE_URL"] = named["DATABASE_URL"]
		}
		if app["POSTGRES_URL"] == "" && named["POSTGRES_URL"] != "" {
			app["POSTGRES_URL"] = named["POSTGRES_URL"]
		}
		if app["REDIS_URL"] == "" && named["REDIS_URL"] != "" {
			app["REDIS_URL"] = named["REDIS_URL"]
		}
	}
	if app["POSTGRES_URL"] == "" && strings.Contains(strings.ToLower(app["DATABASE_URL"]), "postgres") {
		app["POSTGRES_URL"] = app["DATABASE_URL"]
	}
	if app["DATABASE_URL"] == "" && app["POSTGRES_URL"] != "" {
		app["DATABASE_URL"] = app["POSTGRES_URL"]
	}
	// Isolated mysql/mongodb jobs keep *_PWD as the superuser for replication.
	// Console interpolates the app user + *_PWD, so prefer the app password.
	if pwd := app["MYSQL_APP_PASSWORD"]; pwd != "" {
		app["MYSQL_PWD"] = pwd
	}
	if pwd := app["MONGO_APP_PASSWORD"]; pwd != "" {
		app["MONGO_PWD"] = pwd
	}
	if su := app["KAFKA_SUPERUSER_PASSWORD"]; su != "" {
		app["FLYNN_KAFKA_SASL_PASSWORD"] = su
		app["FLYNN_KAFKA_SASL_USERNAME"] = "flynn-admin"
		app["FLYNN_KAFKA_SASL_MECHANISM"] = "SCRAM-SHA-256"
	}
	if resource != "" {
		host := "leader." + resource + ".discoverd"
		for _, key := range []string{"REDIS_HOST", "MYSQL_HOST", "MONGO_HOST", "CLICKHOUSE_HOST", "KAFKA_HOST"} {
			if app[key] == "" {
				app[key] = host
			}
		}
		if app["FLYNN_KAFKA_BOOTSTRAP_SERVERS"] == "" {
			app["FLYNN_KAFKA_BOOTSTRAP_SERVERS"] = host + ":9092"
		}
	}
}

func pluginJobIO(config *runConfig, action *plugin.CLIAction, args *docopt.Args) (func(), error) {
	var closers []io.Closer
	var bars []*pb.ProgressBar
	cleanup := func() {
		for _, b := range bars {
			b.Finish()
		}
		for _, c := range closers {
			c.Close()
		}
	}

	quiet := false
	if action.Quiet != "" {
		quiet = args.Bool[action.Quiet]
	}
	showProgress := action.Progress && !quiet && term.IsTerminal(os.Stderr.Fd())

	if action.StdoutFile != "" {
		config.Stdout = os.Stdout
		if filename := args.String[action.StdoutFile]; filename != "" {
			f, err := os.Create(filename)
			if err != nil {
				cleanup()
				return nil, err
			}
			closers = append(closers, f)
			config.Stdout = f
		}
		if showProgress {
			bar := pb.New(0)
			bar.SetUnits(pb.U_BYTES)
			bar.ShowBar = false
			bar.ShowSpeed = true
			bar.Output = os.Stderr
			bar.Start()
			bars = append(bars, bar)
			config.Stdout = io.MultiWriter(config.Stdout, bar)
		}
	}

	if action.StdinFile != "" {
		config.Stdin = os.Stdin
		var size int64
		if filename := args.String[action.StdinFile]; filename != "" {
			f, err := os.Open(filename)
			if err != nil {
				cleanup()
				return nil, err
			}
			closers = append(closers, f)
			stat, err := f.Stat()
			if err != nil {
				cleanup()
				return nil, err
			}
			size = stat.Size()
			config.Stdin = f
		}
		if showProgress {
			bar := pb.New(0)
			bar.SetUnits(pb.U_BYTES)
			if size > 0 {
				bar.Total = size
			} else {
				bar.ShowBar = false
			}
			bar.ShowSpeed = true
			bar.Output = os.Stderr
			bar.Start()
			bars = append(bars, bar)
			config.Stdin = bar.NewProxyReader(config.Stdin)
		}
	}
	return cleanup, nil
}

// pluginActionName is the colon form of an action (scheduler:list).
func pluginActionName(spec *plugin.CLI, action *plugin.CLIAction) string {
	if action == nil {
		return spec.Command
	}
	return plugin.ColonName(spec.Command, action.Name)
}

// pluginJobReleaseEnv says whether the job asks for its release's env
// (release_env). A plugin API job never does: its release is the plugin's,
// whose env holds the plugin's CONTROLLER_KEY, and the job runs on a user's
// app (NEW-89). It authenticates with its job token.
func pluginJobReleaseEnv(config *runConfig, action *plugin.CLIAction) bool {
	if action == nil || !action.ReleaseEnv {
		return false
	}
	return config == nil || config.Plugin == nil || !config.Plugin.API
}
