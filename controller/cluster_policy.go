package main

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/host/resource"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"golang.org/x/net/context"
)

// enterprisePluginApp is the app flynn-host plugin:install enterprise creates.
const enterprisePluginApp = "enterprise-plugin"

func (c *controllerAPI) GetClusterPolicy(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	p, err := c.loadClusterPolicy()
	if err != nil {
		respondWithError(w, err)
		return
	}
	httphelper.JSON(w, 200, p)
}

func (c *controllerAPI) PutClusterPolicy(ctx context.Context, w http.ResponseWriter, req *http.Request) {
	var body ct.ClusterPolicy
	if err := httphelper.DecodeJSON(req, &body); err != nil {
		respondWithError(w, err)
		return
	}
	normalizeClusterPolicy(&body)
	if body.DefaultRuntime != "" {
		p, err := c.runtimeProfileRepo.GetByName(body.DefaultRuntime)
		if err == data.ErrNotFound {
			httphelper.ValidationError(w, "default_runtime", fmt.Sprintf("unknown runtime %q", body.DefaultRuntime))
			return
		} else if err != nil {
			respondWithError(w, err)
			return
		}
		body.DefaultRuntime = p.Name
	}
	if err := c.tenancy.SetClusterPolicy(&body); err != nil {
		respondWithError(w, err)
		return
	}
	_ = c.tenancy.Audit(c.actor(ctx), "policy.set", "", "", body)
	installed, err := c.enterprisePluginInstalled()
	if err != nil {
		respondWithError(w, err)
		return
	}
	body.Enforced = installed
	httphelper.JSON(w, 200, &body)
}

// loadClusterPolicy returns the stored policy with Enforced set. The policy
// is kept when the enterprise plugin is uninstalled so a reinstall restores
// it, but it is not enforced in the meantime.
func (c *controllerAPI) loadClusterPolicy() (*ct.ClusterPolicy, error) {
	p, err := c.tenancy.GetClusterPolicy()
	if err != nil {
		return nil, err
	}
	if p.Enforced, err = c.enterprisePluginInstalled(); err != nil {
		return nil, err
	}
	return p, nil
}

func (c *controllerAPI) enterprisePluginInstalled() (bool, error) {
	if c.appRepo == nil {
		return false, nil
	}
	app, err := c.appRepo.Get(enterprisePluginApp)
	if err == data.ErrNotFound {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return app.(*ct.App).Plugin(), nil
}

func normalizeClusterPolicy(p *ct.ClusterPolicy) {
	p.DefaultRuntime = strings.ToLower(strings.TrimSpace(p.DefaultRuntime))
	p.AllowedBuildpacks = normalizePolicyList(p.AllowedBuildpacks)
	p.ImageAllowlist = normalizePolicyList(p.ImageAllowlist)
	p.Enforced = false
	p.UpdatedAt = nil
}

func normalizePolicyList(in []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(in))
	for _, v := range in {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// enforceClusterPolicy applies the stored policy to a release for a
// non-system app before it is persisted.
func (c *controllerAPI) enforceClusterPolicy(app *ct.App, release *ct.Release) error {
	if app == nil || app.System() || release == nil {
		return nil
	}
	pol, err := c.loadClusterPolicy()
	if err != nil {
		return err
	}
	if !pol.Enforced {
		return nil
	}
	var images []*ct.Artifact
	if len(pol.ImageAllowlist) > 0 {
		ids := slices.Clone(release.ArtifactIDs)
		if len(ids) == 0 && release.LegacyArtifactID != "" {
			ids = append(ids, release.LegacyArtifactID)
		}
		for _, proc := range release.Processes {
			if proc.Artifact != "" && !slices.Contains(ids, proc.Artifact) {
				ids = append(ids, proc.Artifact)
			}
		}
		for _, id := range ids {
			a, err := c.artifactRepo.Get(id)
			if err == data.ErrNotFound {
				continue // the insert of the release refuses it
			}
			if err != nil {
				return err
			}
			images = append(images, a.(*ct.Artifact))
		}
	}
	return applyClusterPolicy(pol, release, images...)
}

// applyClusterPolicy sets the default runtime on new process types and
// rejects custom limits or images outside the allowlist. images are all that
// the release has: a slug belongs to the slugrunner under it, and each other
// one must be in the list, or a user puts an image over one that is (CORE-90).
func applyClusterPolicy(pol *ct.ClusterPolicy, release *ct.Release, images ...*ct.Artifact) error {
	if pol == nil {
		return nil
	}
	for name, proc := range release.Processes {
		if ct.IsInternalProcessType(name) || strings.TrimSpace(proc.RuntimeProfile) != "" {
			continue
		}
		if !resource.HasMemoryOrCPU(proc.Resources) {
			if pol.DefaultRuntime != "" {
				proc.RuntimeProfile = pol.DefaultRuntime
				release.Processes[name] = proc
			}
			continue
		}
		if pol.DisableCustomCPU {
			return ct.ValidationError{
				Field:   "processes." + name + ".resources",
				Message: fmt.Sprintf("custom CPU limits are disabled by cluster policy; set a named runtime with `flynn limit:runtime %s <runtime>`", name),
			}
		}
	}
	return imageAllowlistError(pol, release, images...)
}

// jobImagesError refuses a one-off job on app with an image outside the allowlist, as
// enforceClusterPolicy does a release. images are all that the job runs, and release is the one
// that it names, which can be older than the list.
//
// A job that runs what a release of a system app has is not checked: the client of an attached
// database, a task of a plugin. Only an admin makes such an app and its releases, and
// runJobAllowsRelease and resolvePluginJob say who may run one. A job that brings its own images
// runs these, whatever release it names.
func (c *controllerAPI) jobImagesError(app *ct.App, release *ct.Release, newJob *ct.NewJob, images []*ct.Artifact) error {
	if app.System() {
		return nil
	}
	if len(newJob.ArtifactIDs) == 0 && releaseOwnedByApp(release, app) != nil {
		owner, err := c.appRepo.Get(release.AppID)
		if err != nil && err != data.ErrNotFound {
			return err
		}
		if err == nil && owner.(*ct.App).System() {
			return nil
		}
	}
	pol, err := c.loadClusterPolicy()
	if err != nil {
		return err
	}
	if !pol.Enforced {
		return nil
	}
	return imageAllowlistError(pol, release, images...)
}

// imageAllowlistError refuses images outside the allowlist of the policy.
func imageAllowlistError(pol *ct.ClusterPolicy, release *ct.Release, images ...*ct.Artifact) error {
	if len(pol.ImageAllowlist) == 0 {
		return nil
	}
	overSlugrunner := slices.ContainsFunc(images, (*ct.Artifact).IsSlugrunner)
	for _, image := range images {
		if overSlugrunner && isSlug(image) {
			continue
		}
		names := releaseImageNames(release, image)
		if slices.ContainsFunc(names, func(n string) bool { return slices.Contains(pol.ImageAllowlist, n) }) {
			continue
		}
		desc := image.URI
		if len(names) > 0 {
			desc = names[0]
		}
		return ct.ValidationError{
			Field:   "artifacts",
			Message: fmt.Sprintf("image %q is not in the cluster image allowlist", desc),
		}
	}
	return nil
}

// isSlug reports whether slugbuilder stored the image. Nobody else can write under /slugs/.
func isSlug(image *ct.Artifact) bool {
	return strings.HasPrefix(image.URI, "http://blobstore.discoverd/slugs/")
}

// releaseImageNames lists the stack and image names an allowlist entry can
// match: the artifact's flynn.component (with and without a version
// suffix), its docker-receive.repository, and its stack. The user writes the
// meta of the release, so it can only say that an image is a container. The
// stack of a slug comes from the slugrunner.
func releaseImageNames(release *ct.Release, image *ct.Artifact) []string {
	var names []string
	add := func(v string) {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			names = append(names, v)
		}
	}
	if image.Meta != nil {
		comp := image.Meta["flynn.component"]
		add(comp)
		if i := strings.LastIndex(comp, "-"); i > 0 && isDigits(comp[i+1:]) {
			add(comp[:i])
		}
		add(image.Meta[metaDockerRepository])
	}
	if image.IsSlugrunner() {
		version := strings.TrimPrefix(image.Meta["flynn.component"], "slugrunner-")
		if !isDigits(version) {
			version = "24" // the old name has none
		}
		add("heroku-" + version)
	} else if release.Meta["docker-receive"] != "true" && release.Meta["slugrunner.stack"] == "container" {
		add("container")
	}
	return names
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
