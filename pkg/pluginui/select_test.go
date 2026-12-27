package pluginui_test

import (
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/randy-girard/flynn/pkg/pluginui"
	"github.com/randy-girard/flynn/pkg/pluginui/pluginuitest"
)

// NEW-177: two plugins had a copy each. In one of them a browser did not send the fields
// after a select in which the user can add a value.
func TestSelectInAForm(t *testing.T) {
	options := []pluginui.Option{
		{Value: "go", Label: "Go", Description: "Go modules & more", Tag: "official"},
		{Value: "node", Label: "Node <js>"}, {Value: "node2", Label: "Node 2"},
	}
	all := pluginui.WithValues(options, []string{" go ", "own\"one", "", "own\"one"}, "Yours.")
	page := `<form id="f" method="post" action="x">` +
		pluginui.Select{Name: "one", Placeholder: "Pick <one>", Options: options, Values: []string{" node ", "node2"}}.HTML() +
		pluginui.Select{Name: "none", Placeholder: "None", Options: options, Values: []string{"gone"}}.HTML() +
		pluginui.Select{Name: "many", Placeholder: "None", Options: all, Values: []string{"own\"one", " go "}, Multiple: true, Add: `Name or "URL"`}.HTML() +
		pluginui.Select{Name: "empty", Placeholder: "None", Multiple: true}.HTML() +
		`<input name="after" value="1">` + pluginui.Button{Label: "Save"}.HTML() + `</form>`
	pluginuitest.CheckButtons(t, page)
	want := url.Values{"one": {"node"}, "none": {""}, "many": {`go,own"one`}, "empty": {""}, "after": {"1"}}
	if got := pluginuitest.Sent(t, page, "f"); !reflect.DeepEqual(got, want) {
		t.Errorf("a browser sends %v, want %v", got, want)
	}
	parts := strings.Split(page, "data-rich-select")
	for i, wants := range [][]string{
		{`class="rich-select"`},
		{`data-placeholder="Pick &lt;one&gt;"`, `<span class="rich-select-trigger-label">Node &lt;js&gt;</span>`, `data-value="go" data-label="Go" aria-selected="false"`, `is-selected" data-value="node" data-label="Node &lt;js&gt;" aria-selected="true"`, "Go modules &amp; more", `<span class="rich-select-tag">official</span>`},
		{`<span class="rich-select-trigger-label is-placeholder">None</span>`},
		{`data-multiple="1"`, `data-allow-create="1"`, `<span class="rich-select-chip"><span>Go</span></span><span class="rich-select-chip"><span>own&#34;one</span></span>`, "Add a new one", `placeholder="Name or &#34;URL&#34;"`, "Yours.", `<span class="rich-select-tag">custom</span>`},
		{`data-multiple="1"`, `is-placeholder">None</span>`, "No options"},
	} {
		for _, want := range wants {
			if !strings.Contains(parts[i], want) {
				t.Errorf("part %d has no %s: %s", i, want, parts[i])
			}
		}
	}
	for i, not := range []string{"", "Add a new one", "Add a new one", "No options", "Add a new one"} {
		if not != "" && strings.Contains(parts[i], not) {
			t.Errorf("part %d has %q: %s", i, not, parts[i])
		}
	}
	if len(options) != 3 || len(all) != 4 {
		t.Errorf("options %v, all %v", options, all)
	}
}

func TestSelectWithoutAChoice(t *testing.T) {
	// An option can have no value, such as "None". It is what the placeholder says.
	html := pluginui.Select{Name: "runtime", Placeholder: "Default", Options: []pluginui.Option{{Label: "None"}, {Value: "go", Label: "Go"}}, Values: []string{" "}}.HTML()
	if !strings.Contains(html, `is-placeholder">Default<`) || strings.Contains(html, "is-selected") {
		t.Error(html)
	}
}

func TestWithValuesKeepsTheOptions(t *testing.T) {
	options := append(make([]pluginui.Option, 0, 4), pluginui.Option{Value: "go"})
	one := pluginui.WithValues(options, []string{"one"}, "")
	two := pluginui.WithValues(options, []string{"two"}, "")
	if one[1].Value != "one" || two[1].Value != "two" {
		t.Errorf("%v, %v", one, two)
	}
}

// The script is for a page that a browser opens by itself. The dashboard has its own.
func TestSelectScriptKnowsTheMarkup(t *testing.T) {
	script := pluginui.SelectScript()
	if !strings.HasPrefix(script, "<script>") || !strings.HasSuffix(script, "</script>") || strings.Count(script, "</script") != 1 {
		t.Fatalf("no script: %.60s", script)
	}
	html := pluginui.Select{Name: "a", Options: []pluginui.Option{{Value: "x", Label: "X", Tag: "t", Description: "d"}}, Values: []string{"x"}, Multiple: true, Add: "URL"}.HTML()
	for _, part := range []string{"data-rich-select", "data-multiple", "data-placeholder", "data-value", "data-label", "is-selected", "rich-select-trigger", "rich-select-chips", "rich-select-menu", "rich-select-create", "rich-select-create-toggle", "rich-select-create-form", "rich-select-create-input"} {
		if !strings.Contains(script, part) || !strings.Contains(html, part) {
			t.Errorf("%s: in the script %v, in the page %v", part, strings.Contains(script, part), strings.Contains(html, part))
		}
	}
}
