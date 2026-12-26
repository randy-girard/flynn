package pluginkit

import (
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

var testAddOns = AddOns{AppKey: "FLYNN_DB", IDKey: "FLYNN_DB_ID"}

func addOn(id, external, app string) *ct.Resource {
	return &ct.Resource{ID: id, ExternalID: external, Env: map[string]string{"FLYNN_DB": app, "FLYNN_DB_LEADER": "db-leader"}}
}

// DATA-98: a promote leaves the resource of the old primary and the one of the
// promoted follower on one instance. It goes with the last of them.
func TestDestroyKeepsAnInstanceThatAnotherAddOnNames(t *testing.T) {
	list := []*ct.Resource{nil, addOn("row-1", "/dbs/id-old", "db-new"), addOn("row-2", "id-new", "db-new"), addOn("row-3", "id-x", "db-x"), addOn("row-4", " ", "db-y")}
	for _, tc := range []struct {
		name, id, on string
		last         map[string]bool
	}{
		{"the old primary's", "/dbs/id-old", "db-new", map[string]bool{"db-new": false, "id-old": true, "db-x": false}},
		{"without its prefix", "id-old", "db-new", map[string]bool{"db-new": false}},
		{"the promoted one's", "id-new", "db-new", map[string]bool{"db-new": false}},
		{"the only one", "id-x", "db-x", map[string]bool{"db-x": true, "db-leader": true}},
		{"by the shared name", "db-new", "", map[string]bool{"db-new": false}},
		// The resource of this DELETE is gone: it came twice.
		{"by its own name", "db-x", "", map[string]bool{"db-x": false}},
		{"without an external ID", "db-y", "db-y", map[string]bool{"db-y": true, "db-x": false}},
		{"by its row", "row-3", "db-x", map[string]bool{"db-x": true}},
		{"unknown", "gone", "", map[string]bool{"db-none": true}},
		{"none", "", "", map[string]bool{"db-x": false, "db-none": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testAddOns.Destroy(list, tc.id)
			if got := d.Instance(); got != tc.on {
				t.Errorf("it is on %q, want %q", got, tc.on)
			}
			for ref, want := range tc.last {
				if got := d.Last(nil, ref, ""); got != want {
					t.Errorf("last add-on of %s: %v", ref, got)
				}
			}
		})
	}
	// The one that goes does not count, one that is only named like it does.
	if d := testAddOns.Destroy(list, "id-x"); d.Named("db-x") || !d.Named("db-new") || d.Named("") {
		t.Error("Named is wrong for the resource that goes")
	}
	if d := testAddOns.Destroy(list, "db-z"); !d.Named("db-x") || d.Named("db-none") {
		t.Error("Named is wrong for a delete by name")
	}
	if testAddOns.Destroy(list, "").None() || !testAddOns.Destroy([]*ct.Resource{nil, {ID: "a", ExternalID: "db-x"}}, "").None() {
		t.Error("None is wrong")
	}
	if d := testAddOns.Destroy([]*ct.Resource{{ID: "a", Env: map[string]string{"FLYNN_DB_ID": "id-1"}}, addOn("b", "", "db-1")}, "b"); d.Last(nil, "db-1", "id-1") {
		t.Error("an add-on that names the instance by its ID does not count")
	}
}

// Two add-ons of one instance destroyed at once: the controller removes each
// row only after the plugin's answer, so both are still listed. The first one
// is noted on the app, and the second one takes the instance with it.
func TestDestroyOfBothAddOnsAtOnce(t *testing.T) {
	list := []*ct.Resource{addOn("row-1", "id-old", "db-new"), addOn("row-2", "id-new", "db-new")}
	app := &ct.App{Name: "db-new", Meta: map[string]string{"keep": "me"}}
	first, second := testAddOns.Destroy(list, "id-old"), testAddOns.Destroy(list, "id-new")
	if first.Last(app, "db-new") {
		t.Fatal("the other one still names it")
	}
	if app.Meta = first.Note(app); app.Meta["keep"] != "me" || app.Meta[MetaDestroyed] != "row-1" {
		t.Fatalf("meta %v", app.Meta)
	}
	if again := first.Note(app); again[MetaDestroyed] != "row-1" {
		t.Errorf("noted twice: %v", again)
	}
	if !second.Last(app, "db-new") {
		t.Error("nobody destroys the instance")
	}
	if first.Last(app, "db-new") {
		t.Error("the first one, asked again, does not know of the second")
	}
	if got := testAddOns.Destroy(list, "db-new").Note(app); got[MetaDestroyed] != "row-1" {
		t.Errorf("a delete by name says not which add-on goes: %v", got)
	}
}
