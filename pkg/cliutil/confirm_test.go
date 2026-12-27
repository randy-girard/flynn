package cliutil

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestConfirm(t *testing.T) {
	for _, c := range []struct {
		in    string
		want  bool
		again int
	}{
		{"yes\n", true, 0}, {"y\n", true, 0}, {"Yes \r\n", true, 0}, {"yes", true, 0},
		{"no\n", false, 0}, {"n\n", false, 0},
		{"\nwhat\nyes\n", true, 2}, {"maybe\nno\n", false, 1},
	} {
		var out bytes.Buffer
		if got, err := Confirm(strings.NewReader(c.in), &out, "Delete it?"); err != nil || got != c.want {
			t.Errorf("%q: %v %v, want %v", c.in, got, err, c.want)
		}
		if want := "Delete it? (yes/no): " + strings.Repeat("Please type 'yes' or 'no': ", c.again); out.String() != want {
			t.Errorf("%q: %q, want %q", c.in, out.String(), want)
		}
	}
}

// A script without a terminal gets an error at once. It used to be asked again
// without end.
func TestConfirmEndsWithItsInput(t *testing.T) {
	for _, in := range []io.Reader{strings.NewReader(""), strings.NewReader("what\n"), strings.NewReader("what"), iotest.ErrReader(errors.New("bad file descriptor"))} {
		var out bytes.Buffer
		got, err := Confirm(in, &out, "Delete it?")
		if got || !errors.Is(err, ErrNoAnswer) || out.Len() > 200 {
			t.Errorf("%v %v %d", got, err, out.Len())
		}
	}
}

// The next question reads the next line.
func TestConfirmReadsOneLine(t *testing.T) {
	in := strings.NewReader("yes\nno\n")
	first, _ := Confirm(in, io.Discard, "1?")
	second, err := Confirm(in, io.Discard, "2?")
	if !first || second || err != nil {
		t.Errorf("%v %v %v", first, second, err)
	}
}
