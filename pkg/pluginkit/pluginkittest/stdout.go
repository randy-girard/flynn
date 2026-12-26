package pluginkittest

import (
	"io"
	"os"
	"testing"
)

// Stdout is what run prints, for the tests of the plugins' CLI tasks. run may
// print as much as a pipe holds.
func Stdout(t testing.TB, run func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old := os.Stdout
	os.Stdout = w
	err = run()
	os.Stdout = old
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
