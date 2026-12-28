package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// DATA-167, seen live: the host of a database primary was lost while an app waited for an
// answer. The follower took over after 3 minutes, and the app waited on its old connection for
// as long as TCP tries, which is about 15 minutes, or 2 hours when it only reads.
func TestAJobGivesUpAPeerThatIsGone(t *testing.T) {
	limits := jobTCPLimits()
	n := func(name string) (v int) {
		if _, err := fmt.Sscan(limits["net.ipv4."+name], &v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return v
	}
	var sends time.Duration
	for i, wait := 0, 200*time.Millisecond; i <= n("tcp_retries2"); i, wait = i+1, min(2*wait, 2*time.Minute) {
		sends += wait
	}
	idle := time.Duration(n("tcp_keepalive_time")+n("tcp_keepalive_intvl")*n("tcp_keepalive_probes")) * time.Second
	// RFC 1122 wants at least 100 seconds, and a failover takes 3 minutes.
	for what, d := range map[string]time.Duration{"a connection that sends": sends, "one that waits": idle} {
		if d < 100*time.Second || d > 3*time.Minute {
			t.Errorf("%s gives up after %s", what, d)
		}
	}

	// Jobs with their own network get them, and a job with that of the host does not.
	src, err := os.ReadFile("libcontainer_backend.go")
	if err != nil {
		t.Fatal(err)
	}
	_, own, _ := strings.Cut(string(src), "config.Namespaces = append(config.Namespaces, configs.Namespace{Type: configs.NEWNET})\n")
	if !strings.HasPrefix(strings.TrimSpace(own), "config.Sysctl = jobTCPLimits()") || strings.Count(string(src), "config.Sysctl") != 1 {
		t.Error("the limits are not set right where a job gets its own network")
	}

	// A job does not start when one of them cannot be written. A user job has a user namespace.
	script := "set -e\n"
	for name, value := range limits {
		file := "/proc/sys/" + strings.ReplaceAll(name, ".", "/")
		script += fmt.Sprintf("echo %s > %s; test \"$(cat %s)\" = %s\n", value, file, file, value)
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: 0, Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: 0, Size: 1}},
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("write them in a user namespace: %v %s", err, out)
	}
}
