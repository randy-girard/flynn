package pluginui

import (
	"regexp"
	"strings"
	"testing"
)

func TestButtonsLookTheSameInEveryPlugin(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{AddLink("Add <app>", `new?a=1&b="2"`),
			`<a class="btn btn-primary btn-sm" href="new?a=1&amp;b=&#34;2&#34;">Add &lt;app&gt;</a>`},
		{SubmitButton("Save", ""),
			`<button type="submit" class="btn btn-primary btn-sm">Save</button>`},
		{SubmitButton("Create topic", "topic-form", [2]string{"data-name-submit"}, [2]string{"data-confirm", `Create "a"?`}),
			`<button type="submit" form="topic-form" class="btn btn-primary btn-sm" data-name-submit data-confirm="Create &#34;a&#34;?">Create topic</button>`},
		{Button{Label: "Drop", Kind: Danger}.HTML(),
			`<button type="submit" class="btn btn-danger btn-sm">Drop</button>`},
		{Button{Label: "Close", Kind: Ghost, Href: "./"}.HTML(),
			`<a class="btn btn-ghost btn-sm" href="./">Close</a>`},
		{Button{Label: "Back up now", Type: "button", Attrs: [][2]string{{"id", "dump"}}}.HTML(),
			`<button type="button" class="btn btn-sm" id="dump">Back up now</button>`},
	} {
		if c.got != c.want {
			t.Errorf("got  %s\nwant %s", c.got, c.want)
		}
	}
}

func TestToolbarPutsTheActionsAtTheRight(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{Toolbar("", AddLink("New", "new")),
			`<div class="tab-toolbar"><div class="tab-toolbar-actions"><a class="btn btn-primary btn-sm" href="new">New</a></div></div>`},
		{Toolbar("<h2>Users</h2>", "<i>1</i>", "", "<i>2</i>"),
			`<div class="tab-toolbar is-spread"><h2>Users</h2><div class="tab-toolbar-actions"><i>1</i><i>2</i></div></div>`},
		// A user who may only read gets no actions.
		{Toolbar("<h2>Users</h2>", ""), `<div class="tab-toolbar is-spread"><h2>Users</h2></div>`},
		{Toolbar("", ""), ""},
	} {
		if c.got != c.want {
			t.Errorf("got  %s\nwant %s", c.got, c.want)
		}
	}
}

func TestStyleHasEveryClassOfTheHelpers(t *testing.T) {
	page := AddLink("a", "b") + SubmitButton("a", "") + Button{Kind: Danger}.HTML() + Button{Kind: Ghost}.HTML() + Toolbar("a", "b")
	for _, m := range regexp.MustCompile(`class="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		for _, class := range strings.Fields(m[1]) {
			if !regexp.MustCompile(`\.` + class + `[ ,.:{]`).MatchString(CSS) {
				t.Errorf("the stylesheet has no .%s", class)
			}
		}
	}
}

func TestStyle(t *testing.T) {
	if want := "<style>\n" + CSS + "</style>"; Style() != want {
		t.Errorf("Style() = %.60q...", Style())
	}
	// It is not a format string, and it must not end the element or load anything.
	for _, bad := range []string{"%%", "</", "@import", "url("} {
		if strings.Contains(CSS, bad) {
			t.Errorf("the stylesheet contains %q", bad)
		}
	}
	if open, end := strings.Count(CSS, "{"), strings.Count(CSS, "}"); open == 0 || open != end {
		t.Errorf("%d { and %d }", open, end)
	}
	// The dashboard styles no button without a class, so a page that needs a rule
	// here looks different there.
	if m := regexp.MustCompile(`(?m)^\s*button\b[^,{]*[{]|^button[.:,]`).FindString(CSS); m != "" {
		t.Errorf("the stylesheet styles a button without a class: %q", m)
	}
}

// The light colours are there twice: for the system's theme and for the chosen one.
func TestStyleLightThemesAreEqual(t *testing.T) {
	vars := regexp.MustCompile(`--[\w-]+: [^;]+;`)
	block := func(start string) []string {
		_, rest, ok := strings.Cut(CSS, start)
		if !ok {
			t.Fatalf("no %s", start)
		}
		body, _, _ := strings.Cut(rest, "}")
		return vars.FindAllString(body, -1)
	}
	system, chosen := block(`:root:not([data-theme="dark"]) {`), block(`html[data-theme="light"] {`)
	if len(system) == 0 || strings.Join(system, "") != strings.Join(chosen, "") {
		t.Errorf("system %v\nchosen %v", system, chosen)
	}
}
