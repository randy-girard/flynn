package pluginkittest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// DashScale is the dashboard that scales a resource: it calls the path that
// flynn-plugin.json has, below base_url, on the plugin's handler. The test sets
// DASHBOARD_SSO_OPTIONAL=1.
type DashScale struct {
	Handler http.Handler
	// Manifest is the path of flynn-plugin.json, "../../flynn-plugin.json" without it.
	Manifest string
}

// Do sends a request of a user of app, or one without a session when app is "". The
// count goes in the field that the manifest names when body is a number.
func (d DashScale) Do(t testing.TB, method, instance, app, permissions, body string) (code int, answer map[string]any) {
	t.Helper()
	path, field := d.scale(t)
	if body != "" && strings.Trim(body, "0123456789") == "" {
		body = `{"` + field + `":` + body + `}`
	}
	req := httptest.NewRequest(method, strings.ReplaceAll(path, "{instance}", instance), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if app != "" {
		req.Header.Set("X-Flynn-Dashboard-App", app)
		req.Header.Set("X-Flynn-Dashboard-Permissions", permissions)
	}
	rec := httptest.NewRecorder()
	d.Handler.ServeHTTP(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		answer = map[string]any{"error": rec.Body.String()}
	}
	return rec.Code, answer
}

// End waits for the end of a scale and returns the answer to GET.
func (d DashScale) End(t testing.TB, instance, app string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		code, answer := d.Do(t, http.MethodGet, instance, app, "app:resources:read", "")
		if state := answer["state"]; code == http.StatusOK && (state == "done" || state == "failed") {
			return answer
		}
		if time.Now().After(deadline) {
			t.Fatalf("the scale of %s does not end: %d %v", instance, code, answer)
		}
	}
}

// Free waits until no lock is held, and fails when one is left behind. held is
// Locks.Held. A scale gives its lock back a moment after its end is known.
func Free(t testing.TB, held func() (map[string]bool, error)) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		locks, err := held()
		if err != nil {
			t.Fatal(err)
		}
		if len(locks) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lock left behind: %v", locks)
		}
	}
}

func (d DashScale) scale(t testing.TB) (path, field string) {
	t.Helper()
	file := d.Manifest
	if file == "" {
		file = "../../flynn-plugin.json"
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Dashboard struct {
			BaseURL  string `json:"base_url"`
			Resource struct {
				Scale struct {
					Field string `json:"field"`
					Path  string `json:"path"`
				} `json:"scale"`
			} `json:"resource"`
		} `json:"dashboard"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	_, base, _ := strings.Cut(strings.TrimPrefix(manifest.Dashboard.BaseURL, "http://"), "/")
	scale := manifest.Dashboard.Resource.Scale
	if base == "" || scale.Field == "" || !strings.HasPrefix(scale.Path, "/") || !strings.Contains(scale.Path, "{instance}") {
		t.Fatalf("base_url %q, scale %+v", manifest.Dashboard.BaseURL, scale)
	}
	return "/" + base + scale.Path, scale.Field
}
