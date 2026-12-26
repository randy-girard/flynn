package pluginui_test

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/pluginui"
	"github.com/randy-girard/flynn/pkg/pluginui/pluginuitest"
)

func TestFromPage(t *testing.T) {
	for name, c := range map[string]struct {
		path, kind string
		want       bool
	}{
		"a form":                    {"/api/backups", "application/x-www-form-urlencoded", true},
		"a form with a charset":     {"/api/backups", "Application/X-WWW-Form-Urlencoded; charset=UTF-8", true},
		"a form with a file":        {"/api/restore?from_page=1", "multipart/form-data; boundary=x", true},
		"a file from the dashboard": {"/api/restore?app_id=a", "multipart/form-data; boundary=x", false},
		"JSON":                      {"/api/backups", "application/json", false},
		"nothing":                   {"/api/backups", "", false},
	} {
		r := httptest.NewRequest("POST", c.path, nil)
		r.Header.Set("Content-Type", c.kind)
		if got := pluginui.FromPage(r); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestNotice(t *testing.T) {
	if got := pluginui.Notice("", nil); got != "" {
		t.Errorf("nothing to say: %q", got)
	}
	if got := pluginui.Notice("Restored <b>.", nil); !strings.Contains(got, "banner-ok") || !strings.Contains(got, ">Restored &lt;b&gt;.<") {
		t.Errorf("done: %q", got)
	}
	if got := pluginui.Notice("Restored.", errors.New("no <b>")); !strings.Contains(got, "banner-error") || !strings.Contains(got, ">no &lt;b&gt;<") || strings.Contains(got, "Restored") {
		t.Errorf("an error: %q", got)
	}
}

func TestDumpForms(t *testing.T) {
	one := pluginui.DumpForms("", "Restore RDB", "Restore this file? It replaces the data.")
	pluginuitest.CheckButtons(t, one)
	for _, want := range []string{`action="api/dump"`, `action="api/restore?from_page=1"`, `enctype="multipart/form-data"`, `name="dump" required`, "It replaces the data."} {
		if !strings.Contains(one, want) {
			t.Errorf("no %s in %s", want, one)
		}
	}
	two := pluginui.DumpForms(`a&b "c"`, "Restore <b>", "Restore?") + pluginui.DumpForms("d", "Restore", "Restore?")
	pluginuitest.CheckButtons(t, two)
	for _, want := range []string{`action="api/dump?instance=a%26b+%22c%22"`, `action="api/restore?from_page=1&amp;instance=a%26b+%22c%22"`, `action="api/dump?instance=d"`, "Restore &lt;b&gt;"} {
		if !strings.Contains(two, want) {
			t.Errorf("no %s in %s", want, two)
		}
	}
}
