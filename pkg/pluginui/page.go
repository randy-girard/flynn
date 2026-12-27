package pluginui

import (
	_ "embed"
	"encoding/json"
	"html"
	"strings"
	"time"
)

// CSS is the one stylesheet of the plugin pages. It holds for a page that a plugin
// serves alone. The dashboard drops it and shows the page with its own stylesheet,
// which has the same classes.
//
//go:embed style.css
var CSS string

// Style is CSS as an element for the head of a page. Write it with %s: it is not a
// format string.
func Style() string { return "<style>\n" + CSS + "</style>" }

// Kind is what a button does, which sets its colour.
type Kind string

const (
	Plain   Kind = ""        // one of several actions
	Primary Kind = "primary" // adds something, or saves a form
	Danger  Kind = "danger"  // removes something
	Ghost   Kind = "ghost"   // closes or cancels
)

// Button is a button of a plugin page, or a link that looks like one. The classes are
// those of the dashboard, because it shows no style of a plugin.
type Button struct {
	Label string
	Kind  Kind
	Href  string // makes it a link
	Form  string // the id of the form to send, when the button is not in it
	Type  string // "submit" when empty
	// Attrs are more attributes, such as {"id", "dump"}. One without a value gets
	// its name only.
	Attrs [][2]string
}

func (b Button) HTML() string {
	var s strings.Builder
	attr := func(name, value string) {
		s.WriteString(" " + name)
		if value != "" {
			s.WriteString(`="` + html.EscapeString(value) + `"`)
		}
	}
	tag := "button"
	if b.Href != "" {
		tag = "a"
	}
	s.WriteString("<" + tag)
	if tag == "button" {
		kind := b.Type
		if kind == "" {
			kind = "submit"
		}
		attr("type", kind)
		if b.Form != "" {
			attr("form", b.Form)
		}
	}
	class := "btn btn-sm"
	if b.Kind != Plain {
		class = "btn btn-" + string(b.Kind) + " btn-sm"
	}
	attr("class", class)
	if tag == "a" {
		attr("href", b.Href)
	}
	for _, a := range b.Attrs {
		attr(a[0], a[1])
	}
	s.WriteString(">" + html.EscapeString(b.Label) + "</" + tag + ">")
	return s.String()
}

// AddLink opens the page or the side panel that adds something. It belongs in the
// actions of a Toolbar. Without an address it is a link that leads nowhere, which
// pluginuitest.CheckButtons refuses. It never is a button, because that would send the
// form around it.
func AddLink(label, href string) string {
	if href == "" {
		href = "#"
	}
	return Button{Label: label, Kind: Primary, Href: href}.HTML()
}

// SubmitButton adds or saves something. It belongs in the foot of a side panel, or in
// the actions of a Toolbar. form is the id of its form, or "" when it is in the form.
func SubmitButton(label, form string, attrs ...[2]string) string {
	return Button{Label: label, Kind: Primary, Form: form, Attrs: attrs}.HTML()
}

// Confirm is the attribute of a form that asks the question before the form is sent. The
// question is a text in a script in an attribute, so it is escaped for both. With HTML
// alone the name bob's would end the text: then nobody is asked, and the rest of the name
// runs as a script.
func Confirm(question string) string {
	text, _ := json.Marshal(question)
	return `onsubmit="` + html.EscapeString("return confirm("+string(text)+")") + `"`
}

// Failed is a note for the top of a page. A task in the background failed, so no answer
// to a request told the user.
func Failed(task string, started time.Time, reason string) string {
	return `<p class="banner">` + html.EscapeString(task+", started "+started.UTC().Format("2 January 15:04 UTC")+", failed: "+reason) + `</p>`
}

// Toolbar is the head of a section: left, which is HTML such as a heading, and at the
// top right its actions. Empty actions are left out, so a user who may only read gets
// none.
func Toolbar(left string, actions ...string) string {
	right := strings.Join(actions, "")
	if right != "" {
		right = `<div class="tab-toolbar-actions">` + right + `</div>`
	}
	switch {
	case left != "":
		return `<div class="tab-toolbar is-spread">` + left + right + `</div>`
	case right != "":
		return `<div class="tab-toolbar">` + right + `</div>`
	}
	return ""
}
