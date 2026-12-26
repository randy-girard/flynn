package zfs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/randy-girard/flynn/host/volume"
)

// NEW-82: volumes from before the host recorded a size have their limit only
// in ZFS.
func TestRestoredVolumeTellsItsRefquota(t *testing.T) {
	for _, tc := range []struct {
		name string
		info volume.Info
		zfs  string // what the read of the refquota does
		want int64
	}{
		{"recorded", volume.Info{Type: volume.VolumeTypeData, Size: 5}, "echo 7", 5},
		{"only in zfs", volume.Info{Type: volume.VolumeTypeData}, "echo 10737418240", 10737418240},
		{"from before volumes had a type", volume.Info{}, "echo 10737418240", 10737418240},
		{"no limit", volume.Info{Type: volume.VolumeTypeData}, "echo 0", 0},
		{"snapshot", volume.Info{Type: volume.VolumeTypeData}, "echo -", 0},
		{"zfs fails", volume.Info{Type: volume.VolumeTypeData}, "echo 7; exit 1", 0},
		{"image layer", volume.Info{Type: volume.VolumeTypeSquashfs}, "echo 7", 0},
	} {
		// "get all" is the dataset, and "mount" mounts it.
		dir := t.TempDir()
		script := "#!/bin/sh\ncase \"$1 $2 $4\" in\n\"get -Hpo refquota\") " + tc.zfs + " ;;\nesac\n"
		if err := os.WriteFile(filepath.Join(dir, "zfs"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		p := &Provider{volumes: map[string]*zfsVolume{}}
		info := tc.info
		info.ID = "v"
		data, err := json.Marshal(zfsVolumeRecord{Dataset: "pool/v", Basemount: filepath.Join(dir, "mnt")})
		if err != nil {
			t.Fatal(err)
		}
		v, err := p.RestoreVolumeState(&info, data)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := v.Info().Size; got != tc.want {
			t.Errorf("%s: size %d, want %d", tc.name, got, tc.want)
		}
	}
}
