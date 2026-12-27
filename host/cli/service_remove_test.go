package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	discoverd "github.com/randy-girard/flynn/discoverd/client"
)

// CORE-43-F1: discoverd can remove a service, but no command did it.
func TestRemoveDiscoverdService(t *testing.T) {
	const notFound = `{"code":"object_not_found","message":"service not found"}`
	for _, tc := range []struct {
		name, instances, meta string // "" is a 404
		force                 bool
		removed               bool
		want                  string
	}{
		{"left over", `[]`, "", false, true, "removed gone"},
		{"unknown", "", "", false, false, "has no service gone"},
		{"has jobs", `[{"id":"1","addr":"10.0.0.1:80"},{"id":"2","addr":"10.0.0.2:80"}]`, "", false, false, "2 running instances"},
		{"has jobs, forced", `[{"id":"1","addr":"10.0.0.1:80"}]`, "", true, true, "removed gone"},
		{"has a state", `[]`, `{"data":{"generation":3},"index":4}`, false, false, "--force"},
		{"has a state, forced", `[]`, `{"data":{"generation":3},"index":4}`, true, true, "removed gone"},
		{"cannot be read", "500", "", false, false, "500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			removed := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				answer := func(s string) {
					w.Header().Set("Content-Type", "application/json")
					switch s {
					case "":
						w.WriteHeader(404)
						s = notFound
					case "500":
						w.WriteHeader(500)
						s = `{"code":"unknown_error","message":"500"}`
					}
					fmt.Fprint(w, s)
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /services/gone/instances":
					answer(tc.instances)
				case "GET /services/gone/meta":
					answer(tc.meta)
				case "DELETE /services/gone":
					removed = true
				default:
					t.Errorf("%s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()
			var out bytes.Buffer
			err := removeDiscoverdService(&out, discoverd.NewClientWithURL(srv.URL), "gone", tc.force)
			if removed != tc.removed || (err == nil) != tc.removed {
				t.Errorf("removed %v, error %v", removed, err)
			}
			if got := out.String() + fmt.Sprint(err); !strings.Contains(got, tc.want) {
				t.Errorf("says %q, want %q", got, tc.want)
			}
		})
	}
}
