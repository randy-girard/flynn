//go:build linux

package containerinit

import (
	"sort"
	"strings"
	"syscall"
	"testing"
)

func TestAppExitStatus(t *testing.T) {
	exited := func(code int) syscall.WaitStatus { return syscall.WaitStatus(code << 8) }
	killed := func(sig syscall.Signal) syscall.WaitStatus { return syscall.WaitStatus(sig) }
	for _, tc := range []struct {
		name      string
		ws        syscall.WaitStatus
		forwarded bool
		want      int
	}{
		{"clean exit", exited(0), false, 0},
		{"non-zero exit", exited(3), false, 3},
		{"non-zero exit after stop", exited(1), true, 1},
		{"stopped by forwarded SIGTERM", killed(syscall.SIGTERM), true, 0},
		{"stopped by forwarded SIGKILL", killed(syscall.SIGKILL), true, 0},
		{"killed from outside", killed(syscall.SIGKILL), false, 137},
		{"segfault", killed(syscall.SIGSEGV), false, 139},
	} {
		if got := appExitStatus(tc.ws, tc.forwarded, tc.forwarded, false); got != tc.want {
			t.Errorf("%s: appExitStatus = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A stop is no success for a command that has to run to its end (EDGE-126). 143 and not
// 137: flynn-host takes that for the kernel's OOM kill.
func TestAStoppedCommandDidNotSucceed(t *testing.T) {
	exited := func(code int) syscall.WaitStatus { return syscall.WaitStatus(code << 8) }
	killed := func(sig syscall.Signal) syscall.WaitStatus { return syscall.WaitStatus(sig) }
	for _, tc := range []struct {
		name               string
		ws                 syscall.WaitStatus
		forwarded, stopped bool
		want               int
	}{
		{"it ends", exited(0), false, false, 0},
		{"it fails", exited(3), false, false, 3},
		{"a signal that is no stop", exited(0), true, false, 0},
		{"it dies from one", killed(syscall.SIGHUP), true, false, 143},
		{"stopped", killed(syscall.SIGTERM), true, true, 143},
		{"stopped by force", killed(syscall.SIGKILL), true, true, 143},
		{"it catches the stop and says 0", exited(0), true, true, 143},
		{"it catches the stop and says 1", exited(1), true, true, 1},
		{"killed from outside", killed(syscall.SIGKILL), false, false, 137},
	} {
		if got := appExitStatus(tc.ws, tc.forwarded, tc.stopped, true); got != tc.want {
			t.Errorf("%s: appExitStatus = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestChildEnvHidesDiscoverdForUserJobs(t *testing.T) {
	got := childEnv(map[string]string{
		"PATH":               "/bin",
		"DISCOVERD":          "http://50.116.33.9:1111",
		"DISCOVERD_AUTH_KEY": "disc-secret",
		HideDiscoverdEnv:     "1",
		"CURSOR_API_KEY":     "keep-me",
		"EXTERNAL_IP":        "100.64.0.10",
	})
	sort.Strings(got)
	joined := strings.Join(got, ",")
	if strings.Contains(joined, "DISCOVERD=") || strings.Contains(joined, "DISCOVERD_AUTH_KEY=") || strings.Contains(joined, HideDiscoverdEnv) {
		t.Fatalf("user child env leaked discoverd: %v", got)
	}
	want := []string{"CURSOR_API_KEY=keep-me", "EXTERNAL_IP=100.64.0.10", "PATH=/bin"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestChildEnvHidesDiscoverdWhenHostRegisters(t *testing.T) {
	got := childEnv(map[string]string{
		"DISCOVERD":           "http://100.64.57.1:1111",
		"DISCOVERD_AUTH_KEY":  "disc-secret",
		HostRegistersServices: "1",
		"PATH":                "/bin",
	})
	sort.Strings(got)
	joined := strings.Join(got, ",")
	if strings.Contains(joined, "DISCOVERD=") || strings.Contains(joined, "DISCOVERD_AUTH_KEY=") || strings.Contains(joined, HostRegistersServices) {
		t.Fatalf("host-registered jobs must not leak discoverd: %v", got)
	}
}

func TestChildEnvKeepsDiscoverdForSystemJobs(t *testing.T) {
	got := childEnv(map[string]string{
		"DISCOVERD":          "http://50.116.33.9:1111",
		"DISCOVERD_AUTH_KEY": "disc-secret",
		"PATH":               "/bin",
	})
	sort.Strings(got)
	if strings.Join(got, ",") != "DISCOVERD=http://50.116.33.9:1111,DISCOVERD_AUTH_KEY=disc-secret,PATH=/bin" {
		t.Fatalf("system jobs must keep DISCOVERD and DISCOVERD_AUTH_KEY: %v", got)
	}
}

func TestDiscoverdClientFromEnvSetsAuthKey(t *testing.T) {
	t.Setenv("DISCOVERD_AUTH_KEY", "")
	c := discoverdClientFromEnv(map[string]string{
		"DISCOVERD":          "http://127.0.0.1:1111",
		"DISCOVERD_AUTH_KEY": "from-job-env",
	})
	if c.Key != "from-job-env" {
		t.Fatalf("Key=%q, want from-job-env (containerinit os.Environ does not carry job env)", c.Key)
	}
}
