package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
)

type fakeInstallationOwner struct {
	id    int64
	owner string
	calls int
}

func (f *fakeInstallationOwner) SetGitHubInstallationOwner(id int64, owner string) error {
	f.id, f.owner = id, owner
	f.calls++
	return nil
}

func parseOwnerArgs(t *testing.T, argv ...string) *docopt.Args {
	t.Helper()
	args, err := docopt.Parse(commands["github:installation-owner"].usage, append([]string{"github:installation-owner"}, argv...), false, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

// NEW-57: an operator sets or clears an installation's owner claim from a
// host, through the controller (the plugin route is not reachable from a
// laptop).
func TestGitHubInstallationOwnerCommand(t *testing.T) {
	fake := &fakeInstallationOwner{}
	var out bytes.Buffer
	if err := runGitHubInstallationOwner(parseOwnerArgs(t, "941001", "org:acme"), fake, &out); err != nil {
		t.Fatal(err)
	}
	if fake.id != 941001 || fake.owner != "org:acme" || !strings.Contains(out.String(), "org:acme") {
		t.Fatalf("%+v %q", fake, out.String())
	}
	out.Reset()
	if err := runGitHubInstallationOwner(parseOwnerArgs(t, "941001", "--clear"), fake, &out); err != nil {
		t.Fatal(err)
	}
	if fake.owner != "" || !strings.Contains(out.String(), "cleared") {
		t.Fatalf("%+v %q", fake, out.String())
	}
}

func TestGitHubInstallationOwnerCommandValidates(t *testing.T) {
	fake := &fakeInstallationOwner{}
	for _, argv := range [][]string{{"0", "org:a"}, {"abc", "org:a"}, {"7", "acme"}} {
		if err := runGitHubInstallationOwner(parseOwnerArgs(t, argv...), fake, &bytes.Buffer{}); err == nil {
			t.Errorf("%v: no error", argv)
		}
	}
	if fake.calls != 0 {
		t.Fatalf("invalid input reached the controller %d times", fake.calls)
	}
}
