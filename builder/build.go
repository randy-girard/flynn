package main

import (
	"bufio"
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"io"
	"io/ioutil"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/cheggaaa/pb"
	"github.com/flynn/go-docopt"
	"github.com/golang/groupcache/singleflight"
	"github.com/inconshreveable/log15"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/controller/utils"
	"github.com/randy-girard/flynn/host/resource"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/exec"
	"github.com/randy-girard/flynn/pkg/term"
	cjson "github.com/tent/canonical-json-go"
)

// apt archives from the host bind-mounted here persist .deb downloads across flynn-builder
// jobs when ./ubuntu_ports_cache (or $FLYNN_APT_ARCHIVE_CACHE) is configured.
const aptArchiveCacheMountPoint = "/var/cache/apt/archives"

// aptListsCacheMountPoint holds the apt index files (~40-60 MB per build) so apt-get update
// does conditional/incremental refreshes instead of re-downloading every list each build.
const aptListsCacheMountPoint = "/var/lib/apt/lists"

// aptListsCacheSubdir stores apt list indices under ubuntu_ports_cache.
const aptListsCacheSubdir = "_apt_lists"

// flynnHTTPDownloadMountPoint holds cached plain HTTP GET bodies (curl) alongside the APT tree.
const flynnHTTPDownloadMountPoint = "/var/cache/flynn-http-cache"

// flynnHTTPDownloadSubdir stores curl cache blobs under ubuntu_ports_cache.
const flynnHTTPDownloadSubdir = "_flynn_http"

// flynnGitCacheMountPoint exposes bare-mirror git repos for the flynn-git shim.
const flynnGitCacheMountPoint = "/var/cache/flynn-git-cache"

// flynnGitCacheSubdir stores the git mirrors under ubuntu_ports_cache.
const flynnGitCacheSubdir = "_git_mirrors"

// goBuildCacheMountPoint is where the shared Go build cache is bind-mounted
// inside layers that compile Go. It lives under root/.cache, which
// squashfs.DefaultExcludes already drops, so the cache never lands in a layer.
const goBuildCacheMountPoint = "/root/.cache/go-build"

// defaultGoBuildCacheDir is the host directory backing goBuildCacheMountPoint.
// It is outside /var/lib/flynn so `install-flynn --remove --clean` (run by
// build.sh prep) keeps it, and on local disk rather than the Vagrant share.
const defaultGoBuildCacheDir = "/var/cache/flynn/go-build"

// flynnAptLayerPrelude runs before layers that invoke apt. Ubuntu runs downloads as _apt; minimal
// base layers and host bind mounts often leave /var/cache/apt/archives/partial root-only, which
// breaks pkgAcquire (Permission denied). chmod fixes the cache; APT::Sandbox::User mirrors common
// container guidance so downloads are not forced through the _apt sandbox.
//
// Also: retries + IPv4, and drop leaked docker.com/mongodb sources. The builder VM adds those
// repos for host Docker; a leaked docker.sources plus --error-on=any fails the whole image build
// when download.docker.com blips.
const flynnAptLayerPrelude = `mkdir -p /tmp; chmod 1777 /tmp 2>/dev/null || true; ` +
	`mkdir -p /var/cache/apt/archives/partial /var/lib/apt/lists/partial && ` +
	`chmod a+rwx /var/cache/apt/archives /var/cache/apt/archives/partial 2>/dev/null || true && ` +
	`chmod -R a+rwX /var/cache/apt/archives/partial 2>/dev/null || true && ` +
	`chmod a+rwx /var/lib/apt/lists /var/lib/apt/lists/partial 2>/dev/null || true && ` +
	`chmod -R a+rwX /var/lib/apt/lists/partial 2>/dev/null || true && ` +
	`install -d /etc/apt/apt.conf.d && ` +
	`printf '%s\n' 'APT::Sandbox::User "root";' > /etc/apt/apt.conf.d/50flynn-apt-sandbox.conf && ` +
	`printf '%s\n' 'Acquire::Retries "5";' 'Acquire::http::Timeout "30";' 'Acquire::https::Timeout "30";' 'Acquire::ForceIPv4 "true";' > /etc/apt/apt.conf.d/80-flynn-retries && ` +
	`rm -f /etc/apt/sources.list.d/docker.sources /etc/apt/sources.list.d/docker.list /etc/apt/sources.list.d/mongodb-org-8.0.list /etc/apt/sources.list.d/mongodb-org-*.list 2>/dev/null || true`

// Delimiter for heredoc wrapping apt layer commands (must not appear in layer scripts).
const flynnAptArchiveFlockHeredoc = "FLYNN_BUILDER_APT_FLOCK_SCRIPT_EOF_7c4a8319"

// wrapAptCommandsWithExclusiveLock runs the layer script under flock on the shared APT
// archive directory. Several build jobs mount the same host cache at
// /var/cache/apt/archives; concurrent apt-get then fights over archives/lock.
func wrapAptCommandsWithExclusiveLock(lines []string) []string {
	if len(lines) == 0 {
		return lines
	}
	lock := filepath.Join(aptArchiveCacheMountPoint, ".flynn-builder-exclusive-apt.lock")
	inner := strings.Join(lines, "\n")
	// Same line-oriented execution as the outer bash -exs driver; inner bash is one job
	// holding the shared lock until all apt (and related) commands finish.
	s := fmt.Sprintf("flock -w 86400 %q bash -exo pipefail <<'%s'\n%s\n%s",
		lock, flynnAptArchiveFlockHeredoc, inner, flynnAptArchiveFlockHeredoc)
	return []string{s}
}

func layerUsesAPT(l *Layer) bool {
	if strings.TrimSpace(l.Script) != "" {
		return true
	}
	for _, r := range l.Run {
		s := strings.TrimSpace(r)
		if strings.HasPrefix(s, "apt ") ||
			strings.HasPrefix(s, "apt-get ") ||
			strings.Contains(s, " apt-get ") ||
			strings.Contains(s, "apt install") ||
			strings.Contains(s, "; apt ") ||
			strings.Contains(s, "&& apt ") ||
			strings.Contains(s, "|| apt ") {
			return true
		}
	}
	return false
}

var cmdBuild = Command{
	Run: runBuild,
	Usage: `
usage: flynn-builder build [options]

options:
  -x, --version=<version>   version to use [default: dev]
  -v, --verbose             be verbose
  -o, --only=<ids>          only build these images (comma-separated IDs, or toolchain/apps/test)

Build Flynn images using builder/manifest.json (generated from builder/manifest.json.template).

 Named --only groups:

   toolchain  base/tool images (ubuntu-noble, go, heroku-24, ...)
   apps       production cluster and CLI images (omits test, test-apps,
              controller-examples; used by GitHub Releases and build.sh)
   test       cluster-integration images (test, test-apps, controller-examples)

 APT package cache:

   By default bind-mounts "$(pwd)/ubuntu_ports_cache" at /var/cache/apt/archives
   inside each build job (flynn-host must run on this machine). APT writes go to that
   host directory, not into the layer diff (SquashFS is built from /.container-diff).

   Set FLYNN_APT_ARCHIVE_CACHE to an absolute directory to override, or
   FLYNN_NO_APT_ARCHIVE_CACHE=1 to disable.

   The cache directory is chmodded 0777 on the flynn-builder host because APT downloads
   as user _apt and needs write access to partial/ beneath the bind mount.

   When this cache is enabled, apt-get is serialized with flock(1) on a lock under
   /var/cache/apt/archives so parallel image builds do not share one archives/lock (which
   fails with "Unable to lock directory" or bogus PIDs).

   Alongside the .deb archives, ./_apt_lists is mounted at /var/lib/apt/lists so
   apt-get update does conditional/incremental refreshes (HTTP If-Modified-Since)
   instead of re-downloading ~40-60 MB of indices on every build.

   The same directory also contains ./_flynn_http (mounted at /var/cache/flynn-http-cache)
   where trivial curl GETs from layer scripts are cached (PATH supplies a small shim).

   The shim never caches URLs containing "/current/" or ending in SHA256SUMS[.gpg]
   (rolling paths whose body changes under a stable URL). Extend this with
   FLYNN_HTTP_CACHE_SKIP_PATTERNS (a colon-separated list of substrings to match
   against the URL), or set FLYNN_NO_HTTP_CACHE=1 to bypass the shim entirely.

   Finally, ./_git_mirrors is mounted at /var/cache/flynn-git-cache where the
   flynn-git shim (PATH-installed as "git") maintains a bare mirror of each cloned
   repository. "git clone <url> <dir>" then becomes a local clone of the mirror;
   subsequent builds reuse it. FLYNN_GIT_CACHE_TTL (seconds; default 3600) controls
   how often the mirror is refreshed. Set FLYNN_NO_GIT_CACHE=1 to bypass.

 Go build cache:

   Layers that run go build / cgo build / gobin / protoc bind-mount a shared Go
   build cache (default /var/cache/flynn/go-build on this machine) at
   /root/.cache/go-build and set GOCACHE to it. A fresh job then recompiles only
   the packages whose sources changed instead of the whole vendor tree, the same
   way an incremental compile works. Layer IDs are still derived only from the
   declared inputs, so image identity and cache hits are unchanged; the cache
   only speeds up layers that would be rebuilt anyway.

   Set FLYNN_GO_BUILD_CACHE to an absolute directory to override the location,
   or FLYNN_NO_GO_BUILD_CACHE=1 to compile cold. Go trims entries unused for
   five days; rm -rf the directory to reset it.

`[1:],
}

// goBuildCacheDir returns the host directory backing the shared Go build cache
// and whether the cache is enabled.
func goBuildCacheDir(log log15.Logger) (string, bool) {
	if strings.TrimSpace(os.Getenv("FLYNN_NO_GO_BUILD_CACHE")) == "1" {
		return "", false
	}
	p := strings.TrimSpace(os.Getenv("FLYNN_GO_BUILD_CACHE"))
	if p == "" {
		return defaultGoBuildCacheDir, true
	}
	if low := strings.ToLower(p); p == "-" || low == "disable" || low == "off" {
		return "", false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		if log != nil {
			log.Warn("invalid FLYNN_GO_BUILD_CACHE", "path", p, "err", err)
		}
		return "", false
	}
	return abs, true
}

// layerBuildsGo reports whether the layer runs the Go toolchain and so
// benefits from the shared build cache.
func layerBuildsGo(l *Layer) bool {
	if l == nil {
		return false
	}
	return len(l.GoBuild) > 0 || len(l.CGoBuild) > 0 || len(l.GoBin) > 0 || len(l.ProtoBuild) > 0
}

// appendGoBuildCacheMount bind-mounts the shared Go build cache into a Go
// build job and points GOCACHE at it. It must run after generateLayerID:
// GOCACHE is job plumbing, not a layer input, exactly like FLYNN_VERSION.
func (b *Builder) appendGoBuildCacheMount(job *host.Job, l *Layer) bool {
	if !layerBuildsGo(l) {
		return false
	}
	dir, want := goBuildCacheDir(b.log)
	if !want || dir == "" {
		return false
	}
	if !setupSharedCacheDir(b.log, "go build cache", dir) {
		return false
	}
	job.Config.Mounts = append(job.Config.Mounts, host.Mount{
		Target:    dir,
		Location:  goBuildCacheMountPoint,
		Writeable: true,
	})
	if job.Config.Env == nil {
		job.Config.Env = make(map[string]string)
	}
	job.Config.Env["GOCACHE"] = goBuildCacheMountPoint
	b.log.Info("go build cache mounted", "host_path", dir, "mount", goBuildCacheMountPoint)
	return true
}

func aptArchiveCacheDir(log log15.Logger) (string, bool) {
	if strings.TrimSpace(os.Getenv("FLYNN_NO_APT_ARCHIVE_CACHE")) == "1" {
		return "", false
	}
	if p := strings.TrimSpace(os.Getenv("FLYNN_APT_ARCHIVE_CACHE")); p != "" {
		low := strings.ToLower(p)
		if p == "-" || low == "disable" || low == "off" {
			return "", false
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			log.Warn("invalid FLYNN_APT_ARCHIVE_CACHE", "path", p, "err", err)
			return "", false
		}
		return abs, true
	}
	wd, err := os.Getwd()
	if err != nil {
		log.Warn("apt archive cache skipped: cannot get cwd", "err", err)
		return "", false
	}
	dir := filepath.Join(wd, "ubuntu_ports_cache")
	abs, err := filepath.Abs(dir)
	if err != nil {
		log.Warn("apt archive cache skipped: cannot resolve path", "path", dir, "err", err)
		return "", false
	}
	return abs, true
}

func prependMntBinToPath(env map[string]string) {
	if env == nil {
		return
	}
	const prefix = "/mnt/bin"
	p := strings.TrimSpace(env["PATH"])
	if p == "" {
		env["PATH"] = prefix + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
		return
	}
	if strings.HasPrefix(p, prefix+":") {
		return
	}
	env["PATH"] = prefix + ":" + p
}

func (b *Builder) appendBuildCacheMounts(job *host.Job) bool {
	dir, want := aptArchiveCacheDir(b.log)
	if !want || dir == "" {
		return false
	}
	if err := os.MkdirAll(dir, 0777); err != nil {
		b.log.Warn("apt archive cache: cannot create dir, skipping",
			"path", dir, "err", err)
		return false
	}
	// APT's pkg Acquire runs downloads as user _apt; a root-owned 0755 bind mount denies
	// writes under partial/, producing "Couldn't be accessed by user '_apt'".
	if err := os.Chmod(dir, 0777); err != nil {
		b.log.Warn("apt archive cache: cannot chmod dir", "path", dir, "err", err)
		return false
	}
	partialDir := filepath.Join(dir, "partial")
	if err := os.MkdirAll(partialDir, 0777); err != nil {
		b.log.Warn("apt archive cache: cannot create partial/", "path", partialDir, "err", err)
		return false
	}
	if err := os.Chmod(partialDir, 0777); err != nil {
		b.log.Warn("apt archive cache: cannot chmod partial/", "path", partialDir, "err", err)
		return false
	}
	job.Config.Mounts = append(job.Config.Mounts, host.Mount{
		Target:    dir,
		Location:  aptArchiveCacheMountPoint,
		Writeable: true,
	})
	b.log.Info("apt archive cache mounted", "host_path", dir, "mount", aptArchiveCacheMountPoint)

	// apt lists cache: a second sibling directory that holds the per-mirror Packages index
	// files. Without this, apt-get update re-downloads ~40-60 MB on every build.
	listsDir := filepath.Join(dir, aptListsCacheSubdir)
	if listsOK := setupSharedCacheDir(b.log, "apt lists cache", listsDir); listsOK {
		// partial/ has to exist and be writable by _apt; create it before the first apt-get update
		// in case the layer prelude has not run yet.
		_ = os.MkdirAll(filepath.Join(listsDir, "partial"), 0777)
		_ = os.Chmod(filepath.Join(listsDir, "partial"), 0777)
		job.Config.Mounts = append(job.Config.Mounts, host.Mount{
			Target:    listsDir,
			Location:  aptListsCacheMountPoint,
			Writeable: true,
		})
		b.log.Info("apt lists cache mounted", "host_path", listsDir, "mount", aptListsCacheMountPoint)
	}

	httpDir := filepath.Join(dir, flynnHTTPDownloadSubdir)
	if setupSharedCacheDir(b.log, "http download cache", httpDir) {
		job.Config.Mounts = append(job.Config.Mounts, host.Mount{
			Target:    httpDir,
			Location:  flynnHTTPDownloadMountPoint,
			Writeable: true,
		})
		b.log.Info("http download cache mounted", "host_path", httpDir, "mount", flynnHTTPDownloadMountPoint)
	}

	gitDir := filepath.Join(dir, flynnGitCacheSubdir)
	if setupSharedCacheDir(b.log, "git mirror cache", gitDir) {
		job.Config.Mounts = append(job.Config.Mounts, host.Mount{
			Target:    gitDir,
			Location:  flynnGitCacheMountPoint,
			Writeable: true,
		})
		b.log.Info("git mirror cache mounted", "host_path", gitDir, "mount", flynnGitCacheMountPoint)
	}

	return true
}

// setupSharedCacheDir creates and 0777s a host cache directory used by a build-job bind mount.
// Returns false (and logs) if creation/chmod fails, so callers can skip the mount.
func setupSharedCacheDir(log log15.Logger, label, path string) bool {
	if err := os.MkdirAll(path, 0777); err != nil {
		log.Warn(label+": cannot create dir, skipping", "path", path, "err", err)
		return false
	}
	if err := os.Chmod(path, 0777); err != nil {
		log.Warn(label+": cannot chmod dir", "path", path, "err", err)
		return false
	}
	return true
}

func shouldChmodCopyDest(dst string) bool {
	switch {
	case strings.HasSuffix(dst, ".sh"):
		return true
	case strings.HasPrefix(dst, "/bin/"), strings.HasPrefix(dst, "/builder/"), strings.HasPrefix(dst, "/runner/"):
		return true
	default:
		return false
	}
}

// installShim copies a build-time PATH shim (e.g. flynn-curl, flynn-git) into the
// shared bin/ directory used by build jobs. Missing source files are logged but not
// fatal — layers fall back to the system binary. copyFile is the per-run closure
// that knows the shared dir prefix.
func installShim(log log15.Logger, dir, label, src, dst string, copyFile func(string, string) error) error {
	if _, err := os.Stat(src); err != nil {
		log.Warn(label+" shim missing, image builds will use the system binary", "path", src, "err", err)
		return nil
	}
	if err := copyFile(src, dst); err != nil {
		return fmt.Errorf("copy %s shim: %w", label, err)
	}
	if err := os.Chmod(filepath.Join(dir, dst), 0755); err != nil {
		return fmt.Errorf("chmod %s shim: %w", label, err)
	}
	return nil
}

type Builder struct {
	// baseLayer is used when building an image which has no
	// dependencies (e.g. the ubuntu-noble image)
	baseLayer *host.Mountspec

	// artifacts is a map of built artifacts and is written to
	// build/images.json on success
	artifacts    map[string]*ct.Artifact
	artifactsMtx sync.RWMutex

	// layerCacheDir overrides defaultLayerCacheDir (tests only)
	layerCacheDir string

	// envTemplateData is used as the data when interpolating
	// environment variable templates
	envTemplateData map[string]string

	// goInputs is a set of Go input loaders per platform
	goInputs    map[GoPlatform]*GoInputs
	goInputsMtx sync.Mutex

	// layerGroup is used to ensure layers for a given ID are only
	// generated by a single job
	layerGroup singleflight.Group

	// buildLayerHook, when set, replaces the host build job after a
	// layer-cache miss. Production leaves it nil. Tests use it to prove a
	// previously written artifact does not skip a rebuild when an input
	// changes.
	buildLayerHook func(id string) (*ct.ImageLayer, error)

	fileCacheMtx sync.Mutex
	fileCache    map[string]*fileInput

	log     log15.Logger
	version string
	bar     *pb.ProgressBar
}

type Manifest struct {
	BaseLayer *host.Mountspec   `json:"base_layer,omitempty"`
	Images    []*Image          `json:"images,omitempty"`
	Templates map[string]*Image `json:"templates,omitempty"`
	Manifests map[string]string `json:"manifests,omitempty"`
}

type Image struct {
	ID         string              `json:"id,omitempty"`
	Base       string              `json:"base,omitempty"`
	Template   string              `json:"template,omitempty"`
	Env        map[string]string   `json:"env,omitempty"`
	Layers     []*Layer            `json:"layers,omitempty"`
	Entrypoint *ct.ImageEntrypoint `json:"entrypoint,omitempty"`
}

type Layer struct {
	// Name is the name of the layer used in log output (defaults to the
	// image's ID)
	Name string `json:"name,omitempty"`

	// BuildWith overrides the image used to build the layer (which
	// defaults to the image's base image), thus supports using tools
	// to build a layer but not putting those tools in the final image
	BuildWith string `json:"build_with,omitempty"`

	// Inputs is a list of files required to build the layer, each of them
	// being hashed to generate the resulting layer ID
	Inputs []string `json:"inputs,omitempty"`

	// Run is a list of commands to be run to build the layer, each of them
	// being hashed to generate the resulting layer ID
	Run []string `json:"run,omitempty"`

	// Script is added as an input and run with 'bash -e'
	Script string `json:"script,omitempty"`

	// ProtoBuild is a list of directories to compile using 'protoc'.
	ProtoBuild []string `json:"protobuild,omitempty"`

	// GoBuild is a set of directories to build using 'go build'.
	//
	// The go/build package is used to load the required source files which
	// are then added as inputs.
	GoBuild map[string]string `json:"gobuild,omitempty"`

	// CGoBuild is a set of directories to build with cgo enabled.
	//
	// The go/build package is used to load the required source files which
	// are then added as inputs.
	CGoBuild map[string]string `json:"cgobuild,omitempty"`

	// GoBin is a list of binaries to build using 'gobin' and install into `/bin`.
	GoBin []string `json:"gobin,omitempty"`

	// Copy is a set of inputs to copy into the layer
	Copy map[string]string `json:"copy,omitempty"`

	// Env is a set of environment variables to set when building the
	// layer, each of them being hashed to generate the resulting layer ID
	Env map[string]string `json:"env,omitempty"`

	// Limits is a set of limits to set on the build job
	Limits map[string]string `json:"limits,omitempty"`

	// GoBuildP, if positive, is passed as 'go build -p <GoBuildP>' to cap compiler
	// parallelism. Without this, 'go build' defaults to compiling as many packages
	// concurrently as CPUs, which overflows the default build job cgroup (memory)
	// on smaller hosts especially when multiple cross-compile images run in parallel.
	GoBuildP int `json:"go_build_p,omitempty"`

	// LinuxCapabilities is a list of extra capabilities to set
	LinuxCapabilities []string `json:"linux_capabilities,omitempty"`
}

// Build is used to track an image build
type Build struct {
	Image *Image

	// Err is set if the build fails, in which case all dependent builds
	// are aborted
	Err error

	// Once is used to ensure the build is only started once
	Once sync.Once

	// StartedAt is the time the build started
	StartedAt time.Time

	// Abort is set if a dependency fails to build
	Abort bool

	// Dependencies is a list of builds which this build depends on
	Dependencies map[*Build]struct{}

	// Dependents is a list of builds which depend on this build
	Dependents map[*Build]struct{}
}

func NewBuild(image *Image) *Build {
	return &Build{
		Image:        image,
		Dependencies: make(map[*Build]struct{}),
		Dependents:   make(map[*Build]struct{}),
	}
}

func (b *Build) AddDependency(dep *Build) {
	b.Dependencies[dep] = struct{}{}
}

func (b *Build) RemoveDependency(dep *Build) {
	delete(b.Dependencies, dep)
}

func (b *Build) AddDependent(dep *Build) {
	b.Dependents[dep] = struct{}{}
}

func runBuild(args *docopt.Args) error {
	tty := term.IsTerminal(os.Stderr.Fd())

	manifest, err := loadManifest()
	if err != nil {
		return err
	} else if len(manifest.Images) == 0 {
		return errors.New("no images to build")
	}

	debugLog := fmt.Sprintf("build/log/build-%d.log", time.Now().UnixNano())
	if err := os.MkdirAll(filepath.Dir(debugLog), 0755); err != nil {
		return err
	}
	log := newLogger(tty, debugLog, args.Bool["--verbose"])

	log.Info("building Flynn", "version", args.String["--version"], "log", debugLog)

	for _, image := range manifest.Images {
		if image.Template != "" {
			t, ok := manifest.Templates[image.Template]
			if !ok {
				return fmt.Errorf("unknown template %q", image.Template)
			}
			image.Layers = t.Layers
		}
	}

	images, err := expandImageSelection(manifest.Images, args.String["--only"])
	if err != nil {
		return err
	} else if len(images) == 0 {
		return errors.New("no images to build after --only filter")
	}
	if only := args.String["--only"]; only != "" {
		ids := make([]string, len(images))
		for i, img := range images {
			ids[i] = img.ID
		}
		log.Info("filtered images", "only", only, "count", len(images), "ids", strings.Join(ids, ","))
	}

	bar, err := NewProgressBar(len(images), tty)
	if err != nil {
		return err
	}
	bar.Start()
	defer bar.Finish()

	artifacts, err := loadArtifacts(imagesJSONPath)
	if err != nil {
		return err
	}
	if artifacts == nil {
		artifacts = make(map[string]*ct.Artifact)
	} else if n := len(artifacts); n > 0 {
		log.Info("loaded existing images.json", "count", n)
	}
	fromDir, err := loadImageDirArtifacts(imageDirPath)
	if err != nil {
		return err
	}
	if n := len(fromDir); n > 0 {
		artifacts = mergeArtifacts(artifacts, fromDir)
		log.Info("loaded per-image artifacts", "dir", imageDirPath, "count", n)
	}

	builder := &Builder{
		baseLayer: manifest.BaseLayer,
		artifacts: artifacts,
		envTemplateData: map[string]string{
			"Version": args.String["--version"],
		},
		goInputs:  make(map[GoPlatform]*GoInputs),
		fileCache: make(map[string]*fileInput),
		log:       log,
		version:   args.String["--version"],
		bar:       bar,
	}

	log.Info("building images")
	buildErr := builder.Build(images)
	// Persist whatever succeeded so a retry can skip cached images. Previously
	// a single ENOMEM failure discarded all in-memory artifacts and the next
	// flynn-builder process rebuilt every image from scratch (looks like a hang).
	if err := builder.WriteImages(); err != nil {
		if buildErr == nil {
			return err
		}
		log.Error("writing images.json after build failure", "err", err)
	} else if buildErr != nil {
		log.Info("persisted successful image artifacts for retry", "path", imagesJSONPath)
	}
	if buildErr != nil {
		return buildErr
	}

	if builder.hasAllImageArtifacts(manifest.Images) {
		log.Info("writing manifests")
		if err := builder.WriteManifests(manifest.Manifests); err != nil {
			return err
		}
	} else {
		log.Info("skipping manifests; not all image artifacts available yet")
	}

	return nil
}

// toolchainImageIDs are the base/tool images that must build before app images.
// App images depend on these via base/build_with but not on each other.
var toolchainImageIDs = map[string]struct{}{
	"ubuntu-noble":    {},
	"busybox":         {},
	"go":              {},
	"protoc":          {},
	"heroku-24":       {},
	"heroku-24-build": {},
	"slugrunner-24":   {},
}

// testImageIDs are used only by the cluster integration suite (test/).
// Bootstrap and util/release/images_template.json never reference them, so
// production --only=apps builds and GitHub Releases omit them.
var testImageIDs = map[string]struct{}{
	"test":                {},
	"test-apps":           {},
	"controller-examples": {},
}

func isTestImage(id string) bool {
	_, ok := testImageIDs[id]
	return ok
}

// expandImageSelection filters images by --only (comma-separated IDs or the
// named groups "toolchain" / "apps" / "test"), then includes transitive
// base/build_with dependencies so the dependency graph stays complete.
func expandImageSelection(all []*Image, only string) ([]*Image, error) {
	if strings.TrimSpace(only) == "" {
		return all, nil
	}

	byID := make(map[string]*Image, len(all))
	for _, img := range all {
		byID[img.ID] = img
	}

	requested := make(map[string]struct{})
	for _, tok := range strings.Split(only, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		switch tok {
		case "toolchain":
			for id := range toolchainImageIDs {
				if _, ok := byID[id]; !ok {
					return nil, fmt.Errorf("toolchain image %q missing from manifest", id)
				}
				requested[id] = struct{}{}
			}
		case "apps":
			for id := range byID {
				if _, ok := toolchainImageIDs[id]; ok {
					continue
				}
				if isTestImage(id) {
					continue
				}
				requested[id] = struct{}{}
			}
		case "test":
			for id := range testImageIDs {
				if _, ok := byID[id]; !ok {
					return nil, fmt.Errorf("test image %q missing from manifest", id)
				}
				requested[id] = struct{}{}
			}
		default:
			if _, ok := byID[tok]; !ok {
				return nil, fmt.Errorf("unknown image %q", tok)
			}
			requested[tok] = struct{}{}
		}
	}
	if len(requested) == 0 {
		return nil, errors.New("empty --only selection")
	}

	needed := make(map[string]struct{})
	var add func(string) error
	add = func(id string) error {
		if _, ok := needed[id]; ok {
			return nil
		}
		img, ok := byID[id]
		if !ok {
			return fmt.Errorf("unknown image dependency %q", id)
		}
		needed[id] = struct{}{}
		if img.Base != "" {
			if err := add(img.Base); err != nil {
				return err
			}
		}
		for _, l := range img.Layers {
			if bw := layerBuildWith(l); bw != "" {
				if err := add(bw); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for id := range requested {
		if err := add(id); err != nil {
			return nil, err
		}
	}

	out := make([]*Image, 0, len(needed))
	for _, img := range all {
		if _, ok := needed[img.ID]; ok {
			out = append(out, img)
		}
	}
	return out, nil
}

// layerBuildWith returns the effective build_with image ID for a layer, matching
// the implicit go/protoc defaults applied in Builder.Build.
func layerBuildWith(l *Layer) string {
	if l == nil {
		return ""
	}
	if l.BuildWith != "" {
		return l.BuildWith
	}
	if len(l.ProtoBuild) > 0 {
		return "protoc"
	}
	if len(l.GoBuild) > 0 || len(l.CGoBuild) > 0 || len(l.GoBin) > 0 {
		return "go"
	}
	return ""
}

const imagesJSONPath = "build/images.json"
const imageDirPath = "build/image"

// goBuildParallelFlag returns `go build -p N ` when compiler fan-out should be
// capped. Layer GoBuildP wins; otherwise FLYNN_GO_BUILD_P; on GitHub Actions
// default to 2 so concurrent image jobs do not each compile with GOMAXPROCS
// and OOM the hosted runner (`readdirent: cannot allocate memory`).
func goBuildParallelFlag(layerP int) string {
	p := layerP
	if p <= 0 {
		if s := os.Getenv("FLYNN_GO_BUILD_P"); s != "" {
			if n, err := strconv.Atoi(s); err == nil && n > 0 {
				p = n
			}
		}
	}
	if p <= 0 && os.Getenv("GITHUB_ACTIONS") != "" {
		p = 2
	}
	if p <= 0 {
		return ""
	}
	return fmt.Sprintf("-p %d ", p)
}

// imageBuildTimeout is 0 for no deadline. GitHub Actions defaults to 30m so a
// swapping/stuck overlay job fails the image instead of sitting until a human
// cancels the workflow.
func imageBuildTimeout() time.Duration {
	if s := os.Getenv("FLYNN_IMAGE_BUILD_TIMEOUT"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			return 0
		}
		return d
	}
	if os.Getenv("GITHUB_ACTIONS") != "" {
		return 30 * time.Minute
	}
	return 0
}

func (b *Builder) buildImageWithTimeout(image *Image) error {
	timeout := imageBuildTimeout()
	if timeout <= 0 {
		return b.BuildImage(image)
	}
	done := make(chan error, 1)
	go func() {
		done <- b.BuildImage(image)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("%s image build timed out after %s", image.ID, timeout)
	}
}

func loadArtifacts(path string) (map[string]*ct.Artifact, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	artifacts := make(map[string]*ct.Artifact)
	if err := json.NewDecoder(f).Decode(&artifacts); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return artifacts, nil
}

// loadImageDirArtifacts reads build/image/<id>.json written as each image
// finishes. Used when the previous flynn-builder process died before it could
// merge those artifacts into images.json.
func loadImageDirArtifacts(dir string) (map[string]*ct.Artifact, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make(map[string]*ct.Artifact)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		var artifact ct.Artifact
		decErr := json.NewDecoder(f).Decode(&artifact)
		f.Close()
		if decErr != nil {
			return nil, fmt.Errorf("decode %s: %w", path, decErr)
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		out[id] = &artifact
	}
	return out, nil
}

func mergeArtifacts(dst, src map[string]*ct.Artifact) map[string]*ct.Artifact {
	if dst == nil {
		dst = make(map[string]*ct.Artifact)
	}
	for id, artifact := range src {
		dst[id] = artifact
	}
	return dst
}

func writeArtifacts(path string, artifacts map[string]*ct.Artifact) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp, err := os.Create(path + ".tmp")
	if err != nil {
		return err
	}
	defer tmp.Close()
	if err := json.NewEncoder(tmp).Encode(artifacts); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (b *Builder) hasAllImageArtifacts(images []*Image) bool {
	b.artifactsMtx.RLock()
	defer b.artifactsMtx.RUnlock()
	for _, img := range images {
		if isTestImage(img.ID) {
			continue
		}
		if _, ok := b.artifacts[img.ID]; !ok {
			return false
		}
	}
	return true
}

// artifactLayersCached reports whether every layer referenced by the artifact
// exists in the local layer cache (config + squashfs).
func (b *Builder) artifactLayersCached(artifact *ct.Artifact) bool {
	if artifact == nil {
		return false
	}
	manifest := artifact.Manifest()
	if manifest == nil {
		return false
	}
	for _, rootfs := range manifest.Rootfs {
		for _, layer := range rootfs.Layers {
			if layer == nil || layer.ID == "" {
				return false
			}
			if _, err := os.Stat(b.layerConfigPath(layer.ID)); err != nil {
				return false
			}
			if _, err := os.Stat(b.layerPath(layer.ID)); err != nil {
				return false
			}
		}
	}
	return true
}

// newLogger returns a log15.Logger which writes to stdout and a log file
func newLogger(tty bool, file string, verbose bool) log15.Logger {
	stdoutFormat := log15.LogfmtFormat()
	if tty {
		stdoutFormat = log15.TerminalFormat()
	}
	stdoutHandler := log15.StreamHandler(os.Stdout, stdoutFormat)
	if !verbose {
		stdoutHandler = log15.LvlFilterHandler(log15.LvlInfo, stdoutHandler)
	}
	log := log15.New()
	log.SetHandler(log15.MultiHandler(
		log15.Must.FileHandler(file, log15.LogfmtFormat()),
		stdoutHandler,
	))
	return log
}

func loadManifest() (*Manifest, error) {
	f, err := os.Open("builder/manifest.json")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	manifest := &Manifest{}
	return manifest, json.NewDecoder(f).Decode(manifest)
}

// Build builds a list of images, ensuring that each image is built after any
// dependent images have been built
func (b *Builder) Build(images []*Image) error {
	builds := make(map[string]*Build, len(images))
	for _, image := range images {
		builds[image.ID] = NewBuild(image)
	}

	addDependency := func(build *Build, dependsOn string) error {
		dep, ok := builds[dependsOn]
		if !ok {
			return fmt.Errorf("unknown image dependency: %s -> %s", build.Image.ID, dependsOn)
		}
		build.AddDependency(dep)
		dep.AddDependent(build)
		return nil
	}

	for _, build := range builds {
		image := build.Image

		// determine build dependencies
		// TODO: check for circular dependencies
		if image.Base != "" {
			addDependency(build, image.Base)
		}
		for _, l := range image.Layers {
			if len(l.ProtoBuild) > 0 && l.BuildWith == "" {
				l.BuildWith = "protoc"
			}
			// build Go binaries using the Go image
			if len(l.GoBuild) > 0 || len(l.CGoBuild) > 0 || len(l.GoBin) > 0 {
				if l.BuildWith == "" {
					l.BuildWith = "go"
				}
				l.Inputs = append(l.Inputs, "go.mod", "go.sum", "vendor/**")
			}
			if l.BuildWith != "" {
				addDependency(build, l.BuildWith)
			}
		}
	}

	// cap the number of images that build concurrently. Defaults to NumCPU
	// to preserve historical behavior on capable hosts (Vagrant, production);
	// can be lowered via FLYNN_BUILD_CONCURRENCY for memory-constrained
	// environments (e.g. GitHub Actions runners) where unbounded fan-out of
	// `go build` jobs exhausts host RAM and triggers ENOMEM in readdirent.
	concurrency := runtime.NumCPU()
	if s := os.Getenv("FLYNN_BUILD_CONCURRENCY"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			concurrency = n
		}
	}
	if concurrency < 1 {
		concurrency = 1
	}
	b.log.Info("build concurrency", "limit", concurrency)
	if p := goBuildParallelFlag(0); p != "" {
		b.log.Info("go build parallelism", "flag", strings.TrimSpace(p))
	}
	if d := imageBuildTimeout(); d > 0 {
		b.log.Info("image build timeout", "timeout", d.String())
	}
	sem := make(chan struct{}, concurrency)

	// build images until there are no pending builds left
	done := make(chan *Build, len(builds))
	failures := make(map[string]error)
	inFlight := make(map[string]time.Time)
	var inFlightMu sync.Mutex
	progress := time.NewTicker(60 * time.Second)
	defer progress.Stop()
	waitDone := func() *Build {
		for {
			select {
			case build := <-done:
				return build
			case <-progress.C:
				inFlightMu.Lock()
				ids := make([]string, 0, len(inFlight))
				for id, started := range inFlight {
					ids = append(ids, fmt.Sprintf("%s=%s", id, time.Since(started).Round(time.Second)))
				}
				inFlightMu.Unlock()
				sort.Strings(ids)
				b.log.Info("image builds still running", "in_flight", strings.Join(ids, ","), "remaining", len(builds))
			}
		}
	}
	for len(builds) > 0 {
		for _, build := range builds {
			// if the build has no more pending dependencies, build it
			if len(build.Dependencies) == 0 {
				build.Once.Do(func() {
					// if the build is aborted due to a dependency
					// failure, just send it to the done channel
					if build.Abort {
						b.log.Info(fmt.Sprintf("%s build abort", build.Image.ID))
						done <- build
						return
					}

					go func(build *Build) {
						sem <- struct{}{}
						defer func() { <-sem }()
						inFlightMu.Lock()
						inFlight[build.Image.ID] = time.Now()
						inFlightMu.Unlock()
						defer func() {
							inFlightMu.Lock()
							delete(inFlight, build.Image.ID)
							inFlightMu.Unlock()
						}()
						build.StartedAt = time.Now()
						b.log.Info(fmt.Sprintf("%s build start", build.Image.ID))
						build.Err = b.buildImageWithTimeout(build.Image)
						done <- build
					}(build)
				})
			}
		}

		// wait for a build to finish
		build := waitDone()
		b.bar.Increment()
		if build.Err == nil {
			b.log.Info(fmt.Sprintf("%s build done", build.Image.ID), "duration", time.Since(build.StartedAt))
		} else {
			b.log.Error(fmt.Sprintf("%s build error", build.Image.ID), "duration", time.Since(build.StartedAt), "err", build.Err)
		}

		// remove from the pending list
		delete(builds, build.Image.ID)

		// remove the build as a pending dependency from all
		// dependents
		for dependent := range build.Dependents {
			// if the build failed or was aborted, abort the
			// dependent builds
			if build.Err != nil || build.Abort {
				dependent.Abort = true
			}
			dependent.RemoveDependency(build)
		}

		if build.Err != nil {
			failures[build.Image.ID] = build.Err
		}
	}

	if len(failures) > 0 {
		b.log.Error("the following builds failed:")
		for id, err := range failures {
			b.log.Error("* "+id, "err", err)
		}
		return fmt.Errorf("%d builds failed", len(failures))
	}

	return nil
}

// BuildImage builds the image's layers and adds the resulting artifact to
// b.artifacts
func (b *Builder) BuildImage(image *Image) error {
	// A previous artifact whose layers are still on disk is not a reason to
	// skip. Layer IDs are hashes of the current inputs; GetCachedLayer
	// reuses a squashfs only when that hash still matches. Skipping here
	// shipped the previous image after test/apps or component sources changed.
	var layers []*ct.ImageLayer
	for _, l := range image.Layers {
		name := l.Name
		if name == "" {
			name = image.ID
		}

		env := make(map[string]string, len(image.Env)+len(l.Env))
		for k, v := range image.Env {
			env[k] = v
		}
		for k, v := range l.Env {
			env[k] = v
		}

		run := make([]string, len(l.Run))
		for i, cmd := range l.Run {
			run[i] = cmd
		}

		var inputs []string

		// add the script as an input and run with 'bash -e'
		if l.Script != "" {
			inputs = append(inputs, l.Script)
			run = append(run, "bash -e "+l.Script)
		}

		// add the explicit inputs, expanding globs
		for _, input := range l.Inputs {
			// Special handling for vendor directory
			if input == "vendor/**" {
				err := filepath.Walk("vendor", func(path string, info os.FileInfo, err error) error {
					if err != nil {
						return err
					}
					if !info.IsDir() {
						inputs = append(inputs, path)
					}
					return nil
				})
				if err != nil {
					return err
				}
				continue
			}
			paths, err := filepath.Glob(input)
			if err != nil {
				return err
			}
			inputs = append(inputs, paths...)
		}

		if len(l.GoBin) > 0 {
			// Pre-download all modules from go.mod to populate the cache before gobin runs.
			// This avoids Go 1.21+ module cache issues where zip files may not be fully
			// written before go install attempts to read them.
			// run = append(run, "GOPROXY=https://proxy.golang.org GO111MODULE=on go mod download all")
			for _, bin := range l.GoBin {
				run = append(run, "GOBIN=/bin GOBIN_CACHE=/tmp/gobin gobin -m "+bin)
			}
		}

		// if building protocols, add .proto inputs and build using
		// 'protoc' into /mnt/out/proto
		if len(l.ProtoBuild) > 0 {
			// add the build commands in a predictable order so
			// the generated layer ID is deterministic
			dirs := make([]string, 0, len(l.ProtoBuild))
			for _, dir := range l.ProtoBuild {
				dirs = append(dirs, dir)
			}
			sort.Strings(dirs)
			for _, dir := range dirs {
				paths, err := filepath.Glob(filepath.Join(dir, "*.proto"))
				if err != nil {
					return err
				}
				inputs = append(inputs, paths...)
				outDir := filepath.Join("/mnt/out/proto", dir)
				run = append(run,
					fmt.Sprintf("mkdir -p %s", outDir),
					// PATH: prefer /bin so we invoke protoc-gen-go(go install) before any other PATH binary.
					// protoc 3.11's well-known types still declare legacy go_package paths; map them to
					// google.golang.org/protobuf/types/known/* so -mod=vendor builds do not require genproto/ptypes.
					fmt.Sprintf("PATH=/bin:/usr/local/bin:/usr/bin protoc -I /usr/local/include -I %s --go_out=%s --go_opt=module=github.com/randy-girard/flynn/controller/api --go_opt=Mgoogle/protobuf/timestamp.proto=google.golang.org/protobuf/types/known/timestamppb --go_opt=Mgoogle/protobuf/duration.proto=google.golang.org/protobuf/types/known/durationpb --go_opt=Mgoogle/protobuf/empty.proto=google.golang.org/protobuf/types/known/emptypb --go_opt=Mgoogle/protobuf/field_mask.proto=google.golang.org/protobuf/types/known/fieldmaskpb --go-grpc_out=%s --go-grpc_opt=module=github.com/randy-girard/flynn/controller/api --go-grpc_opt=require_unimplemented_servers=false --go-grpc_opt=Mgoogle/protobuf/timestamp.proto=google.golang.org/protobuf/types/known/timestamppb --go-grpc_opt=Mgoogle/protobuf/duration.proto=google.golang.org/protobuf/types/known/durationpb --go-grpc_opt=Mgoogle/protobuf/empty.proto=google.golang.org/protobuf/types/known/emptypb --go-grpc_opt=Mgoogle/protobuf/field_mask.proto=google.golang.org/protobuf/types/known/fieldmaskpb %s",
						dir, outDir, outDir, strings.Join(paths, " ")),
					// go build compiles /mnt/src, not /mnt/out/proto. Flatten generated
					// stubs into the package so this layer cannot ship a binary built
					// from a stale or string-replaced protobuf rawDesc.
					fmt.Sprintf("find %s -name '*.go' -exec cp -f {} %s/ \\;", outDir, dir),
				)
			}
		}

		// if building Go binaries, load Go inputs for the configured
		// GOOS / GOARCH and build with 'go build' / 'cgo build'
		if len(l.GoBuild) > 0 || len(l.CGoBuild) > 0 {
			goInputs := b.GoInputsFor(GoPlatform{OS: env["GOOS"], Arch: env["GOARCH"]})

			// add the commands in a predictable order so the
			// generated layer ID is deterministic
			dirs := make([]string, 0, len(l.GoBuild))
			for dir := range l.GoBuild {
				dirs = append(dirs, dir)
			}
			sort.Strings(dirs)
			goParallel := goBuildParallelFlag(l.GoBuildP)
			for _, dir := range dirs {
				i, err := goInputs.Load(dir)
				if err != nil {
					return err
				}
				inputs = append(inputs, i...)
				// Create target directory in overlay upper dir first to prevent symlink following
				run = append(run, fmt.Sprintf("mkdir -p %q && go build %s-o %s %s", filepath.Dir(l.GoBuild[dir]), goParallel, l.GoBuild[dir], "./"+dir))
			}
			dirs = make([]string, 0, len(l.CGoBuild))
			for dir := range l.CGoBuild {
				dirs = append(dirs, dir)
			}
			sort.Strings(dirs)
			for _, dir := range dirs {
				i, err := goInputs.Load(dir)
				if err != nil {
					return err
				}
				inputs = append(inputs, i...)
				// Create target directory in overlay upper dir first to prevent symlink following
				run = append(run, fmt.Sprintf("mkdir -p %q && cgo build %s-o %s %s", filepath.Dir(l.CGoBuild[dir]), goParallel, l.CGoBuild[dir], "./"+dir))
			}
		}

		// copy the l.Copy inputs in a predictable order so the
		// generated layer ID is deterministic
		copyPaths := make([]string, 0, len(l.Copy))
		for path := range l.Copy {
			copyPaths = append(copyPaths, path)
		}
		sort.Strings(copyPaths)
		for _, path := range copyPaths {
			inputs = append(inputs, path)
			dst := l.Copy[path]
			run = append(run, fmt.Sprintf("mkdir -p %q && cp %q %q", filepath.Dir(dst), path, dst))
			if shouldChmodCopyDest(dst) {
				run = append(run, fmt.Sprintf("chmod +x %q", dst))
			}
		}

		// run the build job with either l.BuildWith or image.Base
		var artifact *ct.Artifact
		var err error
		if l.BuildWith != "" {
			artifact, err = b.Artifact(l.BuildWith)
		} else if image.Base != "" {
			artifact, err = b.Artifact(image.Base)
		}
		if err != nil {
			return err
		}

		// interpolate the environment variables
		for k, v := range env {
			tmpl, err := template.New("env").Parse(v)
			if err != nil {
				return fmt.Errorf("error parsing env template %q: %s", v, err)
			}
			var buf bytes.Buffer
			if err := tmpl.Execute(&buf, b.envTemplateData); err != nil {
				return fmt.Errorf("error parsing env template %q: %s", v, err)
			}
			env[k] = buf.String()
		}

		if layerUsesAPT(l) && len(run) > 0 {
			run = append([]string{flynnAptLayerPrelude}, run...)
			if _, want := aptArchiveCacheDir(b.log); want {
				run = wrapAptCommandsWithExclusiveLock(run)
			}
		}

		// generate the layer ID from the layer config, artifact and
		// list of inputs
		id, err := b.generateLayerID(name, run, env, artifact, inputs...)
		if err != nil {
			return err
		}

		start := time.Now()
		l, err := b.layerGroup.Do(id, func() (interface{}, error) {
			return b.BuildLayer(l, id, name, run, env, artifact, inputs)
		})
		if err != nil {
			return err
		}
		layer := l.(*ct.ImageLayer)
		b.log.Debug(fmt.Sprintf("%s layer done", name), "layer.id", id, "duration", time.Since(start))
		layers = append(layers, layer)
	}

	// generate an artifact based on image.Base and add to b.artifacts
	var baseLayers []*ct.ImageLayer
	if image.Base != "" {
		baseArtifact, err := b.Artifact(image.Base)
		if err != nil {
			return err
		}
		for _, rootfs := range baseArtifact.Manifest().Rootfs {
			baseLayers = append(baseLayers, rootfs.Layers...)
		}
	}
	manifest := ct.ImageManifest{
		Type: ct.ImageManifestTypeV1,
		Rootfs: []*ct.ImageRootfs{{
			Platform: ct.ImagePlatformFor(""),
			Layers:   append(baseLayers, layers...),
		}},
	}
	if image.Entrypoint != nil {
		manifest.Entrypoints = map[string]*ct.ImageEntrypoint{
			"_default": image.Entrypoint,
		}
	}
	imageURL := fmt.Sprintf("file:///var/lib/flynn/images/%s.json?name=%s", manifest.ID(), image.ID)
	artifact := &ct.Artifact{
		Type:             ct.ArtifactTypeFlynn,
		URI:              imageURL,
		RawManifest:      manifest.RawManifest(),
		Hashes:           manifest.Hashes(),
		Size:             int64(len(manifest.RawManifest())),
		LayerURLTemplate: layerURLTemplate,
		Meta: map[string]string{
			"manifest.id":        manifest.ID(),
			"flynn.component":    image.ID,
			"flynn.system-image": "true",
		},
	}
	b.artifactsMtx.Lock()
	b.artifacts[image.ID] = artifact
	b.artifactsMtx.Unlock()

	// write the artifact to build/image/ID.json
	path := filepath.Join("build", "image", image.ID+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(artifact)
}

var imageArtifactPattern = regexp.MustCompile(`\$image_artifact\[[^\]]+\]`)

// WriteManifests interpolates a set of manifests and writes them to the
// build/manifests directory
func (b *Builder) WriteManifests(manifests map[string]string) error {
	for src, name := range manifests {
		dst := filepath.Join("build", "manifests", name)
		b.log.Debug("writing manifest", "src", src, "dst", dst)

		manifest, err := ioutil.ReadFile(src)
		if err != nil {
			return err
		}
		var replaceErr error
		manifest = imageArtifactPattern.ReplaceAllFunc(manifest, func(raw []byte) []byte {
			name := string(raw[16 : len(raw)-1])
			artifact, ok := b.artifacts[name]
			if !ok {
				replaceErr = fmt.Errorf("unknown image %q", name)
				return nil
			}
			artifact.Meta = map[string]string{
				"flynn.component":    name,
				"flynn.system-image": "true",
			}
			data, err := json.Marshal(artifact)
			if err != nil {
				replaceErr = err
				return nil
			}
			return data
		})
		if replaceErr != nil {
			return replaceErr
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		if err := ioutil.WriteFile(dst, manifest, 0644); err != nil {
			return err
		}
	}
	return nil
}

// WriteImages merges built images into build/images.json (preserving any
// artifacts already on disk that were not rebuilt in this run).
func (b *Builder) WriteImages() error {
	existing, err := loadArtifacts(imagesJSONPath)
	if err != nil {
		return err
	}
	b.artifactsMtx.RLock()
	merged := mergeArtifacts(existing, b.artifacts)
	b.artifactsMtx.RUnlock()
	return writeArtifacts(imagesJSONPath, merged)
}

func (b *Builder) Artifact(name string) (*ct.Artifact, error) {
	b.artifactsMtx.RLock()
	defer b.artifactsMtx.RUnlock()
	artifact, ok := b.artifacts[name]
	if !ok {
		return nil, fmt.Errorf("missing %q artifact", name)
	}
	return artifact, nil
}

// GetCachedLayer gets a layer from the local /var/lib/flynn/layer-cache
// directory, returning a nil layer for a cache miss.
//
// Both the squashfs blob and the sidecar JSON must exist. Metadata-only cache
// hits used to skip rebuilds and then package_layers would omit the blob,
// so images.json shipped layer IDs that were not GitHub Release assets.
func (b *Builder) GetCachedLayer(name, id string) (*ct.ImageLayer, error) {
	squashfsPath, configPath := b.layerPath(id), b.layerConfigPath(id)
	layer, err := cachedLayerFromFiles(squashfsPath, configPath)
	if err != nil {
		return nil, err
	}
	if layer == nil {
		if _, jsonErr := os.Stat(configPath); jsonErr == nil {
			if b.log != nil {
				b.log.Info("layer cached without a matching squashfs; rebuilding", "name", name, "id", id)
			}
		}
		return nil, nil
	}
	// The cache now persists across builds (build.sh prep keeps it), so mark
	// last use: `flynn-builder prune` evicts by mtime.
	touchLayerFiles(squashfsPath, configPath)
	if b.log != nil {
		b.log.Info(fmt.Sprintf("%s layer reuse (cached)", name), "layer.id", id)
	}
	return layer, nil
}

// touchLayerFiles bumps mtime on a reused layer so age-based pruning treats
// the cache as LRU. Failures are ignored: a stale mtime only risks an early
// evict-and-rebuild, never a wrong image.
func touchLayerFiles(paths ...string) {
	now := time.Now()
	for _, p := range paths {
		_ = os.Chtimes(p, now, now)
	}
}

// cachedLayerFromFiles returns a decoded layer only when the squashfs blob and
// sidecar JSON are both present, the blob has the recorded length and, when
// the sidecar carries one, the recorded sha512_256 digest. A missing or
// mismatched blob is a cache miss so the layer is rebuilt instead of reused.
// Digest verification matters now that the cache outlives a single build.
func cachedLayerFromFiles(squashfsPath, configPath string) (*ct.ImageLayer, error) {
	st, err := os.Stat(squashfsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	f, err := os.Open(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	layer := &ct.ImageLayer{}
	if err := json.NewDecoder(f).Decode(layer); err != nil {
		return nil, err
	}
	if layer.Length > 0 && st.Size() != layer.Length {
		return nil, nil
	}
	if want := layer.Hashes["sha512_256"]; want != "" {
		got, err := fileSHA512_256(squashfsPath)
		if err != nil {
			return nil, err
		}
		if got != want {
			return nil, nil
		}
	}
	return layer, nil
}

func fileSHA512_256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha512.New512_256()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// BuildLayer either returns a cached layer or runs a job to build the layer
func (b *Builder) BuildLayer(l *Layer, id, name string, run []string, env map[string]string, artifact *ct.Artifact, inputs []string) (*ct.ImageLayer, error) {
	// try and get the cached layer first
	layer, err := b.GetCachedLayer(name, id)
	if err != nil {
		return nil, err
	} else if layer != nil {
		return layer, nil
	}
	if b.buildLayerHook != nil {
		return b.buildLayerHook(id)
	}

	// create a shared directory containing the inputs so we can ensure the
	// job only accesses declared inputs (thus enforcing the correctness of
	// the generated layer ID)
	dir, err := ioutil.TempDir("", "flynn-build-mnt")
	if err != nil {
		return nil, err
	}
	keepDir := os.Getenv("FLYNN_BUILDER_KEEP_TEMP") != ""
	// keepOnFail is set to true on failure so the temp dir survives for inspection.
	keepOnFail := false
	if !keepDir {
		defer func() {
			if keepOnFail {
				b.log.Info("flynn-builder: preserving build temp dir after failure", "layer", name, "dir", dir)
				return
			}
			os.RemoveAll(dir)
		}()
	} else {
		b.log.Info("flynn-builder: preserving build temp dir", "layer", name, "dir", dir)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		return nil, err
	}
	for _, subdir := range []string{"bin", "out", "src"} {
		if err := os.MkdirAll(filepath.Join(dir, subdir), 0755); err != nil {
			return nil, err
		}
	}
	copyFile := func(srcPath, dstPath string) error {
		src, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		defer src.Close()
		stat, err := src.Stat()
		if err != nil {
			return err
		}
		path := filepath.Join(dir, dstPath)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, stat.Mode())
		if err != nil {
			return err
		}
		defer dst.Close()
		_, err = io.Copy(dst, src)
		return err
	}
	for _, input := range inputs {
		if err := copyFile(input, filepath.Join("src", input)); err != nil {
			b.log.Error("error copying input", "input", input, "err", err)
			return nil, err
		}
	}

	// Write a sidecar listing of every input copied so the failed build can be
	// diagnosed when the temp dir is preserved on error.
	if f, ferr := os.Create(filepath.Join(dir, ".flynn-builder-inputs.txt")); ferr == nil {
		for _, in := range inputs {
			fmt.Fprintln(f, in)
		}
		f.Close()
	}

	// copy the flynn-builder binary into the shared directory so we can
	// run it inside the job
	if err := copyFile(os.Args[0], "bin/flynn-builder"); err != nil {
		b.log.Error("error copying flynn-builder binary", "err", err)
		return nil, err
	}

	if err := installShim(b.log, dir, "flynn-curl", "builder/img/flynn-curl.sh", "bin/curl", copyFile); err != nil {
		return nil, err
	}
	if err := installShim(b.log, dir, "flynn-git", "builder/img/flynn-git.sh", "bin/git", copyFile); err != nil {
		return nil, err
	}
	if err := installShim(b.log, dir, "flynn-apt-get", "builder/img/flynn-apt-get.sh", "bin/apt-get", copyFile); err != nil {
		return nil, err
	}

	if env == nil {
		env = make(map[string]string)
	}

	job := &host.Job{
		Config: host.ContainerConfig{
			Env:        env,
			DisableLog: true,
		},
		Resources: resource.Defaults(),
		Metadata: map[string]string{
			"flynn-system-app":          "true",
			"flynn-controller.app_name": "builder",
			"flynn-controller.type":     name,
		},
	}
	cacheOK := b.appendBuildCacheMounts(job)
	prependMntBinToPath(job.Config.Env)
	if cacheOK {
		job.Config.Env["FLYNN_HTTP_CACHE_ROOT"] = flynnHTTPDownloadMountPoint
		job.Config.Env["FLYNN_GIT_CACHE_ROOT"] = flynnGitCacheMountPoint
	}
	// Shared GOCACHE so a changed package recompiles only itself and its
	// dependents. id was generated from env before this point, so GOCACHE
	// (like FLYNN_VERSION below) does not affect layer identity.
	b.appendGoBuildCacheMount(job, l)
	cmd := exec.Cmd{Job: job}

	// run bash inside the job, passing the commands via stdin
	job.Config.Args = []string{"/mnt/bin/flynn-builder", "run", "bash", "-exs"}
	job.Config.Stdin = true
	cmd.Stdin = strings.NewReader(strings.Join(run, "\n"))

	// set FLYNN_VERSION which will be assigned to the pkg/version.version
	// constant using ldflags when building Go binaries.
	//
	// This is not treated as an input because we only want to build a new
	// binary with the given version if the build inputs have changed.
	job.Config.Env["FLYNN_VERSION"] = b.version

	// run the job in the host network to avoid a kernel bug which causes
	// subsequent jobs to block waiting on the lo network device to become
	// free (see https://github.com/docker/docker/issues/5618).
	//
	// NOTE: this leads to an impure build, jobs sometimes use the state of
	//   the network to change the installation procedure (e.g. PostgreSQL
	//   changes the default port to 5433 if something is already listening
	//   on port 5432 at install time)
	job.Config.HostNetwork = true

	linuxCapabilities := append(host.DefaultCapabilities, l.LinuxCapabilities...)
	job.Config.LinuxCapabilities = &linuxCapabilities

	if l.Limits == nil {
		l.Limits = make(map[string]string)
	}
	if l.Limits["temp_disk"] == "" {
		l.Limits["temp_disk"] = "1G"
	}
	for typ, v := range l.Limits {
		limit, err := resource.ParseLimit(resource.Type(typ), v)
		if err != nil {
			return nil, fmt.Errorf("error parsing limit %q = %q: %s", typ, v, err)
		}
		job.Resources.SetLimit(resource.Type(typ), limit)
	}

	// Bind-mount the host temp dir at /mnt so mksquashfs writes layer.squashfs
	// on local disk. 9p (used previously) stalls for hours on large host-image
	// diffs because squashfs does many small writes through netfs.
	// Logs still go to build/log on the Vagrant share.
	job.Config.Mounts = append(job.Config.Mounts, host.Mount{
		Target:    dir,
		Location:  "/mnt",
		Writeable: true,
	})
	job.Config.WorkingDir = "/mnt/src"

	if artifact == nil {
		// use the base layer if there is no artifact to build with
		job.Mountspecs = []*host.Mountspec{b.baseLayer}
	} else {
		utils.SetupMountspecs(job, []*ct.Artifact{artifact})
	}

	// copy output to log file + prefix stdout / stderr with the layer name
	logPath := filepath.Join("build/log", name+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0755); err != nil {
		return nil, err
	}
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	logR, logW := io.Pipe()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	go io.Copy(logW, stdout)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	go io.Copy(logW, stderr)
	go func() {
		defer logFile.Close()
		s := bufio.NewScanner(logR)
		for s.Scan() {
			fmt.Fprintf(os.Stderr, "%s: %s: %s\n", time.Now().Format("15:04:05.999"), name, s.Text())
			fmt.Fprintln(logFile, s.Text())
		}
	}()

	// run the job
	b.log.Info("building layer", "layer.name", name, "layer.id", id)
	if err := cmd.Run(); err != nil {
		keepOnFail = true
		b.log.Error("error running the build job", "name", name, "err", err, "temp_dir", dir)
		return nil, err
	}

	// extract any generated protocol files back into the source directory
	// so they can be committed into git
	protoDir := filepath.Join(dir, "out", "proto")
	if _, err := os.Stat(protoDir); err == nil {
		if err := filepath.Walk(protoDir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			src, err := os.Open(path)
			if err != nil {
				return err
			}
			defer src.Close()
			dstPath, err := filepath.Rel(protoDir, path)
			if err != nil {
				return err
			}
			dstPath = normalizeGeneratedProtoRel(dstPath)
			if err := os.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
				return err
			}
			dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode())
			if err != nil {
				return err
			}
			defer dst.Close()
			_, err = io.CopyN(dst, src, info.Size())
			return err
		}); err != nil {
			return nil, fmt.Errorf("error extracting generated protocol files: %s", err)
		}
	}

	// copy the layer to the cache
	f, err := os.Open(filepath.Join(dir, "out", "layer.squashfs"))
	if err != nil {
		return nil, fmt.Errorf("error opening SquashFS layer: %s", err)
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("error opening SquashFS layer: %s", err)
	}
	return b.storeLayer(id, f, stat.Size())
}

// storeLayer copies a built squashfs into the layer cache. The blob gets its
// name last: flynn-host removes a squashfs without a sidecar from the cache
// every 15 minutes (host/cleanup), also one that is being written.
func (b *Builder) storeLayer(id string, src io.Reader, length int64) (*ct.ImageLayer, error) {
	h := sha512.New512_256()
	dst, err := os.CreateTemp(b.layerCache(), id+partialLayerInfix+"*")
	if err != nil {
		return nil, fmt.Errorf("error writing to layer cache: %s", err)
	}
	defer os.Remove(dst.Name())
	defer dst.Close()
	if _, err := io.Copy(dst, io.TeeReader(src, h)); err != nil {
		return nil, fmt.Errorf("error writing to layer cache: %s", err)
	}
	if err := dst.Chmod(0644); err != nil {
		return nil, fmt.Errorf("error writing to layer cache: %s", err)
	}
	if err := dst.Close(); err != nil {
		return nil, fmt.Errorf("error writing to layer cache: %s", err)
	}
	layer := &ct.ImageLayer{
		ID:     id,
		Type:   ct.ImageLayerTypeSquashfs,
		Length: length,
		Hashes: map[string]string{
			"sha512_256": hex.EncodeToString(h.Sum(nil)),
		},
	}
	data, err := json.Marshal(layer)
	if err != nil {
		return nil, fmt.Errorf("error encoding layer config: %s", err)
	}
	if err := ioutil.WriteFile(b.layerConfigPath(id), data, 0644); err != nil {
		return nil, fmt.Errorf("error writing to layer cache: %s", err)
	}
	if err := os.Rename(dst.Name(), b.layerPath(id)); err != nil {
		return nil, fmt.Errorf("error writing to layer cache: %s", err)
	}
	return layer, nil
}

func (b *Builder) GoInputsFor(platform GoPlatform) *GoInputs {
	b.goInputsMtx.Lock()
	defer b.goInputsMtx.Unlock()
	if g, ok := b.goInputs[platform]; ok {
		return g
	}
	g := NewGoInputs(platform)
	b.goInputs[platform] = g
	return g
}

const (
	defaultLayerCacheDir = "/var/lib/flynn/layer-cache"

	// partialLayerInfix follows the layer ID in the name of a blob that is
	// still being copied to the cache.
	partialLayerInfix = ".partial-"
	layerURLTemplate  = "file://" + defaultLayerCacheDir + "/{id}.squashfs"
)

// layerCache returns the layer cache directory (b.layerCacheDir when set,
// which tests use; otherwise the fixed location build.sh and script/release
// share).
func (b *Builder) layerCache() string {
	if b.layerCacheDir != "" {
		return b.layerCacheDir
	}
	return defaultLayerCacheDir
}

func (b *Builder) layerPath(id string) string {
	return filepath.Join(b.layerCache(), id+".squashfs")
}

func (b *Builder) layerConfigPath(id string) string {
	return filepath.Join(b.layerCache(), id+".json")
}

type fileInput struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	SHA  string `json:"sha"`
}

// generateLayerID generates a layer ID from a set of all inputs required to
// build the layer, which prevents rebuilding a layer if the inputs haven't
// changed.
//
// It does this by constructing a canonicalised JSON object representing the
// inputs and computing the SHA512/256 sum of the resulting bytes.
//
// TODO: consider storing a map of filenames to hashes and cache based
//
//	on the last modified time to avoid unnecessary work.
func (b *Builder) generateLayerID(name string, run []string, env map[string]string, artifact *ct.Artifact, inputs ...string) (id string, err error) {
	start := time.Now()
	defer func() {
		b.log.Debug("generated layer ID", "name", name, "id", id, "duration", time.Since(start))
	}()

	var layer = struct {
		Name        string            `json:"name"`
		Run         []string          `json:"run,omitempty"`
		Env         map[string]string `json:"env,omitempty"`
		RawManifest json.RawMessage   `json:"manifest,omitempty"`
		Files       []*fileInput      `json:"files,omitempty"`
	}{
		Name:  name,
		Run:   run,
		Env:   env,
		Files: make([]*fileInput, 0, len(inputs)),
	}
	if artifact != nil {
		layer.RawManifest = artifact.RawManifest
	}
	addFile := func(path string) error {
		b.fileCacheMtx.Lock()
		cached, ok := b.fileCache[path]
		b.fileCacheMtx.Unlock()
		if ok {
			layer.Files = append(layer.Files, cached)
			return nil
		}

		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		stat, err := f.Stat()
		if err != nil {
			return err
		}
		h := sha512.New512_256()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		fi := &fileInput{
			Path: path,
			Size: stat.Size(),
			SHA:  hex.EncodeToString(h.Sum(nil)),
		}
		b.fileCacheMtx.Lock()
		b.fileCache[path] = fi
		b.fileCacheMtx.Unlock()
		layer.Files = append(layer.Files, fi)
		return nil
	}
	for _, input := range inputs {
		if err := addFile(input); err != nil {
			return "", err
		}
	}
	data, err := cjson.Marshal(layer)
	if err != nil {
		return "", err
	}
	sum := sha512.Sum512_256(data)
	return hex.EncodeToString(sum[:]), nil
}

// NewProgressBar creates a progress bar which is pinned to the bottom of the
// terminal screen
func NewProgressBar(count int, tty bool) (*pb.ProgressBar, error) {
	bar := pb.New(count)

	if !tty {
		bar.Output = os.Stderr
		return bar, nil
	}

	// replace os.Stdout / os.Stderr with a pipe and copy output to a
	// channel so that the progress bar can be wiped before printing output
	type stdOutput struct {
		Out  io.Writer
		Text string
	}
	output := make(chan *stdOutput)
	wrap := func(out io.Writer) (*os.File, error) {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		go func() {
			s := bufio.NewScanner(r)
			for s.Scan() {
				output <- &stdOutput{out, s.Text()}
			}
		}()
		return w, nil
	}
	stdout := os.Stdout
	var err error
	os.Stdout, err = wrap(stdout)
	if err != nil {
		return nil, err
	}
	stderr := os.Stderr
	os.Stderr, err = wrap(stderr)
	if err != nil {
		return nil, err
	}

	progress := make(chan string)
	bar.Callback = func(out string) { progress <- out }
	go func() {
		var barText string
		for {
			select {
			case out := <-output:
				// if we have printed the bar, replace it with
				// spaces then write the output on the same line
				if len(barText) > 0 {
					spaces := make([]byte, len(barText))
					for i := 0; i < len(barText); i++ {
						spaces[i] = ' '
					}
					fmt.Fprint(stderr, "\r", string(spaces), "\r")
				}
				fmt.Fprintln(out.Out, out.Text)

				// re-print the bar on the next line
				if len(barText) > 0 {
					fmt.Fprint(stderr, "\r"+barText)
				}
			case out := <-progress:
				// print the bar over the previous bar
				barText = out
				fmt.Fprint(stderr, "\r"+out)
			}
		}
	}()

	return bar, nil
}

type GoPlatform struct {
	OS   string
	Arch string
}

// GoInputs determines all the Go files which are required to build a Go
// program contained in a directory.
//
// It skips stdlib files as they are contained within the Go image so do not
// need to be treated as file inputs.
type GoInputs struct {
	ctx    build.Context
	srcDir string
	inputs map[string][]string
	mtx    sync.RWMutex
	loader singleflight.Group
}

func NewGoInputs(platform GoPlatform) *GoInputs {
	srcDir, _ := os.Getwd()
	ctx := build.Default
	ctx.CgoEnabled = true
	if platform.OS != "" {
		ctx.GOOS = platform.OS
	}
	if platform.Arch != "" {
		ctx.GOARCH = platform.Arch
	}
	return &GoInputs{
		ctx:    ctx,
		srcDir: srcDir,
		inputs: make(map[string][]string),
	}
}

func packageBuildFiles(p *build.Package) ([]string, error) {
	files := append([]string{}, p.GoFiles...)
	files = append(files, p.CgoFiles...)
	files = append(files, p.CFiles...)
	files = append(files, p.HFiles...)
	files = append(files, p.SFiles...)
	files = append(files, p.IgnoredGoFiles...)
	embeds, err := embedFilesForPackage(p.Dir, p.EmbedPatterns)
	if err != nil {
		return nil, err
	}
	files = append(files, embeds...)
	return files, nil
}

// embedFilesForPackage expands //go:embed patterns relative to the package
// directory. go/build used to expose EmbedFiles; Go 1.27 only keeps patterns.
func embedFilesForPackage(pkgDir string, patterns []string) ([]string, error) {
	seen := map[string]struct{}{}
	var files []string
	add := func(path string) error {
		rel, err := filepath.Rel(pkgDir, path)
		if err != nil {
			return err
		}
		if _, ok := seen[rel]; ok {
			return nil
		}
		seen[rel] = struct{}{}
		files = append(files, rel)
		return nil
	}
	for _, pat := range patterns {
		pat = strings.TrimPrefix(pat, "all:")
		matches, err := filepath.Glob(filepath.Join(pkgDir, pat))
		if err != nil {
			return nil, err
		}
		for _, m := range matches {
			fi, err := os.Lstat(m)
			if err != nil {
				return nil, err
			}
			if !fi.IsDir() {
				if err := add(m); err != nil {
					return nil, err
				}
				continue
			}
			err = filepath.Walk(m, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}
				if info.IsDir() {
					return nil
				}
				return add(path)
			})
			if err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

func (g *GoInputs) Load(dir string) ([]string, error) {
	p, err := g.ctx.ImportDir(dir, 0)
	if err != nil {
		return nil, err
	}
	dedupe := make(map[string]struct{})
	pkgFiles, err := packageBuildFiles(p)
	if err != nil {
		return nil, err
	}
	inputs := make([]string, len(pkgFiles))
	for i, file := range pkgFiles {
		inputs[i] = filepath.Join(dir, file)
	}
	for _, pkg := range p.Imports {
		imports, err := g.load(pkg)
		if err != nil {
			return nil, err
		}
		for _, f := range imports {
			if _, ok := dedupe[f]; ok {
				continue
			}
			inputs = append(inputs, f)
			dedupe[f] = struct{}{}
		}
	}
	return inputs, nil
}

func (g *GoInputs) load(pkg string) ([]string, error) {
	g.mtx.RLock()
	cached, ok := g.inputs[pkg]
	g.mtx.RUnlock()
	if ok {
		return cached, nil
	}

	inputs, err := g.loader.Do(pkg, func() (interface{}, error) {
		if pkg == "C" {
			return []string{}, nil
		}

		// load the package
		p, err := g.ctx.Import(pkg, g.srcDir, 0)
		if err != nil {
			return nil, err
		}

		// skip standard lib packages (they exist in the Go image)
		if p.Goroot {
			g.mtx.Lock()
			g.inputs[pkg] = []string{}
			g.mtx.Unlock()
			return []string{}, nil
		}

		files, err := packageBuildFiles(p)
		if err != nil {
			return nil, err
		}

		inputs := make([]string, len(files))
		for i, file := range files {
			path, _ := filepath.Rel(g.srcDir, filepath.Join(p.Dir, file))
			inputs[i] = path
		}

		// recursively add imported packages. Each package is listed once,
		// in first-seen order: without the dedupe a diamond-shaped import
		// graph multiplies every shared dependency's list (tens of
		// millions of entries for discoverd/server), which OOMs the builder.
		seen := make(map[string]struct{}, len(inputs))
		for _, in := range inputs {
			seen[in] = struct{}{}
		}
		for _, pkg := range p.Imports {
			imports, err := g.load(pkg)
			if err != nil {
				return nil, err
			}
			for _, f := range imports {
				if _, ok := seen[f]; ok {
					continue
				}
				seen[f] = struct{}{}
				inputs = append(inputs, f)
			}
		}

		return inputs, nil
	})
	if err != nil {
		return nil, err
	}

	g.mtx.Lock()
	g.inputs[pkg] = inputs.([]string)
	g.mtx.Unlock()
	return inputs.([]string), nil
}

// normalizeGeneratedProtoRel maps nested protoc-gen-go output (paths derived from
// option go_package) back to the tree Flynn expects next to each .proto file.
// See controller/api: outputs land under .../controller/api/github.com/flynn/.../api/
func normalizeGeneratedProtoRel(rel string) string {
	nested := filepath.Join("controller", "api", "github.com", "randy-girard", "flynn", "controller", "api")
	if rel == nested {
		return rel
	}
	sep := string(filepath.Separator)
	if strings.HasPrefix(rel, nested+sep) {
		return filepath.Join("controller", "api", filepath.Base(rel))
	}
	return rel
}
