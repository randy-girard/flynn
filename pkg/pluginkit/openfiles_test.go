//go:build !windows

package pluginkit

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The limit is for the child processes: the Go runtime gives them back the one that
// the process started with, unless the program sets it.
func TestRaiseOpenFilesLimitIsForChildProcesses(t *testing.T) {
	if os.Getenv("OPEN_FILES_TEST") != "" {
		if err := RaiseOpenFilesLimit(); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", "-c", "echo limit=$(ulimit -Sn)").Output()
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout.Write(out)
		return
	}
	cmd := exec.Command("sh", "-c", `ulimit -Sn 1024 && ulimit -Hn 4096 && exec "$0" -test.run='^TestRaiseOpenFilesLimitIsForChildProcesses$'`, os.Args[0])
	cmd.Env = append(os.Environ(), "OPEN_FILES_TEST=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if !strings.Contains(string(out), "limit=4096\n") {
		t.Fatalf("a child process has %s, want limit=4096", strings.TrimSpace(string(out)))
	}
}
