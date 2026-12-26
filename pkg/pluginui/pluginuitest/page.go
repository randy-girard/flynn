package pluginuitest

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// notMarkup finds what a page has besides its elements. The last part finds the tags, so
// that nothing is taken out of an attribute.
var notMarkup = regexp.MustCompile(`(?is)<script\b.*?</script>|<style\b.*?</style>|<!--.*?-->|<!doctype[^>]*>|(</?[a-z](?:"[^"]*"|'[^']*'|[^"'>])*>)`)

// element is one element of a page.
type element struct {
	tag     string
	attrs   map[string]string
	text    string   // all of a button, a link or a heading; of others what is directly in it
	in      *element // the element around it
	form    *element // the form that a browser gives a control without the attribute form
	foot    *element // the foot of a side panel that it is in
	options []*element
	legend  *element // the first legend of a fieldset
	works   bool     // it is, or has in it, a link or a submit button: a browser needs no script for them
}

func (e *element) class() string { return e.attrs["class"] }

func (e *element) has(class string) bool {
	return e != nil && slices.Contains(strings.Fields(e.class()), class)
}

func (e *element) attr(name string) bool { _, ok := e.attrs[name]; return ok }

// up is the nearest element around e with the class, or nil.
func (e *element) up(class string) *element {
	in := e.in
	for in != nil && !in.has(class) {
		in = in.in
	}
	return in
}

func (e *element) inside(class string) bool { return e.up(class) != nil }

// around names the classes of the elements around e, the nearest first.
func (e *element) around() (classes []string) {
	for in := e.in; in != nil; in = in.in {
		if in.class() != "" {
			classes = append(classes, in.class())
		}
	}
	return classes
}

func (e *element) button() bool {
	return e.tag == "button" || e.tag == "input" && slices.Contains([]string{"submit", "button", "reset", "image"}, e.attrs["type"])
}

func (e *element) submit() bool {
	switch e.attrs["type"] {
	case "submit", "image":
		return true
	case "button", "reset":
		return false
	}
	return e.tag == "button"
}

// field reports whether e has a value for its form, which is not that of a button.
func (e *element) field() bool {
	return e.attrs["name"] != "" && !e.button() && (e.tag == "input" || e.tag == "select" || e.tag == "textarea")
}

// disabled reports whether the browser leaves e out, also because of what is around it.
func (e *element) disabled() bool {
	if e.attr("disabled") {
		return true
	}
	child := e
	for in := e.in; in != nil; child, in = in, in.in {
		if in.tag == "optgroup" && in.attr("disabled") || in.tag == "fieldset" && in.attr("disabled") && in.legend != child {
			return true
		}
	}
	return false
}

// bound reports whether the dashboard has the script for e: the parts of a rich select, the
// rows of variables and the ports of a graph.
func (e *element) bound() bool {
	if e.attr("data-env-add") || e.attr("data-env-remove") || e.has("blueprint-port") {
		return true
	}
	for in := e.in; in != nil; in = in.in {
		if in.attr("data-rich-select") {
			return true
		}
	}
	return false
}

func (e *element) label() string {
	if e.tag == "input" {
		return e.attrs["value"]
	}
	return strings.Join(strings.Fields(e.text), " ")
}

// picked is what a select sends. A list that shows one row starts with its first option
// that is not off, a longer one with none.
func (e *element) picked() (picked []*element) {
	rows, _ := strconv.Atoi(e.attrs["size"])
	for _, o := range e.options {
		switch {
		case o.attr("selected") && e.attr("multiple"):
			picked = append(picked, o)
		case o.attr("selected"):
			picked = []*element{o}
		}
	}
	for _, o := range e.options {
		if len(picked) == 0 && !e.attr("multiple") && rows < 2 && !o.disabled() {
			picked = []*element{o}
		}
	}
	return slices.DeleteFunc(picked, (*element).disabled)
}

// document is what the checks need of a page.
type document struct {
	controls []*element // buttons, links and fields
	headings []*element
	forms    []*element
	clicks   []*element // those with an onclick
	panels   []*element
	feet     []*element
	ids      map[string][]*element
	scripts  []script
	faults   []string
}

// script is one in an attribute, for example onclick.
type script struct {
	in   *element
	text string
}

func (d *document) fault(format string, args ...any) {
	d.faults = append(d.faults, fmt.Sprintf(format, args...))
}

// owner is the form that gets a control, or nil. fault says what is wrong with it.
func (d *document) owner(e *element) (form *element, fault string) {
	if !e.attr("form") {
		return e.form, ""
	}
	id := e.attrs["form"]
	n := 0
	for _, f := range d.forms {
		if id != "" && f.attrs["id"] == id {
			form, n = f, n+1
		}
	}
	if n != 1 {
		return nil, fmt.Sprintf("is for the form %q, and the page has %d", id, n)
	}
	return form, ""
}

// parse reads a page as a browser does. It works on the tags as they are written: a tree
// of the page would not show a form inside of another one. A browser ignores the start
// of the inner form, and its end tag ends the outer form, so all later fields are lost.
func parse(page string) (*document, error) {
	doc := &document{ids: map[string][]*element{}}
	d := xml.NewDecoder(strings.NewReader(notMarkup.ReplaceAllString(page, "$1") + "<p/>"))
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	var at, form *element
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return doc, nil
		}
		if err != nil {
			return doc, err
		}
		switch tok := tok.(type) {
		case xml.StartElement:
			e := &element{tag: strings.ToLower(tok.Name.Local), attrs: map[string]string{}, in: at}
			for _, a := range tok.Attr {
				// Of two with the same name a browser takes the first.
				if name := strings.ToLower(a.Name.Local); !e.attr(name) {
					e.attrs[name] = a.Value
				}
			}
			e.attrs["type"] = strings.ToLower(e.attrs["type"])
			if at != nil {
				e.foot = at.foot
			}
			if e.has("side-panel-foot") {
				e.foot = e
				doc.feet = append(doc.feet, e)
			}
			if e.has("side-panel") {
				doc.panels = append(doc.panels, e)
			}
			if id := e.attrs["id"]; id != "" {
				doc.ids[id] = append(doc.ids[id], e)
			}
			for _, a := range tok.Attr {
				if name := strings.ToLower(a.Name.Local); strings.HasPrefix(name, "on") {
					doc.scripts = append(doc.scripts, script{e, e.attrs[name]})
				}
			}
			for in := at; in != nil; in = in.in {
				if in.tag == "textarea" {
					doc.fault("the field %q has a <%s> in its text, which is not escaped", in.attrs["name"], e.tag)
				}
				if in.tag == "template" && e.field() {
					doc.fault("the field %q is in a <template>, so no form has it", e.attrs["name"])
				}
			}
			if e.attr("onclick") {
				doc.clicks = append(doc.clicks, e)
			}
			if e.button() && e.submit() || e.tag == "a" && e.attrs["href"] != "" {
				for in := e; in != nil; in = in.in {
					in.works = true
				}
			}
			switch e.tag {
			case "form":
				if at != nil && slices.Contains([]string{"table", "thead", "tbody", "tfoot", "tr"}, at.tag) {
					doc.fault("the form %q is directly in a <%s>: the dashboard shows it without its fields", e.attrs["id"], at.tag)
				}
				if form != nil {
					doc.fault("a form is inside of another one, %q: a browser ends the outer form where the inner one ends", form.attrs["id"])
				} else {
					form = e
					doc.forms = append(doc.forms, e)
				}
			case "a", "button", "input", "select", "textarea":
				e.form = form
				doc.controls = append(doc.controls, e)
			case "h1", "h2", "h3", "h4":
				doc.headings = append(doc.headings, e)
			case "legend":
				if at != nil && at.legend == nil {
					at.legend = e
				}
			case "option":
				for in := at; in != nil; in = in.in {
					if in.tag == "select" {
						in.options = append(in.options, e)
						break
					}
				}
			}
			at = e
		case xml.EndElement:
			if at.tag == "form" {
				form = nil
			}
			at = at.in
		case xml.CharData:
			if at == nil {
				continue
			}
			to := at
			for in := at; in != nil; in = in.in {
				switch in.tag {
				case "a", "button", "h1", "h2", "h3", "h4":
					to = in
				}
			}
			to.text += string(tok)
		}
	}
}

// Sent returns what a browser sends for the form with this id when the user changes
// nothing, without the value of the button. It leaves out the fields that the form
// loses, for example behind a form inside of it, so a test can send the page back.
func Sent(t testing.TB, page, form string) url.Values {
	t.Helper()
	sent := url.Values{}
	doc, err := parse(page)
	if err != nil {
		t.Errorf("cannot read the page: %v", err)
	}
	if found := doc.ids[form]; len(found) != 1 || found[0].tag != "form" {
		t.Errorf("the page has %d elements with the id %q, not one form", len(found), form)
		return sent
	}
	for _, e := range doc.controls {
		owner, _ := doc.owner(e)
		if !e.field() || owner == nil || owner.attrs["id"] != form || e.disabled() {
			continue
		}
		name := e.attrs["name"]
		switch {
		case e.tag == "textarea":
			sent.Add(name, strings.TrimPrefix(e.text, "\n"))
		case e.tag == "select":
			for _, o := range e.picked() {
				value := strings.Join(strings.Fields(o.text), " ")
				if o.attr("value") {
					value = o.attrs["value"]
				}
				sent.Add(name, value)
			}
		case e.attrs["type"] == "checkbox" || e.attrs["type"] == "radio":
			if !e.attr("checked") {
				continue
			}
			value := "on"
			if e.attr("value") {
				value = e.attrs["value"]
			}
			sent.Add(name, value)
		case e.attrs["type"] != "file":
			sent.Add(name, e.attrs["value"])
		}
	}
	return sent
}

// Submit returns the request that a browser makes of the form with this id when the user
// gives these fields other values. base is the address of the page, such as "/dashboard/".
func Submit(t testing.TB, base, page, form string, change url.Values) *http.Request {
	t.Helper()
	fields := Sent(t, page, form)
	doc, _ := parse(page) // Sent tells the error
	has := map[string]bool{}
	for _, e := range doc.controls {
		if owner, _ := doc.owner(e); e.field() && owner != nil && owner.attrs["id"] == form {
			has[e.attrs["name"]] = true
		}
	}
	for name, values := range change {
		if !has[name] {
			t.Errorf("the form %q has no field %q", form, name)
		}
		fields[name] = values
	}
	action := ""
	for _, f := range doc.forms {
		if f.attrs["id"] == form {
			action = f.attrs["action"]
			if !strings.EqualFold(f.attrs["method"], "post") {
				t.Errorf("the form %q is not sent with POST", form)
			}
		}
	}
	r := httptest.NewRequest(http.MethodPost, base+action, strings.NewReader(fields.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}
