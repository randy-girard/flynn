package pluginkit

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/julienschmidt/httprouter"
)

func strp(s string) *string { return &s }

// The one rule (REF-PLUGINKIT): a key an attachment injects can be neither
// set nor unset while the resource is attached, whatever its name. It is the
// same rule `flynn env:set` / `env:unset` apply in the CLI.
func TestRejectAttachedEnvChange(t *testing.T) {
	attached := map[string]string{
		"REDIS_URL":           "rediss://x",
		"FLYNN_POSTGRES_ROLE": "shop",
	}
	for name, tc := range map[string]struct {
		attached map[string]string
		updates  map[string]*string
		blocked  string
	}{
		"set attached url":       {attached, map[string]*string{"REDIS_URL": strp("y")}, "REDIS_URL"},
		"unset attached url":     {attached, map[string]*string{"REDIS_URL": nil}, "REDIS_URL"},
		"set attached non-url":   {attached, map[string]*string{"FLYNN_POSTGRES_ROLE": strp("x")}, "FLYNN_POSTGRES_ROLE"},
		"unset attached non-url": {attached, map[string]*string{"FLYNN_POSTGRES_ROLE": nil}, "FLYNN_POSTGRES_ROLE"},
		"sorted list":            {attached, map[string]*string{"REDIS_URL": nil, "FLYNN_POSTGRES_ROLE": nil, "FOO": strp("1")}, "FLYNN_POSTGRES_ROLE, REDIS_URL"},
		"other key":              {attached, map[string]*string{"FOO": strp("1"), "BAR": nil}, ""},
		"after detach":           {map[string]string{}, map[string]*string{"REDIS_URL": strp("y")}, ""},
		"nil attached":           {nil, map[string]*string{"REDIS_URL": nil}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := RejectAttachedEnvChange(tc.attached, tc.updates)
			if tc.blocked == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrAttachedEnv) || !strings.HasSuffix(err.Error(), ": "+tc.blocked) {
				t.Fatalf("got %v, want ErrAttachedEnv for %s", err, tc.blocked)
			}
		})
	}
}

func envSetRouter(t *testing.T, check func(id, app string, updates map[string]*string) error) *httprouter.Router {
	t.Helper()
	r := httprouter.New()
	r.POST("/databases/:id/env-set", EnvSetHandler(check, func(w http.ResponseWriter, err error) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(err.Error()))
	}))
	return r
}

func TestEnvSetHandlerChecksSetAndUnset(t *testing.T) {
	var gotID, gotApp string
	var got map[string]*string
	r := envSetRouter(t, func(id, app string, updates map[string]*string) error {
		gotID, gotApp, got = id, app, updates
		return RejectAttachedEnvChange(map[string]string{"DATABASE_URL": "x"}, updates)
	})
	body, _ := json.Marshal(map[string]any{"app": "shop", "vars": map[string]string{"FOO": "1"}, "unset": []string{"BAR"}})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/databases/db-1/env-set", strings.NewReader(string(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if gotID != "db-1" || gotApp != "shop" || got["FOO"] == nil || *got["FOO"] != "1" {
		t.Fatalf("id=%q app=%q updates=%v", gotID, gotApp, got)
	}
	if v, ok := got["BAR"]; !ok || v != nil {
		t.Fatalf("unset BAR must reach the check as nil: %v", got)
	}

	for _, body := range []string{
		`{"app":"shop","vars":{"DATABASE_URL":"postgres://elsewhere"}}`,
		`{"app":"shop","unset":["DATABASE_URL"]}`,
	} {
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/databases/db-1/env-set", strings.NewReader(body)))
		if rec.Code != http.StatusTeapot || !strings.Contains(rec.Body.String(), "DATABASE_URL") {
			t.Fatalf("%s: status %d %s, want the plugin's error writer", body, rec.Code, rec.Body)
		}
	}
}

func TestEnvSetHandlerEmptyBodyIsNoChange(t *testing.T) {
	called := false
	r := envSetRouter(t, func(id, app string, updates map[string]*string) error {
		called = true
		if len(updates) != 0 {
			t.Fatalf("updates %v", updates)
		}
		return nil
	})
	for _, body := range []string{"", "{}"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/databases/db-1/env-set", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%q: status %d", body, rec.Code)
		}
	}
	if !called {
		t.Fatal("check not called")
	}
}

func TestEnvSetHandlerRejectsBadJSON(t *testing.T) {
	r := envSetRouter(t, func(string, string, map[string]*string) error {
		t.Fatal("check must not run on a bad body")
		return nil
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/databases/db-1/env-set", strings.NewReader("{")))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("status %d", rec.Code)
	}
	big := `{"app":"` + strings.Repeat("a", 2<<20) + `"}`
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/databases/db-1/env-set", strings.NewReader(big)))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("oversize body: status %d", rec.Code)
	}
}
