package release_cleanup

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/flynn/que-go"
	"github.com/inconshreveable/log15"
	"github.com/jackc/pgx"
	"github.com/randy-girard/flynn/controller/data"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/postgres"
	"github.com/randy-girard/flynn/pkg/random"
	"github.com/randy-girard/flynn/pkg/testutils/postgres"
	tarreceive "github.com/randy-girard/flynn/tarreceive/utils"
)

// layerStore is a blobstore that holds objects by URL with their age. As the
// real one does, it refuses to delete a layer when its squashfs or its config
// is younger than the age that the request asks for.
type layerStore map[string]time.Duration

func (s layerStore) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	uri := req.URL.String()
	stem := strings.TrimSuffix(strings.TrimSuffix(uri, ".squashfs"), ".json")
	if min := req.Header.Get("Blobstore-Min-Age"); min != "" {
		d, err := time.ParseDuration(min)
		if err != nil || !strings.Contains(uri, "/layers/") {
			rec.WriteHeader(http.StatusBadRequest)
			return rec.Result(), nil
		}
		for _, name := range []string{stem + ".squashfs", stem + ".json"} {
			if age, ok := s[name]; ok && age < d {
				rec.WriteHeader(http.StatusConflict)
				return rec.Result(), nil
			}
		}
	}
	delete(s, uri)
	return rec.Result(), nil
}

func (s layerStore) names() []string {
	names := make([]string, 0, len(s))
	for name := range s {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type fixture struct {
	t         *testing.T
	db        *postgres.DB
	app       *ct.App
	artifacts *data.ArtifactRepo
	releases  *data.ReleaseRepo
	blobs     layerStore
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	const dbname = "controller_release_cleanup_test"
	if err := pgtestutils.SetupPostgres(dbname); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgtestutils.ConnConfigForDatabase(dbname)
	if err != nil {
		t.Fatal(err)
	}
	migratePool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg})
	if err != nil {
		t.Fatal(err)
	}
	err = data.MigrateDB(postgres.New(migratePool, nil))
	migratePool.Close()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgx.NewConnPool(pgx.ConnPoolConfig{ConnConfig: cfg, AfterConnect: data.PrepareStatements})
	if err != nil {
		t.Fatal(err)
	}
	db := postgres.New(pool, nil)
	t.Cleanup(db.Close)
	fx := &fixture{t: t, db: db, artifacts: data.NewArtifactRepo(db), blobs: layerStore{}}
	fx.releases = data.NewReleaseRepo(db, fx.artifacts, que.NewClient(db.ConnPool))
	fx.app = &ct.App{Name: "layers-" + strings.ToLower(random.String(8))}
	if err := data.NewAppRepo(db, "example.com", data.NewRouteRepo(db)).Add(fx.app); err != nil {
		t.Fatal(err)
	}
	orig := blobClient
	blobClient = &http.Client{Transport: fx.blobs}
	t.Cleanup(func() { blobClient = orig })
	return fx
}

// image registers an image of the app with one layer, as a push does.
func (fx *fixture) image(layerID string) *ct.Artifact {
	fx.t.Helper()
	manifest := ct.ImageManifest{
		Type: ct.ImageManifestTypeV1,
		Rootfs: []*ct.ImageRootfs{{Layers: []*ct.ImageLayer{{
			ID: layerID, Type: ct.ImageLayerTypeSquashfs, Meta: map[string]string{"tar.layer_id": layerID},
		}}}},
	}
	a := &ct.Artifact{
		Type:             ct.ArtifactTypeFlynn,
		URI:              "http://blobstore.discoverd/tarreceive/apps/" + fx.app.ID + "/images/" + random.String(12) + ".json",
		Meta:             map[string]string{"blobstore": "true"},
		RawManifest:      manifest.RawManifest(),
		LayerURLTemplate: tarreceive.LayerURLTemplateFor(fx.app.ID),
	}
	if err := fx.artifacts.Add(a); err != nil {
		fx.t.Fatal(err)
	}
	return a
}

// deleteRelease deletes a release of the image, which queues its cleanup.
func (fx *fixture) deleteRelease(a *ct.Artifact) {
	fx.t.Helper()
	release := &ct.Release{AppID: fx.app.ID, ArtifactIDs: []string{a.ID}}
	if err := fx.releases.Add(release); err != nil {
		fx.t.Fatal(err)
	}
	if err := fx.releases.Delete(fx.app, release); err != nil {
		fx.t.Fatal(err)
	}
}

// run performs the queued job of the class, whenever it is due, and returns in how long that is.
func (fx *fixture) run(class string, handler func(*que.Job) error) time.Duration {
	fx.t.Helper()
	var args []byte
	var in float64
	if err := fx.db.QueryRow(`DELETE FROM que_jobs WHERE job_class = $1 RETURNING args, EXTRACT(EPOCH FROM run_at - now())::float8`, class).Scan(&args, &in); err != nil {
		fx.t.Fatalf("no %s job: %s", class, err)
	}
	if err := handler(&que.Job{Type: class, Args: args}); err != nil {
		fx.t.Fatal(err)
	}
	return time.Duration(in * float64(time.Second))
}

func (fx *fixture) queued() (n int) {
	fx.t.Helper()
	if err := fx.db.QueryRow(`SELECT COUNT(*) FROM que_jobs`).Scan(&n); err != nil {
		fx.t.Fatal(err)
	}
	return n
}

func (fx *fixture) deletedFiles() []string {
	fx.t.Helper()
	return fx.deletion().DeletedFiles
}

// deletion is what the event says.
func (fx *fixture) deletion() *ct.ReleaseDeletion {
	fx.t.Helper()
	var raw []byte
	if err := fx.db.QueryRow(`SELECT data FROM events WHERE object_type = 'release_deletion' ORDER BY event_id DESC LIMIT 1`).Scan(&raw); err != nil {
		fx.t.Fatal(err)
	}
	var e ct.ReleaseDeletionEvent
	if err := json.Unmarshal(raw, &e); err != nil {
		fx.t.Fatal(err)
	}
	if e.Error != "" {
		fx.t.Fatalf("event has an error: %s", e.Error)
	}
	return e.ReleaseDeletion
}

// EDGE-90: a push of the same image got the stored layer from tarreceive and
// has not registered its artifact yet when the release that used the layer is
// deleted. The new artifact must not name a deleted layer.
func TestReleaseDeleteLeavesRecentlyReusedLayer(t *testing.T) {
	fx := newFixture(t)
	id := random.Hex(32)
	old := fx.image(id)
	layer := tarreceive.LayerURLFor(fx.app.ID, id)
	config := tarreceive.ConfigURLFor(fx.app.ID, id)
	fx.blobs[old.URI], fx.blobs[layer], fx.blobs[config] = 48*time.Hour, 48*time.Hour, 48*time.Hour

	fx.blobs[config] = time.Minute // the push reuses the layer
	fx.deleteRelease(old)
	fx.run("release_cleanup", JobHandler(fx.db, nil, log15.New()))

	want := []string{config, layer}
	sort.Strings(want)
	if got := fx.blobs.names(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the blobstore holds %v, want %v", got, want)
	}
	if got := fx.deletedFiles(); !reflect.DeepEqual(got, []string{old.URI}) {
		t.Fatalf("the event lists %v, want only the manifest", got)
	}
	if got := fx.deletion().KeptFiles; got != 2 {
		t.Fatalf("the event says that %d files stay for now, want the 2 of the layer", got)
	}

	// The push registers its artifact. The second look, an hour later, finds it.
	fx.image(id)
	fx.blobs[layer], fx.blobs[config] = 49*time.Hour, time.Hour+time.Minute
	if in := fx.run("release_layer_cleanup", LayerJobHandler(fx.db, nil, log15.New())); in < 59*time.Minute || in > 61*time.Minute {
		t.Fatalf("the second look is due in %s, want an hour", in)
	}
	if got := fx.blobs.names(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the second look the blobstore holds %v, want %v", got, want)
	}
	if n := fx.queued(); n != 0 {
		t.Fatalf("%d jobs are left, want none for a layer in use", n)
	}
}

// The push that reused the layer failed: the second look deletes the layer, and it does not
// report the deletion of the release again. A layer that is reused once more waits again.
func TestReleaseDeleteDeletesReusedLayerLater(t *testing.T) {
	fx := newFixture(t)
	id := random.Hex(32)
	old := fx.image(id)
	layer := tarreceive.LayerURLFor(fx.app.ID, id)
	config := tarreceive.ConfigURLFor(fx.app.ID, id)
	fx.blobs[old.URI], fx.blobs[layer], fx.blobs[config] = 48*time.Hour, 48*time.Hour, time.Minute
	fx.deleteRelease(old)
	fx.run("release_cleanup", JobHandler(fx.db, nil, log15.New()))

	again := LayerJobHandler(fx.db, nil, log15.New())
	fx.run("release_layer_cleanup", again) // reused in the meantime
	if got := fx.blobs.names(); len(got) != 2 {
		t.Fatalf("the blobstore holds %v, want the layer", got)
	}
	fx.blobs[config] = 2 * time.Hour
	fx.run("release_layer_cleanup", again)
	if got := fx.blobs.names(); len(got) != 0 {
		t.Fatalf("the blobstore holds %v, want nothing", got)
	}
	if n := fx.queued(); n != 0 {
		t.Fatalf("%d jobs are left", n)
	}
	var events int
	if err := fx.db.QueryRow(`SELECT COUNT(*) FROM events WHERE object_type = 'release_deletion'`).Scan(&events); err != nil || events != 1 {
		t.Fatalf("%d release_deletion events, want 1 (%v)", events, err)
	}
}

// A layer that nobody touched is deleted with the release, unless the artifact of a push came
// after the deletion counted.
func TestReleaseDeleteOldLayer(t *testing.T) {
	fx := newFixture(t)
	cleanup := JobHandler(fx.db, nil, log15.New())
	for _, pushed := range []bool{false, true} {
		id := random.Hex(32)
		old := fx.image(id)
		layer := tarreceive.LayerURLFor(fx.app.ID, id)
		config := tarreceive.ConfigURLFor(fx.app.ID, id)
		fx.blobs[old.URI], fx.blobs[layer], fx.blobs[config] = 48*time.Hour, 48*time.Hour, 48*time.Hour
		fx.deleteRelease(old)
		want := 0
		if pushed {
			fx.image(id)
			want = 2
		}
		fx.run("release_cleanup", cleanup)
		if got := fx.blobs.names(); len(got) != want {
			t.Fatalf("pushed %v: the blobstore holds %v, want %d objects", pushed, got, want)
		}
		if got := fx.deletedFiles(); len(got) != 3-want {
			t.Fatalf("pushed %v: the event lists %v", pushed, got)
		}
		if got := fx.deletion().KeptFiles; got != 0 {
			t.Fatalf("pushed %v: the event says that %d files stay for now", pushed, got)
		}
		if n := fx.queued(); n != 0 {
			t.Fatalf("%d jobs are left", n)
		}
	}
}
