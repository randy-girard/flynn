package main

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

// The release meta is readable by everyone who can read the app. Neither an
// older taffy nor the previous release may bring a token into it.
func TestReleaseMetaDropsCloneURLCredentials(t *testing.T) {
	const clean = "https://github.com/acme/app.git"
	const secret = "https://x-access-token:ghs_secret@github.com/acme/app.git"
	for name, tc := range map[string]struct{ prev, push map[string]string }{
		"pushed":                {nil, map[string]string{"clone_url": secret}},
		"kept from the release": {map[string]string{"clone_url": secret}, map[string]string{"git": "true"}},
	} {
		prev := &ct.Release{Meta: tc.prev}
		if got := slugRelease("app", prev, "r", "s", nil, tc.push, "heroku-24", nil).Meta["clone_url"]; got != clean {
			t.Errorf("slug, %s: %q", name, got)
		}
		if got := containerReleaseMeta(prev, tc.push)["clone_url"]; got != clean {
			t.Errorf("container, %s: %q", name, got)
		}
	}
	if _, ok := slugRelease("app", &ct.Release{}, "r", "s", nil, nil, "heroku-24", nil).Meta["clone_url"]; ok {
		t.Error("clone_url made up")
	}
}
