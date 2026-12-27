package pluginui

import (
	_ "embed"
	"fmt"
	"html"
	"slices"
	"strings"
)

// Option is one value of a Select. Tag and Description can be "".
type Option struct {
	Value, Label, Description, Tag string
}

// Select is a list whose options have a description each. The form of the page sends the
// chosen value, or all of them with commas in between, so a value must not have a comma.
type Select struct {
	Name string
	// Placeholder is shown when nothing is chosen, and is the name for screen readers.
	Placeholder string
	Options     []Option
	// Values are the chosen ones. Those that are no option, or "", are left out. Without
	// Multiple the first option among them is the chosen one.
	Values   []string
	Multiple bool
	// Add lets the user type a value of their own. It says what that is, such as "ISO code".
	Add string
}

// WithValues is options and those of values that are none of them, such as the currency of
// an older plan. description says what these are.
func WithValues(options []Option, values []string, description string) []Option {
	out := slices.Clone(options)
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" && !slices.ContainsFunc(out, func(o Option) bool { return o.Value == v }) {
			out = append(out, Option{Value: v, Label: v, Description: description, Tag: "custom"})
		}
	}
	return out
}

//go:embed select.js
var selectJS string

// SelectScript is for a page with a Select that a browser opens by itself. The dashboard
// drops it and has one of its own.
func SelectScript() string { return "<script>\n" + selectJS + "</script>" }

// HTML goes into a form. It has no <form> of its own: at its end a browser would end the
// form of the page too, and the fields after it would not be sent.
func (s Select) HTML() string {
	var values []string
	for _, v := range s.Values {
		if v = strings.TrimSpace(v); v != "" {
			values = append(values, v)
		}
	}
	var picked []Option
	var sent []string
	for _, o := range s.Options {
		if slices.Contains(values, o.Value) {
			picked, sent = append(picked, o), append(sent, o.Value)
			if !s.Multiple {
				break
			}
		}
	}
	explain, multiple, add := "", "", ""
	if s.Multiple {
		explain, multiple = " rich-select-explain", ` data-multiple="1"`
	}
	if s.Add != "" {
		add = ` data-allow-create="1"`
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<div class="rich-select%s" data-rich-select%s%s data-placeholder="%s">`, explain, multiple, add, html.EscapeString(s.Placeholder))
	fmt.Fprintf(&b, `<input type="hidden" name="%s" value="%s">`, html.EscapeString(s.Name), html.EscapeString(strings.Join(sent, ",")))
	button := func(class, label string) {
		fmt.Fprintf(&b, `<button type="button" class="input rich-select-trigger%s" aria-haspopup="listbox" aria-expanded="false" aria-label="%s">%s<span class="rich-select-caret" aria-hidden="true">▾</span></button>`,
			class, html.EscapeString(s.Placeholder), label)
	}
	none := `<span class="rich-select-trigger-label is-placeholder">` + html.EscapeString(s.Placeholder) + `</span>`
	switch {
	case s.Multiple:
		chips := ""
		for _, o := range picked {
			chips += `<span class="rich-select-chip"><span>` + html.EscapeString(o.Label) + `</span></span>`
		}
		if chips == "" {
			chips = none
		}
		button(" is-multiple", `<span class="rich-select-chips">`+chips+`</span>`)
	case len(picked) > 0:
		button("", `<span class="rich-select-trigger-label">`+html.EscapeString(picked[0].Label)+`</span>`)
	default:
		button("", none)
	}
	menu := explain
	if s.Add != "" {
		menu += " has-create"
	}
	fmt.Fprintf(&b, `<div class="rich-select-menu%s" hidden><ul role="listbox">`, menu)
	if len(s.Options) == 0 {
		b.WriteString(`<li class="rich-select-empty">No options</li>`)
	}
	for _, o := range s.Options {
		class, chosen := "", slices.Contains(sent, o.Value)
		if chosen {
			class = " is-selected"
		}
		fmt.Fprintf(&b, `<li role="option" class="rich-select-option%s" data-value="%s" data-label="%s" aria-selected="%t"><span class="rich-select-option-head"><span class="rich-select-option-label">%[3]s</span>`,
			class, html.EscapeString(o.Value), html.EscapeString(o.Label), chosen)
		if o.Tag != "" {
			b.WriteString(`<span class="rich-select-tags"><span class="rich-select-tag">` + html.EscapeString(o.Tag) + `</span></span>`)
		}
		b.WriteString(`</span>`)
		if o.Description != "" {
			b.WriteString(`<span class="rich-select-option-desc">` + html.EscapeString(o.Description) + `</span>`)
		}
		b.WriteString(`</li>`)
	}
	b.WriteString(`</ul>`)
	if s.Add != "" {
		b.WriteString(`<div class="rich-select-create"><button type="button" class="rich-select-create-toggle">Add a new one</button><div class="rich-select-create-form" hidden>` +
			`<input type="text" class="input rich-select-create-input" placeholder="` + html.EscapeString(s.Add) + `" aria-label="Add a new one" autocomplete="off" spellcheck="false">` +
			`<button type="button" class="btn btn-sm">Add</button></div></div>`)
	}
	b.WriteString(`</div></div>`)
	return b.String()
}
