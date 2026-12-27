package main

import (
	"errors"
	"os"
	"testing"

	"github.com/randy-girard/flynn/pkg/cliutil"
)

// flynn apps:destroy without --yes and without a terminal is an error: it must
// not look like a delete that worked.
func TestPromptWithoutInputIsAnError(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	stdin := os.Stdin
	os.Stdin = null
	defer func() { os.Stdin = stdin }()
	if yes, err := promptYesNo("Delete it?"); yes || !errors.Is(err, cliutil.ErrNoAnswer) {
		t.Errorf("%v %v", yes, err)
	}
}
