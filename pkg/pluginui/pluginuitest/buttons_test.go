package pluginuitest

import (
	"fmt"
	"net/url"
	"reflect"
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
` + pluginui.Toolbar(`<h2>Topics &nbsp; &middot; all</h2>`, pluginui.AddLink("Add topic", "new")) + `
<div class="card-head-row"><h2>Users</h2><div class="table-actions">` + pluginui.SubmitButton("Add user", "f") + `</div></div>
<form id="f" onsubmit="return confirm('a > b')"><input name="user" required><select><option selected>a<option>b</select><br>
<button type="submit" class="btn btn-danger btn-sm" disabled>Drop</button></form>
<div class="segmented"><button type="button" class="active">Cron</button><button type="button" class="">Interval</button></div>
<p>No license. <a class="table-link" href="license">Add a license</a>.</p><a class="table-link" href="apps/new-shop">new-shop</a>
<input type="search" aria-label="Filter"><input type="submit" class="btn btn-sm" form="f" value="Test">
<h3>Create the GitHub App</h3><div class="side-panel"><div class="side-panel-head"><h2>Add scheduled  job</h2></div><div class="rich-select"><button type="button" class="input rich-select-trigger">Pick</button>
<div class="rich-select-create"><button type="button" class="rich-select-create-toggle">Add a new one</button><button type="button" class="btn btn-sm">Add</button></div></div>
<div class="side-panel-body"><form id="g"><input name="cmd"><button type="button" class="btn btn-ghost btn-sm">Add env var</button></form></div>` +
		fmt.Sprintf(foot, `<button type="submit" form="g" class="btn btn-sm" name="preview" value="1">Preview</button>`+pluginui.SubmitButton("Add scheduled job", "g")) + `</div></body></html>`
	if got := check(page, "Add topic", "Add user", "Add scheduled job"); got != "" {
		t.Error(got)
	}
	two := ""
	for _, name := range []string{"Add app", "Invite user"} {
		two += `<form class="side-panel"><div class="side-panel-head"><h2>` + name + `</h2></div>` + fmt.Sprintf(foot, pluginui.SubmitButton(name, "")) + `</form>`
	}
	if got := check(two); got != "" {
		t.Error(got)
	}
	for _, ask := range []string{pluginui.Confirm(`Delete bob's "group"\?`), `onsubmit="return confirm('Drop it?');"`, `onsubmit="return confirm('Remove ' + &#34;bob's&#34; + '?')"`} {
		if got := check(`<form ` + ask + `>` + pluginui.Button{Label: "Delete"}.HTML() + `</form>`); got != "" {
			t.Errorf("%s: %s", ask, got)
		}
	}
	del := `<form class="side-panel">` + fmt.Sprintf(foot, `<button type="submit" class="btn btn-danger btn-sm">Delete</button>`) + `</form>`
	if got := check(del); got != "" {
		t.Error(got)
	}
}

func TestCheckButtonsRefuses(t *testing.T) {
	form := func(s string) string { return `<form id="f">` + s + `</form>` }
	top := func(s string) string {
		return `<div class="tab-toolbar"><div class="tab-toolbar-actions">` + s + `</div></div>`
	}
	panel := func(s string) string { return form(`<div class="side-panel">` + fmt.Sprintf(foot, s) + `</div>`) }
	for name, c := range map[string]struct {
		page, want string
		primary    []string
	}{
		"a button without a class":          {page: form(`<button type="submit">Drop</button>`), want: `"Drop" has no class`},
		"the classes of the old pages":      {page: form(`<button class="danger">Drop</button>`), want: `"Drop" has the class "danger"`},
		"an old class next to btn":          {page: form(`<button class="btn btn-sm primary">Save</button>`), want: `"Save" has the class`},
		"a plain add button":                {page: top(`<a class="btn btn-sm" href="x">Add app</a>`), want: `"Add app" has the class`},
		"a full-size add button":            {page: top(`<a class="btn btn-primary" href="x">Add app</a>`), want: `"Add app" has the class`},
		"an add button in the text":         {page: form(`<p><button class="btn btn-primary btn-sm">Add user</button></p>`), want: `"Add user" is not`},
		"an add button in a card":           {page: form(`<div class="card"><button class="btn btn-primary btn-sm">Add user</button></div>`), want: `"Add user" is not`},
		"table actions in a row":            {page: form(`<table><tr><td class="table-actions"><button class="btn btn-primary btn-sm">Add user</button></td></tr></table>`), want: `"Add user" is not`},
		"actions without a toolbar":         {page: form(`<div class="tab-toolbar-actions"><button class="btn btn-primary btn-sm">Add user</button></div>`), want: `"Add user" is not`},
		"a provision button":                {page: form(`<button class="btn btn-sm">Provision</button>`), want: `"Provision" has the class`},
		"an invite button":                  {page: form(`<button class="btn btn-sm">Invite user</button>`), want: `"Invite user" has the class`},
		"an add link without btn":           {page: `<div class="card"><a href="new">Add app</a></div>`, want: `"Add app" has the class ""`},
		"an add button in small case":       {page: top(`<a class="btn btn-sm" href="x">add app</a>`), want: `"add app" has the class`},
		"an input that submits":             {page: form(`<input type="submit" value="Add user">`), want: `"Add user" has no class`},
		"a full-size input":                 {page: form(`<input type="submit" class="btn btn-primary" value="Save">`), want: `"Save" is not small`},
		"a full-size primary button":        {page: form(`<button class="btn btn-primary">Save app</button>`), want: `"Save app" is not small`},
		"a full-size danger button":         {page: form(`<button class="btn btn-danger">Drop app</button>`), want: `"Drop app" is not small`},
		"a full-size plain button":          {page: `<a class="btn" href="x">Back</a>`, want: `"Back" is not small`},
		"a full-size button of a panel":     {page: panel(`<a class="btn btn-ghost" href="x">Back</a>` + pluginui.SubmitButton("Save", "")), want: `"Back" is not small`},
		"a plain submit of a panel":         {page: panel(`<button type="submit" class="btn btn-sm">Save</button>`), want: `"Save" sends the side panel`},
		"a panel that sends nothing":        {page: panel(""), want: "no submit button"},
		"a panel without a foot":            {page: form(`<div class="side-panel"><input name="a">` + pluginui.SubmitButton("Save", "") + `</div>`), want: "no foot"},
		"an add button after a panel":       {page: panel(pluginui.SubmitButton("Save", "")) + form(pluginui.SubmitButton("Add app", "")), want: `"Add app" is not`},
		"a wanted button that is not there": {page: `<p>no access</p>`, primary: []string{"Add topic"}, want: `no button "Add topic"`},
		"a wanted button with another look": {page: top(`<a class="btn btn-sm" href="x">Connect</a>`), primary: []string{"Connect"}, want: `"Connect" has the class`},
		"a name that ends the question": {page: `<form onsubmit="return confirm('Delete bob&#39;s group?')">` + pluginui.Button{Label: "Delete"}.HTML() + `</form>`,
			want: "confirm('Delete bob's group?')"},
		"a second question, which a browser ignores": {page: `<form onsubmit="return confirm('Delete bob&#39;s group?')" ` + pluginui.Confirm("Delete it?") + `>` + pluginui.Button{Label: "Delete"}.HTML() + `</form>`,
			want: "confirm('Delete bob's group?')"},
		"a question of a button":     {page: form(`<button class="btn btn-sm" onclick="return confirm('Drop bob&#39;s?')">Drop</button>`), want: "confirm('Drop bob's?')"},
		"a button that says create":  {page: top(`<a class="btn btn-primary btn-sm" href="x">Create app</a>`), want: `"Create app" is not called "Add ..."`},
		"a button that says new":     {page: top(`<a class="btn btn-primary btn-sm" href="x">new app</a>`), want: `"new app" is not called "Add ..."`},
		"a section that says create": {page: `<form id="f"></form>` + pluginui.Toolbar(`<h2>Create topic</h2>`, pluginui.SubmitButton("Add topic", "f")), want: `"Create topic" is not called "Add ..."`},
		"a panel that says new":      {page: form(`<div class="side-panel"><div class="side-panel-head"><h2>New job</h2></div>` + fmt.Sprintf(foot, pluginui.SubmitButton("Add job", "")) + `</div>`), want: `"New job" is not called "Add ..."`},
		"a panel with two names":     {page: form(`<div class="side-panel"><div class="side-panel-head"><h2>Add job</h2></div>` + fmt.Sprintf(foot, pluginui.SubmitButton("Save job", "")) + `</div>`), want: `the panel "Add job" has no submit button with this name`},
		"two panels":                 {page: panel(pluginui.SubmitButton("Add job", "")) + `<form><div class="side-panel"><div class="side-panel-head"><h2>Add job</h2></div>` + fmt.Sprintf(foot, pluginui.SubmitButton("Save", "")) + `</div></form>`, want: `the panel "Add job" has no submit button with this name`},
		"a page that cannot be read": {page: form(`<button class="btn btn-sm" onclick="return confirm("Drop?")">Drop</button>`), want: "cannot read the page"},

		// The forms. A browser hides each of these faults.
		"a submit without a form":              {page: `<button class="btn btn-sm">Drop</button>`, want: `"Drop" sends no form`},
		"an input without a form":              {page: `<input type="submit" class="btn btn-sm" value="Drop">`, want: `"Drop" sends no form`},
		"a form that is not there":             {page: form(`<input name="user">`) + top(pluginui.SubmitButton("Add user", "user-form")), want: `"Add user" is for the form "user-form", and the page has 0`},
		"a form that is there twice":           {page: form("") + form("") + top(pluginui.SubmitButton("Add user", "f")), want: `2 elements have the id "f"`},
		"another element with the id":          {page: `<div id="f"></div>` + form("") + top(pluginui.SubmitButton("Add user", "f")), want: `2 elements have the id "f"`},
		"an id that is not of a form":          {page: `<div id="g"></div>` + top(pluginui.SubmitButton("Add user", "g")), want: `"Add user" is for the form "g", and the page has 0`},
		"a form in a form":                     {page: form(`<form class="x"><input></form>`), want: "a form is inside of another one"},
		"a field after a form in it":           {page: form(`<div><form class="x"><input></form></div><input type="hidden" name="images">`), want: `the field "images" is in no form`},
		"a field without a form":               {page: `<select name="size"><option>1</select>` + form(""), want: `the field "size" is in no form`},
		"a field of a missing form":            {page: `<textarea name="note" form="g"></textarea>`, want: `"note" is for the form "g", and the page has 0`},
		"a link without an address":            {page: top(`<a class="btn btn-primary btn-sm">Add app</a>`), want: `"Add app" leads nowhere`},
		"a link of AddLink without an address": {page: top(pluginui.AddLink("Add app", "")), want: `"Add app" leads nowhere`},
	} {
		if got := check(c.page, c.primary...); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q does not contain %q", name, got, c.want)
		}
	}
}

func TestSentIsWhatABrowserSends(t *testing.T) {
	page := `<input name="far" form="f" value="1&amp;2"><form id="f"><input name="text" value="a"><input name="empty"><input type="hidden" name="list" value="x,y">
<input type="checkbox" name="off"><input type="checkbox" name="on" checked><input type="radio" name="size" value="s"><input type="radio" name="size" value="m" checked>
<input name="gone" value="1" disabled><input value="no name"><textarea name="note">
two
lines</textarea>
<select name="first"><option value="1">One<option value="2">Two</select><select name="picked"><option value="1">One</option><option selected> Two </option></select>
<select name="many" multiple><option selected>a</option><option>b</option><option selected>c</option></select><select name="none" multiple><option>a</option></select>
<button name="preview" value="1" class="btn btn-sm">Preview</button><input type="submit" name="go" value="Go"><input type="file" name="up">
<input name="other" form="g" value="1"></form><form id="g"></form>
<form id="outer"><input name="before" value="1"><form><input name="inner" value="1"></form><input name="after" value="1"></form>`
	want := url.Values{"far": {"1&2"}, "text": {"a"}, "empty": {""}, "list": {"x,y"}, "on": {"on"}, "size": {"m"}, "note": {"two\nlines"},
		"first": {"1"}, "picked": {"Two"}, "many": {"a", "c"}}
	if got := Sent(t, page, "f"); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	// A browser ignores the inner form, and its end tag ends the outer one.
	if got, want := Sent(t, page, "outer"), (url.Values{"before": {"1"}, "inner": {"1"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	r := &recorder{}
	if got := Sent(r, page, "none"); len(got) != 0 || len(r.errs) != 1 {
		t.Errorf("a form that is not on the page: %v %v", got, r.errs)
	}
}
