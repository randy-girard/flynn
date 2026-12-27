package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// On a busy host buildkitd needs longer than the two seconds that the script
// of moby/buildkit gives it. The build failed then (NEW-209).
func TestBuildWaitsForASlowBuildkitd(t *testing.T) {
	image, err := os.ReadFile("../../dockerbuilder/img/buildctl-daemonless.sh")
	if err != nil {
		t.Fatal(err)
	}
	if string(image) != buildctlDaemonlessScript {
		t.Error("the script in dockerbuilder/img and the one in dockerbuilder_bootstrap.go are not the same")
	}
	dir := t.TempDir()
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	stub("run.sh", buildctlDaemonlessScript)
	stub("sleep", "exit 0\n")
	stub("buildkitd", "exec /bin/sleep 60\n")
	stub("buildctl", `case "$*" in
*"debug workers"*) echo x >>`+dir+`/tries; [ $(wc -l <`+dir+`/tries) -gt 40 ] ;;
*) echo built ;;
esac
`)
	cmd := exec.Command("sh", filepath.Join(dir, "run.sh"), "build")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "XDG_RUNTIME_DIR="+dir, "ROOTLESSKIT=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
