package v1controller

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/randy-girard/flynn/pkg/httpclient"
)

func TestProvisionResourceKeepsCallerDialer(t *testing.T) {
	b, err := os.ReadFile("client.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "httphelper.ClientForProvision(c.HTTP)") {
		t.Fatal("provision must keep the caller's dialer so flynn-host can resolve *.discoverd")
	}
	if strings.Contains(src, "httphelper.ProvisionClient)") {
		t.Fatal("ProvisionClient uses system DNS and breaks plugin install on the host")
	}
}

// The controller answers when the plugin has removed the add-on (NEW-144).
func TestDeleteResourceWaitsForThePlugin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/providers/p/resources/r" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`{"id":"r"}`))
	}))
	defer srv.Close()
	c := &Client{Client: &httpclient.Client{URL: srv.URL, HTTP: &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 50 * time.Millisecond}}}}
	res, err := c.DeleteResource("p", "r")
	if err != nil || res.ID != "r" {
		t.Fatalf("%+v %v", res, err)
	}
}

// A process that does not end on SIGTERM is killed after 30 s. The answer comes
// after that (NEW-144).
func TestDeleteJobWaitsForTheProcess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/apps/a/jobs/j" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()
	c := &Client{Client: &httpclient.Client{URL: srv.URL, HTTP: &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 50 * time.Millisecond}}}}
	if err := c.DeleteJob("a", "j"); err != nil {
		t.Fatal(err)
	}
}
