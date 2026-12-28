package backup

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/shutdown"
)

// TenantDumpNotice is printed for every cluster backup. Tenant dumps live in
// the blobstore and are not part of the tarball.
const TenantDumpNotice = "Tenant database dumps are in the blobstore under backups/ and are not applied by cluster restore. Tenant volumes are not in this tarball."

// WriteFile creates a cluster backup at path (stdout when path is empty).
// The tarball holds the cluster root secrets, so the file is owner-only, also
// when it is encrypted: it
// is written to a 0600 temp file beside path, synced and closed with the
// errors checked, then renamed into place. A failed backup never replaces an
// existing file. progress may be nil.
func WriteFile(client controller.Client, path string, stderr io.Writer, progress ProgressBar) error {
	fmt.Fprintln(stderr, "Creating cluster backup...")
	fmt.Fprintln(stderr, TenantDumpNotice)
	key, err := backupKey(client)
	if err != nil {
		return err
	}
	fmt.Fprint(stderr, keyNotice(key))
	if path == "" {
		finish := onInterrupt(func() {})
		err = run(client, key, os.Stdout, progress)
		finish()
	} else {
		err = WriteFileAtomic(path, func(w io.Writer) error {
			return run(client, key, w, progress)
		})
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(stderr, "Backup complete.")
	return nil
}

// keyNotice says what a restore of the backup needs.
func keyNotice(key *ct.SecretsBackupKey) string {
	if key.File == nil {
		return "WARNING: the backup is NOT encrypted. It has every secret of the cluster in clear text: keep it as safe as a password. See flynn-host secrets:enable.\n"
	}
	notice := "The backup is encrypted with the secrets key " + key.MasterKeyID + ". A restore needs that key.\n"
	if !key.KeySaved {
		notice += "WARNING: nobody has confirmed that the key is saved away from the cluster. When the hosts are lost, this backup is lost without it. Run flynn-host secrets:export-key, and then flynn-host secrets:key-saved.\n"
	}
	return notice
}

// WriteFileAtomic writes a file that may hold secrets (a cluster backup, an
// app export). write gets a 0600 temp file beside path; the temp file is then
// synced, closed and renamed over path, with every error returned. When write
// or any later step fails, or the process is told to stop, the temp file is
// removed and an existing file at path is left as it was. A path that names a device, a pipe, or an open fd
// (/dev/stdout, /dev/fd/N, /proc/self/fd/N) is written in place instead.
func WriteFileAtomic(path string, write func(io.Writer) error) error {
	var temp *os.File
	var mtx sync.Mutex
	finish := onInterrupt(func() {
		mtx.Lock() // for good, so that no file is made between here and the exit
		if temp != nil {
			temp.Close()
			os.Remove(temp.Name())
		}
	})
	defer finish()

	// A device or pipe (for example /dev/stdout) cannot be renamed over, and
	// an fd path (/dev/stdout redirected to a file) resolves to a regular file
	// whose directory is /dev. Both are written in place, as os.Create did.
	if fi, err := os.Stat(path); err == nil && (!fi.Mode().IsRegular() || isFdPath(path)) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			return err
		}
		if err := write(f); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}

	// CreateTemp opens with O_CREATE|O_EXCL and mode 0600.
	mtx.Lock()
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	temp = f
	mtx.Unlock()
	if err != nil {
		return err
	}
	tmp := f.Name()
	done := false
	defer func() {
		if !done {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := write(f); err != nil {
		return err
	}
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	done = true
	return nil
}

// onInterrupt calls abort when the process is told to stop (Ctrl-C, SIGTERM, or the terminal is
// gone) before finish is called. The process then exits with an error, not with the 0 of a server
// that was asked to stop.
func onInterrupt(abort func()) (finish func()) {
	var mtx sync.Mutex
	finished := false
	shutdown.BeforeExit(func() {
		mtx.Lock()
		defer mtx.Unlock()
		if finished {
			return
		}
		abort()
		fmt.Fprintln(os.Stderr, "\ninterrupted, the file is not complete")
		shutdown.Fail()
	})
	// pkg/shutdown leaves SIGHUP alone. With nohup it is ignored, and has to stay so.
	hup, done := make(chan os.Signal, 1), make(chan struct{})
	if !signal.Ignored(syscall.SIGHUP) {
		signal.Notify(hup, syscall.SIGHUP)
	}
	go func() {
		select {
		case <-hup:
			shutdown.Exit()
		case <-done:
		}
	}()
	return func() {
		signal.Stop(hup)
		close(done)
		mtx.Lock()
		finished = true
		mtx.Unlock()
	}
}

// isFdPath reports whether path names an already open file through /dev
// (/dev/stdout, /dev/fd/N) or /proc (/proc/self/fd/N).
func isFdPath(path string) bool {
	clean := filepath.Clean(path)
	return strings.HasPrefix(clean, "/dev/") || strings.HasPrefix(clean, "/proc/")
}
