package pluginkit

import (
	"errors"
	"fmt"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// InPlace restarts an instance on a changed release, in the app and on the
// volume that it has. It is for an instance that no other one can take over
// from. When the new release does not start or does not serve, the old one runs
// again. Meanwhile the app has a record of the restart (MetaSwitch), so that
// any process can end one that stopped half way (Settle). The caller holds the
// lock of the instance.
type InPlace struct {
	// ProcessName and Scale are those of Adoption.
	ProcessName string
	Scale       ct.ScaleOptions
	// Holding is the Holding of Adoption: is the lock still held?
	Holding func() error
	// Prepare changes the release for the restart.
	Prepare func(rel *ct.Release) error
	// Role is what rel makes of the instance, for example "primary". When that
	// changed after the restart began, another instance took over, and Settle
	// leaves this one as it is.
	Role func(rel *ct.Release) string
	// Serves asks the instance once whether it works, a primary whether it
	// takes writes. After the start it has Wait to do so, also when the process
	// that restarted it dies meanwhile.
	Serves func() error
	Wait   time.Duration
}

const noteRole = "role"

// Restart restarts app. After an error the old release runs, except after an
// ErrUnsettled: then the record is still there, for Settle.
func (p InPlace) Restart(c AppController, app string) error {
	rel, err := c.GetAppRelease(app)
	if err != nil || rel == nil {
		return notFound(err, "app %s has no release", app)
	}
	ad := p.adoption(c, false)
	ad.Note = map[string]string{noteRole: p.role(rel)}
	ad.Prepare = func(rel *ct.Release, _ Identity) error { return p.Prepare(rel) }
	ad.Verify = func(Identity) error { return p.waitServes() }
	if err := ad.Promote(c, Identity{}, Identity{App: app}); err != nil && !errors.Is(err, ErrKept) {
		return err
	}
	return ad.Done(c, app)
}

// Settle ends a Restart of app that stopped half way, if there is one: when the
// instance serves it stays, else its release from before runs again. While it
// may still start, nothing changes, and the error is an ErrUnsettled.
func (p InPlace) Settle(c AppController, app string) error {
	ap, err := c.GetApp(app)
	if errors.Is(err, ct.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	s, err := SwitchOf(ap)
	if err != nil || s == nil {
		return err
	}
	if s.Original != "" || s.New.App != ap.ID {
		return fmt.Errorf("%w: %s has the record of a switch, not of a restart", ErrUnsettled, app)
	}
	rel, err := c.GetAppRelease(ap.ID)
	if err != nil {
		return err
	}
	ad := p.adoption(c, true)
	if p.role(rel) != s.Note[noteRole] {
		return ad.Done(c, ap.ID)
	}
	if rel.ID != s.Next {
		s.New.Release = rel.ID // Something else in it can have changed since.
	}
	kept, err := ad.Settle(c, s)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsettled, err)
	}
	if kept {
		return ad.Done(c, ap.ID)
	}
	return nil
}

// adoption is the Adoption of a restart. settles is whether that began in
// another run: then nobody has waited for the instance.
func (p InPlace) adoption(c AppController, settles bool) Adoption {
	return Adoption{
		ProcessName: p.ProcessName, DefaultScale: p.Scale, Resumable: true, Holding: p.Holding,
		// The volume stays, so an undo loses no write. It is only a second
		// restart, which an instance that works does not need.
		Served: func(s *Switch) (bool, error) {
			rel, err := c.GetAppRelease(s.New.App)
			if err != nil {
				return false, err
			}
			for _, id := range []string{rel.ID, s.Next} {
				if wantsNone(c, s.New.App, id) {
					continue
				}
				if p.Serves == nil {
					return true, nil
				}
				err := p.Serves()
				// The clock of the process that began can be far from this one.
				if err != nil && settles && time.Since(s.At).Abs() < p.Wait {
					return false, fmt.Errorf("it may still start: %w", err)
				}
				return err == nil, nil
			}
			return false, nil
		},
	}
}

func (p InPlace) role(rel *ct.Release) string {
	if p.Role == nil {
		return ""
	}
	return strings.TrimSpace(p.Role(rel))
}

func (p InPlace) waitServes() error {
	if p.Serves == nil {
		return nil
	}
	for deadline := time.Now().Add(p.Wait); ; time.Sleep(min(stepPause, p.Wait)) {
		err := p.Serves()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("it did not serve within %s on its new release: %w", p.Wait, err)
		}
	}
}
