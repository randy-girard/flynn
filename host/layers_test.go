package main

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
	volumemanager "github.com/randy-girard/flynn/host/volume/manager"
	"github.com/randy-girard/flynn/pkg/random"
)

// gate lets a step wait until the test opens it. A nil gate is open.
type gate struct {
	ch   chan struct{}
	once sync.Once
}

func newGate() *gate { return &gate{ch: make(chan struct{})} }

func (g *gate) wait() {
	if g != nil {
		<-g.ch
	}
}

func (g *gate) open() {
	if g != nil {
		g.once.Do(func() { close(g.ch) })
	}
}

// layerProvider takes as long as its gates for an image layer and for the writable layer
// of a job. The writable layer fails then: these jobs do not need to run.
type layerProvider struct {
	volume.Provider
	dir              string // where the next volume is
	unpack, writable *gate
	runs             bool // the writable layer does not fail
}

func (*layerProvider) Kind() string                                       { return "layers" }
func (*layerProvider) MarshalGlobalState() (json.RawMessage, error)       { return []byte("{}"), nil }
func (*layerProvider) MarshalVolumeState(string) (json.RawMessage, error) { return []byte("{}"), nil }
func (*layerProvider) DestroyVolume(volume.Volume) error                  { return nil }
func (p *layerProvider) ImportFilesystem(fs *volume.Filesystem) (volume.Volume, error) {
	if fs.Type != volume.VolumeTypeSquashfs {
		p.writable.wait()
		if p.runs {
			return &layerVolume{p: p, dir: p.dir, info: fs.Info()}, nil
		}
		return nil, errors.New("no writable layer in this test")
	}
	p.unpack.wait()
	if _, err := io.Copy(io.Discard, fs.Data); err != nil {
		return nil, err
	}
	return &layerVolume{p: p, dir: p.dir, info: fs.Info()}, nil
}

type layerVolume struct {
	volume.Volume
	p    *layerProvider
	dir  string
	info *volume.Info
}

func (v *layerVolume) Info() *volume.Info        { return v.info }
func (v *layerVolume) Provider() volume.Provider { return v.p }
func (v *layerVolume) Location() string          { return v.dir }

// CORE-101: a job is "starting" also while its host fetches and unpacks image layers. The
// host says so again and again until they are there, and not when the start hangs after it.
func TestHostReportsThatAJobWaitsForImageLayers(t *testing.T) {
	defer func(d time.Duration) { layerReportEvery = d }(layerReportEvery)
	layerReportEvery = 20 * time.Millisecond
	data := []byte("a layer")
	sum := sha512.Sum512_256(data)

	for name, c := range map[string]struct {
		fetch, unpack *gate // of the job's own layer
		other         *gate // another image is unpacked, the layer of the job is there
		writable      bool  // after the fetch the volume manager hangs with another job
		waits         bool
	}{
		"slow to fetch":                      {fetch: newGate(), waits: true},
		"slow to unpack":                     {unpack: newGate(), waits: true},
		"the host unpacks a layer of others": {other: newGate(), waits: true},
		"hangs with its layers in place":     {},
		"the host hangs after the fetch":     {fetch: newGate(), writable: true, waits: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c.fetch.wait()
				w.Write(data)
			}))
			defer srv.Close()
			tmpfs := filepath.Join(t.TempDir(), "tmpfs")
			if err := os.WriteFile(tmpfs, nil, 0600); err != nil {
				t.Fatal(err)
			}
			p := &layerProvider{dir: t.TempDir(), writable: newGate()}
			log := log15.New()
			log.SetHandler(log15.DiscardHandler())
			vman := volumemanager.New(filepath.Join(t.TempDir(), "volumes.bolt"), log, func() (volume.Provider, error) { return p, nil })
			if err := vman.OpenDB(); err != nil {
				t.Fatal(err)
			}
			defer vman.CloseDB()
			state := NewState("h1", filepath.Join(t.TempDir(), "state.bolt"))
			if err := state.OpenDB(); err != nil {
				t.Fatal(err)
			}
			defer state.CloseDB()
			l := &LibcontainerBackend{
				LibcontainerConfig: &LibcontainerConfig{State: state, VolManager: vman, Logger: log, PartitionCGroups: map[string]int64{"system": 1}},
				httpClient:         srv.Client(),
				defaultTmpfs:       &Tmpfs{Path: tmpfs},
			}
			layer := func(id string) *volume.Filesystem {
				return &volume.Filesystem{ID: id, Data: bytes.NewReader(data), Size: int64(len(data)), Type: volume.VolumeTypeSquashfs}
			}
			job := &host.Job{
				ID:        "h1-" + random.UUID(),
				Partition: "system",
				Config:    host.ContainerConfig{HostNetwork: true, Env: map[string]string{"DISCOVERD": "none"}},
				Mountspecs: []*host.Mountspec{{
					Type: host.MountspecTypeSquashfs, ID: random.UUID(), URL: srv.URL, Size: int64(len(data)),
					Hashes: map[string]string{"sha512_256": hex.EncodeToString(sum[:])},
				}},
			}
			if c.fetch == nil && c.unpack == nil {
				if _, err := vman.ImportFilesystem("default", layer(job.Mountspecs[0].ID)); err != nil {
					t.Fatal(err)
				}
			}
			p.unpack = c.unpack
			if c.other != nil {
				p.unpack = c.other
				go vman.ImportFilesystem("default", layer(random.UUID()))
				time.Sleep(50 * time.Millisecond)
			}
			events := state.AddListener(job.ID)
			reports := make(chan time.Time, 1000)
			go func() {
				for e := range events {
					if e.Event == host.JobEventLayers {
						reports <- *e.Job.LayersAt
					}
				}
			}()
			if err := state.AddJob(job); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				done <- l.Run(job, nil, nil)
			}()
			openAll := func() {
				for _, g := range []*gate{c.fetch, c.unpack, c.other} {
					g.open()
				}
			}
			defer func() {
				openAll()
				p.writable.open()
				<-ended
			}()

			if c.waits {
				for i := 0; i < 3; i++ {
					select {
					case <-reports:
					case err := <-done:
						t.Fatalf("the start has ended: %v", err)
					case <-time.After(5 * time.Second):
						t.Fatalf("%d reports, and no more", i)
					}
				}
				if at := state.GetJob(job.ID).LayersAt; at == nil || time.Since(*at) > 5*time.Second {
					t.Fatalf("the state says %v", at)
				}
			}
			if c.writable {
				go vman.ImportFilesystem("default", &volume.Filesystem{ID: random.UUID(), Type: volume.VolumeTypeExt2})
				time.Sleep(50 * time.Millisecond)
			}
			openAll()
			// The start hangs now for another reason.
			time.Sleep(200 * time.Millisecond)
			before := state.GetJob(job.ID).LayersAt
			time.Sleep(200 * time.Millisecond)
			after := state.GetJob(job.ID)
			if after.Status != host.StatusStarting {
				t.Fatalf("status %s", after.Status)
			}
			if c.waits && !after.LayersAt.Equal(*before) || !c.waits && after.LayersAt != nil {
				t.Fatalf("a start that hangs still waits for layers: %v, then %v", before, after.LayersAt)
			}
			p.writable.open()
			if err := <-done; err == nil {
				t.Fatal("no error")
			}
			// Nothing is said about a job that has ended.
			state.SetLayersAt(job.ID, time.Now().Add(time.Hour))
			if at := state.GetJob(job.ID).LayersAt; at != nil && time.Until(*at) > 0 {
				t.Fatal("a report about a job that is over")
			}
			state.SetLayersAt("h1-unknown", time.Now())
		})
	}
}

// An image with many layers is copied together before the job starts. That is a time of its
// layers too, however long it takes.
func TestHostReportsThatLayersArePutTogether(t *testing.T) {
	defer func(d time.Duration) { layerReportEvery = d }(layerReportEvery)
	layerReportEvery = time.Millisecond
	log := log15.New()
	log.SetHandler(log15.DiscardHandler())
	tmpfs := filepath.Join(t.TempDir(), "tmpfs")
	if err := os.WriteFile(tmpfs, nil, 0600); err != nil {
		t.Fatal(err)
	}
	p := &layerProvider{runs: true}
	vman := volumemanager.New(filepath.Join(t.TempDir(), "volumes.bolt"), log, func() (volume.Provider, error) { return p, nil })
	if err := vman.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer vman.CloseDB()
	state := NewState("h1", filepath.Join(t.TempDir(), "state.bolt"))
	if err := state.OpenDB(); err != nil {
		t.Fatal(err)
	}
	defer state.CloseDB()
	l := &LibcontainerBackend{
		LibcontainerConfig: &LibcontainerConfig{State: state, VolManager: vman, Logger: log},
		defaultTmpfs:       &Tmpfs{Path: tmpfs},
	}
	job := &host.Job{ID: "h1-" + random.UUID(), Partition: "system"}
	for i := 0; i <= maxDirectOverlayLayers; i++ {
		p.dir = t.TempDir()
		for f := 0; i == 0 && f < 5000; f++ {
			if err := os.WriteFile(filepath.Join(p.dir, strconv.Itoa(f)), nil, 0644); err != nil {
				t.Fatal(err)
			}
		}
		id := random.UUID()
		if _, err := vman.ImportFilesystem("default", &volume.Filesystem{ID: id, Data: bytes.NewReader(nil), Type: volume.VolumeTypeSquashfs}); err != nil {
			t.Fatal(err)
		}
		job.Mountspecs = append(job.Mountspecs, &host.Mountspec{Type: host.MountspecTypeSquashfs, ID: id})
	}
	p.dir = t.TempDir()
	if err := state.AddJob(job); err != nil {
		t.Fatal(err)
	}
	// The overlays need root, and a file system that takes them: only the copy matters here.
	stop := l.reportLayers(job.ID)
	defer stop()
	root := t.TempDir()
	_, err := l.setupRootOverlay(root, t.TempDir(), job, nil)
	defer unmountUnder(root)
	if state.GetJob(job.ID).LayersAt == nil {
		t.Fatalf("no report (%v)", err)
	}
}
