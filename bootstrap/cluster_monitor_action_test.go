package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"testing"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/cluster"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// NEW-234: discoverd made the service, but its answer was lost, so the client asked
// again. The same when a bootstrap that stopped after this step runs again: discoverd
// takes metadata with index 0 only when there is none.
func TestClusterMonitorAcceptsItsService(t *testing.T) {
	var meta *discoverd.ServiceMeta
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "PUT /services/cluster-monitor":
			httphelper.ObjectExistsError(w, "service cluster-monitor already exists")
		case "GET /services/cluster-monitor/meta":
			if meta == nil {
				httphelper.ObjectNotFoundError(w, "service meta not found")
				return
			}
			httphelper.JSON(w, 200, meta)
		case "PUT /services/cluster-monitor/meta":
			var m discoverd.ServiceMeta
			if err := httphelper.DecodeJSON(r, &m); err != nil {
				t.Error(err)
			}
			if meta != nil && m.Index == 0 {
				httphelper.ObjectExistsError(w, `Service metadata for "cluster-monitor" already exists`)
				return
			} else if meta != nil && m.Index != meta.Index {
				httphelper.Error(w, httphelper.PreconditionFailedErr("index"))
				return
			}
			meta = &m
			meta.Index++
			httphelper.JSON(w, 200, meta)
		default:
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	old := discoverd.DefaultClient
	defer func() { discoverd.DefaultClient = old }()
	discoverd.DefaultClient = discoverd.NewClientWithURL(srv.URL)

	for run, want := range []string{`{"enabled":true}`, `{"enabled":true,"hosts":3}`} {
		s := &State{}
		if run == 1 {
			s.Hosts = make([]*cluster.Host, 3)
		}
		if err := (&ClusterMonitorAction{Enabled: true}).Run(s); err != nil {
			t.Fatalf("run %d: %v", run+1, err)
		}
		if string(meta.Data) != want {
			t.Fatalf("run %d: metadata %s, want %s", run+1, meta.Data, want)
		}
	}
}
