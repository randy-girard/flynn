package backup

import (
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httpclient"
	"github.com/randy-girard/flynn/pkg/shutdown"
)

// slowClient has a database dump that does not end.
type slowClient struct{ fakeClient }

func (slowClient) RunJobAttached(string, *ct.NewJob) (httpclient.ReadWriteCloser, error) {
	os.Stdout.WriteString("dumping\n")
	select {}
}

// This is flynn-host backup in a process of its own, for the tests below.
func TestInterruptedBackupProcess(t *testing.T) {
	path, ok := os.LookupEnv("TEST_BACKUP_FILE")
	if !ok {
		t.Skip("only for the tests below")
	}
	if os.Getenv("TEST_BACKUP_FAST") != "" {
		if err := WriteFile(newFakeClient(), path, os.Stderr, nil); err != nil {
			t.Fatal(err)
		}
		shutdown.Exit() // as at the end of each command of flynn
	}
	if os.Getenv("TEST_BACKUP_NOHUP") != "" {
		signal.Ignore(syscall.SIGHUP)
	}
	t.Fatal(WriteFile(slowClient{newFakeClient()}, path, os.Stderr, nil))
}

func TestAFinishedBackupIsNotInterrupted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cluster.tar")
	cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptedBackupProcess$")
	cmd.Env = append(os.Environ(), "TEST_BACKUP_FILE="+path, "TEST_BACKUP_FAST=1")
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "interrupted") {
		t.Errorf("%v: %s", err, out)
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		t.Errorf("the backup: %v, %v", fi, err)
	}
}

// CORE-119: the unfinished file has the secrets of the cluster, and is as big as its blobs.
func TestAnInterruptedBackupLeavesNoFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sig    syscall.Signal
		stdout bool
		nohup  bool
	}{
		{name: "Ctrl-C", sig: syscall.SIGINT},
		{name: "kill", sig: syscall.SIGTERM},
		{name: "a lost terminal", sig: syscall.SIGHUP},
		{name: "a lost terminal, with nohup", sig: syscall.SIGHUP, nohup: true},
		{name: "to stdout", sig: syscall.SIGTERM, stdout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "cluster.tar")
			if err := os.WriteFile(path, []byte("the last backup"), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptedBackupProcess$")
			cmd.Env = append(os.Environ(), "TEST_BACKUP_FILE="+path)
			if tc.stdout {
				cmd.Env = append(cmd.Env, "TEST_BACKUP_FILE=")
			}
			if tc.nohup {
				cmd.Env = append(cmd.Env, "TEST_BACKUP_NOHUP=1")
			}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Process.Kill()
			dumping, ended := make(chan struct{}), make(chan error, 1)
			go func() {
				var out []byte
				buf := make([]byte, 4096)
				for !strings.Contains(string(out), "dumping") {
					n, err := stdout.Read(buf)
					if err != nil {
						break
					}
					out = append(out, buf[:n]...)
				}
				close(dumping)
				io.Copy(io.Discard, stdout)
				ended <- cmd.Wait()
			}()
			files := func() (names []string) {
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					names = append(names, e.Name())
				}
				return names
			}
			select {
			case <-dumping:
			case <-time.After(10 * time.Second):
				t.Fatal("the backup did not start")
			}
			if got := files(); !tc.stdout && len(got) != 2 {
				t.Fatalf("in the middle of the backup there is %v", got)
			}
			cmd.Process.Signal(tc.sig)
			if tc.nohup {
				select {
				case err := <-ended:
					t.Fatalf("the backup did not go on: %v", err)
				case <-time.After(300 * time.Millisecond):
				}
				cmd.Process.Signal(syscall.SIGTERM)
			}
			select {
			case err = <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("the backup did not stop")
			}
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || !strings.Contains(stderr.String(), "interrupted") {
				t.Errorf("the backup ended with %v and %q", err, stderr.String())
			}
			if got := files(); len(got) != 1 {
				t.Errorf("the backup left %v", got)
			}
			if last, _ := os.ReadFile(path); string(last) != "the last backup" {
				t.Errorf("the last backup is %q", last)
			}
		})
	}
}
