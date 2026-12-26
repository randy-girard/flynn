package plugin

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

var (
	appGoneTimeout = 2 * time.Minute
	appGonePoll    = 500 * time.Millisecond
)

// uninstallAPI is the controller subset used to tear down an installed plugin.
// Tests replace Installer.UninstallClient.
type uninstallAPI interface {
	AppList() ([]*ct.App, error)
	GetApp(id string) (*ct.App, error)
	GetAppRelease(appID string) (*ct.Release, error)
	DeleteApp(appID string) (*ct.AppDeletion, error)
	ResourceList(providerID string) ([]*ct.Resource, error)
	AppResourceList(appID string) ([]*ct.Resource, error)
	GetProvider(providerID string) (*ct.Provider, error)
	DeleteProvider(providerID string) error
}

// UninstallOptions is flynn-host plugin:uninstall.
type UninstallOptions struct {
	Name        string
	Force       bool
	Yes         bool
	Cwd         string
	GitHubOrg   string
	PluginsFile string
	CredsFile   string
}

func (in *Installer) uninstallAPI() uninstallAPI {
	if in != nil && in.UninstallClient != nil {
		return in.UninstallClient
	}
	if in != nil && in.Client != nil {
		return in.Client
	}
	return nil
}

// Uninstall removes an installed plugin app, its host webhooks, and optional
// uninstall hook. Flynn does not special-case plugin names. Resource-provider
// plugins with provisioned resources still in use refuse unless Force is set.
// Exclusive platform-postgres databases (metrics, sessions) are only dropped
// after --yes or an interactive confirm. DeleteApp then drops HTTP/TCP routes
// and those exclusive resources. waitAppGone polls until the app is gone so a
// reinstall cannot reuse a release DATABASE_URL after the Postgres role has
// been dropped.
func (in *Installer) Uninstall(opts UninstallOptions) error {
	api := in.uninstallAPI()
	if api == nil {
		return fmt.Errorf("missing controller client")
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		return fmt.Errorf("plugin name is required")
	}
	apps, err := api.AppList()
	if err != nil {
		return fmt.Errorf("list apps: %w", err)
	}
	app, err := LookupPluginApp(apps, name)
	if err != nil {
		return err
	}
	rec := RecordFromApp(app)
	in.logf("uninstalling plugin %s (kind %s)", rec.Name, rec.Kind)

	if err := in.ensureProviderUnused(rec, app.ID, opts.Force); err != nil {
		return err
	}
	if err := in.confirmPluginDatabaseDeletion(api, rec, app, opts); err != nil {
		return err
	}
	if err := in.runUninstallHook(rec, opts); err != nil {
		return err
	}
	in.removeInstalledDBRuntimes(rec)
	if err := in.removePluginWebhooks(rec.Name); err != nil {
		return err
	}

	in.logf("deleting app %s", app.Name)
	var delErr error
	if _, err := api.DeleteApp(app.ID); err != nil {
		delErr = fmt.Errorf("delete app %s: %w", app.Name, err)
	}
	if err := in.waitAppGone(api, app); err != nil {
		if delErr != nil {
			return delErr
		}
		return err
	}
	in.deleteProvider(api, rec)
	in.persistInventory()
	in.logf("plugin %s uninstalled", rec.Name)
	return nil
}

// deleteProvider deletes the provider of a plugin whose app is gone (NEW-191). It
// stays when another app has it, and the controller keeps it while a resource of it
// exists (--force). The plugin is uninstalled either way.
func (in *Installer) deleteProvider(api uninstallAPI, rec Installed) {
	if rec.Kind != KindResourceProvider {
		return
	}
	stays := func(why any) { in.logf("the provider %s stays: %v", rec.provider(), why) }
	p, err := api.GetProvider(rec.provider())
	if errors.Is(err, controller.ErrNotFound) {
		return
	}
	if err != nil {
		stays(err)
		return
	}
	apps, err := api.AppList()
	if err != nil {
		stays(err)
		return
	}
	user := providerUser(apps, p.URL, rec.AppID)
	for _, app := range apps {
		if app != nil && app.Plugin() && app.ID != rec.AppID && RecordFromApp(app).provider() == p.Name {
			user = "the app " + app.Name
		}
	}
	if user != "" {
		stays("it belongs to " + user)
		return
	}
	if err := api.DeleteProvider(p.ID); err != nil {
		stays(err)
		return
	}
	in.logf("deleted the provider %s", p.Name)
}

// provider is the name of the plugin's provider, or empty.
func (rec Installed) provider() string {
	name := strings.TrimSpace(rec.Provider)
	if name == "" && rec.Kind == KindResourceProvider {
		name = rec.Name
	}
	return name
}

func (in *Installer) waitAppGone(api uninstallAPI, app *ct.App) error {
	if api == nil || app == nil {
		return nil
	}
	deadline := time.Now().Add(appGoneTimeout)
	ids := []string{app.ID, app.Name}
	for {
		gone := true
		for _, id := range ids {
			if strings.TrimSpace(id) == "" {
				continue
			}
			_, err := api.GetApp(id)
			if err == nil {
				gone = false
				break
			}
			if err != controller.ErrNotFound && !errors.Is(err, controller.ErrNotFound) {
				return fmt.Errorf("wait for %s deletion: %w", app.Name, err)
			}
		}
		if gone {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for app %s to be deleted", app.Name)
		}
		in.logf("waiting for app %s to finish deleting", app.Name)
		time.Sleep(appGonePoll)
	}
}

func (in *Installer) ensureProviderUnused(rec Installed, pluginAppID string, force bool) error {
	provider := rec.provider()
	if provider == "" {
		return nil
	}
	api := in.uninstallAPI()
	if api == nil {
		return nil
	}
	resources, err := api.ResourceList(provider)
	if err != nil {
		if !force {
			return fmt.Errorf("list %s resources: %w (pass --force to uninstall anyway)", provider, err)
		}
		in.logf("warning: could not list %s resources: %s (--force)", provider, err)
		return nil
	}
	// Count every resource except those attached only to the plugin app.
	// A resource with no attached app still holds provider state.
	n := 0
	for _, r := range resources {
		if r == nil {
			continue
		}
		inUse := true
		if len(r.Apps) > 0 {
			inUse = false
			for _, appID := range r.Apps {
				if appID != pluginAppID {
					inUse = true
					break
				}
			}
		}
		if inUse {
			n++
		}
	}
	if n == 0 {
		return nil
	}
	if !force {
		return fmt.Errorf("%s still has %d provisioned resource(s); deprovision them or pass --force", provider, n)
	}
	in.logf("warning: uninstalling %s with %d provisioned resource(s) still in use (--force)", provider, n)
	return nil
}

func pluginDatabaseDeletionError(name string) error {
	return fmt.Errorf("uninstalling %s would delete its platform-postgres database. Re-run with --yes to confirm, or confirm on a TTY", strings.TrimSpace(name))
}

// confirmPluginDatabaseDeletion asks before DeleteApp deprovisions an exclusive
// platform-postgres database. Plugin update must not reach this path.
func (in *Installer) confirmPluginDatabaseDeletion(api uninstallAPI, rec Installed, app *ct.App, opts UninstallOptions) error {
	if app == nil {
		return nil
	}
	var resources []*ct.Resource
	if api != nil {
		listed, err := api.AppResourceList(app.ID)
		if err != nil {
			in.logf("warning: could not list resources for %s: %s", app.Name, err)
		} else {
			resources = listed
		}
	}
	var release *ct.Release
	if api != nil {
		if r, err := api.GetAppRelease(app.ID); err == nil {
			release = r
		}
	}
	if !pluginWouldDropDatabase(resources, release) {
		return nil
	}
	in.logf("uninstalling %s will delete its exclusive platform-postgres database", rec.Name)
	if opts.Yes {
		in.logf("accepted database deletion via --yes")
		return nil
	}
	if !in.interactive() {
		return pluginDatabaseDeletionError(rec.Name)
	}
	fmt.Fprintf(in.writer(), "Delete the platform-postgres database for %s? This cannot be undone. [y/N]: ", rec.Name)
	line, err := bufio.NewReader(in.reader()).ReadString('\n')
	if err != nil && err != io.EOF {
		return fmt.Errorf("confirm database deletion: %w", err)
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "y" || ans == "yes" {
		return nil
	}
	return fmt.Errorf("uninstall of %s declined", rec.Name)
}

func pluginWouldDropDatabase(resources []*ct.Resource, release *ct.Release) bool {
	for _, r := range resources {
		if resourceIsExclusivePluginDatabase(r) {
			return true
		}
	}
	if release != nil && release.Env != nil && strings.TrimSpace(release.Env["DATABASE_URL"]) != "" {
		return true
	}
	return false
}

func resourceIsExclusivePluginDatabase(r *ct.Resource) bool {
	if r == nil || len(r.Apps) > 1 {
		return false
	}
	if r.Env == nil {
		return false
	}
	if strings.TrimSpace(r.Env["DATABASE_URL"]) != "" {
		return true
	}
	return strings.TrimSpace(r.Env["FLYNN_POSTGRES"]) != ""
}

func (in *Installer) runUninstallHook(rec Installed, opts UninstallOptions) error {
	source := strings.TrimSpace(rec.Source)
	if source == "" {
		source = rec.Name
	}
	resolved, err := Resolve(InstallOptions{
		Source:      source,
		Ref:         rec.Ref,
		Cwd:         opts.Cwd,
		GitHubOrg:   opts.GitHubOrg,
		PluginsFile: opts.PluginsFile,
		CredsFile:   opts.CredsFile,
	})
	if err != nil {
		in.logf("skipping uninstall hook (could not resolve plugin source: %s)", err)
		return nil
	}
	root := resolved.Dir
	cleanup := func() {}
	if resolved.GitHub != nil {
		dir, err := in.fetchGitHub(resolved.GitHub, opts.CredsFile)
		if err != nil {
			in.logf("skipping uninstall hook (could not fetch GitHub source: %s)", err)
			return nil
		}
		cleanup = func() { os.RemoveAll(dir) }
		root = dir
	}
	defer cleanup()
	m, err := loadManifestAnyNames(root)
	if err != nil {
		in.logf("skipping uninstall hook: %s", err)
		return nil
	}
	rel := m.uninstallHook()
	if rel == "" {
		return nil
	}
	cluster := map[string]string{}
	if in.Client != nil {
		if env, err := ClusterEnv(in.Client); err == nil {
			cluster = env
		}
	}
	return in.runHook(root, m, rel, cluster)
}

func (in *Installer) removePluginWebhooks(pluginName string) error {
	hosts, err := in.webhookHosts()
	if err != nil {
		in.logf("warning: could not list hosts to remove plugin webhooks: %s", err)
		return nil
	}
	prefix := pluginWebhookIDPrefix(pluginName)
	for _, h := range hosts {
		listed, err := h.ListWebhooks()
		if err != nil {
			return fmt.Errorf("list webhooks on %s: %w", h.ID(), err)
		}
		for _, wh := range listed {
			if wh == nil || !strings.HasPrefix(wh.ID, prefix) {
				continue
			}
			if err := h.RemoveWebhook(wh.ID); err != nil {
				return fmt.Errorf("remove webhook %s on %s: %w", wh.ID, h.ID(), err)
			}
			in.logf("removed webhook %s from %s", wh.ID, h.ID())
		}
	}
	return nil
}
