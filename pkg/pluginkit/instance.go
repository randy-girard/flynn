package pluginkit

import (
	"errors"
	"fmt"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/resname"
)

// IsInstance tells whether app is an instance of a plugin: a system app whose
// name is one of its instances, which isolated tells. The name alone says
// nothing, because a tenant can give an app any name and any env. Only the
// platform can mark an app as a system app.
func IsInstance(app *ct.App, isolated func(name string) bool) bool {
	return app != nil && app.System() && isolated(app.Name)
}

// WithOldNames is isolated, and true for the names <engine>-<UUID> too that the
// plugins for Redis, Kafka and ClickHouse gave until 2026-09-26. Such an instance
// still belongs to its resource, which can be destroyed, scaled and saved.
func WithOldNames(engine string, isolated func(name string) bool) func(name string) bool {
	return func(name string) bool {
		return isolated(name) || len(name) == len(engine)+37 && strings.HasPrefix(name, engine+"-") && resname.EndsInUUID(name)
	}
}

// ErrNoInstance says that an app has the name of an instance and is none.
var ErrNoInstance = errors.New("the app is not marked as a system app (flynn-system-app=true), so it is no instance of this plugin; nothing was changed")

// AppGetter reads an app by its name.
type AppGetter interface {
	GetApp(string) (*ct.App, error)
}

// InstanceApp is the app of the instance name. It is ErrNoInstance when some
// other app has the name: a tenant can take the name of an instance that was
// destroyed. The plugin must not write to such an app or delete it. An error of
// GetApp is returned as it is.
func InstanceApp(c AppGetter, name string, isolated func(name string) bool) (*ct.App, error) {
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

// AppsToDelete is which of the apps names a destroy may delete: instances, and
// what upgrades put aside (RetiredFrom). An instance that cannot be read is one
// of them. An app with another kind of name is left out. The answer is
// ErrNoInstance when a tenant's app has the name of an instance: then the
// destroy must delete nothing, and say so.
func AppsToDelete(c AppGetter, names []string, isolated func(name string) bool) (out []string, err error) {
	for _, name := range names {
		app, err := c.GetApp(name)
		_, aside := RetiredFrom(app, isolated)
		if err == nil && !aside && isolated(name) && !IsInstance(app, isolated) {
			return nil, fmt.Errorf("%s: %w", name, ErrNoInstance)
		}
		if aside || isolated(name) {
			out = append(out, name)
		}
	}
	return out, nil
}
