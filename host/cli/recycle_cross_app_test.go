package cli

import (
	"errors"
	"testing"

	"github.com/inconshreveable/log15"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

type recycleClient struct {
	controller.Client
	release *ct.Release
	created int
}

func (c *recycleClient) GetAppRelease(string) (*ct.Release, error) { return c.release, nil }
func (c *recycleClient) CreateRelease(string, *ct.Release) error {
	c.created++
	return errors.New("stop here")
}

// CORE-52-F1: an app of before CORE-18 that runs another app's release got that release
// as its own, and cross-app:check did not list it any more.
func TestRecycleSkipsCrossAppCurrentRelease(t *testing.T) {
	log := log15.New()
	log.SetHandler(log15.DiscardHandler())
	for owner, copied := range map[string]int{"a2": 0, "a1": 1, "": 1} {
		c := &recycleClient{release: &ct.Release{ID: "r1", AppID: owner, ArtifactIDs: []string{"image"}}}
		err := deployOrRecycleUserApp(c, &ct.App{ID: "a1", Name: "shop"}, nil, nil, false, log)
		var skipped errDeploySkipped
		if c.created != copied || errors.As(err, &skipped) != (copied == 0) {
			t.Errorf("release of %q: %v, created %d", owner, err, c.created)
		}
	}
}
