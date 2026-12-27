package config

import (
	"fmt"
	"io"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kardianos/osext"
)

func CACertPath(name string) string {
	return filepath.Join(Dir(), "ca-certs", name+".pem")
}

func CACertFile(name string) (*os.File, error) {
	path := CACertPath(name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	return os.Create(path)
}

// gitLockWait is how long to try again while another process writes the
// global git config. git gives up at once.
var gitLockWait = 3 * time.Second

func gitConfig(args ...string) error {
	args = append([]string{"config", "--global"}, args...)
	for start := time.Now(); ; time.Sleep(time.Duration(10+rand.Intn(40)) * time.Millisecond) {
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "LC_ALL=C") // for the texts below
		out, err := cmd.CombinedOutput()
		if err == nil {
			return nil
		}
		// --rename-section does not say why it did not get the lock.
		locked := strings.Contains(string(out), "File exists") ||
			args[2] == "--rename-section" && strings.Contains(string(out), "could not lock config file")
		if !locked || time.Since(start) >= gitLockWait {
			return fmt.Errorf("error %q running %q: %q", err, strings.Join(cmd.Args, " "), out)
		}
	}
}

func WriteGlobalGitConfig(gitURL, caFile string) error {
	if caFile != "" {
		if err := gitConfig(fmt.Sprintf("http.%s.sslCAInfo", gitURL), caFile); err != nil {
			return err
		}
	}

	self, err := gitCredentialHelperPath()
	if err != nil {
		return err
	}

	// An empty helper makes git forget the helpers of the system, and those the
	// user has for every host. macOS would ask its keychain first, which keeps
	// the login token of the last push and answers with it after it expired.
	want := []string{"", self + " git-credentials"}
	if have := gitHelpers(gitURL); len(have) >= 2 && slices.Equal(have[len(have)-2:], want) {
		return nil
	}
	return addGitHelpers(gitURL, want)
}

func gitHelpers(gitURL string) []string {
	out, err := exec.Command("git", "config", "--global", "--get-all", fmt.Sprintf("credential.%s.helper", gitURL)).Output()
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
}

// addGitHelpers adds helpers to those of gitURL. git config writes one value at
// a time, and with only the empty one git has no helper at all. So they go into
// a section that git does not know, which then gets its name in one write.
func addGitHelpers(gitURL string, helpers []string) error {
	// Without the URL: git does not find a section with a bracket (IPv6) to rename it.
	section := fmt.Sprintf("flynn-%s-%d", strconv.FormatInt(time.Now().UnixNano(), 36), os.Getpid())
	for _, h := range helpers {
		if err := gitConfig("--add", section+".helper", h); err != nil {
			gitConfig("--remove-section", section)
			return err
		}
	}
	if err := gitConfig("--rename-section", section, "credential."+gitURL); err != nil {
		gitConfig("--remove-section", section)
		return err
	}
	return nil
}

// RepairGitConfig adds what an older CLI left out of the settings that it
// wrote for gitURL: the empty helper that keeps git from asking the keychain
// first. It changes nothing if the settings have no Flynn helper.
func RepairGitConfig(gitURL string) {
	if gitURL == "" {
		return
	}
	helpers := gitHelpers(gitURL)
	if len(helpers) == 1 && helpers[0] == "" && hasFlynnCA(gitURL) {
		// An earlier repair wrote only the empty helper (EDGE-104).
		if self, err := gitCredentialHelperPath(); err == nil {
			addGitHelpers(gitURL, []string{"", self + " git-credentials"})
		}
		return
	}
	flynn := func(h string) bool { return strings.HasSuffix(h, " git-credentials") }
	if slices.Contains(helpers, "") || !slices.ContainsFunc(helpers, flynn) {
		return
	}
	addGitHelpers(gitURL, append([]string{""}, helpers...))
}

// hasFlynnCA reports whether cluster:add wrote the settings for gitURL. It names
// the CA of the cluster there, unless it was called with --no-ca.
func hasFlynnCA(gitURL string) bool {
	out, err := exec.Command("git", "config", "--global", "--get", fmt.Sprintf("http.%s.sslCAInfo", gitURL)).Output()
	return err == nil && filepath.Dir(strings.TrimSpace(string(out))) == filepath.Dir(CACertPath(""))
}

// gitCredentialHelperPath is a Flynn CLI git can exec on this machine.
// Vagrant image builds replace build-dev/bin/flynn with a Linux symlink
// (flynn-linux-*), so cluster:add must not record that path on macOS.
func gitCredentialHelperPath() (string, error) {
	self, err := osext.Executable()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(self)
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		dir = filepath.Dir(resolved)
		self = resolved
	}
	nativeName := "flynn-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		nativeName += ".exe"
	}
	candidates := []string{
		self,
		filepath.Join(dir, nativeName),
		"/usr/local/bin/flynn",
	}
	if p, err := exec.LookPath("flynn"); err == nil {
		candidates = append(candidates, p)
	}
	seen := map[string]bool{}
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		if !nativeCLI(c) {
			continue
		}
		return filepath.ToSlash(c), nil
	}
	return "", fmt.Errorf("no native flynn CLI for git-credentials (build-dev/bin/flynn is often a Linux cluster binary after vagrant builds; install with make vagrant-cli and use /usr/local/bin/flynn)")
}

func nativeCLI(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = path
	}
	fi, err := os.Stat(resolved)
	if err != nil || fi.IsDir() {
		return false
	}
	f, err := os.Open(resolved)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	switch runtime.GOOS {
	case "darwin":
		return isMachO(magic)
	case "linux":
		return magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F'
	case "windows":
		return magic[0] == 'M' && magic[1] == 'Z'
	default:
		return true
	}
}

func isMachO(magic [4]byte) bool {
	switch {
	case magic[0] == 0xcf && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe:
		return true
	case magic[0] == 0xce && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe:
		return true
	case magic[0] == 0xfe && magic[1] == 0xed && magic[2] == 0xfa && magic[3] == 0xcf:
		return true
	case magic[0] == 0xca && magic[1] == 0xfe && magic[2] == 0xba && magic[3] == 0xbe:
		return true
	default:
		return false
	}
}

func RemoveGlobalGitConfig(gitURL string) {
	for section, key := range map[string]string{
		fmt.Sprintf("http.%s", gitURL):       "sslCAInfo",
		fmt.Sprintf("credential.%s", gitURL): "helper",
	} {
		if gitConfig("--remove-section", section) != nil {
			gitConfig("--unset-all", section+"."+key) // git finds no section with a [ in its name
		}
	}
}

// ClearSystemCredentials clears any cached credentials for the given gitURL
// from the OS-specific system credential store (e.g. macOS Keychain, Windows
// Credential Manager). This prevents stale credentials from a previous cluster
// setup from causing the first git push to fail.
//
// If the credential erase command fails, a warning is printed to stderr but the
// error is not propagated so that the calling operation (cluster add/remove)
// can still succeed.
func ClearSystemCredentials(gitURL string) {
	u, err := url.Parse(gitURL)
	if err != nil {
		return
	}
	host := u.Host
	if host == "" {
		return
	}

	credInput := fmt.Sprintf("protocol=https\nhost=%s\n\n", host)

	switch runtime.GOOS {
	case "darwin":
		eraseCredential(credInput, "git", []string{"credential-osxkeychain", "erase"},
			fmt.Sprintf("Warning: Could not clear cached git credentials from macOS Keychain.\n"+
				"If your first git push fails with \"Authentication required\", run:\n"+
				"  printf \"protocol=https\\nhost=%s\\n\" | git credential-osxkeychain erase\n", host))
	case "windows":
		// Try git-credential-manager first (Git Credential Manager), fall back to wincred
		if err := eraseCredentialErr(credInput, "git", "credential-manager", "erase"); err != nil {
			eraseCredential(credInput, "git", []string{"credential-wincred", "erase"},
				fmt.Sprintf("Warning: Could not clear cached git credentials from Windows Credential Manager.\n"+
					"If your first git push fails with \"Authentication required\", run:\n"+
					"  printf \"protocol=https\\nhost=%s\\n\" | git credential-wincred erase\n", host))
		}
	case "linux":
		// Linux typically uses credential-cache (in-memory, not persistent) or
		// credential-libsecret. Try both; failures are silently ignored since
		// most Linux systems don't have a persistent system credential store.
		eraseCredentialErr(credInput, "git", "credential-cache", "erase")
		eraseCredentialErr(credInput, "git", "credential-libsecret", "erase")
	}
}

func eraseCredentialErr(input string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader(input)
	return cmd.Run()
}

func eraseCredential(input string, name string, args []string, warning string) {
	if err := eraseCredentialErr(input, name, args...); err != nil {
		fmt.Fprint(os.Stderr, warning)
	}
}
