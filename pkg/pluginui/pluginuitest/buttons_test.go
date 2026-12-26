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
<table><tr class="is-clickable" onclick="location.href='edit'"><td><a class="btn btn-ghost btn-sm" href="edit" onclick="event.stopPropagation()">Edit</a></td></tr></table>
<button type="button" class="btn btn-danger btn-sm" disabled onclick="drop()">Destroy</button><button type="button" class="blueprint-port" aria-label="Drag"></button>
<p>No license. <a class="table-link" href="license">Add a license</a>.</p><a class="table-link" href="apps/new-shop">new-shop</a>
<input type="search" aria-label="Filter"><input type="submit" class="btn btn-sm" form="f" value="Test">
<h3>Create the GitHub App</h3><div class="side-panel"><div class="side-panel-head"><h2>Add scheduled  job</h2></div><div class="rich-select" data-rich-select="app"><button type="button" class="input rich-select-trigger">Pick</button>
<div class="rich-select-create"><button type="button" class="rich-select-create-toggle">Add a new one</button><button type="button" class="btn btn-sm">Add</button></div></div>
<div class="side-panel-body"><form id="g"><input name="cmd"><button type="button" class="btn btn-ghost btn-sm" data-env-remove>Remove</button><button type="button" class="btn btn-ghost btn-sm" data-env-add>Add env var</button><button type="reset" class="btn btn-ghost btn-sm">Reset</button></form></div>` +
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
	for name, page := range map[string]string{
		"scripts with whole texts":     `<form><button class="btn btn-sm" onclick="drop('bob\'s', &quot;a'b&quot;); go(this.dataset.name)">Go</button></form><table><tr onclick="event.stopPropagation()"><td><a href="x">x</a></td></tr></table>`,
		"a question of the button":     `<form><button class="btn btn-danger btn-sm" ` + strings.Replace(pluginui.Confirm("Drop bob's?"), "onsubmit", "onclick", 1) + `>Drop</button></form>`,
		"a question for the dashboard": `<form data-confirm="Drop bob's?"><button class="btn btn-danger btn-sm">Drop</button></form>`,
		"a template without fields":    `<template><p>x</p></template>`,
		"a delete that is off":         `<form><button class="btn btn-danger btn-sm" disabled>Drop</button></form>`,
		"a script that is off":         `<fieldset disabled><button type="button" class="btn btn-sm" onclick="go()">Go</button></fieldset>`,
		"a password that is posted":    `<form method="POST"><input type="password" name="key"></form><input type="password" aria-label="no name">`,
		"a form in a cell":             `<table><tr><td><form><input name="a"></form></td></tr></table>`,
		"another aria-label":           `<div class="tab-toolbar"><div class="tab-toolbar-actions"><a class="btn btn-primary btn-sm" href="x" aria-label="Add user to shop">Add user</a></div></div>`,
	} {
		if got := check(page); got != "" {
			t.Errorf("%s: %s", name, got)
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

		// The dashboard drops the scripts of a page.
		"a button for a script":             {page: `<button type="button" id="dump" class="btn btn-sm">Back up now</button><script>document.getElementById("dump").onclick=run</script>`, want: `"Back up now" needs a script`},
		"a button with a script":            {page: `<button type="button" class="btn btn-sm" onclick="dashPost('api/scale')">Scale</button>`, want: `"Scale" needs a script`},
		"a button for a script in a form":   {page: form(`<button type="button" class="btn btn-sm">Test</button>`), want: `"Test" needs a script`},
		"an input for a script":             {page: form(`<input type="button" class="btn btn-sm" value="Test">`), want: `"Test" needs a script`},
		"a segment for a script":            {page: `<div class="segmented"><button type="button" class="active">Cron</button></div>`, want: `"Cron" needs a script`},
		"a select that no script knows":     {page: `<div class="rich-select"><button type="button" class="rich-select-trigger">Pick</button></div>`, want: `"Pick" needs a script`},
		"a question before nothing":         {page: `<button type="button" class="btn btn-sm" onclick="return confirm('Drop it?')">Drop</button>`, want: `"Drop" needs a script`},
		"a row that leads only by a script": {page: `<p><a class="btn btn-sm" href="x">Back</a></p><table><tr onclick="location.href='edit'"><td>rake</td></tr></table>`, want: `needs a script: <tr onclick="location.href='edit'">.`},
		"a row with a dead button":          {page: `<table><tr onclick="go()"><td><button type="button" class="btn btn-sm" disabled>Edit</button></td></tr></table>`, want: `needs a script: <tr onclick="go()">`},
		"a row with a dead link":            {page: `<table><tr onclick="go()"><td><a>rake</a></td></tr></table>`, want: `needs a script: <tr onclick="go()">`},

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

		// The scripts in attributes. HTML escapes do not count there: the browser decodes
		// them before it reads the script.
		"a name that ends a text of a script": {page: form(`<button type="button" class="btn btn-sm" onclick="drop('bob&#39;s')">Drop it</button>`), want: `a name can end a text of this script: drop('bob's')`},
		"a prompt with such a name":           {page: form(`<button class="btn btn-sm" onclick="return prompt('bob&#39;s?')">Rename</button>`), want: "a name can end a text"},
		"an address in a script":              {page: `<table><tr onclick="location.href='x/bob&#39;s'"><td>x</td></tr></table>`, want: "a name can end a text"},
		"a change of a field":                 {page: form(`<input name="a" onchange="set(&quot;bob&quot;s&quot;)">`), want: "a name can end a text"},
		"a name with a backslash":             {page: form(`<input name="a" onchange="set('bob\')">`), want: "a name can end a text"},
		"a question with a space":             {page: form(`<button class="btn btn-sm btn-danger" onclick="return confirm ('Drop bob&#39;s?')">Drop</button>`), want: "this question is not one text"},
		"a link with a script":                {page: `<p><a href=" JavaScript:drop()">Drop</a></p>`, want: `the link "Drop" is a script`},

		// What removes something, and what a browser does with a field or a form.
		"a delete without a question":     {page: form(`<button class="btn btn-danger btn-sm">Remove</button>`), want: `"Remove" does not ask first`},
		"a delete with dots":              {page: form(`<button class="btn btn-sm">Delete…</button>`), want: `"Delete…" does not ask first`},
		"a delete that is a cross":        {page: form(`<button class="btn btn-sm" aria-label="Delete domain">×</button>`), want: `"×" does not ask first`},
		"a delete beside a save":          {page: panel(`<button form="g" class="btn btn-danger btn-sm">Delete</button>`+pluginui.SubmitButton("Save", "")) + `<form id="g"></form>`, want: `"Delete" does not ask first`},
		"a form that is a script":         {page: `<form action="java&#9;script:x()">` + pluginui.Button{Label: "Go"}.HTML() + `</form>`, want: `"Go" sends its form to a script`},
		"a button that is a script":       {page: form(`<button class="btn btn-sm" formaction=" JavaScript:x()">Go</button>`), want: `"Go" sends its form to a script`},
		"a link that is a split script":   {page: `<a href="java&#10;script:x()">Go</a>`, want: `the link "Go" is a script`},
		"a danger without a question":     {page: form(`<button class="btn btn-danger btn-sm">Stop primary</button>`), want: `"Stop primary" does not ask first`},
		"a delete with an empty question": {page: `<form data-confirm=" "><button class="btn btn-sm">Detach</button></form>`, want: `"Detach" does not ask first`},
		"a question at another place":     {page: `<div onclick="return confirm('Drop it?')">x</div>` + form(`<button class="btn btn-sm">Detach</button>`), want: `"Detach" does not ask first`},
		"a password in the address":       {page: form(`<input type="password" name="key">`), want: `the form "f" puts the password "key" into the address: it has no method="post"`},
		"a password in a get form":        {page: `<form id="f" method="get"><input type="PASSWORD" name="key"></form>`, want: "into the address"},
		"a form directly in a table":      {page: `<table><form id="f"><tr><td><input name="a"></td></tr></form></table>`, want: `the form "f" is directly in a <table>`},
		"a form directly in a row":        {page: `<table><tr><form id="f"><td><input name="a"></td></form></tr></table>`, want: `the form "f" is directly in a <tr>`},
		"markup in a textarea":            {page: form(`<textarea name="a">x <b>y</b></textarea>`), want: `the field "a" has a <b> in its text`},
		"markup in an attribute":          {page: form(`<input name="a" value="<!-- x --><script>y</script>">`), want: "cannot read the page"},
		"another name for a reader":       {page: top(`<a class="btn btn-primary btn-sm" href="x" aria-label="Create user">Add user</a>`), want: `"Create user" is not called "Add ..."`},
		"a field in a template":           {page: form(`<template><input name="a"></template>`), want: `the field "a" is in a <template>`},
		"a form that starts in a panel":   {page: `<div class="side-panel"><form id="f"></div><input name="a"></form>`, want: `cannot read the page`},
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
	// Compared with Chromium.
	page2 := `<form id="f"><fieldset disabled><legend><input name="legend" value="1"></legend><input name="off" value="1"><fieldset><select name="off2"><option>1</select></fieldset><legend><input name="off3" value="1"></legend></fieldset>
<fieldset><input name="on" value="1"></fieldset><select name="first"><option disabled>a<option>b</select><select name="chosen"><option>a<option selected disabled>b</select>
<select name="all" ><option disabled>a</select><optgroup><select name="group"><optgroup disabled><option>a</optgroup><option>b</select>
<select name="list" size="3"><option>a<option>b</select><select name="one" size="1"><option>a</select><select name="two"><option selected>a<option selected>b</select><select name="many" multiple><option selected disabled>a<option selected>b</select></form>`
	want2 := url.Values{"legend": {"1"}, "on": {"1"}, "first": {"b"}, "group": {"b"}, "one": {"a"}, "two": {"b"}, "many": {"b"}}
	if got := Sent(t, page2, "f"); !reflect.DeepEqual(got, want2) {
		t.Errorf("got  %v\nwant %v", got, want2)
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

func TestSubmitIsTheRequestOfABrowser(t *testing.T) {
	page := `<form id="f" method="post" action="api/jobs?a=1&amp;b=2"><input name="cmd" value="rake"><input type="checkbox" name="on"></form><form id="get" action="x"></form><input name="late" form="f" value="1">`
	r := &recorder{}
	req := Submit(r, "/dashboard/", page, "f", url.Values{"cmd": {"a b"}, "on": {"on"}})
	if err := req.ParseForm(); err != nil {
		t.Fatal(err)
	}
	if want := (url.Values{"cmd": {"a b"}, "on": {"on"}, "late": {"1"}}); len(r.errs) != 0 || req.Method != "POST" || req.URL.String() != "/dashboard/api/jobs?a=1&b=2" || !reflect.DeepEqual(req.PostForm, want) {
		t.Errorf("%s %s %v, errors %v", req.Method, req.URL, req.PostForm, r.errs)
	}
	for want, send := range map[string]func(testing.TB){
		`the form "f" has no field "name"`:     func(t testing.TB) { Submit(t, "/", page, "f", url.Values{"name": {"x"}}) },
		`the form "get" is not sent with POST`: func(t testing.TB) { Submit(t, "/", page, "get", nil) },
		`0 elements with the id "g", not one`:  func(t testing.TB) { Submit(t, "/", page, "g", nil) },
	} {
		r := &recorder{}
		if send(r); !strings.Contains(strings.Join(r.errs, "\n"), want) {
			t.Errorf("%q does not contain %q", r.errs, want)
		}
	}
}
