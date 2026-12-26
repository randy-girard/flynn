// Package pluginuitest checks that the pages of a plugin look like those of the others.
package pluginuitest

import (
	"encoding/xml"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const primaryClass = "btn btn-primary btn-sm"

var (
	notMarkup = regexp.MustCompile(`(?is)<script\b.*?</script>|<style\b.*?</style>|<!--.*?-->|<!doctype[^>]*>`)
	adds      = regexp.MustCompile(`^(Add|Create|New|Invite|Provision)\b`)
)

// button is a button of a page, or a link that looks like one.
type button struct {
	label, class string
	submit       bool
	named        bool     // sends a value of its own, so it is not the one that saves
	foot         int      // which foot of a side panel it is in, from 1, or 0
	in           []string // the classes of the elements around it, the outermost first
}

func hasClass(classes, class string) bool { return slices.Contains(strings.Fields(classes), class) }

func (b *button) has(class string) bool { return hasClass(b.class, class) }

func (b *button) inside(class string) bool {
	return slices.ContainsFunc(b.in, func(c string) bool { return hasClass(c, class) })
}

// topRight reports whether b is in the head of a section, where the actions are at the
// right, or in the foot of a side panel.
func (b *button) topRight() bool {
	return b.foot > 0 || b.inside("page-toolbar") || b.inside("tab-toolbar-actions") ||
		b.inside("table-actions") && b.inside("card-head-row")
}

// CheckButtons fails the test unless the buttons of page look as in every other plugin,
// also in the dashboard, which drops the styles of a plugin:
//   - A button has the class btn, or it is a part of a control that has its own class.
//   - What adds something is btn btn-primary btn-sm and is at the top right of its
//     section. So is each button of the page whose label is in primary.
//   - A side panel has small buttons, and its submit button is btn btn-primary btn-sm.
//     One that removes something is btn-danger.
func CheckButtons(t testing.TB, page string, primary ...string) {
	t.Helper()
	buttons, feet, err := parse(page)
	if err != nil {
		t.Errorf("cannot read the page: %v", err)
	}
	found := map[string]bool{}
	saves := map[int]bool{}
	for i := range buttons {
		b := &buttons[i]
		found[b.label] = true
		switch {
		case b.class == "" && !(len(b.in) > 0 && b.in[len(b.in)-1] == "segmented"):
			t.Errorf("%q has no class", b.label)
		case b.has("primary") || b.has("danger"):
			t.Errorf("%q has the class %q, which the dashboard does not know", b.label, b.class)
		}
		add := adds.MatchString(b.label) && !b.inside("side-panel-body") && !b.inside("rich-select")
		if add || slices.Contains(primary, b.label) {
			if b.class != primaryClass {
				t.Errorf("%q has the class %q, not %q", b.label, b.class, primaryClass)
			}
			if !b.topRight() {
				t.Errorf("%q is not at the top right of its section: it is in %q", b.label, b.in)
			}
		}
		if b.foot == 0 {
			continue
		}
		if !b.has("btn") || !b.has("btn-sm") {
			t.Errorf("%q in the foot of a side panel has the class %q", b.label, b.class)
		}
		if b.submit && !b.named {
			if b.class != primaryClass && !b.has("btn-danger") {
				t.Errorf("%q sends the side panel and has the class %q, not %q", b.label, b.class, primaryClass)
			}
			saves[b.foot] = true
		}
	}
	if len(saves) < feet {
		t.Errorf("a side panel has no submit button")
	}
	for _, label := range primary {
		if !found[label] {
			t.Errorf("the page has no button %q", label)
		}
	}
}

// parse reads the buttons of a page and counts the feet of side panels.
func parse(page string) (buttons []button, feet int, err error) {
	d := xml.NewDecoder(strings.NewReader(notMarkup.ReplaceAllString(page, "")))
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	var open []string // the classes of the open elements
	in := -1          // the button that is read now
	depth, foot := 0, 0
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return buttons, feet, nil
		}
		if err != nil {
			return buttons, feet, err
		}
		switch tok := tok.(type) {
		case xml.StartElement:
			attrs := map[string]string{}
			for _, a := range tok.Attr {
				attrs[strings.ToLower(a.Name.Local)] = a.Value
			}
			class := attrs["class"]
			if hasClass(class, "side-panel-foot") {
				feet++
				foot = feet
			}
			name := strings.ToLower(tok.Name.Local)
			if name == "button" || name == "a" && hasClass(class, "btn") {
				buttons = append(buttons, button{class: class, foot: foot, in: slices.Clone(open), named: attrs["name"] != "",
					submit: name == "button" && attrs["type"] != "button"})
				in, depth = len(buttons)-1, len(open)
			}
			open = append(open, class)
		case xml.EndElement:
			if hasClass(open[len(open)-1], "side-panel-foot") {
				foot = 0
			}
			open = open[:len(open)-1]
			if in >= 0 && len(open) == depth {
				buttons[in].label = strings.Join(strings.Fields(buttons[in].label), " ")
				in = -1
			}
		case xml.CharData:
			if in >= 0 {
				buttons[in].label += string(tok)
			}
		}
	}
}
