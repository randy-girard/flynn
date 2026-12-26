package pluginkit

import (
	"maps"

	ct "github.com/randy-girard/flynn/controller/types"
)

// SetAppMeta changes one key in the metadata of app; an empty value removes it.
// An update replaces the whole metadata, so this reads the app first.
func SetAppMeta(c interface {
	GetApp(string) (*ct.App, error)
	UpdateAppMeta(*ct.App) error
}, app, key, value string) error {
	cur, err := c.GetApp(app)
	if err != nil {
		return err
	}
	if cur.Meta[key] == value {
		return nil
	}
	next := *cur
	next.Meta = maps.Clone(cur.Meta)
	if next.Meta == nil {
		next.Meta = map[string]string{}
	}
	delete(next.Meta, key)
	if value != "" {
		next.Meta[key] = value
	}
	return c.UpdateAppMeta(&next)
}
