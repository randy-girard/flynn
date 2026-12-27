package main

import (
	"archive/tar"
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/cheggaaa/pb"
	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/backup"
	hh "github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/term"
	router "github.com/randy-girard/flynn/router/types"
)

func init() {
	register("apps:export", runExport, `
usage: flynn apps:export [options]

Export application configuration and data.

The application's metadata, deploy strategy, release configuration, slug,
formation, and the data of its databases will be exported to a tar file.

Every resource attached to the app must be in the export. A built-in Postgres
or MySQL (FLYNN_POSTGRES / FLYNN_MYSQL) is dumped as before, and a plugin
Redis is dumped with the plugin's redis:dump. An add-on whose plugin has the
actions export and import (newer Postgres and MySQL plugins) is exported with
every database in it. The export fails for one that a new resource could not
load, and says why. Any other plugin database (MongoDB, ClickHouse, Kafka) and
a follower cannot be put in the file: the export fails, names each one, and
prints how to back it up. --skip-databases exports without them instead,
prints a warning, and lists them as databases-skipped in the archive's
resources.json.

Plugin add-ons (flynn addons, such as scheduler and its jobs) cannot be put
in the file either: the export fails and names them. --skip-addons exports
without them, prints a warning, and lists them in the archive's addons.json;
the import warns that the new app does not have them. It also exports when
the add-ons cannot be listed (an add-on plugin that is down).

Options:
	-f, --file=<file>   name of file to export to (defaults to stdout)
	-q, --quiet         don't print progress
	--skip-databases    export without the data of resources the export cannot dump
	--skip-addons       export without the app's plugin add-ons (scheduler)
`)

	register("apps:import", runImport, `
usage: flynn apps:import [options]

Create a new application using exported configuration and data.

The application will be created using the metadata, deploy strategy, release
configuration, slug, formation, and database data from the provided export
file. Each database in the export is restored into a new resource for the new
app. The source app's database connection env (DATABASE_URL, REDIS_URL,
FLYNN_POSTGRES*, FLYNN_REDIS_*_URL and the other attachment variables) is not
copied, so the new app never uses the source app's databases.
--keep-database-env copies it anyway: the new app then shares those
databases, and plugin dumps in the export are not restored.

The import fails when the data of a database does not load, and the new app is
then not complete. --skip-databases goes on without that data and prints a
warning: the app has no resource and no connection env for it.

The new app does not get the account and the creator of the source app. Like
an app of apps:create, it belongs to --owner, else to the handle of flynn
context, else to you; with the cluster key it then belongs to no account.

Options:
	-f, --file=<file>     name of file to import from (defaults to stdin)
	-n, --name=<name>     name of app to create (defaults to exported app name)
	--owner=<owner>       handle that owns the new app (defaults to the current context)
	-q, --quiet           don't print progress
	-r, --routes          import routes
	-j, --jobs=<jobs>     number of pg_restore jobs to use [default: 4]
	--keep-database-env   copy the source app's database connection env
	--skip-databases      import without the data of databases that do not load
`)
}

func runExport(args *docopt.Args, client controller.Client) error {
	var bar backup.ProgressBar
	if !args.Bool["--quiet"] && term.IsTerminal(os.Stderr.Fd()) {
		b := pb.New(0)
		b.SetUnits(pb.U_BYTES)
		b.ShowBar = false
		b.ShowSpeed = true
		b.Output = os.Stderr
		b.Start()
		defer b.Finish()
		bar = b
	}

	opts := exportOptions{SkipDatabases: args.Bool["--skip-databases"], SkipAddons: args.Bool["--skip-addons"]}

	// The export holds the release env and database dumps, so a file is
	// written owner-only and only replaces path once it is complete.
	if filename := args.String["--file"]; filename != "" {
		return backup.WriteFileAtomic(filename, func(w io.Writer) error {
			return exportApp(client, w, bar, opts)
		})
	}
	return exportApp(client, os.Stdout, bar, opts)
}

// exportApp writes the app export tar to dest. The tar trailer is part of the
// export, so an error closing the tar writer is returned.
func exportApp(client controller.Client, dest io.Writer, bar backup.ProgressBar, opts exportOptions) error {
	app, err := client.GetApp(mustApp())
	if err != nil {
		return fmt.Errorf("error getting app: %s", err)
	}
	tw := backup.NewTarWriter(app.Name, dest, bar)
	if err := writeExportEntries(client, tw, app, bar, opts); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("error finishing export: %w", err)
	}
	return nil
}

func writeExportEntries(client controller.Client, tw *backup.TarWriter, app *ct.App, bar backup.ProgressBar, opts exportOptions) (err error) {
	routes, err := client.AppRouteList(mustApp())
	if err != nil {
		return fmt.Errorf("error getting routes: %s", err)
	}
	release, err := client.GetAppRelease(mustApp())
	if err != nil && err != controller.ErrNotFound {
		return fmt.Errorf("error retrieving app: %s", err)
	}
	if err != nil { // the client returns an empty release beside the error
		release = nil
	} else if err := refuseReleaseOfAnotherApp(app, release); err != nil {
		return err
	}
	// Decide what happens to every attached resource before writing, so an
	// export that would leave out a database fails before it starts.
	plan := &exportPlan{}
	if release == nil {
		if err := planExportAddons(client, mustApp(), plan, opts); err != nil {
			return err
		}
	} else {
		if plan, err = planExport(client, mustApp(), release, opts); err != nil {
			return err
		}
		defer plan.close()
		if opts.SkipDatabases {
			plan.runExportActions(client, bar)
		}
		// The warnings of the plan are far above the end of a long export.
		defer func() {
			if left := plan.manifest.DatabasesSkipped; err == nil && len(left) > 0 {
				exportLogf("WARNING: THIS EXPORT IS NOT COMPLETE. It has no data of %s. Do not delete the app or its databases because of it.", strings.Join(left, ", "))
			}
		}()
	}

	if err := tw.WriteJSON("app.json", app); err != nil {
		return fmt.Errorf("error exporting app: %s", err)
	}
	if err := tw.WriteJSON("routes.json", routes); err != nil {
		return fmt.Errorf("error exporting routes: %s", err)
	}
	if len(plan.addons.AddonsSkipped) > 0 {
		if err := tw.WriteJSON(exportAddonsEntry, &plan.addons); err != nil {
			return fmt.Errorf("error exporting the list of skipped add-ons: %s", err)
		}
	}
	if release == nil {
		// if the app has no release then there is nothing more to export
		return nil
	}

	// Do not allow the exporting of passwords.
	delete(release.Env, "REDIS_PASSWORD")
	if err := tw.WriteJSON("release.json", release); err != nil {
		return fmt.Errorf("error exporting release: %s", err)
	}
	if len(plan.manifest.Resources) > 0 {
		if err := tw.WriteJSON(exportManifestEntry, &plan.manifest); err != nil {
			return fmt.Errorf("error exporting resources: %s", err)
		}
	}

	blobstoreRelease, err := client.GetAppRelease("blobstore")
	if err != nil {
		return fmt.Errorf("error getting blobstore release: %s", err)
	}
	download := func(name, url string, release *ct.Release) error {
		reqR, reqW := io.Pipe()
		config := blobstoreHTTPRunConfig(release, blobstoreRawHTTPCommand("GET", url), reqW, ioutil.Discard, nil)
		if bar != nil {
			config.Stdout = io.MultiWriter(reqW, bar)
		}
		go func() {
			err := runJob(client, config)
			if err != nil {
				reqW.CloseWithError(err)
				return
			}
			reqW.Close()
		}()
		req := bufio.NewReader(reqR)
		var res *http.Response
		maxRedirects := 5
		for i := 0; i < maxRedirects; i++ {
			res, err = http.ReadResponse(req, nil)
			if err != nil {
				return fmt.Errorf("error reading HTTP response: %s", err)
			}
			if res.StatusCode != http.StatusFound {
				break
			}
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("unexpected status downloading %s: %d", name, res.StatusCode)
		}
		length, err := strconv.Atoi(res.Header.Get("Content-Length"))
		if err != nil {
			return fmt.Errorf("download of %s has missing or malformed Content-Length", name)
		}

		if err := tw.WriteHeader(name, length); err != nil {
			return fmt.Errorf("error writing header for %s: %s", name, err)
		}
		if _, err := io.Copy(tw, res.Body); err != nil {
			return fmt.Errorf("error writing %s: %s", name, err)
		}
		return nil
	}

	artifacts := make([]*ct.Artifact, 0, len(release.ArtifactIDs))
	for _, id := range release.ArtifactIDs {
		artifact, err := client.GetArtifact(id)
		if err != nil && err != controller.ErrNotFound {
			return fmt.Errorf("error retrieving artifact %s: %s", id, err)
		} else if err == nil {
			artifacts = append(artifacts, artifact)
		}
	}
	if len(artifacts) > 0 {
		if err := tw.WriteJSON("artifacts.json", artifacts); err != nil {
			return fmt.Errorf("error exporting artifacts: %s", err)
		}
	}
	// save layers of any Flynn artifacts stored in the blobstore
	for _, artifact := range artifacts {
		if artifact.Type != ct.ArtifactTypeFlynn {
			continue
		}
		if !artifact.Blobstore() {
			continue
		}
		for _, rootfs := range artifact.Manifest().Rootfs {
			for _, layer := range rootfs.Layers {
				name := layer.ID + ".layer"
				url := artifact.LayerURL(layer)
				if err := download(name, url, blobstoreRelease); err != nil {
					return err
				}
			}
		}
	}

	formation, err := client.GetFormation(mustApp(), release.ID)
	if err != nil && err != controller.ErrNotFound {
		return fmt.Errorf("error retrieving formation: %s", err)
	} else if err == nil {
		if err := tw.WriteJSON("formation.json", formation); err != nil {
			return fmt.Errorf("error exporting formation: %s", err)
		}
	}

	// if the release was deployed via docker-receive and has a deprecated
	// "docker" artifact, pull the docker image and add it to the export
	// using "docker save"
	if release.IsDockerReceiveDeploy() && len(artifacts) > 0 && artifacts[0].Type == ct.DeprecatedArtifactTypeDocker {
		cluster, err := getCluster()
		if err != nil {
			return err
		}
		host, err := cluster.DockerPushHost()
		if err != nil {
			return err
		}

		// the artifact will have an internal discoverd URL which will
		// not work if the Docker daemon is outside the cluster, so
		// generate a reference using the configured DockerPushURL
		repo := artifacts[0].Meta["docker-receive.repository"]
		digest := artifacts[0].Meta["docker-receive.digest"]
		ref := fmt.Sprintf("%s/%s@%s", host, repo, digest)

		// pull the Docker image
		cmd := exec.Command("docker", "pull", ref)
		log.Printf("flynn: pulling Docker image with %q", strings.Join(cmd.Args, " "))
		// forward stdout to stderr in case we are writing the backup to stdout
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return err
		}

		// give the image an explicit, random tag so that "docker save"
		// will export an image that we can reference on import (just
		// using the digest is not enough as "docker inspect" only
		// works with tags)
		tag := fmt.Sprintf("%s:flynn-export-%s", repo, random.String(8))
		if out, err := exec.Command("docker", "tag", ref, tag).CombinedOutput(); err != nil {
			return fmt.Errorf("error tagging docker image: %s: %q", err, out)
		}
		defer exec.Command("docker", "rmi", tag).Run()

		if err := dockerSave(tag, tw, bar); err != nil {
			return fmt.Errorf("error exporting docker image: %s", err)
		}

		// add the tag to the backup so we know how to reference the
		// image once it has been imported
		config := struct {
			Tag string `json:"tag"`
		}{tag}
		if err := tw.WriteJSON("docker-image.json", &config); err != nil {
			return fmt.Errorf("error exporting docker image: %s", err)
		}
	}

	// explicitly export slugs from old clusters which either have them as
	// file artifacts or in SLUG_URL
	var slugURL string
	if release.IsGitDeploy() && len(artifacts) > 1 && artifacts[1].Type == ct.DeprecatedArtifactTypeFile {
		slugURL = artifacts[1].URI
	} else if u, ok := release.Env["SLUG_URL"]; ok {
		slugURL = u
	}
	if slugURL != "" {
		if err := download("slug.tar.gz", slugURL, release); err != nil {
			return err
		}
	}

	if pgConfig := plan.legacyPG; pgConfig != nil {
		configPgDump(pgConfig)
		if err := tw.WriteCommandOutput(client, exportPostgresEntry, pgConfig.App, &ct.NewJob{
			ReleaseID:  pgConfig.Release,
			Args:       pgConfig.Args,
			Env:        pgConfig.Env,
			DisableLog: pgConfig.DisableLog,
		}); err != nil {
			return fmt.Errorf("error creating postgres dump: %s", err)
		}
	}

	if mysqlConfig := plan.legacyMySQL; mysqlConfig != nil {
		configMysqlDump(mysqlConfig)
		if err := tw.WriteCommandOutput(client, exportMysqlEntry, mysqlConfig.App, &ct.NewJob{
			ReleaseID:  mysqlConfig.Release,
			Args:       mysqlConfig.Args,
			Env:        mysqlConfig.Env,
			DisableLog: mysqlConfig.DisableLog,
		}); err != nil {
			return fmt.Errorf("error creating mysql dump: %s", err)
		}
	}

	for _, d := range plan.pluginDumps {
		if err := writePluginDump(client, tw, d, bar); err != nil {
			return err
		}
	}

	return nil
}

func runImport(args *docopt.Args, client controller.Client) error {
	jobs, err := strconv.Atoi(args.String["--jobs"])
	if err != nil {
		return err
	}
	owner, err := newAppOwner(client, args.String["--owner"])
	if err != nil {
		return err
	}
	var src io.Reader = os.Stdin
	if filename := args.String["--file"]; filename != "" {
		f, err := os.Open(filename)
		if err != nil {
			return fmt.Errorf("error opening export file: %s", err)
		}
		defer f.Close()
		src = f
	}
	tr := tar.NewReader(src)

	var (
		app         *ct.App
		sourceID    string
		release     *ct.Release
		artifacts   []*ct.Artifact
		formation   *ct.Formation
		routes      []router.Route
		legacySlug  io.Reader
		dockerImage struct {
			config struct {
				Tag string `json:"tag"`
			}
			archive io.Reader
		}
		pgDump        io.Reader
		mysqlDump     io.Reader
		uploadSize    int64
		manifest      *exportResourceManifest
		skippedAddons *exportAddonManifest
		resourceDumps = map[string]*os.File{}
	)
	numResources := 0
	numRoutes := 1
	layers := make(map[string]io.Reader)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("error reading export tar: %s", err)
		}

		// Entries are <app>/<name>; plugin resource dumps sit in
		// <app>/resources/.
		rel := header.Name
		if i := strings.Index(rel, "/"); i >= 0 {
			rel = rel[i+1:]
		}
		if strings.HasPrefix(rel, exportResourceDir) {
			f, err := ioutil.TempFile("", "flynn-import-resource-")
			if err != nil {
				return fmt.Errorf("error creating resource dump tempfile: %s", err)
			}
			defer f.Close()
			defer os.Remove(f.Name())
			if _, err := io.Copy(f, tr); err != nil {
				return fmt.Errorf("error reading %s: %s", printableName(header.Name), err)
			}
			resourceDumps[rel] = f
			continue
		}

		filename := path.Base(header.Name)
		if strings.HasSuffix(filename, ".layer") {
			f, err := ioutil.TempFile("", "flynn-layer-")
			if err != nil {
				return fmt.Errorf("error creating layer tempfile: %s", err)
			}
			defer f.Close()
			defer os.Remove(f.Name())
			if _, err := io.Copy(f, tr); err != nil {
				return fmt.Errorf("error reading %s: %s", printableName(header.Name), err)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("error seeking layer tempfile: %s", err)
			}
			layers[strings.TrimSuffix(filename, ".layer")] = f
			uploadSize += header.Size
			continue
		}

		switch filename {
		case "app.json":
			app = &ct.App{}
			if err := json.NewDecoder(tr).Decode(app); err != nil {
				return fmt.Errorf("error decoding app: %s", err)
			}
			sourceID, app.ID = app.ID, ""
		case "release.json":
			release = &ct.Release{}
			if err := json.NewDecoder(tr).Decode(release); err != nil {
				return fmt.Errorf("error decoding release: %s", err)
			}
			release.ID = ""
			release.ArtifactIDs = nil
		case exportManifestEntry:
			manifest = &exportResourceManifest{}
			if err := json.NewDecoder(tr).Decode(manifest); err != nil {
				return fmt.Errorf("error decoding resources: %s", err)
			}
			manifest.makePrintable()
		case exportAddonsEntry:
			skippedAddons = &exportAddonManifest{}
			if err := json.NewDecoder(tr).Decode(skippedAddons); err != nil {
				return fmt.Errorf("error decoding the list of skipped add-ons: %s", err)
			}
		case "artifacts.json":
			if err := json.NewDecoder(tr).Decode(&artifacts); err != nil {
				return fmt.Errorf("error decoding artifacts: %s", err)
			}
		case "formation.json":
			formation = &ct.Formation{}
			if err := json.NewDecoder(tr).Decode(formation); err != nil {
				return fmt.Errorf("error decoding formation: %s", err)
			}
			formation.AppID = ""
			formation.ReleaseID = ""
		case "routes.json":
			if err := json.NewDecoder(tr).Decode(&routes); err != nil {
				return fmt.Errorf("error decoding routes: %s", err)
			}
			for _, route := range routes {
				route.ID = ""
				route.ParentRef = ""
			}
		case "slug.tar.gz":
			f, err := ioutil.TempFile("", "slug.tar.gz")
			if err != nil {
				return fmt.Errorf("error creating slug tempfile: %s", err)
			}
			defer f.Close()
			defer os.Remove(f.Name())
			if _, err := io.Copy(f, tr); err != nil {
				return fmt.Errorf("error reading slug: %s", err)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("error seeking slug tempfile: %s", err)
			}
			legacySlug = f
			uploadSize += header.Size
		case "docker-image.json":
			if err := json.NewDecoder(tr).Decode(&dockerImage.config); err != nil {
				return fmt.Errorf("error decoding docker image json: %s", err)
			}
		case "docker-image.tar":
			f, err := ioutil.TempFile("", "docker-image.tar")
			if err != nil {
				return fmt.Errorf("error creating docker image tempfile: %s", err)
			}
			defer f.Close()
			defer os.Remove(f.Name())
			if _, err := io.Copy(f, tr); err != nil {
				return fmt.Errorf("error reading docker image: %s", err)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("error seeking docker image tempfile: %s", err)
			}
			dockerImage.archive = f
			uploadSize += header.Size
		case "postgres.dump":
			f, err := ioutil.TempFile("", "postgres.dump")
			if err != nil {
				return fmt.Errorf("error creating db tempfile: %s", err)
			}
			defer f.Close()
			defer os.Remove(f.Name())
			if _, err := io.Copy(f, tr); err != nil {
				return fmt.Errorf("error reading db dump: %s", err)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("error seeking db tempfile: %s", err)
			}
			pgDump = f
			uploadSize += header.Size
		case "mysql.dump":
			f, err := ioutil.TempFile("", "mysql.dump")
			if err != nil {
				return fmt.Errorf("error creating db tempfile: %s", err)
			}
			defer f.Close()
			defer os.Remove(f.Name())
			if _, err := io.Copy(f, tr); err != nil {
				return fmt.Errorf("error reading db dump: %s", err)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("error seeking db tempfile: %s", err)
			}
			mysqlDump = f
			uploadSize += header.Size
		}
	}

	if app == nil {
		return fmt.Errorf("missing app.json")
	}
	noteReleaseOfAnotherApp(sourceID, release)
	oldName := app.Name
	if name := args.String["--name"]; name != "" {
		app.Name = name
	}
	keepDatabaseEnv := args.Bool["--keep-database-env"]
	onFailure := importFailure{client: client, app: app.Name, skip: args.Bool["--skip-databases"]}
	var cannot map[string]error
	if manifest != nil && release != nil && !keepDatabaseEnv {
		cannot = checkRestores(manifest.Resources, resourceDumps)
		if len(cannot) > 0 && !onFailure.skip {
			var b strings.Builder
			for _, r := range manifest.Resources {
				if err := cannot[r.Data]; err != nil {
					fmt.Fprintf(&b, "%s\n", err)
				}
			}
			return fmt.Errorf("%sNothing was imported. --skip-databases imports the app without the data that cannot be restored.", b.String())
		}
	}
	// The attachment records name the source app's resources.
	delete(app.Meta, metaAddonAttachments)
	// Nor are its account and its creator those of the new app.
	oldOwner := app.OwnerAccount
	app.OwnerAccount, app.CreatedBy = owner, ""
	if err := client.CreateApp(app); err != nil {
		return fmt.Errorf("error creating app: %s", err)
	}
	if oldOwner != "" && app.OwnerAccount == "" {
		exportLogf("WARNING: %s belonged to the account %s, and %s belongs to no account. To give it one, import with --owner or run flynn apps:transfer.", printableName(oldName), printableName(oldOwner), app.Name)
	}

	var bar *pb.ProgressBar
	if !args.Bool["--quiet"] && uploadSize > 0 && term.IsTerminal(os.Stderr.Fd()) {
		bar = pb.New(0)
		bar.SetUnits(pb.U_BYTES)
		bar.Total = uploadSize
		bar.ShowSpeed = true
		bar.Output = os.Stderr
		bar.Start()
		defer bar.Finish()
	}

	// The archive's release env still points at the source app's
	// databases. A copy that kept it would read and write them, so those
	// keys are dropped. The data the archive holds is restored below into
	// new resources, which add their own env.
	legacyRedis := release != nil && release.Env["FLYNN_REDIS"] != ""
	if release != nil && release.Env != nil {
		if keepDatabaseEnv {
			var kept []string
			for k, v := range release.Env {
				if databaseEnvKey(k, v) {
					kept = append(kept, k)
				}
			}
			sort.Strings(kept)
			if len(kept) > 0 {
				exportLogf("WARNING: --keep-database-env: %s keeps the source app's database env (%s) and shares %s's databases.", app.Name, printableName(strings.Join(kept, ", ")), printableName(oldName))
			}
		} else if dropped := importDropDatabaseEnv(release.Env, manifest); len(dropped) > 0 {
			exportLogf("WARNING: not copying %s's database connection env to %s: %s. The copy does not use the source app's databases; pass --keep-database-env to share them.", printableName(oldName), app.Name, printableName(strings.Join(dropped, ", ")))
		}
	}
	warnSkippedAddons(skippedAddons, app.Name)
	if manifest != nil {
		for _, r := range manifest.Resources {
			if r.Skipped {
				exportLogf("WARNING: the export does not include the data of %s (provider %s, left out with --skip-databases); %s has no copy of it.", r.Name, r.Provider, app.Name)
			}
		}
	}

	if pgDump != nil && release != nil {
		res, err := client.ProvisionResource(&ct.ResourceReq{
			ProviderID: "postgres",
			Apps:       []string{app.ID},
		})
		if err != nil {
			return fmt.Errorf("error provisioning postgres resource: %s", err)
		}
		before := maps.Clone(release.Env)
		if release.Env == nil {
			release.Env = make(map[string]string, len(res.Env))
		}
		for k, v := range res.Env {
			release.Env[k] = v
		}

		config, err := getPgRunConfig(client, app.ID, release)
		if err != nil {
			return fmt.Errorf("error getting postgres config: %s", err)
		}
		config.Stdin = pgDump
		if bar != nil {
			config.Stdin = bar.NewProxyReader(config.Stdin)
		}
		config.Exit = false
		if err := pgRestore(client, config, jobs); err != nil {
			if err := onFailure.leaveOut("the postgres database", "postgres", res, fmt.Errorf("error restoring postgres database: %s", err)); err != nil {
				return err
			}
			release.Env = before
		} else {
			numResources++
		}
	}

	if mysqlDump != nil && release != nil {
		res, err := client.ProvisionResource(&ct.ResourceReq{
			ProviderID: "mysql",
			Apps:       []string{app.ID},
		})
		if err != nil {
			return fmt.Errorf("error provisioning mysql resource: %s", err)
		}
		before := maps.Clone(release.Env)
		if release.Env == nil {
			release.Env = make(map[string]string, len(res.Env))
		}
		for k, v := range res.Env {
			release.Env[k] = v
		}

		config, err := getMysqlRunConfig(client, app.ID, release)
		if err != nil {
			return fmt.Errorf("error getting mysql config: %s", err)
		}
		config.Stdin = mysqlDump
		if bar != nil {
			config.Stdin = bar.NewProxyReader(config.Stdin)
		}
		config.Exit = false
		if err := mysqlRestore(client, config); err != nil {
			if err := onFailure.leaveOut("the mysql database", "mysql", res, fmt.Errorf("error restoring mysql database: %s", err)); err != nil {
				return err
			}
			release.Env = before
		} else {
			numResources++
		}
	}

	restoredRedis := false
	if manifest != nil && release != nil {
		if err := func() error {
			prevApp := flagApp
			flagApp = app.Name
			defer func() { flagApp = prevApp }()
			for _, r := range manifest.Resources {
				if !strings.HasPrefix(r.Data, exportResourceDir) {
					continue
				}
				if keepDatabaseEnv {
					exportLogf("WARNING: --keep-database-env: not restoring %s; %s uses the source app's %s.", printableName(r.Data), app.Name, r.Name)
					continue
				}
				if release.Env == nil {
					release.Env = map[string]string{}
				}
				var (
					env map[string]string
					res *ct.Resource
				)
				err := cannot[r.Data]
				if err == nil {
					env, res, err = restorePluginResource(client, app, release.Env, r, manifest.Resources, resourceDumps[r.Data])
				}
				if err != nil {
					if err := onFailure.leaveOut(r.Name, r.Provider, res, err); err != nil {
						return err
					}
					continue
				}
				for k, v := range env {
					release.Env[k] = v
				}
				numResources++
				if r.Provider == "redis" {
					restoredRedis = true
				}
			}
			return nil
		}(); err != nil {
			return err
		}
	}

	if legacyRedis && !restoredRedis {
		res, err := client.ProvisionResource(&ct.ResourceReq{
			ProviderID: "redis",
			Apps:       []string{app.ID},
		})
		if err != nil {
			return fmt.Errorf("error provisioning redis resource: %s", err)
		}
		numResources++

		if release.Env == nil {
			release.Env = make(map[string]string, len(res.Env))
		}
		for k, v := range res.Env {
			release.Env[k] = v
		}
	}

	var uploadLegacySlug bool

	if legacySlug != nil {
		if err := func() error {
			gitreceiveRelease, err := client.GetAppRelease("gitreceive")
			if err != nil {
				return fmt.Errorf("unable to retrieve gitreceive release: %s", err)
			}

			// handle legacy clusters which reference Docker image URIs
			if uri, ok := gitreceiveRelease.Env["SLUGRUNNER_IMAGE_URI"]; ok {
				artifact := &ct.Artifact{
					Type: ct.DeprecatedArtifactTypeDocker,
					URI:  uri,
				}
				if err := client.CreateArtifact(artifact); err != nil {
					return fmt.Errorf("error creating image artifact: %s", err)
				}
				uploadLegacySlug = true
				release.ArtifactIDs = []string{artifact.ID}
				return nil
			}

			slugBuilderID, ok := gitreceiveRelease.Env["SLUGBUILDER_24_IMAGE_ID"]
			if !ok {
				return fmt.Errorf("gitreceive env missing slugbuilder image")
			}
			slugRunnerID, ok := gitreceiveRelease.Env["SLUGRUNNER_24_IMAGE_ID"]
			if !ok {
				return fmt.Errorf("gitreceive env missing slugrunner image")
			}

			// handle legacy tarball based slugbuilders (which are Docker based)
			slugBuilderImage, err := client.GetArtifact(slugBuilderID)
			if err != nil {
				return fmt.Errorf("unable to get slugbuilder image artifact: %s", err)
			}
			if slugBuilderImage.Type == ct.DeprecatedArtifactTypeDocker {
				uploadLegacySlug = true
				release.ArtifactIDs = []string{slugRunnerID}
				return nil
			}

			// Use slugbuilder to convert the legacy slug to a
			// Flynn squashfs image
			slugImageID := random.UUID()
			config := runConfig{
				App:        app.ID,
				Release:    gitreceiveRelease.ID,
				ReleaseEnv: true,
				Artifacts:  []string{slugBuilderID},
				DisableLog: true,
				Args:       []string{"/bin/convert-legacy-slug.sh"},
				Stdin:      legacySlug,
				Stdout:     ioutil.Discard,
				Stderr:     ioutil.Discard,
				Env:        map[string]string{"SLUG_IMAGE_ID": slugImageID},
			}
			if bar != nil {
				config.Stdin = bar.NewProxyReader(config.Stdin)
			}
			if err := runJob(client, config); err != nil {
				return fmt.Errorf("error uploading slug: %s", err)
			}
			release.ID = ""
			release.ArtifactIDs = []string{slugRunnerID, slugImageID}
			if release.Meta == nil {
				release.Meta = make(map[string]string, 1)
			}
			release.Meta["git"] = "true"
			return nil
		}(); err != nil {
			return err
		}
	} else if dockerImage.config.Tag != "" && dockerImage.archive != nil {
		// load the docker image into the Docker daemon
		cmd := exec.Command("docker", "load")
		cmd.Stdin = dockerImage.archive
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("error running docker load: %s: %q", err, out)
		}

		// use the tag from the config (which will now be applied to
		// the loaded image) to push the image to docker-receive
		cluster, err := getCluster()
		if err != nil {
			return err
		}
		host, err := cluster.DockerPushHost()
		if err != nil {
			return err
		}
		tag := fmt.Sprintf("%s/%s:flynn-import-%s", host, app.Name, random.String(8))
		if out, err := exec.Command("docker", "tag", dockerImage.config.Tag, tag).CombinedOutput(); err != nil {
			return fmt.Errorf("error tagging docker image: %s: %q", err, out)
		}

		artifact, err := dockerPush(client, app.Name, tag)
		if err != nil {
			return fmt.Errorf("error pushing docker image: %s", err)
		}

		release.ArtifactIDs = []string{artifact.ID}
	} else if len(artifacts) > 0 {
		// import blobstore Flynn artifacts
		blobstoreRelease, err := client.GetAppRelease("blobstore")
		if err != nil {
			return fmt.Errorf("unable to retrieve blobstore release: %s", err)
		}
		upload := func(id, url string) error {
			layer, ok := layers[id]
			if !ok {
				return fmt.Errorf("missing layer in export: %s", printableName(id))
			}
			var stderr strings.Builder
			stdin := io.Reader(layer)
			if bar != nil {
				stdin = bar.NewProxyReader(layer)
			}
			// The blobstore image has to run as a blobstore-app job. A
			// user-app one-off cannot resolve blobstore.discoverd and
			// does not receive AUTH_KEY.
			config := blobstoreHTTPRunConfig(blobstoreRelease, blobstoreRawHTTPCommand("PUT", url), ioutil.Discard, &stderr, stdin)
			if err := runJob(client, config); err != nil {
				detail := strings.TrimSpace(stderr.String())
				if detail != "" {
					return fmt.Errorf("error uploading layer: %s: %s", err, detail)
				}
				return fmt.Errorf("error uploading layer: %s", err)
			}
			return nil
		}

		release.ArtifactIDs = make([]string, len(artifacts))
		for i, artifact := range artifacts {
			if artifact.Type != ct.ArtifactTypeFlynn {
				continue
			}
			if !artifact.Blobstore() {
				continue
			}
			for _, rootfs := range artifact.Manifest().Rootfs {
				for _, layer := range rootfs.Layers {
					if err := upload(layer.ID, artifact.LayerURL(layer)); err != nil {
						return err
					}
				}
			}
			artifact.ID = ""
			if err := client.CreateArtifact(artifact); err != nil {
				return fmt.Errorf("error creating artifact: %s", err)
			}
			release.ArtifactIDs[i] = artifact.ID
		}

		// use the current slugrunner image for slug releases
		if release.IsSlugDeploy() {
			gitreceiveRelease, err := client.GetAppRelease("gitreceive")
			if err != nil {
				return fmt.Errorf("unable to retrieve gitreceive release: %s", err)
			}
			var slugRunnerID string
			stack := release.Meta["slugrunner.stack"]
			switch stack {
			case "heroku-24", "":
				slugRunnerID = gitreceiveRelease.Env["SLUGRUNNER_24_IMAGE_ID"]
			default:
				return fmt.Errorf("unknown slugrunner stack %q", stack)
			}
			if slugRunnerID == "" {
				return fmt.Errorf("gitreceive env missing slugrunner image for stack %q", stack)
			}
			release.ArtifactIDs[0] = slugRunnerID
		}
	}

	if release != nil {
		for t, proc := range release.Processes {
			// update legacy slug releases to use Args rather than the
			// deprecated Entrypoint and Cmd fields
			if release.IsSlugDeploy() && len(proc.Args) == 0 {
				proc.Args = append([]string{"/runner/init"}, proc.DeprecatedCmd...)
				proc.DeprecatedCmd = nil
			}
			for i, port := range proc.Ports {
				if port.Service != nil && strings.HasPrefix(port.Service.Name, oldName) {
					proc.Ports[i].Service.Name = strings.Replace(port.Service.Name, oldName, app.Name, 1)
				}
			}
			proc.Service = strings.Replace(proc.Service, oldName, app.Name, 1)
			release.Processes[t] = proc
		}
		if err := client.CreateRelease(app.ID, release); err != nil {
			return fmt.Errorf("error creating release: %s", err)
		}
		if err := client.SetAppRelease(app.ID, release.ID); err != nil {
			return fmt.Errorf("error setting app release: %s", err)
		}
	}

	if uploadLegacySlug {
		blobstoreRelease, err := client.GetAppRelease("blobstore")
		if err != nil {
			return fmt.Errorf("unable to retrieve blobstore release: %s", err)
		}
		slugURI := fmt.Sprintf("http://blobstore.discoverd/%s/slug.tgz", random.UUID())
		var stderr strings.Builder
		stdin := io.Reader(legacySlug)
		if bar != nil {
			stdin = bar.NewProxyReader(legacySlug)
		}
		config := blobstoreHTTPRunConfig(blobstoreRelease, blobstoreRawHTTPCommand("PUT", slugURI), ioutil.Discard, &stderr, stdin)
		if err := runJob(client, config); err != nil {
			detail := strings.TrimSpace(stderr.String())
			if detail != "" {
				return fmt.Errorf("error uploading slug: %s: %s", err, detail)
			}
			return fmt.Errorf("error uploading slug: %s", err)
		}
		slugArtifact := &ct.Artifact{
			Type: ct.DeprecatedArtifactTypeFile,
			URI:  slugURI,
		}
		if err := client.CreateArtifact(slugArtifact); err != nil {
			return fmt.Errorf("error creating slug artifact: %s", err)
		}
		release.ID = ""
		release.ArtifactIDs = append(release.ArtifactIDs, slugArtifact.ID)
		if release.Meta == nil {
			release.Meta = make(map[string]string, 1)
		}
		release.Meta["git"] = "true"
		if err := client.CreateRelease(app.ID, release); err != nil {
			return fmt.Errorf("error creating release: %s", err)
		}
		if err := client.SetAppRelease(app.ID, release.ID); err != nil {
			return fmt.Errorf("error setting app release: %s", err)
		}
	}

	if formation != nil && release != nil {
		formation.ReleaseID = release.ID
		formation.AppID = app.ID
		if err := client.PutFormation(formation); err != nil {
			return fmt.Errorf("error creating formation: %s", err)
		}
	}

	if args.Bool["--routes"] {
		for _, route := range routes {
			if err := client.CreateRoute(app.ID, &route); err != nil {
				if e, ok := err.(hh.JSONError); ok && e.Code == hh.ConflictErrorCode {
					// If the cluster domain matches then the default route
					// exported will conflict with the one created automatically.
					continue
				}
				return fmt.Errorf("error creating route: %s", err)
			}
			numRoutes++
		}
	}

	fmt.Printf("Imported %s (added %d routes, provisioned %d resources)\n", app.Name, numRoutes, numResources)

	return nil
}

// blobstoreHTTPRunConfig runs the blobstore image as a one-off of the
// blobstore app. A user-app job cannot resolve blobstore.discoverd. The
// blobstore release env supplies AUTH_KEY.
func blobstoreHTTPRunConfig(release *ct.Release, args []string, stdout, stderr io.Writer, stdin io.Reader) runConfig {
	config := runConfig{
		App:        "blobstore",
		ReleaseEnv: true,
		DisableLog: true,
		Args:       args,
		Stdout:     stdout,
		Stderr:     stderr,
		Stdin:      stdin,
	}
	if release == nil {
		return config
	}
	config.Release = release.ID
	if len(release.ArtifactIDs) > 0 {
		config.Artifacts = release.ArtifactIDs[:1]
		config.DeprecatedArtifact = release.ArtifactIDs[0]
	}
	return config
}

// blobstoreHTTPScript runs inside the blobstore release. That image is
// busybox plus flynn-blobstore, so it has nc and does not have curl.
// Object routes require Authorization: Bearer matching AUTH_KEY.
const blobstoreHTTPScript = `set -eu
method="$1"
url="$2"
key="${AUTH_KEY:-${CONTROLLER_KEY:-}}"
rest="${url#http://}"
rest="${rest#https://}"
hostport="${rest%%/*}"
case "$rest" in
  */*) path="/${rest#*/}" ;;
  *) path="/" ;;
esac
case "$hostport" in
  *:*) host="${hostport%%:*}"; port="${hostport##*:}" ;;
  *) host="$hostport"; port=80 ;;
esac
if [ "$method" = "PUT" ]; then
  body="$(mktemp)"
  trap 'rm -f "$body" "$body.out"' EXIT
  cat > "$body"
  length="$(wc -c < "$body" | tr -d '[:space:]')"
  # nc's own exit status is not the HTTP status. Some builds return 1 after
  # a response the server closed. The status line decides success.
  {
    printf 'PUT %s HTTP/1.0\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %s\r\nContent-Type: application/octet-stream\r\nConnection: close\r\n\r\n' \
      "$path" "$hostport" "$key" "$length"
    cat "$body"
  } | nc "$host" "$port" > "$body.out" || true
  if [ ! -s "$body.out" ]; then
    echo "blobstore PUT produced no response" >&2
    exit 1
  fi
  cr="$(printf '\r')"
  status="$(head -n 1 "$body.out")"
  status="${status%"$cr"}"
  case "$status" in
    HTTP/*\ 2[0-9][0-9]*) exit 0 ;;
    *)
      echo "blobstore PUT failed: ${status}" >&2
      exit 1
      ;;
  esac
fi
resp="$(mktemp)"
trap 'rm -f "$resp"' EXIT
printf 'GET %s HTTP/1.0\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: close\r\n\r\n' \
  "$path" "$hostport" "$key" | nc "$host" "$port" > "$resp" || true
if [ ! -s "$resp" ]; then
  echo "blobstore GET produced no response" >&2
  exit 1
fi
cat "$resp"
`

// blobstoreRawHTTPCommand speaks one HTTP/1.0 request. GET prints the raw
// response. PUT reads stdin and exits 0 only on a 2xx status line.
// The URL is an argument so it is not interpolated into the script.
func blobstoreRawHTTPCommand(method, url string) []string {
	return []string{"sh", "-c", blobstoreHTTPScript, "blobstore-http", method, url}
}

// noteReleaseOfAnotherApp is for an archive of an older CLI, which exported such
// an app too. It can be all that is left of the data, so it is not refused.
func noteReleaseOfAnotherApp(appID string, release *ct.Release) {
	if appID != "" && release != nil && release.AppID != "" && release.AppID != appID {
		log.Printf("Warning: the release in this archive is one of another app. The new app gets the image and env of that app: check them with `flynn env` and push a build of its own")
	}
}
