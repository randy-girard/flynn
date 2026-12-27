package tenantbackup

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type noteStatus struct{ *memStatus }

func (s noteStatus) Succeed(id, ts string, dbs, notes []string, owner string, now time.Time) error {
	err := s.Finish(id, ts, "succeeded", "", dbs, owner, now)
	if err == nil {
		s.dumps[id][len(s.dumps[id])-1].Notes = notes
	}
	return err
}

// DATA-119: nobody reads the answer of a scheduled backup.
func TestBackupKeepsItsNotes(t *testing.T) {
	long := make([]string, MaxNotes+5)
	for i := range long {
		long[i] = fmt.Sprintf("note %d", i)
	}
	for name, c := range map[string]struct {
		notes, want []string
	}{
		"none":  {},
		"two":   {[]string{"a", "b"}, []string{"a", "b"}},
		"many":  {long, append(append([]string{}, long[:MaxNotes-1]...), "6 more notes are in the log of the plugin.")},
		"large": {[]string{"x\x00" + strings.Repeat("é", MaxNoteBytes)}, []string{"x" + strings.Repeat("é", (MaxNoteBytes-4)/2) + "…"}},
	} {
		status := noteStatus{newMemStatus()}
		in := Input{
			Policy: pgPolicy, Target: Target{ResourceID: "res-1", Role: "primary"}, Now: time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC),
			Destination: Destination{Backend: "minio", Allowed: true}, Blobs: newMemBlobs(), Status: status, Dump: &fakeDump{databases: []string{"a"}},
		}
		if c.notes != nil {
			in.Notes = func() []string { return c.notes }
		}
		if _, err := RunBackup(context.Background(), in); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		dumps, _ := status.ListDumps("res-1")
		if len(dumps) != 1 || strings.Join(dumps[0].Notes, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: %+v", name, dumps)
			continue
		}
		for _, note := range dumps[0].Notes {
			if len(note) > MaxNoteBytes || !utf8.ValidString(note) {
				t.Errorf("%s: a note of %d bytes", name, len(note))
			}
		}
	}
}

// Every backup of a database mostly has the same notes.
func TestListShowsTheNotes(t *testing.T) {
	const body = `{"destination":{"allowed":true},"backups":[{"timestamp":"t3","notes":["no rows of <ids>"]},{"timestamp":"t2","notes":["no rows of <ids>","x is detached"]},{"timestamp":"t1","notes":["no rows of <ids>","x is detached"]}]}`
	want := []string{"t3: no rows of <ids> (2 older backups too)", "t2: x is detached (1 older backup too)"}
	task, out, errOut, _ := taskServer(t, http.StatusOK, body)
	if err := task.List(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "t3\nt2\nt1\n" || errOut.String() != strings.Join(want, "\n")+"\n" {
		t.Errorf("out %q, err %q", out, errOut)
	}
	page := Page{View: View{Destination: Destination{Allowed: true}, Backups: []Dump{{Timestamp: "t3", Notes: []string{"no rows of <ids>"}}, {Timestamp: "t2"}}}}
	if got := page.HTML(); !strings.Contains(got, "<li>t3: no rows of &lt;ids&gt;</li>") || strings.Count(got, "<li>") != 1 {
		t.Error(got)
	}
	page.View.Backups[0].Notes = nil
	if got := page.HTML(); strings.Contains(got, "<ul") {
		t.Error(got)
	}
}
