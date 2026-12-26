package tenantbackup

import (
	"strings"
	"testing"
)

func TestRestoreTimestamp(t *testing.T) {
	const res = "mongodb-kelp-20218"
	for line, want := range map[string]string{
		"":                           "",
		"20261224T030000Z":           "20261224T030000Z",
		"t1":                         "t1",
		"restore":                    "",
		"restore " + res:             "",
		"restore MONGODB-kelp-20218": "",
		"restore amber":              "",
		"restore 2b1f8a6c-6f0e-4a86-9a0e-0d2f7a1c9b11": "",
		// The CLI took the name of the resource out.
		"restore 20261224T030000Z":             "20261224T030000Z",
		"restore 2026-12-24":                   "2026-12-24",
		"restore " + res + " 20261224T030000Z": "20261224T030000Z",
		"restore amber 20261224T030000Z":       "20261224T030000Z",
		"restore " + res + " 2026-12-24":       "2026-12-24",
		"restore a b c":                        "error",
		"restore 20261224T030000Z " + res:      "error",
		"restore " + res + " --force":          "error",
		"a b":                                  "error",
	} {
		got, err := RestoreTimestamp(res, strings.Fields(line))
		if err != nil {
			got = "error"
		}
		if got != want {
			t.Errorf("%q: %q %v, want %q", line, got, err, want)
		}
	}
}
