package tenantbackup

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

const backoffID = "11111111-1111-1111-1111-111111111111"

func failedStatus(last, finished time.Time) Status {
	return Status{
		ResourceID:        backoffID,
		AttemptState:      "failed",
		AttemptFinishedAt: finished,
		AttemptError:      "boom",
		LastSuccessAt:     last,
	}
}

// A failed attempt must not be retried on the next one-minute tick.
func TestBackupDueBacksOffAfterFailure(t *testing.T) {
	last := time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)

	// Past catch-up, failure 3h after the success window opened: wait 3h.
	fin := last.Add(26 * time.Hour)
	st := failedStatus(last, fin)
	if DueFor(st, fin.Add(time.Minute), backoffID, time.Time{}) {
		t.Fatal("retried one minute after a failure")
	}
	if DueFor(st, fin.Add(3*time.Hour-time.Second), backoffID, time.Time{}) {
		t.Fatal("retried before the doubled backoff elapsed")
	}
	if !DueFor(st, fin.Add(3*time.Hour), backoffID, time.Time{}) {
		t.Fatal("not retried after the backoff elapsed")
	}

	// The wait grows with the time spent failing, and is capped.
	fin = last.Add(100 * time.Hour)
	st = failedStatus(last, fin)
	if DueFor(st, fin.Add(RetryMax-time.Second), backoffID, time.Time{}) {
		t.Fatal("backoff exceeded no cap")
	}
	if !DueFor(st, fin.Add(RetryMax), backoffID, time.Time{}) {
		t.Fatal("backoff is longer than the cap")
	}

	// Never succeeded: grows from the resource creation time, minimum 5m.
	created := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	fin = created.Add(time.Minute)
	st = failedStatus(time.Time{}, fin)
	if DueFor(st, fin.Add(RetryMin-time.Second), backoffID, created) {
		t.Fatal("first retry came before the minimum backoff")
	}
	if !DueFor(st, fin.Add(RetryMin), backoffID, created) {
		t.Fatal("first retry did not come at the minimum backoff")
	}
}

func TestBackupDueIgnoresStaleOrNonFailedAttempts(t *testing.T) {
	last := time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)
	now := last.Add(30 * time.Hour)
	// A failure older than the last success does not delay anything.
	if !DueFor(failedStatus(last, last.Add(-time.Hour)), now, backoffID, time.Time{}) {
		t.Fatal("a failure before the last success delayed the next dump")
	}
	// Not failed: plain schedule.
	st := Status{ResourceID: backoffID, AttemptState: "succeeded", AttemptFinishedAt: now.Add(-time.Second), LastSuccessAt: last}
	if !DueFor(st, now, backoffID, time.Time{}) {
		t.Fatal("non-failed status delayed a due dump")
	}
	// Not yet due stays not due.
	if DueFor(Status{LastSuccessAt: last}, last.Add(time.Hour), backoffID, time.Time{}) {
		t.Fatal("backoff made a fresh dump due")
	}
}

func TestFilterBackupDatabasesSkipsUnsupportedName(t *testing.T) {
	kept, skipped := FilterNames(pgPolicy, []string{"postgres", "template0", "shop", "bad-name", "appdb", "shop", "", "bad-name"})
	if strings.Join(kept, ",") != "appdb,shop" {
		t.Fatalf("kept = %v", kept)
	}
	if strings.Join(skipped, ",") != "bad-name" {
		t.Fatalf("skipped = %v, want [bad-name]", skipped)
	}
}

type okBlobs struct{}

func (okBlobs) Put(_ context.Context, _ string, r io.Reader) error {
	_, err := io.Copy(io.Discard, r)
	return err
}
func (okBlobs) Head(context.Context, string) (int64, error) { return 1, nil }
func (okBlobs) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("unused")
}
func (okBlobs) Delete(context.Context, string) error { return nil }

func (okBlobs) List(context.Context, string) ([]string, error) { return nil, nil }

type oddNameDump struct{}

func (oddNameDump) ListDatabases(context.Context, string) ([]string, error) {
	return []string{"bad-name", "appdb"}, nil
}
func (oddNameDump) DumpDatabase(_ context.Context, _, _ string, w io.Writer) error {
	_, err := w.Write([]byte("data"))
	return err
}
func (oddNameDump) RestoreDatabase(context.Context, string, string, io.Reader) error { return nil }

// One unsupported database name must not abort the dump of the others.
func TestRunBackupSkipsUnsupportedDatabaseName(t *testing.T) {
	status := putFailStatus{finished: make(chan string, 4)}
	res, err := RunBackup(context.Background(), Input{
		Policy:      pgPolicy,
		Target:      Target{ResourceID: backoffID, OwnerAccount: "user:ada", Role: "primary", ConnURL: "postgres://u:p@h:1/appdb"},
		Now:         time.Date(2026, 11, 11, 16, 4, 5, 0, time.UTC),
		Destination: Destination{Backend: "s3", Bucket: "b", Allowed: true},
		Blobs:       okBlobs{},
		Status:      status,
		Dump:        oddNameDump{},
	})
	if err != nil {
		t.Fatalf("backup failed over one odd name: %v", err)
	}
	if strings.Join(res.Databases, ",") != "appdb" {
		t.Fatalf("databases = %v", res.Databases)
	}
	if strings.Join(res.Skipped, ",") != "bad-name" {
		t.Fatalf("skipped = %v", res.Skipped)
	}
	if st := <-status.finished; st != "succeeded" {
		t.Fatalf("state = %s", st)
	}
}
