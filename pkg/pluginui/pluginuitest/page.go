package pluginuitest

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var notMarkup = regexp.MustCompile(`(?is)<script\b.*?</script>|<style\b.*?</style>|<!--.*?-->|<!doctype[^>]*>`)

// element is one element of a page.
type element struct {
	tag     string
	attrs   map[string]string
	text    string   // all of a button, a link or a heading; of others what is directly in it
	in      *element // the element around it
	form    *element // the form that a browser gives a control without the attribute form
	foot    *element // the foot of a side panel that it is in
	options []*element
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

func (e *element) label() string {
	if e.tag == "input" {
		return e.attrs["value"]
	}
	return strings.Join(strings.Fields(e.text), " ")
}

// document is what the checks need of a page.
type document struct {
	controls []*element // buttons, links and fields
	headings []*element
	forms    []*element
	panels   []*element
	feet     []*element
	ids      map[string][]*element
	faults   []string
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
	d := xml.NewDecoder(strings.NewReader(notMarkup.ReplaceAllString(page, "") + "<p/>"))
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
			switch e.tag {
			case "form":
				if form != nil {
					doc.faults = append(doc.faults, fmt.Sprintf("a form is inside of another one, %q: a browser ends the outer form where the inner one ends", form.attrs["id"]))
				} else {
					form = e
					doc.forms = append(doc.forms, e)
				}
			case "a", "button", "input", "select", "textarea":
				e.form = form
				doc.controls = append(doc.controls, e)
			case "h1", "h2", "h3", "h4":
				doc.headings = append(doc.headings, e)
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
		if !e.field() || owner == nil || owner.attrs["id"] != form || e.attr("disabled") {
			continue
		}
		name := e.attrs["name"]
		switch {
		case e.tag == "textarea":
			sent.Add(name, strings.TrimPrefix(e.text, "\n"))
		case e.tag == "select":
			var picked []string
			for _, o := range e.options {
				value := strings.Join(strings.Fields(o.text), " ")
				if o.attr("value") {
					value = o.attrs["value"]
				}
				if o.attr("selected") || len(picked) == 0 && !e.attr("multiple") {
					if !e.attr("multiple") {
						picked = nil
					}
					picked = append(picked, value)
				}
			}
			for _, value := range picked {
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
