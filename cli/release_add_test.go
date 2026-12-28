package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	cfg "github.com/randy-girard/flynn/cli/config"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

// addClient is a userClient that also deploys.
type addClient struct {
	userClient
	deployed   []string
	refuse     error
	none       bool
	otherOwner string
}

func (c *addClient) GetAppRelease(app string) (*ct.Release, error) {
	if c.none {
		return nil, controller.ErrNotFound
	}
	r, err := c.userClient.GetAppRelease(app)
	if c.otherOwner != "" {
		r.AppID = c.otherOwner
	}
	return r, err
}

func (c *addClient) DeployAppRelease(_, release string, _ <-chan struct{}) error {
	if c.refuse != nil {
		return c.refuse
	}
	c.deployed = append(c.deployed, release)
	return nil
}

// fakeDocker puts a docker into the path that saves the image "mine:1", and a tarreceive
// that takes it.
func fakeDocker(t *testing.T) (sent *[]string) {
	t.Helper()
	var layer, save bytes.Buffer
	file := func(w *tar.Writer, name string, mode int64, data []byte) {
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		w.Write(data)
	}
	lw := tar.NewWriter(&layer)
	file(lw, "serve", 0755, []byte("#!/bin/sh\n"))
	lw.Close()
	sw := tar.NewWriter(&save)
	file(sw, "layer.tar", 0644, layer.Bytes())
	file(sw, "config.json", 0644, []byte(`{"architecture":"amd64","os":"linux","config":{"Cmd":["/serve"],"Env":["FROM_IMAGE=1"],"ExposedPorts":{"3000/tcp":{}}}}`))
	file(sw, "manifest.json", 0644, []byte(`[{"Config":"config.json","Layers":["layer.tar"]}]`))
	sw.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "save.tar"), save.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1 $2\" = \"save mine:1\" ] || { echo \"no such image: $2\" >&2; exit 1; }\nexec cat %q\n", filepath.Join(dir, "save.tar"))
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sent = &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, key, _ := r.BasicAuth()
		path := r.URL.Path
		if strings.HasPrefix(path, "/layer/") {
			path = "/layer"
		}
		*sent = append(*sent, r.Method+" "+path+"?"+r.URL.RawQuery+" "+key)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET":
			w.WriteHeader(404)
		case path == "/layer":
			json.NewEncoder(w).Encode(ct.ImageLayer{ID: "l"})
		default:
			json.NewEncoder(w).Encode(ct.Artifact{ID: "pushed"})
		}
	}))
	t.Cleanup(srv.Close)
	prev := clusterConf
	clusterConf = &cfg.Cluster{Name: "test", ImageURL: srv.URL, Key: "flynn_pat_mine"}
	t.Cleanup(func() { clusterConf = prev })
	return sent
}

// CORE-90: release:add was for cluster admins, and its image could not run on a cluster of
// today.
func TestAUserAddsARelease(t *testing.T) {
	withApp(t, "shop")
	sent := fakeDocker(t)
	write := func(content string) string {
		f := filepath.Join(t.TempDir(), "release.json")
		if err := os.WriteFile(f, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	web := map[string]ct.ProcessType{"web": {Args: []string{"run"}}}
	const file = `{"id":"r9","app_id":"a9","env":{"A":"1"},"processes":{"web":{"args":["run"]}}}`
	for name, tc := range map[string]struct {
		argv   []string
		images []string
		env    map[string]string
		procs  map[string]ct.ProcessType
		pushed bool
	}{
		"image and file":       {[]string{"-f", write(file), "mine:1"}, []string{"pushed"}, map[string]string{"A": "1"}, web, true},
		"with the type":        {[]string{"-t", "docker", "-f", write(file), "mine:1"}, []string{"pushed"}, map[string]string{"A": "1"}, web, true},
		"file, current image":  {[]string{"-f", write(file)}, []string{"image-of-r2"}, map[string]string{"A": "1"}, web, false},
		"file that names one":  {[]string{"-f", write(`{"artifacts":["image-of-r1"],"processes":{"web":{"args":["run"]}}}`)}, []string{"image-of-r1"}, nil, web, false},
		"only an image":        {[]string{"mine:1"}, []string{"pushed"}, nil, nil, true},
		"image, file with env": {[]string{"-f", write(`{"env":{"A":"1"}}`), "mine:1"}, []string{"pushed"}, map[string]string{"A": "1"}, nil, true},
	} {
		*sent = nil
		out := captureLog(t)
		c := &addClient{}
		if err := runReleaseAdd(parseDelete(t, append([]string{"release:add"}, tc.argv...)...), c); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(c.created) != 1 || len(c.deployed) != 1 || c.deployed[0] != c.created[0].ID || !strings.Contains(out.String(), "Created release "+c.created[0].ID) {
			t.Errorf("%s: created %v, deployed %v, output %q", name, c.created, c.deployed, out)
			continue
		}
		r := c.created[0]
		if !reflect.DeepEqual(r.ArtifactIDs, tc.images) || len(r.Env) != len(tc.env) || r.Env["A"] != tc.env["A"] || r.Env["OF"] != "" {
			t.Errorf("%s: %+v", name, r)
		}
		if tc.procs != nil && !reflect.DeepEqual(r.Processes["web"].Args, tc.procs["web"].Args) || tc.procs != nil && len(r.Processes) != 1 {
			t.Errorf("%s: processes %+v", name, r.Processes)
		}
		if tc.procs == nil {
			if p := r.Processes["app"]; len(r.Processes) != 1 || !reflect.DeepEqual(p.Args, []string{"/serve"}) || len(p.Ports) != 1 || p.Ports[0].Port != 3000 {
				t.Errorf("%s: processes %+v", name, r.Processes)
			}
		}
		want := []string(nil)
		if tc.pushed {
			want = []string{"GET /layer?app=a1 flynn_pat_mine", "POST /layer?app=a1 flynn_pat_mine", "POST /artifact?app=a1 flynn_pat_mine"}
		}
		if !reflect.DeepEqual([]string(*sent), want) {
			t.Errorf("%s: sent %v, want %v", name, *sent, want)
		}
	}
}

func TestReleaseAddRefuses(t *testing.T) {
	withApp(t, "shop")
	sent := fakeDocker(t)
	file := func(content string) string {
		f := filepath.Join(t.TempDir(), "release.json")
		if err := os.WriteFile(f, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	for name, tc := range map[string]struct {
		argv   []string
		client *addClient
		want   string
	}{
		"nothing":                    {nil, &addClient{}, "name a Docker image"},
		"the URL of a registry":      {[]string{"https://registry.hub.docker.com?name=flynn/x&id=1"}, &addClient{}, "docker pull"},
		"another type":               {[]string{"-t", "tar", "mine:1"}, &addClient{}, "tar"},
		"two images":                 {[]string{"-f", file(`{"artifacts":["x"]}`), "mine:1"}, &addClient{}, "artifacts"},
		"a field that is none":       {[]string{"-f", file(`{"proceses":{}}`)}, &addClient{}, "proceses"},
		"a field of a process":       {[]string{"-f", file(`{"processes":{"web":{"comand":"x"}}}`), "mine:1"}, &addClient{}, "comand"},
		"no image yet":               {[]string{"-f", file(`{}`)}, &addClient{none: true}, "no release yet"},
		"the image of another app":   {[]string{"-f", file(`{}`)}, &addClient{otherOwner: "a2"}, "belongs to another app"},
		"an image that docker lacks": {[]string{"theirs:1"}, &addClient{}, "exit status 1"},
	} {
		*sent = nil
		captureLog(t)
		err := runReleaseAdd(parseDelete(t, append([]string{"release:add"}, tc.argv...)...), tc.client)
		if err == nil || !strings.Contains(err.Error(), tc.want) || len(tc.client.created) != 0 || len(*sent) != 0 {
			t.Errorf("%s: %v, created %v, sent %v", name, err, tc.client.created, *sent)
		}
	}
	// Who may make a release and not deploy it is told that it is there.
	captureLog(t)
	c := &addClient{refuse: errNotForUsers}
	err := runReleaseAdd(parseDelete(t, "release:add", "-f", file(`{}`)), c)
	if err == nil || len(c.created) != 1 || !strings.Contains(err.Error(), "release "+c.created[0].ID+" was created, but not deployed") {
		t.Errorf("a refused deploy: %v", err)
	}
}
