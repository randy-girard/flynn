package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNativeCLIRejectsWrongOSMagic(t *testing.T) {
	dir := t.TempDir()
	elf := filepath.Join(dir, "elf")
	if err := os.WriteFile(elf, []byte{0x7f, 'E', 'L', 'F'}, 0755); err != nil {
		t.Fatal(err)
	}
	macho := filepath.Join(dir, "macho")
	if err := os.WriteFile(macho, []byte{0xcf, 0xfa, 0xed, 0xfe}, 0755); err != nil {
		t.Fatal(err)
	}
	switch runtime.GOOS {
	case "darwin":
		if nativeCLI(elf) {
			t.Fatal("linux ELF must not be a macOS git credential helper")
		}
		if !nativeCLI(macho) {
			t.Fatal("Mach-O flynn must be accepted on darwin")
		}
	case "linux":
		if !nativeCLI(elf) {
			t.Fatal("ELF flynn must be accepted on linux")
		}
		if nativeCLI(macho) {
			t.Fatal("Mach-O must not be a linux git credential helper")
		}
	}
}

func TestGitCredentialHelperPrefersSiblingNativeCLI(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native magic checks are OS-specific")
	}
	dir := t.TempDir()
	linux := filepath.Join(dir, "flynn-linux-arm64")
	if err := os.WriteFile(linux, []byte{0x7f, 'E', 'L', 'F'}, 0755); err != nil {
		t.Fatal(err)
	}
	nativeName := "flynn-" + runtime.GOOS + "-" + runtime.GOARCH
	native := filepath.Join(dir, nativeName)
	var magic []byte
	if runtime.GOOS == "darwin" {
		magic = []byte{0xcf, 0xfa, 0xed, 0xfe}
	} else {
		magic = []byte{0x7f, 'E', 'L', 'F'}
	}
	if err := os.WriteFile(native, magic, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "flynn")
	if err := os.Symlink(linux, link); err != nil {
		t.Fatal(err)
	}
	if nativeCLI(link) && runtime.GOOS == "darwin" {
		t.Fatal("symlink to linux ELF must be rejected on darwin")
	}
	if !nativeCLI(native) {
		t.Fatal("sibling native CLI must be accepted")
	}
}

// EDGE-104: macOS puts its keychain before the Flynn helper. After an hour the
// keychain answers with the login token of the last push, which has expired.
func TestGitAsksOnlyTheFlynnHelperForTheCluster(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir) // git stops in a worktree whose repository is not there
	global := filepath.Join(dir, "global")
	stale := "[credential]\n\thelper = \"!printf 'username=Bearer\\\\npassword=stale\\\\n' #\"\n"
	if err := os.WriteFile(global, []byte(stale), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	// GIT_CONFIG_SYSTEM does not replace the file where Apple's git names the real keychain.
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	const url = "https://git.flynn.example"
	git := func(stdin string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	if out := git("", "config", "--get-all", "credential.helper"); strings.Count(out, "\n") != 1 || !strings.Contains(out, "stale") {
		t.Fatalf("git would ask a helper of this machine: %q", out)
	}
	if out := git("url="+url+"\n\n", "credential", "fill"); !strings.Contains(out, "password=stale") {
		t.Fatalf("the first helper of this test does not answer: %s", out)
	}
	for range 2 { // cluster:add --force and a domain migration write it again
		if err := WriteGlobalGitConfig(url, ""); err != nil {
			t.Fatal(err)
		}
	}
	key := "credential." + url + ".helper"
	helpers := strings.Split(strings.TrimSuffix(git("", "config", "--global", "--get-all", key), "\n"), "\n")
	if len(helpers) != 2 || helpers[0] != "" || !strings.HasSuffix(helpers[1], " git-credentials") {
		t.Fatalf("helpers %q", helpers)
	}
	git("", "config", "--global", "--replace-all", key, "!printf 'username=Bearer\\npassword=fresh\\n' #", "git-credentials$")
	if out := git("url="+url+"\n\n", "credential", "fill"); !slices.Contains(strings.Split(out, "\n"), "password=fresh") {
		t.Fatalf("git used another helper: %s", out)
	}
	RemoveGlobalGitConfig(url)
	if raw, _ := os.ReadFile(filepath.Join(dir, "global")); strings.Contains(string(raw), url) {
		t.Fatalf("left %s", raw)
	}
}

// gitGlobal gives the test a global git file of its own. It returns what file has for key.
func gitGlobal(t *testing.T) (global string, get func(key string) []string) {
	dir := t.TempDir()
	t.Chdir(dir)
	global = filepath.Join(dir, "global")
	for k, v := range map[string]string{
		"HOME": dir, "XDG_CONFIG_HOME": dir, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": global, "FLYNNRC": filepath.Join(dir, "flynnrc"),
	} {
		t.Setenv(k, v)
	}
	return global, func(key string) []string {
		out, _ := exec.Command("git", "config", "--file", global, "--get-all", key).Output()
		if len(out) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	}
}

// The settings of an older CLI have only the Flynn helper, so git still asks
// the keychain first (NEW-86, seen live 2026-12-26).
func TestRepairGitConfig(t *testing.T) {
	const url, flynn = "https://git.flynn.example", "/opt/flynn git-credentials"
	key := "credential." + url + ".helper"
	self, err := gitCredentialHelperPath()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		have, want []string
		ca         string
	}{
		"an older CLI":         {have: []string{flynn}, want: []string{flynn, "", flynn}},
		"another helper too":   {have: []string{"mine", flynn}, want: []string{"mine", flynn, "", "mine", flynn}},
		"this CLI":             {have: []string{"", flynn}, want: []string{"", flynn}},
		"cluster:add --no-git": {},
		"the user's own":       {have: []string{"store"}, want: []string{"store"}},
		// A repair that did not get the lock for its second write left this (EDGE-104).
		"only half repaired":          {have: []string{""}, ca: "flynn", want: []string{"", "", self + " git-credentials"}},
		"the user's own empty helper": {have: []string{""}, want: []string{""}},
		"and with a CA of the user":   {have: []string{""}, ca: "/etc/ssl/own.pem", want: []string{""}},
		"the user turned Flynn's off": {have: []string{flynn, ""}, ca: "flynn", want: []string{flynn, ""}},
	} {
		t.Run(name, func(t *testing.T) {
			_, get := gitGlobal(t)
			for _, h := range tc.have {
				if err := gitConfig("--add", key, h); err != nil {
					t.Fatal(err)
				}
			}
			if tc.ca == "flynn" {
				tc.ca = CACertPath("test")
			}
			if tc.ca != "" {
				if err := gitConfig("http."+url+".sslCAInfo", tc.ca); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				RepairGitConfig(url)
			}
			if got := get(key); !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	RepairGitConfig("")
}

// asksOnlyFlynn reports whether git forgets the helpers of the system before it asks Flynn's.
func asksOnlyFlynn(helpers []string) bool {
	for i := len(helpers) - 1; i > 0; i-- {
		if helpers[i-1] == "" {
			return strings.HasSuffix(helpers[len(helpers)-1], " git-credentials")
		}
	}
	return false
}

// EDGE-104: git config fails at once while another process writes the file. Two pushes to
// two clusters at the same moment left clusters without any helper.
func TestGitConfigWaitsForTheLock(t *testing.T) {
	global, get := gitGlobal(t)
	key := func(n int) string { return fmt.Sprintf("credential.https://git%d.flynn.example.helper", n) }
	const clusters = 12
	for n := range clusters {
		if err := gitConfig("--add", key(n), "/opt/flynn git-credentials"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(global+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, func() { os.Remove(global + ".lock") })
	var wg sync.WaitGroup
	for n := range clusters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			url := fmt.Sprintf("https://git%d.flynn.example", n)
			if n%3 != 0 {
				RepairGitConfig(url)
			} else if err := WriteGlobalGitConfig(url, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for n := range clusters {
		if got := get(key(n)); !asksOnlyFlynn(got) {
			t.Errorf("cluster %d: %q", n, got)
		}
	}
}

// git does not rename a section whose name has a bracket.
func TestGitHelpersOfAClusterWithAnIPv6Address(t *testing.T) {
	const url, flynn = "https://[fd00::1]:8443", "/opt/flynn git-credentials"
	for what, write := range map[string]func() error{
		"cluster:add": func() error { return WriteGlobalGitConfig(url, "") },
		"repair": func() error {
			if err := gitConfig("--add", "credential."+url+".helper", flynn); err != nil {
				return err
			}
			RepairGitConfig(url)
			return nil
		},
	} {
		global, get := gitGlobal(t)
		if err := write(); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if got := get("credential." + url + ".helper"); !asksOnlyFlynn(got) {
			t.Errorf("%s: %q", what, got)
		}
		if b, _ := os.ReadFile(global); strings.Contains(string(b), "[flynn-") {
			t.Errorf("%s left a section:\n%s", what, b)
		}
		if err := gitConfig("http."+url+".sslCAInfo", "/ca.pem"); err != nil {
			t.Fatal(err)
		}
		RemoveGlobalGitConfig(url)
		if b, _ := os.ReadFile(global); strings.Contains(string(b), "git-credentials") || strings.Contains(string(b), "ca.pem") {
			t.Errorf("%s, then cluster:remove left\n%s", what, b)
		}
	}
}

// Wherever the writes end, git has the helpers from before or the right ones.
func TestGitConfigIsNotHalfWritten(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { gitLockWait = d }(gitLockWait)
	gitLockWait = 0
	const url, flynn = "https://git.flynn.example", "/opt/flynn git-credentials"
	path := os.Getenv("PATH")
	for _, tc := range []struct {
		what  string
		write func()
		have  []string
	}{
		{"repair", func() { RepairGitConfig(url) }, []string{"mine", flynn}},
		{"cluster:add", func() { WriteGlobalGitConfig(url, "") }, nil},
		{"cluster:add --force", func() { WriteGlobalGitConfig(url, "") }, []string{flynn}},
	} {
		for writes := 0; ; writes++ {
			global, get := gitGlobal(t)
			conf := fmt.Sprintf("[credential %q]\n", url)
			for _, h := range tc.have {
				conf += "\thelper = " + h + "\n"
			}
			if err := os.WriteFile(global, []byte(conf), 0600); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in *--get*) exec %q "$@" ;; esac
echo >> %[2]q
[ $(wc -l < %[2]q) -le %d ] || { echo "error: could not lock config file: File exists" >&2; exit 255; }
exec %[1]q "$@"
`, git, filepath.Join(bin, "count"), writes)
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+path)
			tc.write()
			t.Setenv("PATH", path)
			got := get("credential." + url + ".helper")
			if asksOnlyFlynn(got) && writes > 0 {
				break
			}
			if !slices.Equal(got, tc.have) || writes > 9 {
				t.Errorf("%s, cut off after %d writes: %q", tc.what, writes, got)
				break
			}
		}
	}
}
