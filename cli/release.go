package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"log"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/flynn/go-docopt"
	"github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/dockerimage"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

func init() {
	register("release", runReleaseList, `
usage: flynn release [-q|--quiet]

List releases associated with the app.

Options:
	-q, --quiet  only print release IDs
`)
	register("release:add", runReleaseAdd, `
usage: flynn release:add [-t <type>] [-f <file>] [<image>]

Create a new release and deploy it.

<image> is a Docker image of this computer, as "docker images" lists it. It is
sent to the cluster as docker:push does. Without one the release has the images
that the file names in "artifacts", which must be images of the app, or those of
the current release.

The file has the configuration of the release in JSON: "env", "processes",
"meta" and the other fields of a release ("flynn release:show --json" prints
one). The release has what the file says and nothing of the release before it; to
change the current one, use release:update. Without processes in the file, the
image gets a process "app", which runs the command of the image.

You need the permission app:env:write on the app, and app:deploy to send an image
and to deploy. The controller drops what an app may not have, such as
"host_network", "mounts" and "linux_capabilities" of a process.

Options:
	-t <type>          type of the image. Only 'docker' is supported. [default: docker]
	-f, --file=<file>  release configuration file

Examples:

	$ flynn release:add -f release.json my-custom-image:v2
	Created release 989ce4a8-0088-444c-8379-caddded4b957.

	$ flynn release:add -f release.json
	Created release 1a270395-8d31-4ec1-953a-0683b4f12635.
`)
	register("release:update", runReleaseUpdate, `
usage: flynn release:update <file> [<id>] [--clean]

Update an existing release.

Takes a path to a file containing release configuration in a JSON format.
It can take any of the arguments the controller Release type can take, and
will override existing config with any values set thus. A field that the
release does not have is an error. Omit the ID to update the current release.

By default, the new release fields will be merged with the previous one,
specify --clean to not copy any fields from the previous release. Without
"artifacts" in the file the new release has the images of the previous one,
with --clean too.

Options:
	--clean  update from a clean slate (ignoring prior config)

Examples:

	$ flynn release:update update.json
	Created release 1a270395-8d31-4ec1-953a-0683b4f12635.
`)
	register("release:show", runReleaseShow, `
usage: flynn release:show [--json] [<id>]

Show information about a release. Omit the ID to show the current release.

Options:
	--json  print release configuration in JSON format

Examples:

	$ flynn release:show
	ID:             989ce4a8-0088-444c-8379-caddded4b957
	Artifact:       docker+https://registry.hub.docker.com?name=flynn/slugbuilder&id=15d72b7f573b
	Process Types:  echo
	Created At:     2015-05-06 21:58:12.751741 +0000 UTC
	ENV[MY_VAR]:    Hello World, this will be available in all process types.
`)
	register("release:destroy", runReleaseDelete, `
usage: flynn release:destroy [-y] <id>

Delete a release. Any associated file artifacts (e.g. slugs) will also be deleted.
Files of image layers that were pushed or reused less than an hour ago stay for
another hour, or as long as an image uses them.

Options:
	-y, --yes  skip the confirmation prompt when deleting a release

Examples:

	$ flynn release:destroy --yes c6b7f512-ef49-46f7-bb57-dd39e97bfb09
	Deleted release c6b7f512-ef49-46f7-bb57-dd39e97bfb09 (deleted 1 files)
`)
	register("release:rollback", runReleaseRollback, `
usage: flynn release:rollback [-y] [<id>]

Rollback to a previous release. Deploys the previous release or specified release ID.

Options:
	-y, --yes  skip the confirmation prompt
`)
}

func runReleaseAdd(args *docopt.Args, client controller.Client) error {
	if t := args.String["-t"]; t != "docker" {
		return fmt.Errorf("Release type %s not supported.", t)
	}
	image, file := args.String["<image>"], args.String["--file"]
	if image == "" && file == "" {
		return errors.New("name a Docker image, a release file (--file) or both")
	}
	if strings.Contains(image, "://") {
		return errors.New("release:add takes a Docker image of this computer and not the URL of a registry: get it with `docker pull` first")
	}
	app, err := client.GetApp(mustApp())
	if err != nil {
		return err
	}
	release := &ct.Release{}
	if file != "" {
		data, err := ioutil.ReadFile(file)
		if err != nil {
			return err
		}
		if release, err = updatedRelease(release, data, true); err != nil {
			return err
		}
	}

	if image != "" {
		if len(release.ArtifactIDs) > 0 {
			return fmt.Errorf("%s names the images of the release in \"artifacts\": remove them, or leave %s out", file, image)
		}
		artifact, build, err := pushDockerImage(app, image)
		if err != nil {
			return err
		}
		release.ArtifactIDs = []string{artifact.ID}
		release.LegacyArtifactID = artifact.ID
		if len(release.Processes) == 0 {
			release.Processes = dockerimage.NewAppRelease(app.Name, nil, artifact.ID, build, dockerimage.ReleaseOptions{}).Processes
		}
	} else if len(release.ArtifactIDs) == 0 {
		current, err := controller.HeadRelease(client, app.ID)
		if err == controller.ErrNotFound {
			return fmt.Errorf("%s has no release yet, so there is no image to use: name a Docker image", app.Name)
		}
		if err != nil {
			return err
		}
		if err := refuseReleaseOfAnotherApp(app, current); err != nil {
			return err
		}
		release.ArtifactIDs = current.ArtifactIDs
		release.LegacyArtifactID = current.LegacyArtifactID
	}

	if err := client.CreateRelease(app.ID, release); err != nil {
		return err
	}
	if err := client.DeployAppRelease(app.ID, release.ID, nil); err != nil {
		return fmt.Errorf("release %s was created, but not deployed: %w", release.ID, err)
	}
	log.Printf("Created release %s.", release.ID)
	return nil
}

func runReleaseList(args *docopt.Args, client controller.Client) error {
	list, err := client.AppReleaseList(mustApp())
	if err != nil {
		return err
	}

	if args.Bool["--quiet"] {
		for _, r := range list {
			fmt.Println(r.ID)
		}
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 1, 2, 2, ' ', 0)
	defer w.Flush()
	listRec(w, "ID", "Created")
	for _, r := range list {
		listRec(w, r.ID, humanTime(r.CreatedAt))
	}
	return nil
}

func runReleaseShow(args *docopt.Args, client controller.Client) error {
	var release *ct.Release
	var err error
	if args.String["<id>"] != "" {
		name, _ := app() // a cluster admin needs none
		release, err = controller.ReleaseOfApp(client, name, args.String["<id>"])
	} else {
		release, err = client.GetAppRelease(mustApp())
	}
	if err != nil {
		return err
	}
	if args.Bool["--json"] {
		return json.NewEncoder(os.Stdout).Encode(release)
	}
	var artifacts []string
	for _, id := range release.ArtifactIDs {
		artifact, err := client.GetArtifact(id)
		if httphelper.IsForbidden(err) { // only a cluster admin may read where the image is
			artifacts = append(artifacts, id)
			continue
		}
		if err != nil {
			return err
		}
		artifacts = append(artifacts, fmt.Sprintf("%s+%s", artifact.Type, artifact.URI))
	}
	types := make([]string, 0, len(release.Processes))
	for typ := range release.Processes {
		types = append(types, typ)
	}
	w := tabwriter.NewWriter(os.Stdout, 1, 2, 2, ' ', 0)
	defer w.Flush()
	listRec(w, "ID:", release.ID)
	for i, artifact := range artifacts {
		listRec(w, fmt.Sprintf("Artifact[%d]:", i), artifact)
	}
	listRec(w, "Process Types:", strings.Join(types, ", "))
	listRec(w, "Created At:", release.CreatedAt)
	for k, v := range release.Env {
		listRec(w, fmt.Sprintf("ENV[%s]", k), v)
	}
	for k, v := range release.Meta {
		listRec(w, fmt.Sprintf("META[%s]", k), v)
	}
	return nil
}

func runReleaseUpdate(args *docopt.Args, client controller.Client) error {
	app, err := client.GetApp(mustApp())
	if err != nil {
		return err
	}
	var release *ct.Release
	if args.String["<id>"] != "" {
		release, err = controller.ReleaseOfApp(client, app.ID, args.String["<id>"])
	} else {
		release, err = controller.HeadRelease(client, app.ID)
	}
	if err != nil {
		return err
	}
	if err := refuseReleaseOfAnotherApp(app, release); err != nil {
		return err
	}

	data, err := ioutil.ReadFile(args.String["<file>"])
	if err != nil {
		return err
	}
	release, err = updatedRelease(release, data, args.Bool["--clean"])
	if err != nil {
		return err
	}

	if err := client.CreateRelease(app.ID, release); err != nil {
		return err
	}

	if err := client.DeployAppRelease(app.ID, release.ID, nil); err != nil {
		return err
	}

	log.Printf("Created release %s.", release.ID)

	return nil
}

// updatedRelease returns the release with the values of the file. In env, meta
// and processes, and in the env and resources of a process, a key that the file
// does not name keeps its value. With clean only the images stay.
func updatedRelease(release *ct.Release, file []byte, clean bool) (*ct.Release, error) {
	updates := &ct.Release{}
	if err := decodeStrict(file, updates); err != nil {
		return nil, err
	}
	// ct.ProcessType has its own decoder, which lets every field pass.
	var raw struct{ Processes map[string]json.RawMessage }
	if err := json.Unmarshal(file, &raw); err != nil {
		return nil, err
	}
	type process ct.ProcessType
	for name, data := range raw.Processes {
		if err := decodeStrict(data, &struct {
			process
			OldRuntime string `json:"runtime_profile"`
		}{}); err != nil {
			return nil, fmt.Errorf("process %q: %w", name, err)
		}
	}
	for _, p := range updates.Processes {
		if p.DeprecatedData {
			fmt.Fprintln(os.Stderr, `WARN: ProcessType.Data is deprecated and will be removed in future versions, populate ProcessType.Volumes instead e.g. "volumes": [{"path": "/data"}]`)
			break
		}
	}
	artifacts := release.ArtifactIDs
	if len(updates.ArtifactIDs) > 0 {
		artifacts = updates.ArtifactIDs
	} else if updates.LegacyArtifactID != "" {
		artifacts = []string{updates.LegacyArtifactID}
	}

	if !clean {
		// Merge the JSON and not the structs: a struct does not tell a value
		// that the file sets to false from one that it does not name.
		old, err := json.Marshal(release)
		if err != nil {
			return nil, err
		}
		merged, err := mergeJSON(old, file, []string{"env"}, []string{"meta"}, []string{"processes"},
			[]string{"processes", "*"}, []string{"processes", "*", "env"}, []string{"processes", "*", "resources"})
		if err != nil {
			return nil, err
		}
		given := updates.Processes
		updates = &ct.Release{}
		if err := json.Unmarshal(merged, updates); err != nil {
			return nil, err
		}
		// The file may use the old name of the runtime.
		for name, p := range given {
			if now := updates.Processes[name]; p.RuntimeProfile != "" {
				now.RuntimeProfile = p.RuntimeProfile
				updates.Processes[name] = now
			}
		}
	}
	updates.ID = ""
	updates.ArtifactIDs = artifacts
	updates.LegacyArtifactID = ""
	if len(artifacts) > 0 {
		updates.LegacyArtifactID = artifacts[0]
	}
	return updates, nil
}

// decodeStrict refuses a field that v does not have. It also refuses one in
// capitals, which encoding/json takes and mergeJSON does not find.
func decodeStrict(data []byte, v interface{}) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	for key := range keys {
		if key != strings.ToLower(key) {
			return fmt.Errorf("unknown field %q", key)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// mergeJSON puts the keys of the object new over those of old. The objects at
// the paths are merged key by key, too; every other value is replaced.
func mergeJSON(old, new []byte, paths ...[]string) ([]byte, error) {
	var o, n map[string]json.RawMessage
	if err := json.Unmarshal(old, &o); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(new, &n); err != nil {
		return nil, err
	}
	if o == nil {
		o = map[string]json.RawMessage{}
	}
	for key, value := range n {
		var below [][]string
		merge := false
		for _, p := range paths {
			if p[0] != key && p[0] != "*" {
				continue
			}
			if len(p) == 1 {
				merge = true
			} else {
				below = append(below, p[1:])
			}
		}
		if was, ok := o[key]; ok && merge {
			v, err := mergeJSON(was, value, below...)
			if err != nil {
				return nil, err
			}
			value = v
		}
		o[key] = value
	}
	return json.Marshal(o)
}

func runReleaseDelete(args *docopt.Args, client controller.Client) error {
	releaseID := args.String["<id>"]
	if !args.Bool["--yes"] {
		yes, err := promptYesNo(fmt.Sprintf("Are you sure you want to delete release %q?", releaseID))
		if err != nil {
			return fmt.Errorf("%w; use --yes", err)
		}
		if !yes {
			return nil
		}
	}
	res, err := client.DeleteRelease(mustApp(), releaseID)
	if err != nil {
		return err
	}
	if res.SummaryUnknown {
		// This credential may not read the deletion event, so the counts
		// are not known.
		log.Printf("Deleted release %s", releaseID)
	} else if len(res.RemainingApps) > 0 {
		log.Printf("Release scaled down for app but not fully deleted (still associated with %d other apps)", len(res.RemainingApps))
	} else if res.KeptFiles > 0 {
		log.Printf("Deleted release %s (deleted %d files; %d were pushed less than an hour ago and stay for another hour, or as long as an image uses them)", releaseID, len(res.DeletedFiles), res.KeptFiles)
	} else {
		log.Printf("Deleted release %s (deleted %d files)", releaseID, len(res.DeletedFiles))
	}
	return nil
}

func runReleaseRollback(args *docopt.Args, client controller.Client) error {
	currentRelease, err := client.GetAppRelease(mustApp())
	if err != nil {
		return err
	}
	releaseID := args.String["<id>"]
	if releaseID == "" {
		releases, err := client.AppReleaseList(mustApp())
		if err != nil {
			return err
		}
		if len(releases) < 2 {
			return fmt.Errorf("Not enough releases to perform a rollback.")
		}
		releaseID = releases[1].ID
	} else if releaseID == currentRelease.ID {
		return fmt.Errorf("Release id given is the current release.")
	}

	if !args.Bool["--yes"] {
		yes, err := promptYesNo(fmt.Sprintf("Are you sure you want to rollback to release %q?", releaseID))
		if err != nil {
			return fmt.Errorf("%w; use --yes", err)
		}
		if !yes {
			return nil
		}
	}

	log.Printf("Rolling back to release %s from %s.\n", releaseID, currentRelease.ID)

	if err := client.DeployAppRelease(mustApp(), releaseID, nil); err != nil {
		return err
	}

	log.Printf("Successfully rolled back to release %s.\n", releaseID)

	return nil
}
