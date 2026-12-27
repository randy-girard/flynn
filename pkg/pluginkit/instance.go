package pluginkit

import (
	"errors"
	"fmt"

	ct "github.com/randy-girard/flynn/controller/types"
)

// IsInstance tells whether app is an instance of a plugin: a system app whose
// name is one of its instances, which isolated tells. The name alone says
// nothing, because a tenant can give an app any name and any env. Only the
// platform can mark an app as a system app.
func IsInstance(app *ct.App, isolated func(name string) bool) bool {
	return app != nil && app.System() && isolated(app.Name)
}

// ErrNoInstance says that an app has the name of an instance and is none.
var ErrNoInstance = errors.New("the app is not marked as a system app (flynn-system-app=true), so it is no instance of this plugin; nothing was changed")

// InstanceApp is the app of the instance name. It is ErrNoInstance when some
// other app has the name: a tenant can take the name of an instance that was
// destroyed. The plugin must not write to such an app or delete it. An error of
// GetApp is returned as it is.
func InstanceApp(c interface {
	GetApp(string) (*ct.App, error)
}, name string, isolated func(name string) bool) (*ct.App, error) {
	app, err := c.GetApp(name)
	if err == nil && app == nil {
		err = errors.New("no app")
	}
	if err == nil && !IsInstance(app, isolated) {
		err = fmt.Errorf("%s: %w", name, ErrNoInstance)
	}
	if err != nil {
		return nil, err
	}
	return app, nil
}
