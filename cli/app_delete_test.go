package main

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"

	"github.com/flynn/go-docopt"
	controller "github.com/randy-girard/flynn/controller/client"
	ct "github.com/randy-girard/flynn/controller/types"
)

type fakeDeleteClient struct {
	kept int
	controller.Client
	deleted []string
	res     *ct.AppDeletion
	err     error
}

func (f *fakeDeleteClient) GetApp(id string) (*ct.App, error) {
	return &ct.App{ID: "a1", Name: id}, nil
}

func (f *fakeDeleteClient) DeleteApp(id string) (*ct.AppDeletion, error) {
	f.deleted = append(f.deleted, id)
	return f.res, f.err
}

func parseDelete(t *testing.T, argv ...string) *docopt.Args {
	t.Helper()
	name, rest, _ := resolveCommand(argv[0], argv[1:])
	cmd, ok := commands[name]
	if !ok {
		t.Fatalf("%s is not a command", name)
	}
	args, err := docopt.Parse(cmd.usage, append([]string{name}, rest...), false, "", cmd.optsFirst)
	if err != nil {
		t.Fatalf("parse %v: %v", argv, err)
	}
	return args
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return &buf
}

// NEW-44: `flynn delete` might ignore --yes. delete is apps:destroy and both
// spellings of the flag skip the prompt.
func TestDeleteParsesYes(t *testing.T) {
	for _, argv := range [][]string{{"delete", "--yes"}, {"delete", "-y"}, {"apps:destroy", "--yes"}, {"apps:destroy", "-y"}} {
		if args := parseDelete(t, argv...); !args.Bool["--yes"] {
			t.Errorf("%v: --yes not set", argv)
		}
	}
}

func withApp(t *testing.T, name string) {
	t.Helper()
	prev := flagApp
	flagApp = name
	t.Cleanup(func() { flagApp = prev })
}

// A tenant cannot read the deletion event, so the counts are unknown; the
// CLI must not claim it removed 0 routes and 0 resources.
func TestDeleteWithUnknownSummary(t *testing.T) {
	withApp(t, "app-a")
	buf := captureLog(t)
	c := &fakeDeleteClient{res: &ct.AppDeletion{AppID: "a1", SummaryUnknown: true}}
	if err := runDelete(parseDelete(t, "apps:destroy", "-y", "-r", ""), c); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(buf.String()); got != "Deleted app-a" {
		t.Fatalf("output %q", got)
	}
}

func (f *fakeDeleteClient) DeleteRelease(_, id string) (*ct.ReleaseDeletion, error) {
	f.deleted = append(f.deleted, id)
	return &ct.ReleaseDeletion{AppID: "a1", ReleaseID: id, SummaryUnknown: f.res == nil, KeptFiles: f.kept}, f.err
}

// The same for a release, with an older controller (NEW-249).
func TestDeleteReleaseWithUnknownSummary(t *testing.T) {
	withApp(t, "app-a")
	for _, tc := range []struct {
		known *ct.AppDeletion
		want  string
	}{{nil, "Deleted release r1"}, {&ct.AppDeletion{}, "Deleted release r1 (deleted 0 files)"}} {
		buf := captureLog(t)
		if err := runReleaseDelete(parseDelete(t, "release:destroy", "-y", "r1"), &fakeDeleteClient{res: tc.known}); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(buf.String()); got != tc.want {
			t.Fatalf("output %q, want %q", got, tc.want)
		}
	}
}

// EDGE-90: a layer that a push stored or reused a short time ago stays for now.
func TestDeleteReleaseSaysWhatStays(t *testing.T) {
	withApp(t, "app-a")
	buf := captureLog(t)
	if err := runReleaseDelete(parseDelete(t, "release:destroy", "-y", "r1"), &fakeDeleteClient{res: &ct.AppDeletion{}, kept: 2}); err != nil {
		t.Fatal(err)
	}
	const want = "Deleted release r1 (deleted 0 files; 2 were pushed less than an hour ago and stay for another hour, or as long as an image uses them)"
	if got := strings.TrimSpace(buf.String()); got != want {
		t.Fatalf("output %q, want %q", got, want)
	}
}

// CORE-33-F1: a failed attempt is not final; the worker keeps retrying.
func TestDeleteReportsARetryingAttempt(t *testing.T) {
	withApp(t, "app-a")
	captureLog(t)
	c := &fakeDeleteClient{err: &ct.AppDeletionRetryError{Reason: "resource still attached"}}
	err := runDelete(parseDelete(t, "apps:destroy", "-y", "-r", ""), c)
	if err == nil || !strings.Contains(err.Error(), "resource still attached") || !strings.Contains(err.Error(), "keeps retrying") || !strings.Contains(err.Error(), "apps:info") {
		t.Fatalf("err = %v", err)
	}
	var retry *ct.AppDeletionRetryError
	if !errors.As(err, &retry) {
		t.Fatalf("err %T does not wrap the retry error", err)
	}
}
