package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// CORE-109: psql goes on after a statement that failed, and ends well. Without a look at its
// messages, a restore that lost a table or its rows ends like a good one. It is not stopped at
// the first error (ON_ERROR_STOP), because a good restore gives errors too, and because all of
// the errors together say how bad it is.

// restorePsqlArgs run psql for runRestorePsql: every error comes with its code and statement,
// and "-f -" makes psql say the line, which it does not for plain stdin.
var restorePsqlArgs = []string{"psql", "-X", "--echo-errors", "-v", "VERBOSITY=verbose", "-f", "-"}

// harmlessRestoreErrors are the errors of a good restore. Measured on Postgres 16 with dumps of
// Postgres 16, 11 and 9.6: pg_dumpall --clean makes the database postgres new, but psql or
// Postgres itself is connected to it. Nothing is lost, Flynn stores nothing in it.
var harmlessRestoreErrors = []struct{ code, statement string }{
	{"55006", "DROP DATABASE postgres;"},   // object_in_use
	{"42P04", "CREATE DATABASE postgres "}, // duplicate_database
}

// maxRestoreErrors is how many failed statements an error names. A table that is missing makes
// all later statements about it fail as well.
const maxRestoreErrors = 10

// runRestorePsql gives sql to run, which runs restorePsqlArgs, and fails when a statement did.
// The error names the statements, without the values in them: they can be secrets. debug, when it
// is not nil, gets the output of psql.
func runRestorePsql(run func(stdin io.Reader, stdout, stderr io.Writer) error, sql io.Reader, debug io.Writer) error {
	stdout := debug
	if stdout == nil {
		stdout = io.Discard
	}
	source := &restoreSource{r: sql}
	var stderr bytes.Buffer
	err := run(source, stdout, &stderr)
	databases, readErr := source.result()

	var failed []string
	for _, e := range psqlErrors(stderr.String()) {
		text := e.describe(databases)
		if debug != nil {
			fmt.Fprintln(debug, text)
		}
		if !e.harmless() {
			failed = append(failed, text)
		}
	}
	var problems []string
	if err != nil {
		problems = append(problems, err.Error())
	}
	switch {
	case readErr == io.EOF:
	case readErr != nil: // the job does not say that its input ended with an error
		problems = append(problems, "the backup cannot be read: "+readErr.Error())
	case err == nil:
		problems = append(problems, "psql ended before the end of the backup")
	}
	if n := len(failed); n > 0 {
		if n > maxRestoreErrors {
			failed = append(failed[:maxRestoreErrors], fmt.Sprintf("and %d more", n-maxRestoreErrors))
		}
		problems = append(problems, fmt.Sprintf("data of the backup is missing, because SQL statements failed (%d):\n  %s", n, strings.Join(failed, "\n  ")))
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.New(strings.Join(problems, "; "))
}

// restoreSource notes, while psql reads the SQL, in which database each line runs, and with
// which error the SQL ended.
type restoreSource struct {
	r io.Reader

	mu        sync.Mutex
	err       error
	line      int    // complete lines so far
	start     []byte // the start of the line after them
	databases []restoreDatabase
}

type restoreDatabase struct {
	line int // of its \connect
	name string
}

const maxConnectLine = 256

func (s *restoreSource) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	for rest := p[:n]; len(rest) > 0; {
		part, after, ended := bytes.Cut(rest, []byte("\n"))
		if room := maxConnectLine - len(s.start); room > 0 {
			s.start = append(s.start, part[:min(room, len(part))]...)
		}
		if !ended {
			break
		}
		s.line++
		if name, ok := strings.CutPrefix(string(s.start), `\connect `); ok {
			s.databases = append(s.databases, restoreDatabase{s.line, strings.Trim(name, `'"`)})
		}
		s.start, rest = s.start[:0], after
	}
	if err != nil {
		s.err = err
	}
	return n, err
}

func (s *restoreSource) result() ([]restoreDatabase, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.databases, s.err
}

// psqlError is one error in the output of psql.
type psqlError struct {
	line      int
	code      string // the SQLSTATE, empty for an error of psql itself
	message   string
	statement string
}

var (
	psqlMessagePattern = regexp.MustCompile(`^psql:(?:<stdin>:(\d+):)? (.*)$`)
	psqlErrorPattern   = regexp.MustCompile(`^(?:(?:ERROR|FATAL|PANIC):  ([0-9A-Z]{5}): |error: )(.*)$`)
)

// psqlErrors finds the errors in what psql wrote to stderr. The lines after the first one of a
// message (DETAIL, CONTEXT) can have a row of the backup in them, and are left out.
func psqlErrors(stderr string) []*psqlError {
	var errs []*psqlError
	var last *psqlError // while its statement can come
	inStatement := false
	for _, line := range strings.Split(strings.TrimSuffix(stderr, "\n"), "\n") {
		m := psqlMessagePattern.FindStringSubmatch(line)
		if m == nil {
			if inStatement {
				last.statement += "\n" + line
			}
			continue
		}
		inStatement = false
		if e := psqlErrorPattern.FindStringSubmatch(m[2]); e != nil {
			last = &psqlError{code: e[1], message: e[2]}
			last.line, _ = strconv.Atoi(m[1])
			errs = append(errs, last)
		} else if stmt, ok := strings.CutPrefix(m[2], "STATEMENT:  "); ok && last != nil {
			last.statement, inStatement = stmt, true
		}
	}
	return errs
}

func (e *psqlError) harmless() bool {
	for _, h := range harmlessRestoreErrors {
		if e.code == h.code && strings.HasPrefix(e.statement, h.statement) {
			return true
		}
	}
	return false
}

func (e *psqlError) describe(databases []restoreDatabase) string {
	text := e.message
	if e.code != "" {
		// Bad data and bad syntax are quoted in the message. The other messages quote names.
		if strings.HasPrefix(e.code, "22") || e.code == "42601" {
			text = cutValues(text, `"`)
		}
		text += " (" + e.code + ")"
	}
	if e.statement != "" {
		text = cutValues(strings.Join(strings.Fields(e.statement), " "), "'$") + " - " + text
	}
	database := ""
	for _, d := range databases {
		if d.line < e.line {
			database = d.name
		}
	}
	if database != "" {
		text = "database " + database + ": " + text
	}
	return text
}

// cutValues ends s before the first of quotes, and before it is very long.
func cutValues(s, quotes string) string {
	const max = 160
	end := len(s)
	if i := strings.IndexAny(s, quotes); i >= 0 {
		end = i
	}
	if end > max {
		end = max
	}
	if end == len(s) {
		return s
	}
	return strings.ToValidUTF8(s[:end], "") + "..."
}
