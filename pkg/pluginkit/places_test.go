package pluginkit

import (
	"slices"
	"testing"
)

func TestPlaces(t *testing.T) {
	primary := func(app, serves string) Place { return Place{App: app, ID: "id-" + app, Serves: serves} }
	replica := func(app, leader string) Place { return Place{App: app, ID: "id-" + app, Leader: leader, Replica: true} }
	retired := func(app, leader string) Place {
		p := replica(app, leader)
		p.Retired = true
		return p
	}
	gone := primary("c", "a")
	gone.Gone = true
	for _, tc := range []struct {
		name     string
		all      Places
		of       string
		replaced []string
		refs     []string
		of2, now string // the successor of of2
	}{
		{"alone", Places{primary("a", ""), primary("x", "")}, "a", nil, []string{"a", "id-a"}, "a", ""},
		{"a follower", Places{primary("a", ""), replica("b", "id-a")}, "a", nil, []string{"a", "id-a"}, "b", ""},
		{"not listed", Places{retired("a", "b")}, "b", []string{"a"}, []string{"b", "a", "id-a"}, "a", ""},
		{"promoted", Places{retired("a", "B"), primary("b", "")}, "b", []string{"a"}, []string{"b", "id-b", "a", "id-a"}, "id-a", "b"},
		{"two failovers", Places{primary("c", "a"), retired("b", "c"), retired("a", "id-b")}, "id-c", []string{"a", "b"}, []string{"id-c", "c", "a", "b", "id-a", "id-b"}, "b", "c"},
		{"the old primary's app is gone", Places{primary("b", "a")}, "b", nil, []string{"b", "id-b", "a"}, "a", "b"},
		{"one is deleted", Places{gone, retired("a", "c")}, "c", []string{"a"}, []string{"c", "id-c", "a", "id-a"}, "a", ""},
		// b was the primary between a and c, and follows c now.
		{"through a follower", Places{retired("a", "b"), replica("b", "c"), primary("c", "")}, "c", []string{"a"}, []string{"c", "id-c", "a", "id-a"}, "a", "c"},
		{"what a follower replaced", Places{retired("a", "b"), replica("b", "c"), primary("c", "")}, "b", []string{"a"}, []string{"b", "id-b", "a", "id-a"}, "b", ""},
		{"and another one serves", Places{retired("a", "b"), replica("b", "c"), primary("c", "a")}, "b", []string{"a"}, []string{"b", "id-b"}, "a", "c"},
		// A promote stopped after it retired a and before b became the primary.
		{"half a promote", Places{retired("a", "b"), replica("b", "a")}, "b", []string{"a"}, []string{"b", "id-b", "a", "id-a"}, "a", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.all.Replaced(tc.of); !slices.Equal(got, tc.replaced) {
				t.Errorf("replaced %v, want %v", got, tc.replaced)
			}
			got := tc.all.Refs(tc.of)
			slices.Sort(got)
			slices.Sort(tc.refs)
			if got = slices.Compact(got); !slices.Equal(got, slices.Compact(tc.refs)) {
				t.Errorf("refs %v, want %v", got, tc.refs)
			}
			if got := tc.all.Successor(tc.of2); got != tc.now {
				t.Errorf("the successor of %s is %q, want %q", tc.of2, got, tc.now)
			}
		})
	}
	all := Places{primary("b", ""), retired("a", "b"), primary("y", ""), retired("x", "y")}
	if got := all.Replaced("b", "y"); len(got) != 2 {
		t.Errorf("replaced by two: %v", got)
	}
	all[1].Gone = true
	if got := all.Unmarked([]string{"a", "x", "none"}); !slices.Equal(got, []string{"x", "none"}) {
		t.Errorf("not deleted yet: %v", got)
	}
	if all.Successor("", "none") != "" {
		t.Error("a successor of nothing")
	}
}

func TestPlacesPassedOver(t *testing.T) {
	second := Places{{App: "c", Serves: "a"}, {App: "b", Leader: "c", Replica: true, Retired: true}, {App: "a", Leader: "b", Replica: true, Retired: true}}
	for name, tc := range map[string]struct {
		all  Places
		want []string
	}{
		"one failover":        {Places{{App: "c", Serves: "a"}, {App: "a", Leader: "c", Replica: true, Retired: true}}, nil},
		"two failovers":       {second, []string{"b"}},
		"then a switch":       {append(Places{{App: "d"}, {App: "c", Serves: "a", Leader: "d", Replica: true, Retired: true}}, second[1:]...), []string{"a", "b", "c"}},
		"another serves it":   {append(Places{{App: "e", Serves: "b"}}, second...), nil},
		"it is still running": {Places{{App: "c", Serves: "a"}, {App: "b", Leader: "c", Replica: true}}, nil},
	} {
		if got := tc.all.PassedOver(map[bool]string{true: "d", false: "c"}[name == "then a switch"]); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestPlacesLeader(t *testing.T) {
	at := Places{{App: "a", ID: "1", Leader: "2"}, {App: "b", ID: "2", Leader: "a"}, {App: "c", Leader: "gone"}, {App: "d"}}
	for app, want := range map[string]string{"a": "b", "1": "b", "b": "a", "c": "", "d": "", "e": ""} {
		if got := at.Leader(app); got != want {
			t.Errorf("Leader(%s) = %q, want %q", app, got, want)
		}
	}
}
