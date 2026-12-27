package pluginkit

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/httphelper"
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

// AppToDelete is an app that a destroy may delete. ID is "" when the app was gone
// or could not be read.
type AppToDelete struct{ Name, ID string }

// InstancesToDelete is which of the apps names a destroy may delete: instances, and
// what upgrades put aside (RetiredFrom). An instance that is gone or cannot be read
// is one of them. An app with another kind of name is left out. The answer is
// ErrNoInstance when a tenant's app has the name of an instance: then the
// destroy must delete nothing, and say so.
func InstancesToDelete(c AppGetter, names []string, isolated func(name string) bool) (out []AppToDelete, err error) {
	for _, name := range names {
		app, err := c.GetApp(name)
		_, aside := RetiredFrom(app, isolated)
		if err == nil && !aside && isolated(name) && !IsInstance(app, isolated) {
			return nil, fmt.Errorf("%s: %w", name, ErrNoInstance)
		}
		if !aside && !isolated(name) {
			continue
		}
		a := AppToDelete{Name: name}
		if err == nil {
			a.ID = app.ID
		}
		out = append(out, a)
	}
	return out, nil
}

// AppsToDelete is the names of InstancesToDelete.
func AppsToDelete(c AppGetter, names []string, isolated func(name string) bool) (out []string, err error) {
	apps, err := InstancesToDelete(c, names, isolated)
	for _, app := range apps {
		out = append(out, app.Name)
	}
	return out, err
}

// Read reads the app again, by its ID: a tenant's app can have the name by now. One
// without an ID gets the check of InstancesToDelete again.
func (a AppToDelete) Read(c AppGetter, isolated func(name string) bool) (*ct.App, error) {
	ref := a.ID
	if ref == "" {
		ref = a.Name
	}
	app, err := c.GetApp(ref)
	if err == nil && app == nil {
		err = errors.New("no app")
	}
	if err != nil {
		return nil, err
	}
	if a.ID != "" {
		return app, nil
	}
	if _, aside := RetiredFrom(app, isolated); !aside && !IsInstance(app, isolated) {
		return nil, fmt.Errorf("%s: %w", a.Name, ErrNoInstance)
	}
	return app, nil
}

// AppDeleter deletes apps.
type AppDeleter interface {
	AppGetter
	DeleteApp(id string) (*ct.AppDeletion, error)
}

// Delete deletes the app by its ID. The deletion of one app can take a minute, and
// the next one can be gone after that, with a tenant's app under its name.
func (a AppToDelete) Delete(c AppDeleter, isolated func(name string) bool) error {
	id := a.ID
	if id == "" {
		app, err := a.Read(c, isolated)
		if err != nil {
			return err
		}
		id = app.ID
	}
	_, err := c.DeleteApp(id)
	return err
}

// Request asks for the deletion of the app and returns when the controller has taken
// that on, or refused it. Delete waits for the end of it, up to a minute, and the caller
// of a plugin's DELETE gives up after 10 seconds. The controller tries again by itself
// until no app names the instance. An app that is gone is not an error.
func (a AppToDelete) Request(c AppDeleter, isolated func(name string) bool) error {
	app, err := a.Read(c, isolated)
	if err == nil {
		if q, ok := c.(interface {
			Delete(path string, out interface{}) error
		}); ok {
			err = q.Delete("/apps/"+url.PathEscape(app.ID), nil)
		} else {
			_, err = c.DeleteApp(app.ID)
		}
	}
	if err == nil || errors.Is(err, ct.ErrNotFound) || httphelper.IsObjectNotFoundError(err) {
		return nil
	}
	if errors.Is(err, ErrNoInstance) {
		return err
	}
	return fmt.Errorf("the controller did not take on the deletion of the app %s, so the database may still run: %w", a.Name, err)
}
