// Package pluginuitest checks that the pages of a plugin look like those of the others,
// and that their forms send what they show.
package pluginuitest

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

const primaryClass = "btn btn-primary btn-sm"

var (
	adds = regexp.MustCompile(`(?i)^(add|create|new|invite|provision)(\s|$)`)
	// otherVerbs are other names for "Add ...", which one action must not have.
	otherVerbs = regexp.MustCompile(`(?i)^(create|new)(\s|$)`)
	// asks is a question that is one text, or texts with a + between them.
	asks     = regexp.MustCompile(`^\s*return confirm\s*\(\s*` + jsText + `(\s*\+\s*` + jsText + `)*\s*\)\s*;?\s*$`)
	question = regexp.MustCompile(`\bconfirm\s*\(`)
	texts    = regexp.MustCompile(jsText)
	removes  = regexp.MustCompile(`(?i)^(delete|destroy|detach|drop|flush|purge|remove|reset|revoke|uninstall)(\W|$)`)
)

const jsText = `(?:'(?:[^'\\\n]|\\.)*'|"(?:[^"\\\n]|\\.)*")`

// topRight reports whether b is in the head of a section, where the actions are at the
// right, or in the foot of a side panel.
func topRight(b *element) bool {
	return b.foot != nil || b.inside("tab-toolbar-actions") && b.inside("tab-toolbar") ||
		b.inside("table-actions") && b.inside("card-head-row")
}

// inSentence reports whether b is a link in a text, such as "No license. Add a license."
// It leads to the place where something is added, so it may look like a link.
func inSentence(b *element) bool {
	return b.tag == "a" && !b.has("btn") && b.in != nil && strings.TrimSpace(b.in.text) != ""
}

// CheckButtons fails the test unless the buttons of page look as in every other plugin,
// also in the dashboard, which drops the styles of a plugin:
//   - A button has the classes btn and btn-sm, or it is a part of a control that has its
//     own class. An <input type="submit"> is a button too.
//   - What adds something is btn btn-primary btn-sm and is at the top right of its
//     section. So is each button of the page whose label is in primary. Three are left
//     out: a link in a sentence, the rows that a side panel adds to its own form, and
//     the value that a rich select adds to its list.
//   - It is called "Add ..." on the button that opens a side panel, in the title of the
//     panel and on its submit button, not "Create ..." or "New ...". Two other actions
//     have a name of their own: "Invite ..." and "Provision ...".
//   - A side panel has a foot, and there its submit button is btn btn-primary btn-sm.
//     One that removes something is btn-danger.
//   - A link that looks like a button has an address.
//
// It fails too if the page needs a script of its own, because the dashboard drops those:
//   - A button sends a form, or it is a link. Others are for a script. Left out are a
//     disabled button, and the buttons that the dashboard has a script for: those of a
//     rich select (data-rich-select), of the rows of variables (data-env-add and
//     data-env-remove) and of a graph.
//   - What has an onclick is a link or a submit button, or has one in it, as a row with
//     the link "Edit" does. The dashboard asks the question of an onclick or onsubmit.
//
// And it fails unless the forms of the page work, which a browser does not tell:
//   - Each submit button is in a form, or its attribute form is the id of one.
//   - Each field with a name belongs to a form.
//   - No form is inside of another one, and no two elements share the id of a form.
//   - None is directly in a <table> or a <tr>, and a password is not sent with GET, which
//     puts it into the address.
//   - What removes something asks first, or it is the only one that sends something in the
//     foot of a side panel.
//   - A name cannot end a text of a script in an attribute. Give the test a name with a '
//     in it. Write a question with pluginui.Confirm, and put a name for a script into a
//     data- attribute. No address is a script.
func CheckButtons(t testing.TB, page string, primary ...string) {
	t.Helper()
	doc, err := parse(page)
	if err != nil {
		t.Errorf("cannot read the page: %v", err)
	}
	found := map[string]bool{}
	saves := map[*element]bool{}
	sends := map[*element][]string{} // the submit buttons of a side panel
	for _, b := range doc.controls {
		label := b.label()
		add := adds.MatchString(label) && !inSentence(b)
		if !b.button() && !(b.tag == "a" && (b.has("btn") || add)) {
			continue
		}
		found[label] = true
		small := b.has("btn-sm")
		switch {
		case b.class() == "" && b.tag != "a" && !b.in.has("segmented"):
			t.Errorf("%q has no class", label)
		case b.has("primary") || b.has("danger"):
			t.Errorf("%q has the class %q, which the dashboard does not know", label, b.class())
		case b.has("btn") && !small || b.foot != nil && !b.has("btn"):
			t.Errorf("%q is not small: it has the class %q", label, b.class())
		}
		if href := b.attrs["href"]; b.tag == "a" && (href == "" || href == "#") {
			t.Errorf("%q leads nowhere", label)
		}
		for _, name := range []string{label, b.attrs["aria-label"]} {
			if add && otherVerbs.MatchString(name) {
				t.Errorf(`%q is not called "Add ..."`, name)
			}
		}
		if add && !b.inside("side-panel-body") && !b.inside("rich-select") || slices.Contains(primary, label) {
			if b.class() != primaryClass {
				t.Errorf("%q has the class %q, not %q", label, b.class(), primaryClass)
			}
			if !topRight(b) {
				t.Errorf("%q is not at the top right of its section: it is in %q", label, b.around())
			}
		}
		// One with a name sends a value of its own, such as a preview.
		if b.foot != nil && b.submit() && b.attrs["name"] == "" {
			if b.class() != primaryClass && !b.has("btn-danger") {
				t.Errorf("%q sends the side panel and has the class %q, not %q", label, b.class(), primaryClass)
			}
			saves[b.foot] = true
			panel := b.foot.up("side-panel")
			sends[panel] = append(sends[panel], label)
		}
	}
	for _, h := range doc.headings {
		title := h.label()
		if (h.inside("tab-toolbar") || h.inside("side-panel-head")) && otherVerbs.MatchString(title) {
			t.Errorf(`%q is not called "Add ..."`, title)
		}
		if panel := h.up("side-panel"); h.inside("side-panel-head") && adds.MatchString(title) && !slices.Contains(sends[panel], title) {
			t.Errorf("the panel %q has no submit button with this name: %q", title, sends[panel])
		}
	}
	if len(doc.panels) > len(doc.feet) {
		t.Errorf("a side panel has no foot")
	}
	if len(saves) < len(doc.feet) {
		t.Errorf("a side panel has no submit button")
	}
	for _, label := range primary {
		if !found[label] {
			t.Errorf("the page has no button %q", label)
		}
	}
	checkScripts(t, doc)
	checkForms(t, doc)
}

// isScript reports whether address runs a script. A browser removes tabs and line ends.
func isScript(address string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(address))), "javascript:")
}

// asks reports whether e asks a question. The dashboard asks the one of data-confirm.
func (e *element) asks() bool {
	return question.MatchString(e.attrs["onclick"]) || question.MatchString(e.attrs["onsubmit"]) || strings.TrimSpace(e.attrs["data-confirm"]) != ""
}

func checkScripts(t testing.TB, doc *document) {
	t.Helper()
	for _, b := range doc.controls {
		if b.button() && b.attrs["type"] == "button" && !b.disabled() && !b.bound() {
			t.Errorf("%q needs a script, which the dashboard drops: send a form, or make it a link", b.label())
		}
	}
	for _, e := range doc.clicks {
		if !e.works && !e.button() {
			t.Errorf("this needs a script: <%s onclick=%q>. The dashboard drops it: put a link or a form in it", e.tag, e.attrs["onclick"])
		}
	}
}

func checkForms(t testing.TB, doc *document) {
	t.Helper()
	for _, fault := range doc.faults {
		t.Errorf("%s", fault)
	}
	twice := map[string]bool{}
	for _, f := range doc.forms {
		if id := f.attrs["id"]; len(doc.ids[id]) > 1 && !twice[id] {
			twice[id] = true
			t.Errorf("%d elements have the id %q of a form", len(doc.ids[id]), id)
		}
	}
	for _, s := range doc.scripts {
		if question.MatchString(s.text) && !asks.MatchString(s.text) {
			t.Errorf("this question is not one text: %s", s.text)
		} else if strings.ContainsAny(texts.ReplaceAllString(s.text, ""), "'\"`") {
			t.Errorf("a name can end a text of this script: %s", s.text)
		}
	}
	sends := map[*element]int{} // the submit buttons of a foot
	for _, e := range doc.controls {
		if e.foot != nil && e.button() && e.submit() {
			sends[e.foot]++
		}
	}
	for _, e := range doc.controls {
		owner, fault := doc.owner(e)
		if e.tag == "a" && isScript(e.attrs["href"]) {
			t.Errorf("the link %q is a script", e.label())
		}
		if owner != nil && e.button() && e.submit() && (isScript(owner.attrs["action"]) || isScript(e.attrs["formaction"])) {
			t.Errorf("%q sends its form to a script", e.label())
		}
		if owner != nil && e.field() && e.attrs["type"] == "password" && !strings.EqualFold(owner.attrs["method"], "post") {
			t.Errorf(`the form %q puts the password %q into the address: it has no method="post"`, owner.attrs["id"], e.attrs["name"])
		}
		if owner != nil && e.button() && e.submit() && (e.foot == nil || sends[e.foot] > 1) && !e.disabled() &&
			(e.has("btn-danger") || removes.MatchString(e.label()) || removes.MatchString(e.attrs["aria-label"])) &&
			!e.asks() && !owner.asks() {
			t.Errorf("%q does not ask first: use pluginui.Confirm", e.label())
		}
		switch {
		case e.button() && e.submit():
			if fault != "" {
				t.Errorf("%q %s", e.label(), fault)
			} else if owner == nil {
				t.Errorf("%q sends no form", e.label())
			}
		case e.field():
			if fault != "" {
				t.Errorf("the field %q %s", e.attrs["name"], fault)
			} else if owner == nil {
				t.Errorf("the field %q is in no form", e.attrs["name"])
			}
		}
	}
}
