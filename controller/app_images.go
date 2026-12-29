package main

import (
	"fmt"
	"slices"

	"github.com/randy-girard/flynn/controller/authorizer"
	"github.com/randy-girard/flynn/controller/authz"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/pkg/blobstoreauth"
)

// releaseImagesError refuses a new release of app with an image that is not for the caller
// (appImagesError). A process runs one of the images of its release.
func (c *controllerAPI) releaseImagesError(tok *authorizer.Token, app *ct.App, release *ct.Release) error {
	if tok.HasClusterAdmin() {
		return nil
	}
	images := release.ArtifactIDs
	if len(images) == 0 && release.LegacyArtifactID != "" {
		images = []string{release.LegacyArtifactID} // as ReleaseRepo.Add
	}
	for name, proc := range release.Processes {
		if proc.Artifact != "" && !slices.Contains(images, proc.Artifact) {
			return ct.ValidationError{Field: "processes." + name + ".artifact", Message: fmt.Sprintf("%q is not an image of this release", proc.Artifact)}
		}
	}
	return c.appImagesError(tok, app, images)
}

// appImagesError refuses images that are not for a caller who is no cluster admin (CORE-90).
// Everybody who ever had a role on an app has seen the IDs of its images, so an ID gives no
// right. These are for the caller:
//
//   - what a release of the app has, and what the app runs now,
//   - what was uploaded for the app: a build or tarreceive stored it under its prefix,
//   - the slugrunner, which a build puts under each slug,
//   - what a release of another app has when the caller may read the releases and the env of that
//     app: a promotion copies the image with the token of the user.
//
// The answer is the same for an image that does not exist.
func (c *controllerAPI) appImagesError(tok *authorizer.Token, app *ct.App, images []string) error {
	if tok.HasClusterAdmin() {
		return nil
	}
	var ids []string
	for _, id := range images {
		if !utils.AppIDPattern.MatchString(id) {
			return notAnAppImage(id)
		}
		ids = append(ids, id)
	}
	without := func(has map[string]bool) {
		ids = slices.DeleteFunc(ids, func(id string) bool { return has[id] })
	}

	has, err := c.releaseRepo.ImagesOf([]string{app.ID}, app.ReleaseID, ids)
	if err != nil {
		return err
	}
	if without(has); len(ids) == 0 {
		return nil
	}

	stored, err := c.artifactRepo.ListIDs(ids...)
	if err != nil {
		return err
	}
	has = map[string]bool{}
	for id, a := range stored {
		has[id] = a.IsSlugrunner() || uploadedFor(app.ID, a)
	}
	if without(has); len(ids) == 0 {
		return nil
	}

	var sources []string
	for _, g := range tok.AppGrants {
		if g.AppID != app.ID && utils.AppIDPattern.MatchString(g.AppID) && mayCopyImages(tok, g.AppID) {
			sources = append(sources, g.AppID)
		}
	}
	if has, err = c.releaseRepo.ImagesOf(sources, "", ids); err != nil {
		return err
	}
	if without(has); len(ids) == 0 {
		return nil
	}
	return notAnAppImage(ids[0])
}

// mayReadImage reports whether tok may read the image id. A push reads the images that
// it builds with. Everybody else who gets here reads the env of some apps, and so the images of
// the releases of these: docker:push takes what the ENV of the last image set out of the env.
// No other ID is answered, whether there is such an image or not.
func (c *controllerAPI) mayReadImage(tok *authorizer.Token, id string) (bool, error) {
	if tok.HasClusterAdmin() || authz.IsBuildCredential(tok) {
		return true, nil
	}
	if !utils.AppIDPattern.MatchString(id) {
		return false, nil
	}
	apps := slices.DeleteFunc(authz.AppsWithPermission(tok, authz.PermAppEnvRead), func(id string) bool {
		return !utils.AppIDPattern.MatchString(id)
	})
	apps, err := c.releaseRepo.AppsWithImage(apps, id)
	if err != nil {
		return false, err
	}
	for _, id := range apps {
		app, err := c.appRepo.Get(id)
		if err == ErrNotFound {
			continue
		}
		if err != nil {
			return false, err
		}
		// Only an admin reads the env of a system app.
		if authz.SystemAppAllowed(tok, app.(*ct.App).System()) {
			return true, nil
		}
	}
	return false, nil
}

func notAnAppImage(id string) error {
	return ct.ValidationError{Field: "artifacts", Message: fmt.Sprintf("%q is not an image of this app", id)}
}

// mayCopyImages is for the images of an app that somebody puts into another one. Who runs an
// image reads everything in it, the code and what was built in from the env. app:read alone is
// not enough here: every single permission on an app includes it.
func mayCopyImages(tok *authorizer.Token, appID string) bool {
	perms := authz.GrantFor(tok, appID)
	return authz.HasAppPermission(perms, authz.PermAppActivityRead) && authz.HasAppPermission(perms, authz.PermAppEnvRead)
}

// uploadedFor reports whether a build or tarreceive stored the image for the app: its manifest
// and each of its layers.
func uploadedFor(appID string, a *ct.Artifact) bool {
	if a.Type != ct.ArtifactTypeFlynn {
		return false
	}
	for _, u := range buildArtifactURLs(a) {
		if !blobstoreauth.BuildArtifactURLAllowed(u, []string{appID}) {
			return false
		}
	}
	return true
}
