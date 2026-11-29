package plugin

import (
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
)

// githubLikeCLI declares --auto-deploy and --wait-checks twice: as flags for
// connect and with an <on|off> value for set (NEW-55).
func githubLikeCLI() *CLI {
	return &CLI{
		Command: "github",
		Doc: `usage: flynn github
       flynn github:show
       flynn github:connect [--installation=<id>] [--branch=<branch>] [--auto-deploy] [--wait-checks] <owner/repo>
       flynn github:disconnect
       flynn github:deploy [--branch=<branch>]
       flynn github:set [--branch=<branch>] [--auto-deploy=<on|off>] [--wait-checks=<on|off>]

Connect a GitHub repository.

Options:
  --installation=<id>     GitHub App installation id
  --branch=<branch>       Branch to deploy
  --auto-deploy           github:connect: deploy on push
  --wait-checks           github:connect: wait for checks
  --auto-deploy=<on|off>  github:set: enable or disable push auto-deploys
  --wait-checks=<on|off>  github:set: wait for checks
`,
		Actions: []CLIAction{{Name: "show"}, {Name: "connect"}, {Name: "disconnect"}, {Name: "deploy"}, {Name: "set"}},
	}
}

// Every documented invocation must parse even though the doc declares the
// same option once as a flag and once with a value.
func TestDocoptUsageForResolvesOptionsDeclaredTwice(t *testing.T) {
	c := githubLikeCLI()
	cases := []struct {
		args    []string
		bools   map[string]bool
		strings map[string]string
	}{
		{args: nil},
		{args: []string{"show"}, bools: map[string]bool{"show": true}},
		{args: []string{"disconnect"}, bools: map[string]bool{"disconnect": true}},
		{args: []string{"deploy", "--branch=x"}, bools: map[string]bool{"deploy": true}, strings: map[string]string{"--branch": "x"}},
		{args: []string{"connect", "--auto-deploy", "--wait-checks", "o/r"}, bools: map[string]bool{"connect": true, "--auto-deploy": true, "--wait-checks": true}, strings: map[string]string{"<owner/repo>": "o/r"}},
		{args: []string{"connect", "--installation=7", "o/r"}, bools: map[string]bool{"connect": true}, strings: map[string]string{"--installation": "7"}},
		{args: []string{"set", "--auto-deploy=off"}, bools: map[string]bool{"set": true}, strings: map[string]string{"--auto-deploy": "off"}},
		{args: []string{"set", "--branch=main", "--wait-checks=on"}, bools: map[string]bool{"set": true}, strings: map[string]string{"--branch": "main", "--wait-checks": "on"}},
	}
	for _, tc := range cases {
		argv := append([]string{"github"}, tc.args...)
		parsed, err := docopt.Parse(c.DocoptUsageFor(tc.args), argv, false, "", false, false)
		if err != nil {
			t.Errorf("%v: %v", tc.args, err)
			continue
		}
		for k, v := range tc.bools {
			if parsed.Bool[k] != v {
				t.Errorf("%v: %s = %v, want %v", tc.args, k, parsed.Bool[k], v)
			}
		}
		for k, v := range tc.strings {
			if parsed.String[k] != v {
				t.Errorf("%v: %s = %q, want %q", tc.args, k, parsed.String[k], v)
			}
		}
	}
}

// A wrong value form is a usage error, not a silent success.
func TestDocoptUsageForRejectsWrongOptionForm(t *testing.T) {
	c := githubLikeCLI()
	for _, args := range [][]string{
		{"set", "--auto-deploy"},
		{"connect", "--auto-deploy=on", "o/r"},
		{"bogus", "--auto-deploy"},
	} {
		argv := append([]string{"github"}, args...)
		// exit=false: docopt returns the usage error instead of exiting.
		_, err := docopt.Parse(c.DocoptUsageFor(args), argv, false, "", false, false)
		if err == nil {
			t.Errorf("%v: parsed, want a usage error", args)
			continue
		}
		if strings.Contains(err.Error(), "unique prefix") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// Plugins that never declare an option twice keep the full usage.
func TestDocoptUsageForUnchangedWithoutDuplicates(t *testing.T) {
	c := &CLI{Command: "pg", Doc: "usage: flynn pg psql [--] [<argument>...]\n       flynn pg dump [-q] [-f <file>]\n\nOptions:\n  -q, --quiet  quiet\n  -f <file>    file\n", Actions: []CLIAction{{Name: "psql"}, {Name: "dump"}}}
	if got, want := c.DocoptUsageFor([]string{"dump"}), c.DocoptUsage(); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
