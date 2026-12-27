package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/appmanifest"
	"github.com/randy-girard/flynn/pkg/githubapp"
)

// buildInput is the git archive fed to slugbuilder or dockerbuilder. Tests
// that call the deploy helpers leave it unset, and the build reads os.Stdin.
var buildInput io.Reader

// skipDefaultScale is set when flynn-app.json has a formation. Finish scales
// those quantities instead of the implicit web=1.
var skipDefaultScale bool

// afterDeploy runs formation, routes, postdeploy, and GitHub once the release
// is current.
var afterDeploy func(release *ct.Release, procs map[string]ct.ProcessType) error

// receiveManifestBody is the root flynn-app.json from this push. finishDeploy
// stores it on the release so a later blueprint copy can apply the same file
// without GitHub and without a local slug.
var receiveManifestBody []byte

func archiveReader() io.Reader {
	if buildInput != nil {
		return buildInput
	}
	return os.Stdin
}

func cleanupBuildInput() {
	f, ok := buildInput.(*os.File)
	if !ok {
		return
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	buildInput = nil
}

// prepareReceiveManifest applies the root flynn-app.json of this push, if the
// app is still untouched. The applier gets its own client (see
// manifestControllerClient): it reads cluster-level catalogs and provisions
// add-ons, which the per-app receive token is not allowed to do.
func prepareReceiveManifest(app *ct.App, releaseEnv map[string]string, rev string, meta map[string]string) error {
	receiveManifestBody = nil
	spooled, err := appmanifest.Spool(os.Stdin)
	if err != nil {
		return err
	}
	if info, err := spooled.Stat(); err == nil && info.Size() == 0 {
		spooled.Close()
		os.Remove(spooled.Name())
		return errNoArchive
	}
	manifest, hasBuildpacks, err := appmanifest.RootFiles(spooled)
	if err != nil {
		spooled.Close()
		os.Remove(spooled.Name())
		return err
	}
	if _, err := spooled.Seek(0, io.SeekStart); err != nil {
		spooled.Close()
		os.Remove(spooled.Name())
		return err
	}
	buildInput = spooled
	receiveManifestBody = append([]byte(nil), bytes.TrimSpace(manifest)...)

	pending := false
	if app != nil && app.Meta != nil && strings.TrimSpace(app.Meta[appmanifest.MetaStatus]) == appmanifest.StatusPending {
		pending = true
	}
	if len(bytes.TrimSpace(manifest)) == 0 && !pending {
		return nil
	}

	// receiveOut is the git client and the app log for this whole push.
	logw := receiveWriter()

	manifestClient, err := manifestControllerClient("")
	if err != nil {
		return err
	}
	ap, err := appmanifest.New(manifestClient, logw, true)
	if err != nil {
		return err
	}
	ap.Hooks = appmanifest.Hooks{
		Pipeline:        pipelineEnvironment,
		GitHubInstalled: func() bool { return ap.Catalog != nil && ap.Catalog.Lookup("github") != nil },
		GitHubConnected: githubConnected,
		ConnectGitHub:   connectManifestGitHub,
	}
	state, err := ap.LoadState(app.ID)
	if err != nil {
		return err
	}
	action := appmanifest.Decide(state, len(bytes.TrimSpace(manifest)) > 0)
	switch action {
	case appmanifest.ActionNone:
		return nil
	case appmanifest.ActionSkip:
		fmt.Fprintln(logw, appmanifest.SkipLine)
		return nil
	case appmanifest.ActionResume:
		if len(bytes.TrimSpace(manifest)) == 0 {
			return fmt.Errorf("flynn-app.json is pending and the file is missing; cannot resume")
		}
	}

	ph := receivePlaceholders(app, rev, meta)
	res, err := ap.Prepare(app.ID, manifest, appmanifest.PrepareOptions{
		ExistingEnv:       releaseEnv,
		Placeholders:      ph,
		RepoHasBuildpacks: hasBuildpacks,
		HonorImage:        false,
	})
	if err != nil {
		return err
	}
	blueprint := blueprintPending(app)
	skipDefaultScale = res.HasFormation || blueprint
	afterDeploy = func(release *ct.Release, procs map[string]ct.ProcessType) error {
		return ap.Finish(app.ID, appmanifest.FinishInput{
			Release:           release,
			Processes:         procs,
			DefaultScaled:     !res.HasFormation && !blueprint,
			ReleaseAlreadyRan: true,
		})
	}
	if len(res.InjectBuildpacks) == 0 {
		return nil
	}
	if _, err := spooled.Seek(0, io.SeekStart); err != nil {
		return err
	}
	rewritten, err := os.CreateTemp("", "flynn-app-json-build-")
	if err != nil {
		return err
	}
	body := strings.Join(res.InjectBuildpacks, "\n") + "\n"
	if err := appmanifest.InjectRootFile(spooled, rewritten, ".buildpacks", []byte(body)); err != nil {
		rewritten.Close()
		os.Remove(rewritten.Name())
		return err
	}
	if _, err := rewritten.Seek(0, io.SeekStart); err != nil {
		rewritten.Close()
		os.Remove(rewritten.Name())
		return err
	}
	spooled.Close()
	os.Remove(spooled.Name())
	buildInput = rewritten
	return nil
}

func blueprintPending(app *ct.App) bool {
	return app != nil && app.Meta != nil && strings.TrimSpace(app.Meta[appmanifest.MetaBlueprint]) == appmanifest.StatusPending
}

func receivePlaceholders(app *ct.App, rev string, meta map[string]string) map[string]string {
	ph := map[string]string{}
	if app != nil {
		ph["app"] = app.Name
		if app.Meta != nil {
			if v := strings.TrimSpace(app.Meta[appmanifest.MetaBlueprintEnv]); v != "" {
				ph["base"] = v
			}
			if v := strings.TrimSpace(app.Meta[appmanifest.MetaBlueprintSlot]); v != "" {
				ph["slot"] = v
			}
		}
	}
	if domain := strings.TrimSpace(os.Getenv("DEFAULT_ROUTE_DOMAIN")); domain != "" {
		ph["cluster"] = domain
	}
	if sha := firstMeta(meta, "git.commit", "rev"); sha != "" {
		ph["sha"] = sha
	} else if strings.TrimSpace(rev) != "" {
		ph["sha"] = strings.TrimSpace(rev)
	}
	if branch := firstMeta(meta, "git.branch", "branch"); branch != "" {
		ph["branch"] = branch
	}
	return ph
}

func firstMeta(meta map[string]string, keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(meta[key]); v != "" {
			return v
		}
	}
	return ""
}

func pipelineEnvironment(appID string) (appmanifest.PipelineContext, error) {
	endpoint := "http://pipeline.discoverd/apps/" + url.PathEscape(appID) + "/environment"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return appmanifest.PipelineContext{}, err
	}
	setControllerAuth(req)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return appmanifest.PipelineContext{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return appmanifest.PipelineContext{}, nil
	}
	if res.StatusCode != http.StatusOK {
		return appmanifest.PipelineContext{}, fmt.Errorf("pipeline environment: %s", res.Status)
	}
	var body struct {
		Environment  string            `json:"environment"`
		Placeholders map[string]string `json:"placeholders"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return appmanifest.PipelineContext{}, err
	}
	return appmanifest.PipelineContext{Environment: body.Environment, Placeholders: body.Placeholders}, nil
}

func githubConnected(appID string) (bool, error) {
	endpoint := "http://github.discoverd/apps/" + url.PathEscape(appID) + "/github"
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	setControllerAuth(req)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("github: %s", res.Status)
	}
	return true, nil
}

func connectManifestGitHub(appID string, spec appmanifest.GitHub) error {
	owner, name, err := githubapp.SplitOwnerRepo(spec.Repository)
	if err != nil {
		return err
	}
	body, err := json.Marshal(ct.GitHubRepoConnection{
		Owner:         owner,
		Repo:          name,
		Branch:        spec.Branch,
		AutoDeploy:    spec.AutoDeploy,
		WaitForChecks: spec.WaitChecks,
	})
	if err != nil {
		return err
	}
	endpoint := "http://github.discoverd/apps/" + url.PathEscape(appID) + "/github"
	req, err := http.NewRequest(http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	setControllerAuth(req)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		msg, _ := io.ReadAll(res.Body)
		return fmt.Errorf("github connect: %s", strings.TrimSpace(string(msg)))
	}
	return nil
}

// setControllerAuth sends the per-app receive token when gitreceived minted
// one. CONTROLLER_KEY remains the fallback for a hook that predates the token
// or a gitreceive release without a signing key.
func setControllerAuth(req *http.Request) {
	if req == nil {
		return
	}
	if tok := strings.TrimSpace(os.Getenv("FLYNN_RECEIVE_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
		return
	}
	req.SetBasicAuth("", os.Getenv("CONTROLLER_KEY"))
}
