package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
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

// The settings of an older CLI have only the Flynn helper, so git still asks
// the keychain first (NEW-86, seen live 2026-12-26).
func TestRepairGitConfig(t *testing.T) {
	const url = "https://git.flynn.example"
	key := "credential." + url + ".helper"
	for name, tc := range map[string]struct{ have, want []string }{
		"an older CLI":         {[]string{"/opt/flynn git-credentials"}, []string{"", "/opt/flynn git-credentials"}},
		"another helper too":   {[]string{"mine", "/opt/flynn git-credentials"}, []string{"", "mine", "/opt/flynn git-credentials"}},
		"this CLI":             {[]string{"", "/opt/flynn git-credentials"}, []string{"", "/opt/flynn git-credentials"}},
		"cluster:add --no-git": {nil, nil},
		"the user's own":       {[]string{"store"}, []string{"store"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "global"))
			for _, h := range tc.have {
				if err := gitConfig("--add", key, h); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				RepairGitConfig(url)
			}
			out, _ := exec.Command("git", "config", "--global", "--get-all", key).Output()
			var got []string
			if len(out) > 0 {
				got = strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	RepairGitConfig("")
}
