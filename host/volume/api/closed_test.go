package volumeapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inconshreveable/log15"
	"github.com/julienschmidt/httprouter"
	"github.com/randy-girard/flynn/host/volume"
	"github.com/randy-girard/flynn/host/volume/manager"
	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/random"
)

type fakeProvider struct{ volume.Provider }

func (*fakeProvider) Kind() string                                       { return "fake" }
func (*fakeProvider) MarshalGlobalState() (json.RawMessage, error)       { return []byte("{}"), nil }
func (*fakeProvider) MarshalVolumeState(string) (json.RawMessage, error) { return []byte("{}"), nil }
func (p *fakeProvider) NewVolume(*volume.Info) (volume.Volume, error) {
	return &fakeVolume{p: p, info: &volume.Info{ID: random.UUID()}}, nil
}

type fakeVolume struct {
	volume.Volume
	p    *fakeProvider
	info *volume.Info
}

func (v *fakeVolume) Info() *volume.Info        { return v.info }
func (v *fakeVolume) Provider() volume.Provider { return v.p }

// CORE-71: a request that waited for the end of the database, because flynn-host is
// updated, can be sent again a moment later.
func TestAClosedDatabaseIsRetryable(t *testing.T) {
	vman := volumemanager.New(filepath.Join(t.TempDir(), "volumes.bolt"), log15.New(), func() (volume.Provider, error) { return &fakeProvider{}, nil })
	if err := vman.OpenDB(); err != nil {
		t.Fatal(err)
	}
	vol, err := vman.NewVolume(&volume.Info{})
	if err != nil {
		t.Fatal(err)
	}
	if err := vman.CloseDB(); err != nil {
		t.Fatal(err)
	}
	r := httprouter.New()
	NewHTTPAPI(vman).RegisterRoutes(r)
	for _, req := range []*http.Request{
		httptest.NewRequest("POST", "/storage/providers/default/volumes", strings.NewReader("{}")),
		httptest.NewRequest("DELETE", "/storage/volumes/"+vol.Info().ID, nil),
		httptest.NewRequest("PUT", "/storage/volumes/"+vol.Info().ID+"/snapshot", nil),
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var e httphelper.JSONError
		json.Unmarshal(rec.Body.Bytes(), &e)
		if rec.Code != http.StatusServiceUnavailable || !e.Retry {
			t.Errorf("%s %s: %d %s, want a retryable 503", req.Method, req.URL.Path, rec.Code, rec.Body)
		}
	}
}
