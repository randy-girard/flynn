package pluginkit

import ct "github.com/randy-girard/flynn/controller/types"

// IsInstance tells whether app is an instance of a plugin: a system app whose
// name is one of its instances, which isolated tells. The name alone says
// nothing, because a tenant can give an app any name and any env. Only the
// platform can mark an app as a system app.
func IsInstance(app *ct.App, isolated func(name string) bool) bool {
	return app != nil && app.System() && isolated(app.Name)
}
