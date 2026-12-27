package volumemanager

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/inconshreveable/log15"
	"github.com/randy-girard/flynn/host/volume"
)

type busyProvider struct{ volume.Provider }

func (busyProvider) CreateSnapshot(volume.Volume) (volume.Volume, error) {
	return nil, errors.New("busy")
}

type busyVolume struct{ volume.Volume }

func (busyVolume) Provider() volume.Provider { return busyProvider{} }

// CORE-71: after a host update that failed the database is opened again, while requests
// for volumes are there. The two took the locks in a different order and waited for each
// other for ever.
func TestOpenAgainDuringVolumeOperations(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "volumes.bolt"), log15.New(), func() (volume.Provider, error) { return nil, nil })
	m.volumes["v"] = busyVolume{}
	stop := make(chan struct{})
	defer close(stop)
	for i := 0; i < 8; i++ {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
					m.CreateSnapshot("v")
				}
			}
		}()
	}
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 100; i++ {
			if err := m.OpenDB(); err != nil {
				done <- err
				return
			}
			if err := m.CloseDB(); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("OpenDB and a volume operation wait for each other")
	}
}

func TestOpenAnOpenDatabase(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "volumes.bolt"), log15.New(), func() (volume.Provider, error) { return nil, nil })
	defer m.CloseDB()
	for i := 0; i < 2; i++ {
		if err := m.OpenDB(); err != nil {
			t.Fatalf("time %d: %v", i, err)
		}
	}
}
