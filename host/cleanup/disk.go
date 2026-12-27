package cleanup

import (
	"os"
	"path/filepath"
	"strings"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/host/volume"
)

const (
	ImageTmpDir    = "/var/lib/flynn/image/tmp"
	ImageMntDir    = "/var/lib/flynn/image/mnt"
	LayerCacheDir  = "/var/lib/flynn/layer-cache"
	LayerCacheSuff = ".squashfs"
)

// ImageData removes orphaned per-job image material and unreferenced layer-cache
// files on the local host filesystem. hostID must be this machine's host ID.
// Only image directories for jobs owned by hostID are considered for removal.
// Layer-cache squashfs files that have a builder .json sidecar are kept even
// when no live job or squashfs volume references them.
//
// live is checked immediately before a directory is removed. The jobs snapshot
// is taken before the scan, and flynn-host runs that scan as soon as it starts
// listening. A job created in that window is absent from the snapshot; deleting
// its mount makes the following runc start fail with "rootfs does not exist".
func ImageData(hostID string, jobs map[string]host.ActiveJob, vols []*volume.Info, live func(jobID string) bool) error {
	keepJobs := keepJobIDs(jobs)
	keepLayers := keepLayerIDs(jobs, vols)

	for _, base := range []string{ImageTmpDir, ImageMntDir} {
		entries, err := os.ReadDir(base)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		for _, name := range orphanImageDirs(entries, keepJobs, hostID) {
			if jobAppearedSinceSnapshot(name, live) {
				continue
			}
			path := filepath.Join(base, name)
			// A leaked job leaves its overlay mounted here. That mount holds
			// the ext2 zvol open, so ZFS reports "dataset is busy".
			unmountTree(path)
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
	}

	cacheEntries, err := os.ReadDir(LayerCacheDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	removeLayers(LayerCacheDir, unreferencedLayerIDs(cacheEntries, keepLayers))
	return nil
}

// removeLayers deletes the squashfs of each ID from dir. A layer that has a
// builder sidecar by now was finished after the directory was read, so it stays.
func removeLayers(dir string, ids []string) {
	for _, id := range ids {
		if _, err := os.Lstat(filepath.Join(dir, id+".json")); err == nil {
			continue
		}
		_ = os.Remove(filepath.Join(dir, id+LayerCacheSuff))
	}
}

func keepJobIDs(jobs map[string]host.ActiveJob) map[string]struct{} {
	keep := make(map[string]struct{}, len(jobs))
	for id, j := range jobs {
		if j.Status == host.StatusRunning || j.Status == host.StatusStarting {
			keep[id] = struct{}{}
		}
	}
	return keep
}

func keepLayerIDs(jobs map[string]host.ActiveJob, vols []*volume.Info) map[string]struct{} {
	keep := make(map[string]struct{})
	for _, v := range vols {
		if v.Type == volume.VolumeTypeSquashfs {
			keep[v.ID] = struct{}{}
		}
	}
	for _, j := range jobs {
		if j.Job == nil {
			continue
		}
		if j.Status == host.StatusDone {
			continue
		}
		for _, m := range j.Job.Mountspecs {
			if m.Type == host.MountspecTypeSquashfs && m.ID != "" {
				keep[m.ID] = struct{}{}
			}
		}
	}
	return keep
}

// jobAppearedSinceSnapshot is true when id was created after the cleanup
// snapshot. A nil live function means the caller has no newer view.
func jobAppearedSinceSnapshot(id string, live func(jobID string) bool) bool {
	return live != nil && live(id)
}

func orphanImageDirs(entries []os.DirEntry, keep map[string]struct{}, hostID string) []string {
	var orphans []string
	hostPrefix := hostID + "-"
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if !strings.HasPrefix(e.Name(), hostPrefix) {
			continue
		}
		if _, ok := keep[e.Name()]; ok {
			continue
		}
		orphans = append(orphans, e.Name())
	}
	return orphans
}

func unreferencedLayerIDs(entries []os.DirEntry, keep map[string]struct{}) []string {
	// Builder writes {id}.json next to {id}.squashfs. Those blobs are the
	// release payload: no running job mounts them after flynn-builder
	// finishes, so a keep-set of live jobs/volumes would delete them and
	// images.json would list layers that package_layers cannot upload.
	pinned := builderPinnedLayerIDs(entries)
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, LayerCacheSuff) {
			continue
		}
		id := strings.TrimSuffix(name, LayerCacheSuff)
		if _, ok := keep[id]; ok {
			continue
		}
		if _, ok := pinned[id]; ok {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

func builderPinnedLayerIDs(entries []os.DirEntry) map[string]struct{} {
	pinned := make(map[string]struct{})
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".json") && !e.IsDir() {
			pinned[strings.TrimSuffix(name, ".json")] = struct{}{}
		}
	}
	return pinned
}
