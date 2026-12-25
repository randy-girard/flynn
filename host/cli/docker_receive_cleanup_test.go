package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

// EDGE-110: the restore deleted the legacy docker-receive registry files by
// running curl in a job on the blobstore image, which has no curl, so the
// files always stayed. It now sends the DELETE itself.
func TestDeleteLegacyDockerReceiveFilesUsesHTTPClient(t *testing.T) {
	var method, path, user, pass string
	var authed bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		method, path = req.Method, req.URL.Path
		user, pass, authed = req.BasicAuth()
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	// the first address does not answer: the next one is tried
	if err := deleteLegacyDockerReceiveFiles(http.DefaultClient, []string{"127.0.0.1:1", addr}, "the-key"); err != nil {
		t.Fatal(err)
	}
	if method != "DELETE" || path != "/docker-receive" {
		t.Fatalf("request was %s %s, want DELETE /docker-receive", method, path)
	}
	if !authed || user != "" || pass != "the-key" {
		t.Fatalf("basic auth = %v %q, want the cluster key with an empty user", authed, user)
	}
	if err := deleteLegacyDockerReceiveFiles(http.DefaultClient, nil, "k"); err == nil {
		t.Fatal("no instance is not an error")
	}
}

func TestDeleteLegacyDockerReceiveFilesReportsRefusal(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			calls++
			http.Error(w, "nope", status)
		}))
		addr := strings.TrimPrefix(srv.URL, "http://")
		err := deleteLegacyDockerReceiveFiles(http.DefaultClient, []string{addr, addr}, "wrong")
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), http.StatusText(status)) {
			t.Fatalf("status %d: err = %v", status, err)
		}
		if strings.Contains(err.Error(), "wrong") {
			t.Fatalf("the error holds the key: %v", err)
		}
		if calls != 1 {
			t.Fatalf("status %d: an answer was retried on another instance (%d calls)", status, calls)
		}
	}
}

// Releases that came through the upstream docker migration pull their image
// from /docker-receive/ in the blobstore: the files are not deleted while
// an artifact names them.
func TestDockerReceiveArtifactsInUse(t *testing.T) {
	manifest, _ := json.Marshal(map[string]interface{}{"rootfs": []map[string]interface{}{{"layers": []map[string]string{{"url": "http://blobstore.discoverd/docker-receive/layers/x.squashfs"}}}}})
	artifacts := []*ct.Artifact{
		{ID: "a-slug", URI: "http://blobstore.discoverd/slugs/images/1.json", LayerURLTemplate: "http://blobstore.discoverd/slugs/layers/{id}.squashfs"},
		{ID: "b-migrated", URI: "http://blobstore.discoverd/docker-receive/images/2.json"},
		{ID: "c-template", URI: "http://blobstore.discoverd/x.json", LayerURLTemplate: "http://blobstore.discoverd/docker-receive/layers/{id}.squashfs"},
		{ID: "d-registry", URI: "http://docker-receive.discoverd?name=app&id=sha256:1"},
		{ID: "e-manifest", URI: "http://blobstore.discoverd/y.json", RawManifest: manifest},
		nil,
	}
	got := strings.Join(dockerReceiveArtifacts(artifacts), ",")
	if got != "b-migrated,c-template,d-registry,e-manifest" {
		t.Fatalf("in use = %s", got)
	}
	if n := dockerReceiveArtifacts(artifacts[:1]); len(n) != 0 {
		t.Fatalf("a slug artifact counts as docker-receive: %v", n)
	}
}

func TestFirstKey(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{[]string{"new,old", "c"}, "new"},
		{[]string{"", " , ", "c,d"}, "c"},
		{[]string{"only"}, "only"},
		{nil, ""},
	} {
		if got := firstKey(tc.in...); got != tc.want {
			t.Errorf("firstKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The manual command in the warning must not need curl in the blobstore
// image, and must fail loudly.
func TestLegacyDockerReceiveManualCommand(t *testing.T) {
	if strings.Contains(legacyDockerReceiveManualCommand, "blobstore run curl") {
		t.Fatalf("the manual command runs curl on the blobstore image: %s", legacyDockerReceiveManualCommand)
	}
	for _, want := range []string{"cluster host", "curl -fsS", "-X DELETE", "/docker-receive", "env:get AUTH_KEY", "blobstore web job", "flynn-blobstore cleanup"} {
		if !strings.Contains(legacyDockerReceiveManualCommand, want) {
			t.Errorf("manual command %q lacks %q", legacyDockerReceiveManualCommand, want)
		}
	}
}
