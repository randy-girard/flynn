package secretskey

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestInMemory(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("only root can mount")
	}
	dir := t.TempDir()
	var st unix.Statfs_t
	must(t, unix.Statfs(dir, &st))
	if st.Type == unix.TMPFS_MAGIC {
		t.Skip("the temporary directory is in memory")
	}
	s := NewStore(filepath.Join(dir, "secrets-key"), filepath.Join(dir, "run"))
	defer unix.Unmount(s.memoryDir, unix.MNT_DETACH)
	// The second time it is one already: another mount would hide the keys of the jobs.
	for i := 0; i < 2; i++ {
		must(t, s.Publish())
	}
	must(t, unix.Statfs(s.memoryDir, &st))
	if st.Type != unix.TMPFS_MAGIC {
		t.Errorf("the keys are on a file system of the type %x", st.Type)
	}
	set := NewSet(newKey(t))
	must(t, s.Put(set))
	must(t, s.Publish())
	if got := jobKeys(t, s); len(got) != 1 {
		t.Errorf("a job has the keys %v", got)
	}
	must(t, unix.Unmount(s.memoryDir, 0))
	if files, err := os.ReadDir(s.memoryDir); err != nil || len(files) > 0 {
		t.Errorf("on the disk, or mounted twice: %v, %v", files, err)
	}
}
