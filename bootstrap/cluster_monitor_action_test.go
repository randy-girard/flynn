package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"testing"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// NEW-234: discoverd made the service, but its answer was lost, so the client asked
// again. The same when a bootstrap that stopped after this step runs again.
func TestClusterMonitorAcceptsItsService(t *testing.T) {
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes = append(writes, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/services/cluster-monitor" {
			httphelper.ObjectExistsError(w, "service cluster-monitor already exists")
			return
		}
		httphelper.JSON(w, 200, &discoverd.ServiceMeta{Index: 1})
	}))
	defer srv.Close()
	old := discoverd.DefaultClient
	defer func() { discoverd.DefaultClient = old }()
	discoverd.DefaultClient = discoverd.NewClientWithURL(srv.URL)

	if err := (&ClusterMonitorAction{Enabled: true}).Run(&State{}); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 || writes[1] != "PUT /services/cluster-monitor/meta" {
		t.Fatalf("writes %v", writes)
	}
}
