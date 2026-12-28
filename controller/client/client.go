// Package controller provides a client for each version of the controller API.
package controller

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	v1controller "github.com/randy-girard/flynn/controller/client/v1"
	ct "github.com/randy-girard/flynn/controller/types"
	logagg "github.com/randy-girard/flynn/logaggregator/types"
	"github.com/randy-girard/flynn/pkg/dbruntime"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/pinned"
	"github.com/randy-girard/flynn/pkg/status"
	"github.com/randy-girard/flynn/pkg/stream"
	router "github.com/randy-girard/flynn/router/types"
)

type Client interface {
	SetKey(newKey string)
	GetCACert() ([]byte, error)
	StreamFormations(since *time.Time, output chan<- *ct.ExpandedFormation) (stream.Stream, error)
	PutDomain(dm *ct.DomainMigration) error
	CreateArtifact(artifact *ct.Artifact) error
	CreateRelease(appID string, release *ct.Release) error
	CreateApp(app *ct.App) error
	UpdateApp(app *ct.App) error
	UpdateAppMeta(app *ct.App) error
	AcquireBuildLock(appID string, lock *ct.BuildLock) (*ct.BuildLock, error)
	ReleaseBuildLock(appID, holder string) error
	AcquireKeyedBuildLock(key string, lock *ct.BuildLock) (*ct.BuildLock, error)
	ReleaseKeyedBuildLock(key, holder string) error
	DeleteApp(appID string) (*ct.AppDeletion, error)
	CreateProvider(provider *ct.Provider) error
	UpdateProvider(provider *ct.Provider) error
	DeleteProvider(providerID string) error
	GetProvider(providerID string) (*ct.Provider, error)
	ProvisionResource(req *ct.ResourceReq) (*ct.Resource, error)
	GetResource(providerID, resourceID string) (*ct.Resource, error)
	ResourceListAll() ([]*ct.Resource, error)
	ResourceList(providerID string) ([]*ct.Resource, error)
	AddResourceApp(providerID, resourceID, appID string) (*ct.Resource, error)
	DeleteResourceApp(providerID, resourceID, appID string) (*ct.Resource, error)
	AppResourceList(appID string) ([]*ct.Resource, error)
	ListPluginAddons(appID string) ([]*ct.PluginAddon, error)
	PutPluginAddon(appID, addonType string) (*ct.PluginAddon, error)
	DeletePluginAddon(appID, addonType string) error
	PutResource(resource *ct.Resource) error
	DeleteResource(providerID, resourceID string) (*ct.Resource, error)
	PutFormation(formation *ct.Formation) error
	PutScaleRequest(req *ct.ScaleRequest) error
	PutJob(job *ct.Job) error
	DeleteJob(appID, jobID string) error
	SetAppRelease(appID, releaseID string) error
	GetAppRelease(appID string) (*ct.Release, error)
	RouteList() ([]*router.Route, error)
	AppRouteList(appID string) ([]*router.Route, error)
	GetRoute(appID string, routeID string) (*router.Route, error)
	CreateRoute(appID string, route *router.Route) error
	UpdateRoute(appID string, routeID string, route *router.Route) error
	DeleteRoute(appID string, routeID string) error
	GetFormation(appID, releaseID string) (*ct.Formation, error)
	GetExpandedFormation(appID, releaseID string) (*ct.ExpandedFormation, error)
	FormationList(appID string) ([]*ct.Formation, error)
	FormationListActive() ([]*ct.ExpandedFormation, error)
	DeleteFormation(appID, releaseID string) error
	GetRelease(releaseID string) (*ct.Release, error)
	GetArtifact(artifactID string) (*ct.Artifact, error)
	GetApp(appID string) (*ct.App, error)
	GetAppLog(appID string, options *logagg.LogOpts) (io.ReadCloser, error)
	// PutReleaseOutput stores the git-push transcript for a release. The body
	// is plain text. The controller keeps a gzipped copy any node can read.
	PutReleaseOutput(appID, releaseID string, body []byte) error
	StreamAppLog(appID string, options *logagg.LogOpts, output chan<- *ct.SSELogChunk) (stream.Stream, error)
	GetDeployment(deploymentID string) (*ct.Deployment, error)
	CreateDeployment(appID, releaseID string) (*ct.Deployment, error)
	DeploymentList(appID string) ([]*ct.Deployment, error)
	StreamDeployment(d *ct.Deployment, output chan *ct.DeploymentEvent) (stream.Stream, error)
	DeployAppRelease(appID, releaseID string, stopWait <-chan struct{}) error
	ScaleAppRelease(appID, releaseID string, opts ct.ScaleOptions) error
	StreamJobEvents(appID string, output chan *ct.Job) (stream.Stream, error)
	WatchJobEvents(appID, releaseID string) (ct.JobWatcher, error)
	StreamEvents(opts ct.StreamEventsOptions, output chan *ct.Event) (stream.Stream, error)
	ListEvents(opts ct.ListEventsOptions) ([]*ct.Event, error)
	GetEvent(id int64) (*ct.Event, error)
	CreateSchedulerEvent(appID string, ev *ct.SchedulerEvent) error
	ExpectedScalingEvents(actual, expected map[string]int, releaseProcesses map[string]ct.ProcessType, clusterSize int) ct.JobEvents
	RunJobAttached(appID string, job *ct.NewJob) (httpclient.ReadWriteCloser, error)
	RunJobDetached(appID string, req *ct.NewJob) (*ct.Job, error)
	CreateBuild(appID string, req *ct.BuildRequest) (*ct.Job, error)
	GetBuildSpec(appID, jobID string) (*ct.BuildSpec, error)
	MintBuildToken(appID, jobID string) (string, error)
	ListPendingBuilds() ([]*ct.Job, error)
	GetJob(appID, jobID string) (*ct.Job, error)
	JobList(appID string) ([]*ct.Job, error)
	JobListActive() ([]*ct.Job, error)
	AppList() ([]*ct.App, error)
	AppListVisible() ([]*ct.App, error)
	ArtifactList() ([]*ct.Artifact, error)
	ReleaseList() ([]*ct.Release, error)
	AppReleaseList(appID string) ([]*ct.Release, error)
	ProviderList() ([]*ct.Provider, error)
	VolumeList() ([]*ct.Volume, error)
	AppVolumeList(appID string) ([]*ct.Volume, error)
	GetVolume(appID, volID string) (*ct.Volume, error)
	PutVolume(vol *ct.Volume) error
	DecommissionVolume(appID string, vol *ct.Volume) error
	StreamVolumes(since *time.Time, output chan *ct.Volume) (stream.Stream, error)
	Backup() (io.ReadCloser, error)
	GetBackupMeta() (*ct.ClusterBackup, error)
	GetSecrets() (*ct.SecretsStatus, error)
	CountSecrets() (*ct.SecretsStatus, error)
	EnableSecrets(masterKeyID string) (*ct.SecretsStatus, error)
	DisableSecrets() (*ct.SecretsStatus, error)
	RotateSecrets(masterKeyID string, data bool) (*ct.SecretsStatus, error)
	SecretsKeySaved(masterKeyID string) (*ct.SecretsStatus, error)
	SecretsBackupKey() (*ct.SecretsBackupKey, error)
	DeleteRelease(appID, releaseID string) (*ct.ReleaseDeletion, error)
	ScheduleAppGarbageCollection(appID string) error
	Status() (*status.Status, error)
	CreateSink(sink *ct.Sink) error
	GetSink(sinkID string) (*ct.Sink, error)
	DeleteSink(sinkID string) (*ct.Sink, error)
	ListSinks() ([]*ct.Sink, error)
	StreamSinks(since *time.Time, output chan *ct.Sink) (stream.Stream, error)
	AppSinkList(appID string) ([]*ct.Sink, error)
	CreateAppSink(appID string, sink *ct.Sink) error
	DeleteAppSink(appID, sinkID string) (*ct.Sink, error)
	ListManagedCertificates() ([]*ct.ManagedCertificate, error)
	ListExpiringManagedCertificates(before time.Time) ([]*ct.ManagedCertificate, error)
	ListFailedManagedCertificates() ([]*ct.ManagedCertificate, error)
	ListPendingManagedCertificates() ([]*ct.ManagedCertificate, error)
	GetManagedCertificate(certID string) (*ct.ManagedCertificate, error)
	UpdateManagedCertificate(cert *ct.ManagedCertificate) error
	StreamManagedCertificates(since *time.Time, output chan *ct.ManagedCertificate) (stream.Stream, error)
	GetACMEConfig() (*ct.ACMEConfig, error)
	GetACMEConfigInternal() (*ct.ACMEConfig, error)
	UpdateACMEConfig(config *ct.ACMEConfig) error
	ListDBRuntimes() (*dbruntime.Catalog, error)
	GetPluginCatalog(out interface{}) error
	CreateDBRuntime(runtime *dbruntime.Runtime) error
	ReplaceDBRuntimes(catalog *dbruntime.Catalog) error
	UpdateDBRuntime(engine, name string, runtime *dbruntime.Runtime) error
	DeleteDBRuntime(engine, name string) error
	UpdateDBRuntimeSettings(allowCustomSizes bool) (*dbruntime.Catalog, error)
	ListRuntimeProfiles() ([]*ct.RuntimeProfile, error)
	HostList() ([]*ct.HostInfo, error)
	GetRuntimeProfile(id string) (*ct.RuntimeProfile, error)
	CreateRuntimeProfile(profile *ct.RuntimeProfile) error
	UpdateRuntimeProfile(profile *ct.RuntimeProfile) error
	DeleteRuntimeProfile(id string) error
	GetRuntimeSettings() (*ct.RuntimeSettings, error)
	UpdateRuntimeSettings(settings *ct.RuntimeSettings) error
	GetAppDomain() (*ct.AppDomain, error)
	SetAppDomain(domain string) error
	GetClusterPolicy() (*ct.ClusterPolicy, error)
	ListClusterAudit(after int64, limit int) ([]*ct.AuditEntry, error)
	GetGitHubApp() (*ct.GitHubAppConfig, error)
	UpdateGitHubApp(config *ct.GitHubAppConfig) error
	SetGitHubInstallationOwner(installationID int64, owner string) error
	ListGitHubInstallations() ([]*ct.GitHubInstallation, error)
	ListGitHubInstallationRepos(installationID int64) ([]*ct.GitHubRepo, error)
	GetAppGitHub(appID string) (*ct.GitHubRepoConnection, error)
	PutAppGitHub(appID string, conn *ct.GitHubRepoConnection) error
	DeleteAppGitHub(appID string) error
	DeployAppGitHub(appID string, req *ct.GitHubDeployRequest) (*ct.GitHubDeploy, error)
}

type Config struct {
	Pin    []byte
	Domain string
}

var ErrNotFound = ct.ErrNotFound

// newClient creates a generic Client object, additional attributes must
// be set by the caller
func newClient(key string, url string, http *http.Client) *v1controller.Client {
	c := &v1controller.Client{
		Client: &httpclient.Client{
			ErrNotFound: ErrNotFound,
			Key:         key,
			URL:         url,
			HTTP:        http,
			HostAuthKey: os.Getenv("FLYNN_HOST_AUTH_KEY"),
		},
	}
	return c
}

// MarkUnreadable is for a client that keeps what it has of a row whose secret cannot be
// decrypted: see ct.UnreadableHeader. A client that cannot ask for it, as in a test, stays as it is.
func MarkUnreadable(c interface{}) {
	if c, ok := c.(interface{ MarkUnreadable() }); ok {
		c.MarkUnreadable()
	}
}

// NewClient creates a new Client pointing at uri and using key for
// authentication.
func NewClient(uri, key string) (Client, error) {
	return NewClientWithHTTP(uri, key, httphelper.RetryClient)
}

func NewClientWithHTTP(uri, key string, httpClient *http.Client) (Client, error) {
	if uri == "" {
		uri = "http://controller.discoverd"
	}
	u, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	return newClient(key, u.String(), httpClient), nil
}

// NewClientWithToken creates a new Client that authenticates with a signed
// AccessToken JWT (Authorization: Bearer) rather than the cluster-wide
// controller key. It is used by build jobs, which receive a short-lived,
// app-scoped token instead of the god-key.
func NewClientWithToken(uri, token string) (Client, error) {
	if uri == "" {
		uri = "http://controller.discoverd"
	}
	u, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	c := newClient("", u.String(), httphelper.RetryClient)
	c.Token = token
	return c, nil
}

// NewClientWithConfig acts like NewClient, but supports custom configuration.
func NewClientWithConfig(uri, key string, config Config) (Client, error) {
	if config.Pin == nil {
		return NewClient(uri, key)
	}
	d := &pinned.Config{Pin: config.Pin}
	if config.Domain != "" {
		d.Config = &tls.Config{ServerName: config.Domain}
	}
	httpClient := &http.Client{Transport: &http.Transport{DialTLS: d.Dial}}
	c := newClient(key, uri, httpClient)
	c.Host = config.Domain
	c.HijackDial = d.Dial
	return c, nil
}
