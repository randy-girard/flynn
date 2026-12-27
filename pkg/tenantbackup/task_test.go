package tenantbackup

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// taskServer answers every request with code and body and keeps what it got.
func taskServer(t *testing.T, code int, body string) (*Task, *bytes.Buffer, *bytes.Buffer, *[]string) {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls = append(calls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(raw)))
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	return &Task{Base: srv.URL + "/databases", Resource: "res-1", Out: out, Err: errOut}, out, errOut, &calls
}

// NEW-107: postgres printed nothing for no backups, and only redis and mysql
// said why there are none.
func TestBackupsTaskPrintsNoBackupsAndLastFailure(t *testing.T) {
	const failed = `"status":{"attempt_state":"failed","attempt_finished_at":"2026-12-25T02:00:00Z","attempt_error":"the blobstore is not object storage"}`
	for name, tc := range map[string]struct {
		databases         bool
		body, out, errOut string
	}{
		"none":         {body: `{"backups":[]}`, out: "no backups\n"},
		"none, failed": {body: `{"backups":[],` + failed + `}`, out: "no backups\n", errOut: "last attempt failed at 2026-12-25T02:00:00Z: the blobstore is not object storage\n"},
		"some, failed": {body: `{"backups":[{"timestamp":"b","databases":["x","y"]},{"timestamp":"a"}],` + failed + `}`, out: "b\na\n", errOut: "last attempt failed at 2026-12-25T02:00:00Z: the blobstore is not object storage\n"},
		"databases":    {databases: true, body: `{"backups":[{"timestamp":"b","databases":["x","y"]}],"status":{"attempt_state":"ok"}}`, out: "b\tx y\n"},
	} {
		task, out, errOut, calls := taskServer(t, http.StatusOK, tc.body)
		task.Databases = tc.databases
		if err := task.List(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if out.String() != tc.out || errOut.String() != tc.errOut {
			t.Errorf("%s: out %q, err %q", name, out, errOut)
		}
		if got := strings.Join(*calls, ","); got != "GET /databases/res-1/backups" {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestBackupTaskCreates(t *testing.T) {
	task, out, errOut, calls := taskServer(t, http.StatusOK, `{"timestamp":"20261225T020000Z","databases":["a"],"skipped":["1x","b c"],"notes":["no rows of ext","no rows of ids"]}`)
	if err := task.Create(); err != nil {
		t.Fatal(err)
	}
	if out.String() != "20261225T020000Z\n" || !strings.Contains(errOut.String(), "1x, b c") || !strings.HasSuffix(errOut.String(), "\nno rows of ext\nno rows of ids\n") {
		t.Errorf("out %q, err %q", out, errOut)
	}
	if got := strings.Join(*calls, ","); got != "POST /databases/res-1/backups {}" {
		t.Error(got)
	}
}

func TestBackupTaskRestores(t *testing.T) {
	task, out, _, calls := taskServer(t, http.StatusOK, `{"ok":true,"notes":["topic a: x","topic b: y"]}`)
	if err := task.Restore(map[string]any{"timestamp": "t1", "force": true}); err != nil {
		t.Fatal(err)
	}
	if err := task.Restore(map[string]any{}); err != nil {
		t.Fatal(err)
	}
	const notes = "topic a: x\ntopic b: y\n"
	if out.String() != "restored res-1 from t1\n"+notes+"restored res-1 from the newest backup\n"+notes {
		t.Errorf("out %q", out)
	}
	if got := strings.Join(*calls, ","); got != `POST /databases/res-1/backups/restore {"force":true,"timestamp":"t1"},POST /databases/res-1/backups/restore {}` {
		t.Error(got)
	}
}

// Redis and MySQL answer an error as {"message"}, the others as {"error"}, and
// the controller's proxy can answer in plain text.
func TestBackupTaskSaysWhatWentWrong(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":"a backup runs"}`:                     "a backup runs",
		`{"code":"conflict","message":"a backup runs"}`: "a backup runs",
		"upstream is gone\n":                            "upstream is gone",
		"":                                              "409 Conflict",
	} {
		task, out, _, _ := taskServer(t, http.StatusConflict, body)
		for verb, err := range map[string]error{"backups": task.List(), "backup": task.Create(), "restore": task.Restore(nil)} {
			if err == nil || !strings.HasPrefix(err.Error(), verb+": ") || !strings.Contains(err.Error(), want) {
				t.Errorf("%s with %q: %v", verb, body, err)
			}
		}
		if out.Len() > 0 {
			t.Errorf("printed %q", out)
		}
	}
	task, _, _, _ := taskServer(t, http.StatusOK, "<html>")
	if err := task.List(); err == nil {
		t.Error("an answer that is not JSON passed as a list")
	}
}

func TestBackupTaskRunsAVerb(t *testing.T) {
	task, out, _, calls := taskServer(t, http.StatusOK, `{"timestamp":"t9","backups":[]}`)
	task.Resource = ""
	for _, args := range []string{"dump redis-a", "backups redis-a", "restore redis-a", "restore redis-a t1", "restore redis-a restore redis-a t1"} {
		if err := task.Run(strings.Fields(args), nil); err != nil {
			t.Errorf("%s: %v", args, err)
		}
	}
	if err := task.Run([]string{"restore", "redis-a", "x"}, func(args []string) (map[string]any, error) {
		return map[string]any{"got": strings.Join(args, "+")}, nil
	}); err != nil {
		t.Error(err)
	}
	const at = "POST /databases/redis-a/backups"
	want := []string{at + " {}", "GET /databases/redis-a/backups", at + "/restore {}", at + `/restore {"timestamp":"t1"}`, at + `/restore {"timestamp":"t1"}`, at + `/restore {"got":"x"}`}
	if got := strings.Join(*calls, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("calls\n%s\noutput %s", got, out)
	}

	*calls = nil
	for _, args := range [][]string{nil, {"dump"}, {"dump", " "}, {"dump", "a", "b"}, {"backups", "a", "b"}, {"prune", "a"}, {"restore", "a", "b", "c"},
		{"dump", "a", "-f"}, {"dump", "a", "--file"}, {"dump", "a", "-f=x"}, {"dump", "a", "--file=x"}, {"restore", "a", "-q"}, {"restore", "a", "--quiet"}} {
		if err := task.Run(args, nil); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
	if len(*calls) > 0 {
		t.Errorf("a refused command called the API: %v", *calls)
	}
}

func TestReadView(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	status := newMemStatus()
	dest := Destination{Backend: "s3", Allowed: true}
	view, err := ReadView(status, "res-1", dest, now)
	if err != nil {
		t.Fatal(err)
	}
	if !view.Miss || view.Status.ResourceID != "res-1" || view.Destination != dest {
		t.Errorf("a resource without a backup: %+v", view)
	}
	if raw, _ := json.Marshal(view); !strings.Contains(string(raw), `"backups":[]`) {
		t.Errorf("no list of backups: %s", raw)
	}
	status.rows["res-1"] = Status{ResourceID: "res-1", LastSuccessAt: now.Add(-time.Hour)}
	status.dumps["res-1"] = []Dump{{Timestamp: "20261226T110000Z"}}
	if view, err = ReadView(status, "res-1", dest, now); err != nil || view.Miss || len(view.Backups) != 1 {
		t.Errorf("%+v %v", view, err)
	}
}

func TestNewestBackup(t *testing.T) {
	status := newMemStatus()
	if _, err := Newest(status, "res-1"); err != ErrNotListed {
		t.Errorf("without a backup: %v", err)
	}
	status.dumps["res-1"] = []Dump{{Timestamp: "b"}, {Timestamp: "a"}}
	if got, err := Newest(status, "res-1"); err != nil || got != "b" {
		t.Errorf("%q %v", got, err)
	}
}
