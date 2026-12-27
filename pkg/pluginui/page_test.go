package pluginui

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestButtonsLookTheSameInEveryPlugin(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{AddLink("Add <app>", `new?a=1&b="2"`),
			`<a class="btn btn-primary btn-sm" href="new?a=1&amp;b=&#34;2&#34;">Add &lt;app&gt;</a>`},
		// Without an address it is still a link: a button would send the form around it.
		{AddLink("Add app", ""),
			`<a class="btn btn-primary btn-sm" href="#">Add app</a>`},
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

func TestFailedSaysWhatFailedAndWhen(t *testing.T) {
	at := time.Date(2026, 12, 26, 15, 4, 0, 0, time.FixedZone("EST", -5*3600))
	want := `<p class="banner">The upgrade of a&lt;b, started 26 December 20:04 UTC, failed: no &#34;room&#34;</p>`
	if got := Failed("The upgrade of a<b", at, `no "room"`); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestStyleHasEveryClassOfTheHelpers(t *testing.T) {
	page := Failed("a", time.Time{}, "b") + AddLink("a", "b") + SubmitButton("a", "") + Button{Kind: Danger}.HTML() + Button{Kind: Ghost}.HTML() + Toolbar("a", "b")
	for _, m := range regexp.MustCompile(`class="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		for _, class := range strings.Fields(m[1]) {
			if !regexp.MustCompile(`\.` + class + `[ ,.:{]`).MatchString(CSS) {
				t.Errorf("the stylesheet has no .%s", class)
			}
		}
	}
}

// A name can have a quote, and what follows it must not get out of the text.
func TestConfirmKeepsTheNameInTheQuestion(t *testing.T) {
	for question, want := range map[string]string{
		"Drop it?":                  `onsubmit="return confirm(&#34;Drop it?&#34;)"`,
		"Delete bob's group?":       `onsubmit="return confirm(&#34;Delete bob&#39;s group?&#34;)"`,
		`Delete "a"?`:               `onsubmit="return confirm(&#34;Delete \&#34;a\&#34;?&#34;)"`,
		`x');alert(1);//`:           `onsubmit="return confirm(&#34;x&#39;);alert(1);//&#34;)"`,
		`x");alert(1);//`:           `onsubmit="return confirm(&#34;x\&#34;);alert(1);//&#34;)"`,
		"a\\\nb</form> &amp; &#34;": `onsubmit="return confirm(&#34;a\\\nb\u003c/form\u003e \u0026amp; \u0026#34;&#34;)"`,
	} {
		if got := Confirm(question); got != want {
			t.Errorf("%q\ngot  %s\nwant %s", question, got, want)
		}
	}
}

// The actions of a section are at the right, also when it has no heading.
func TestStylePutsTheActionsAtTheRight(t *testing.T) {
	for class, want := range map[string]string{
		"tab-toolbar": "flex-end", "tab-toolbar.is-spread": "space-between", "card-head-row": "space-between",
		"table-actions": "flex-end", "side-panel-foot": "flex-end",
	} {
		m := regexp.MustCompile(`(?m)^\.`+regexp.QuoteMeta(class)+` \{([^}]*)\}`).FindAllStringSubmatch(CSS, -1)
		if len(m) != 1 || !strings.Contains(m[0][1], " justify-content: "+want+";") {
			t.Errorf(".%s is not one rule with justify-content: %s: %q", class, want, m)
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
