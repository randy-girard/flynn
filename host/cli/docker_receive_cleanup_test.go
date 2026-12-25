package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
	if err := deleteLegacyDockerReceiveFiles(http.DefaultClient, addr, "the-key"); err != nil {
		t.Fatal(err)
	}
	if method != "DELETE" || path != "/docker-receive" {
		t.Fatalf("request was %s %s, want DELETE /docker-receive", method, path)
	}
	if !authed || user != "" || pass != "the-key" {
		t.Fatalf("basic auth = %v %q, want the cluster key with an empty user", authed, user)
	}
}

func TestDeleteLegacyDockerReceiveFilesReportsRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	defer srv.Close()
	err := deleteLegacyDockerReceiveFiles(http.DefaultClient, strings.TrimPrefix(srv.URL, "http://"), "wrong")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v, want the 401", err)
	}
	if strings.Contains(err.Error(), "wrong") {
		t.Fatalf("the error holds the key: %v", err)
	}
	// nothing there is not an error
	srv404 := httptest.NewServer(http.NotFoundHandler())
	defer srv404.Close()
	if err := deleteLegacyDockerReceiveFiles(http.DefaultClient, strings.TrimPrefix(srv404.URL, "http://"), "k"); err != nil {
		t.Fatalf("a 404 (no such files) is an error: %v", err)
	}
}

// The manual command in the warning must work: the blobstore image
// (busybox) has no curl, and neither has gitreceive's, so it is run on a
// cluster host against a blobstore job's address.
func TestLegacyDockerReceiveManualCommand(t *testing.T) {
	if strings.Contains(legacyDockerReceiveManualCommand, "blobstore run curl") {
		t.Fatalf("the manual command runs curl on the blobstore image: %s", legacyDockerReceiveManualCommand)
	}
	for _, want := range []string{"cluster host", "curl", "-X DELETE", "/docker-receive", "flynn -a blobstore env get AUTH_KEY", "blobstore web job"} {
		if !strings.Contains(legacyDockerReceiveManualCommand, want) {
			t.Errorf("manual command %q lacks %q", legacyDockerReceiveManualCommand, want)
		}
	}
}
