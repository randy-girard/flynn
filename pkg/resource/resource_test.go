package resource

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	hh "github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/resname"
)

func TestProvisionWaitsPastTheRetryHeaderTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Longer than RetryClient's 10s header timeout. A provision that
		// is aborted here is retried and starts a second database.
		time.Sleep(hh.RetryResponseHeaderTimeout + time.Second)
		_ = json.NewEncoder(w).Encode(Resource{
			ID:  "db",
			Env: map[string]string{"DATABASE_URL": "postgres://db"},
		})
	}))
	defer srv.Close()

	got, err := Provision(srv.URL+"/databases", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "db" || got.Env["DATABASE_URL"] == "" {
		t.Fatalf("%+v", got)
	}
}

// A plugin that removed an add-on in 30 seconds was cut off after 10. The user
// saw "Something went wrong" and the add-on stayed on the list (NEW-144).
func TestDeprovisionWaitsPastTheRetryHeaderTimeout(t *testing.T) {
	was := hh.RetryClient.Transport.(*http.Transport)
	short := was.Clone()
	short.ResponseHeaderTimeout = 50 * time.Millisecond
	hh.RetryClient.Transport = short
	defer func() { hh.RetryClient.Transport = was }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()
	if err := Deprovision(srv.URL+"/databases", "db"); err != nil {
		t.Fatal(err)
	}
}

func TestProvisionParsesProviderJSONError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(hh.JSONError{
			Code:    hh.UnknownErrorCode,
			Message: "cannot execute CREATE DATABASE in a read-only transaction",
			Retry:   true,
		})
	}))
	defer srv.Close()

	_, err := Provision(srv.URL+"/databases", []byte(`{}`))
	if err == nil {
		t.Fatal("expected error")
	}
	je, ok := err.(hh.JSONError)
	if !ok {
		t.Fatalf("got %T %v", err, err)
	}
	if !je.Retry || !strings.Contains(je.Message, "CREATE DATABASE") {
		t.Fatalf("%+v", je)
	}
}

func TestProvisionIncludesNonJSONBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer srv.Close()

	_, err := Provision(srv.URL+"/databases", []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("got %v", err)
	}
}

func TestProvisionAndDeprovisionSendControllerKey(t *testing.T) {
	t.Setenv("CONTROLLER_KEY", "cluster-secret")
	t.Setenv("AUTH_KEY", "other-secret")
	var postOK, deleteOK bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pass, ok := r.BasicAuth()
		if !ok || pass != "cluster-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			postOK = true
			_ = json.NewEncoder(w).Encode(Resource{ID: "db"})
			return
		}
		if r.Method == http.MethodDelete && r.URL.Query().Get("id") == "db" {
			deleteOK = true
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	got, err := Provision(srv.URL+"/databases", []byte(`{}`))
	if err != nil || got.ID != "db" || !postOK {
		t.Fatalf("provision err=%v id=%v sent=%v", err, got, postOK)
	}
	if err := Deprovision(srv.URL+"/databases", "db"); err != nil || !deleteOK {
		t.Fatalf("deprovision err=%v sent=%v", err, deleteOK)
	}
}

func TestProvisionSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{}` {
			t.Fatalf("config %s", body)
		}
		_ = json.NewEncoder(w).Encode(Resource{
			ID:  "/databases/u:db",
			Env: map[string]string{"DATABASE_URL": "postgres://x"},
		})
	}))
	defer srv.Close()

	got, err := Provision(srv.URL+"/databases", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "/databases/u:db" || got.Env["DATABASE_URL"] != "postgres://x" {
		t.Fatalf("%+v", got)
	}
}

func TestDeprovisionParsesProviderJSONError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Fatalf("method %s", r.Method)
		}
		if r.URL.Query().Get("id") != "store-uuid" {
			t.Fatalf("id %s", r.URL.Query().Get("id"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(hh.JSONError{
			Code:    hh.ValidationErrorCode,
			Message: "postgres instance not found",
		})
	}))
	defer srv.Close()

	err := Deprovision(srv.URL+"/databases", "store-uuid")
	if err == nil {
		t.Fatal("expected error")
	}
	je, ok := err.(hh.JSONError)
	if !ok {
		t.Fatalf("got %T %v", err, err)
	}
	if je.Code != hh.ValidationErrorCode || !strings.Contains(je.Message, "not found") {
		t.Fatalf("%+v", je)
	}
}

func TestDeprovisionIncludesNonJSONBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	err := Deprovision(srv.URL+"/databases", "missing")
	if err == nil {
		t.Fatal("expected error")
	}
	je, ok := err.(hh.JSONError)
	if !ok {
		t.Fatalf("got %T %v", err, err)
	}
	if je.Code != hh.ObjectNotFoundErrorCode || !strings.Contains(je.Error(), "404") {
		t.Fatalf("%+v", je)
	}
}

func TestDeprovisionIDsPrefersExternalThenIdentityName(t *testing.T) {
	got := DeprovisionIDs("store-uuid", map[string]string{"FLYNN_POSTGRES": "pg-orchid-xkhthp"})
	if len(got) != 2 || got[0] != "store-uuid" || got[1] != "pg-orchid-xkhthp" {
		t.Fatalf("%v", got)
	}
	got = DeprovisionIDs("pg-orchid-xkhthp", map[string]string{"FLYNN_POSTGRES": "pg-orchid-xkhthp"})
	if len(got) != 1 || got[0] != "pg-orchid-xkhthp" {
		t.Fatalf("dedupe %v", got)
	}
}

// NEW-148: an engine that only the manifest of its plugin names.
func TestDeprovisionIDsOfAManifestEngine(t *testing.T) {
	env := map[string]string{"FLYNN_RABBITMQ": "rabbitmq-harbor-48291"}
	engine := resname.Engine{Prefix: "FLYNN_RABBITMQ_", Instance: []string{"FLYNN_RABBITMQ"}}
	if got := DeprovisionIDs("store-uuid", env, engine); len(got) != 2 || got[1] != "rabbitmq-harbor-48291" {
		t.Fatalf("%v", got)
	}
	if got := DeprovisionIDs("store-uuid", env); len(got) != 1 {
		t.Fatalf("without the manifest: %v", got)
	}
}

func TestDeprovisionAnyRetriesNameAfterNotFound(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		seen = append(seen, id)
		if id == "store-uuid" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(hh.JSONError{
				Code:    hh.ValidationErrorCode,
				Message: "postgres instance not found",
			})
			return
		}
		if id == "pg-orchid-xkhthp" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	err := DeprovisionAny(srv.URL+"/databases", DeprovisionIDs("store-uuid", map[string]string{
		"FLYNN_POSTGRES": "pg-orchid-xkhthp",
	})...)
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "store-uuid" || seen[1] != "pg-orchid-xkhthp" {
		t.Fatalf("seen %v", seen)
	}
}

func TestDeprovisionAnyRetriesAfterObjectNotFoundJSON(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		seen = append(seen, id)
		if id == "e555a78d-689c-44ca-a514-21d300d6fde4" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(hh.JSONError{
				Code:    hh.ObjectNotFoundErrorCode,
				Message: "redis instance not found",
			})
			return
		}
		if id == "redis-reef-42402" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	err := DeprovisionAny(srv.URL+"/clusters", DeprovisionIDs("e555a78d-689c-44ca-a514-21d300d6fde4", map[string]string{
		"FLYNN_REDIS": "redis-reef-42402",
	})...)
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "e555a78d-689c-44ca-a514-21d300d6fde4" || seen[1] != "redis-reef-42402" {
		t.Fatalf("UUID 404 must retry FLYNN_REDIS name, seen %v", seen)
	}
}

func TestDeprovisionAnyDoesNotRetryFollowers(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		seen = append(seen, id)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(hh.JSONError{
			Code:    hh.ValidationErrorCode,
			Message: "cannot remove a resource while it still has followers: pg-willow-abcdef",
		})
	}))
	defer srv.Close()

	err := DeprovisionAny(srv.URL+"/databases", "store-uuid", "pg-orchid-xkhthp")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "followers") {
		t.Fatalf("got %v", err)
	}
	if len(seen) != 1 || seen[0] != "store-uuid" {
		t.Fatalf("must not retry name after follower block: %v", seen)
	}
}

// The refusal names an app or an instance, and a name can have 404 in it. The next ID
// would drop the backups (DATA-89).
// Only the answer 404 says that the resource is not there. An ID and a name can have 404 too.
func TestDeprovisionAnyDoesNotRetryAnOutage(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"503": func(w http.ResponseWriter, r *http.Request) {
			hh.ServiceUnavailableError(w, "look for the apps that use redis-reef-40404: EOF")
		},
		"500":       func(w http.ResponseWriter, r *http.Request) { http.Error(w, "redis-reef-40404: EOF", 500) },
		"no answer": func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) },
	} {
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if seen = append(seen, r.URL.Query().Get("id")); seen[len(seen)-1] == "/clusters/0c404f3a" {
				answer(w, r)
			}
		}))
		err := DeprovisionAny(srv.URL+"/clusters", "/clusters/0c404f3a", "redis-reef-40404")
		srv.Close() // An answer that never came does not say that the handler has ended.
		if err == nil || strings.Contains(strings.Join(seen, " "), "reef") {
			t.Errorf("%s: %v, asked for %v", name, err, seen)
		}
	}
}

func TestDeprovisionAnyDoesNotRetryAConflict(t *testing.T) {
	for _, plain := range []bool{false, true} {
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if seen = append(seen, r.URL.Query().Get("id")); len(seen) > 1 {
				return
			}
			if plain {
				http.Error(w, "the app shop-404 was not found idle", http.StatusConflict)
				return
			}
			hh.ConflictError(w, "The app shop-404 still names redis-reef-40404 in its env.")
		}))
		defer srv.Close()
		err := DeprovisionAny(srv.URL+"/clusters", "store-uuid", "redis-reef-40404")
		if err == nil || !strings.Contains(err.Error(), "shop-404") || len(seen) != 1 {
			t.Errorf("plain %v: %v, asked for %v", plain, err, seen)
		}
	}
}
