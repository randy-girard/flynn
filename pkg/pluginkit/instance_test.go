package pluginkit

import (
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

func TestIsInstance(t *testing.T) {
	isolated := func(name string) bool { return strings.HasPrefix(name, "redis-") }
	system := map[string]string{"flynn-system-app": "true"}
	for name, c := range map[string]struct {
		app  *ct.App
		want bool
	}{
		"an instance":           {&ct.App{Name: "redis-cove-11111", Meta: system}, true},
		"an app of a tenant":    {&ct.App{Name: "redis-evil-33333"}, false},
		"one that says no":      {&ct.App{Name: "redis-evil-33333", Meta: map[string]string{"flynn-system-app": "false"}}, false},
		"some other system app": {&ct.App{Name: "router", Meta: system}, false},
		"no app":                {nil, false},
	} {
		if got := IsInstance(c.app, isolated); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
