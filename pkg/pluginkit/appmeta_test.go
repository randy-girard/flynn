package pluginkit

import (
	"errors"
	"maps"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

type metaApp struct {
	app  *ct.App
	err  error
	sets int
}

func (c *metaApp) GetApp(string) (*ct.App, error) { return c.app, c.err }
func (c *metaApp) UpdateAppMeta(app *ct.App) error {
	c.app, c.sets = app, c.sets+1
	return nil
}

func TestSetAppMetaKeepsTheOtherKeys(t *testing.T) {
	c := &metaApp{app: &ct.App{ID: "a", Name: "one"}}
	for _, step := range []struct {
		key, value string
		want       map[string]string
		sets       int
	}{
		{"n", "3", map[string]string{"n": "3"}, 1},
		{"m", "x", map[string]string{"n": "3", "m": "x"}, 2},
		{"m", "x", map[string]string{"n": "3", "m": "x"}, 2},
		{"n", "", map[string]string{"m": "x"}, 3},
		{"n", "", map[string]string{"m": "x"}, 3},
	} {
		was, before := c.app, maps.Clone(c.app.Meta)
		err := SetAppMeta(c, "a", step.key, step.value)
		if !maps.Equal(was.Meta, before) && c.app != was {
			t.Errorf("%s=%q: the app that was read has changed", step.key, step.value)
		}
		if err != nil || !maps.Equal(c.app.Meta, step.want) || c.sets != step.sets || c.app.Name != "one" {
			t.Errorf("%s=%q: %v, app %+v after %d updates", step.key, step.value, err, c.app, c.sets)
		}
	}
	c.err = errors.New("no answer")
	if err := SetAppMeta(c, "a", "n", "1"); err != c.err || c.sets != 3 {
		t.Errorf("%v after %d updates", err, c.sets)
	}
}
