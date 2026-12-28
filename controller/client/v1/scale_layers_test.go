package v1controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

// CORE-101: the host needs longer for the layers of an image than a start may be stuck. An
// older host or controller says nothing about layers, and the limit is as before.
func TestScaleWaitsForImageLayers(t *testing.T) {
	defer func(stuck, poll time.Duration, probe func(time.Duration) bool) {
		ct.ScaleStartingStuckTimeout, ct.ScaleStallPollInterval, probeScaleStall = stuck, poll, probe
	}(ct.ScaleStartingStuckTimeout, ct.ScaleStallPollInterval, probeScaleStall)
	ct.ScaleStartingStuckTimeout, ct.ScaleStallPollInterval = 200*time.Millisecond, 10*time.Millisecond
	probeScaleStall = func(time.Duration) bool { return true }

	for name, c := range map[string]struct {
		layers  time.Duration // how long the host says that the job waits for layers
		up      time.Duration // when the job is up, 0 for never
		timeout time.Duration
		want    []string // of the error, none for a scale that completes
	}{
		"slow layers":           {layers: 600 * time.Millisecond, up: 700 * time.Millisecond, timeout: 10 * time.Second},
		"hangs after":           {layers: 400 * time.Millisecond, timeout: 10 * time.Second, want: []string{"jobs stuck in starting", "h1-j1", "after its image layers"}},
		"hangs, no report":      {timeout: 10 * time.Second, want: []string{"jobs stuck in starting", "h1-j1"}},
		"layers without end":    {layers: time.Hour, timeout: 500 * time.Millisecond, want: []string{"timed out", "image layers of web h1-j1"}},
		"up at the same moment": {layers: 100 * time.Millisecond, up: 100 * time.Millisecond, timeout: 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /events":
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "PUT /apps/a1/scale/r1":
					var req ct.ScaleRequest
					json.NewDecoder(r.Body).Decode(&req)
					httphelper.JSON(w, 200, &req)
				case "GET /apps/a1/jobs":
					since := time.Since(start)
					job := &ct.Job{ID: "h1-j1", UUID: "j1", HostID: "h1", ReleaseID: "r1", Type: "web", State: ct.JobStateStarting}
					if c.up > 0 && since > c.up {
						job.State = ct.JobStateUp
					}
					if c.layers > 0 {
						at := start.Add(min(since, c.layers).Truncate(50 * time.Millisecond))
						job.LayersAt = &at
					}
					httphelper.JSON(w, 200, []*ct.Job{job})
				default:
					t.Errorf("%s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()
			err := deleteTestClient(srv).ScaleAppRelease("a1", "r1", ct.ScaleOptions{
				Processes: map[string]int{"web": 1}, Timeout: &c.timeout,
			})
			if len(c.want) == 0 && err != nil {
				t.Fatal(err)
			}
			for _, want := range c.want {
				if !strings.Contains(errText(err), want) {
					t.Errorf("%v does not say %q", err, want)
				}
			}
		})
	}
}
