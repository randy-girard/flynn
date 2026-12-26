package tenantbackup

import (
	"errors"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/pluginui/pluginuitest"
)

// NEW-159: the buttons of this page needed a script, which the dashboard drops.
func TestPage(t *testing.T) {
	page := Page{
		View: View{
			Destination: Destination{Backend: "s3", Bucket: "dumps", Region: "eu <1>", Allowed: true},
			Backups:     []Dump{{Timestamp: "20260102T030405Z", Databases: []string{"shop", `<i>`}}, {Timestamp: "20260101T030405Z"}},
		},
		Note:     "Only <code>shop</code>.",
		Fields:   `<label><input type="checkbox" name="force" value="true"> Append</label>`,
		Question: "Restore the chosen backup?",
	}
	got := page.HTML()
	pluginuitest.CheckButtons(t, got)
	for _, want := range []string{"Back up now", "Restore selected", `action="api/backups"`, "Restore the chosen backup?", "Only <code>shop</code>.", "Stored in s3 · dumps · eu &lt;1&gt;<", "20260102T030405Z · shop, &lt;i&gt;</option>", ">20260101T030405Z</option>"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
	for _, no := range []string{"No current backup", "No backups yet", "banner"} {
		if strings.Contains(got, no) {
			t.Errorf("%q in %s", no, got)
		}
	}
	if sent := pluginuitest.Sent(t, got, "restore-form"); !reflect.DeepEqual(sent, url.Values{"timestamp": {"20260102T030405Z"}}) {
		t.Errorf("the newest backup is not chosen: %v", sent)
	}

	page.View.Backups, page.View.Miss, page.Done = nil, true, "Backed up <1>."
	got = page.HTML()
	pluginuitest.CheckButtons(t, got)
	if strings.Contains(got, "Restore selected") || !strings.Contains(got, "No backups yet") || !strings.Contains(got, "No current backup") || !strings.Contains(got, "Backed up &lt;1&gt;.") {
		t.Errorf("without a backup: %s", got)
	}

	page.View = View{Destination: Destination{Backend: "postgres"}, Miss: true, Backups: []Dump{{Timestamp: "20260101T030405Z"}}}
	page.Err = errors.New("lock lost")
	got = page.HTML()
	pluginuitest.CheckButtons(t, got)
	if strings.Contains(got, "Back up now") || strings.Contains(got, "Restore selected") || strings.Contains(got, "No current backup") || !strings.Contains(got, "Backups are unavailable while") || !strings.Contains(got, "lock lost") || strings.Contains(got, "Stored in") {
		t.Errorf("without an object storage: %s", got)
	}
}

func TestPageSaysWhatAFormDid(t *testing.T) {
	var p Page
	if p.BackedUp(Result{Timestamp: "20260102T030405Z"}, nil); p.Err != nil || p.Done != "The backup 20260102T030405Z is complete." {
		t.Errorf("a backup: %q %v", p.Done, p.Err)
	}
	if p.BackedUp(Result{Timestamp: "20260102T030405Z", Skipped: []string{"tmp", "sys"}}, nil); !strings.Contains(p.Done, "Left out: tmp, sys.") {
		t.Errorf("a backup without two databases: %q", p.Done)
	}
	p = Page{}
	if p.BackedUp(Result{Timestamp: "20260102T030405Z"}, ErrBusy); p.Err != ErrBusy || p.Done != "" {
		t.Errorf("a failed backup: %q %v", p.Done, p.Err)
	}

	form := func(body string) (*Page, string) {
		r := httptest.NewRequest("POST", "/dashboard/api/backups/restore?timestamp=20200101T000000Z", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		p, got := &Page{}, "nothing"
		p.Restore(r, func(stamp string) error {
			got = stamp
			if stamp == "gone" {
				return ErrNotListed
			}
			return nil
		})
		return p, got
	}
	if p, got := form("timestamp=+20260102T030405Z+"); got != "20260102T030405Z" || p.Err != nil || p.Done != "The backup 20260102T030405Z is restored." {
		t.Errorf("a restore: %q %q %v", got, p.Done, p.Err)
	}
	if p, got := form("timestamp=gone"); got != "gone" || p.Err != ErrNotListed || p.Done != "" {
		t.Errorf("a failed restore: %q %q %v", got, p.Done, p.Err)
	}
	// The address does not name a backup, and no name is not the newest one.
	if p, got := form("timestamp=+"); got != "nothing" || p.Err == nil {
		t.Errorf("a restore of nothing: %q %v", got, p.Err)
	}
	if got := (Page{Err: ErrBusy}).HTML(); strings.Contains(got, "unavailable") || strings.Contains(got, "Stored in") {
		t.Errorf("a page without a view: %s", got)
	}
}
