package pluginuitest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/pluginui"
)

type recorder struct {
	testing.TB
	errs []string
}

func (r *recorder) Helper()                      {}
func (r *recorder) Errorf(f string, args ...any) { r.errs = append(r.errs, fmt.Sprintf(f, args...)) }

func check(page string, primary ...string) string {
	r := &recorder{}
	CheckButtons(r, page, primary...)
	return strings.Join(r.errs, "\n")
}

const foot = `<div class="side-panel-foot"><a class="btn btn-ghost btn-sm" href="./">Cancel</a>%s</div>`

func TestCheckButtonsAcceptsTheSharedLook(t *testing.T) {
	page := `<!doctype html><html><head><meta charset="utf-8"><style>a < b {}</style></head><body>
<script>if (a < b && c) { x("</div>"); }</script><!-- <button> -->
` + pluginui.Toolbar(`<h2>Topics &nbsp; &middot; all</h2>`, pluginui.AddLink("Create topic", "new")) + `
<div class="card-head-row"><h2>Users</h2><div class="table-actions">` + pluginui.SubmitButton("Add user", "f") + `</div></div>
<form id="f" onsubmit="return confirm('a > b')"><input name="user" required><select><option selected>a<option>b</select><br>
<button type="submit" class="btn btn-danger btn-sm" disabled>Drop</button></form>
<div class="segmented"><button type="button" class="active">Cron</button><button type="button" class="">Interval</button></div>
<div class="side-panel"><button type="button" class="input rich-select-trigger">Pick</button>
<div class="side-panel-body"><button type="button" class="btn btn-ghost btn-sm">Add env var</button></div>` +
		fmt.Sprintf(foot, `<button type="submit" class="btn btn-sm" name="preview" value="1">Preview</button>`+pluginui.SubmitButton("Save job", "g")) + `</div></body></html>`
	if got := check(page, "Create topic", "Add user", "Save job"); got != "" {
		t.Error(got)
	}
	del := fmt.Sprintf(foot, `<button type="submit" class="btn btn-danger btn-sm">Delete</button>`)
	if got := check(del); got != "" {
		t.Error(got)
	}
}

func TestCheckButtonsRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		page, want string
		primary    []string
	}{
		"a button without a class":     {page: `<button type="submit">Drop</button>`, want: `"Drop" has no class`},
		"the classes of the old pages": {page: `<button class="danger">Drop</button>`, want: `"Drop"`},
		"an old class next to btn":     {page: `<button class="btn btn-sm primary">Save</button>`, want: `"Save"`},
		"a plain add button":           {page: `<div class="tab-toolbar-actions"><a class="btn btn-sm" href="x">Add app</a></div>`, want: `"Add app"`},
		"a full-size add button":       {page: `<div class="tab-toolbar-actions"><a class="btn btn-primary" href="x">New app</a></div>`, want: `"New app"`},
		"an add button in the text":    {page: `<form><p><button class="btn btn-primary btn-sm">Create user</button></p></form>`, want: `"Create user" is not`},
		"table actions in a row":       {page: `<table><tr><td class="table-actions"><button class="btn btn-primary btn-sm">Create user</button></td></tr></table>`, want: `"Create user" is not`},
		"a plain submit of a panel":    {page: fmt.Sprintf(foot, `<button type="submit" class="btn btn-sm">Save</button>`), want: `"Save"`},
		"a panel that sends nothing":   {page: fmt.Sprintf(foot, ""), want: "no submit button"},
		"a full-size button of a panel": {page: fmt.Sprintf(foot, `<a class="btn btn-ghost" href="x">Back</a>`+pluginui.SubmitButton("Save", "")),
			want: `"Back"`},
		"a wanted button that is not there": {page: `<p>no access</p>`, primary: []string{"Create topic"}, want: `no button "Create topic"`},
		"a wanted button with another look": {page: `<div class="tab-toolbar-actions"><a class="btn btn-sm" href="x">Connect</a></div>`,
			primary: []string{"Connect"}, want: `"Connect"`},
	} {
		if got := check(c.page, c.primary...); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q does not contain %q", name, got, c.want)
		}
	}
}
