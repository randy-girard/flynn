package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/pkg/httphelper"
)

// EDGE-151: the blobstore answers a PUT only after it has stored the layer, which also takes
// longer than the 10 seconds of a cluster RPC when its disk is busy.
func TestTheUploadToTheBlobstoreWaitsForASlowStore(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()
	shared := httphelper.RetryClient
	defer func() { httphelper.RetryClient = shared }()
	httphelper.RetryClient = &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 50 * time.Millisecond}}
	if err := upload(strings.NewReader("a layer"), srv.URL+"/layer"); err != nil {
		t.Fatalf("it waits only as long as a cluster RPC: %v", err)
	}
}
