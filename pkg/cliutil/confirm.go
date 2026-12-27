package cliutil

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrNoAnswer says that a question got no answer, because the input ended.
var ErrNoAnswer = errors.New("no answer to the question: there is no more input")

// Confirm asks msg on out until in answers yes or no. The end of in is
// ErrNoAnswer: a script without a terminal would be asked without end.
func Confirm(in io.Reader, out io.Writer, msg string) (bool, error) {
	fmt.Fprintf(out, "%s (yes/no): ", msg)
	for {
		answer, err := readLine(in)
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		if err != nil {
			fmt.Fprintln(out)
			return false, ErrNoAnswer
		}
		fmt.Fprint(out, "Please type 'yes' or 'no': ")
	}
}

// readLine reads no further than the line, so that the next question gets the
// next one.
func readLine(in io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		n, err := in.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				return string(line), nil
			}
			line = append(line, b[0])
		}
		if err != nil {
			return string(line), err
		}
	}
}
