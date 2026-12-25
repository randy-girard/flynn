package pluginkit

import (
	"fmt"
	"strings"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// AppController is the controller subset Adopt needs.
type AppController interface {
	GetApp(string) (*ct.App, error)
	UpdateApp(*ct.App) error
	GetAppRelease(string) (*ct.Release, error)
	GetFormation(appID, releaseID string) (*ct.Formation, error)
	CreateRelease(string, *ct.Release) error
	SetAppRelease(string, string) error
	ScaleAppRelease(string, string, ct.ScaleOptions) error
}

// Identity is the part of a plugin's instance record that names its app.
type Identity struct {
	App         string
	ServiceHost string
	TLSCA       string
}

// AdoptTLS names the release env of an instance's server TLS material.
type AdoptTLS struct {
	CAEnv, CertEnv, KeyEnv string
	// Issue returns a new CA, server certificate and key for the app.
	Issue func(app string) (ca, cert, key string, err error)
}

// Adoption moves a replacement instance app (started under a temporary
// name by an upgrade, image refresh, follower replace or switchover) onto
// the original resource name.
type Adoption struct {
	// ProcessName is the instance process, scaled when a release lists none.
	ProcessName string
	// DefaultScale is used for an app with no running formation.
	DefaultScale ct.ScaleOptions
	// TLS, when set, reissues the server certificate for the original name.
	TLS *AdoptTLS
	// Stopped runs when the original is stopped and the replacement, still
	// under its own name, is not: has the replacement every write of the
	// original? An error undoes the switch.
	Stopped func() error
	// Prepare changes the release that the replacement restarts on, for
	// example from follower to primary. to is the original name.
	Prepare func(rel *ct.Release, to Identity) error
	// Verify is a last check on the replacement under the original name
	// (redis and mysql switchover: is it writable?). An error undoes every
	// step.
	Verify func(Identity) error
}

// stopTimeout bounds each scale-down.
const stopTimeout = 60 * time.Second

// Adopt renames the original app aside (<name>-retired1), gives the
// replacement the original name, and restarts it on a copy of its release
// with the temporary name replaced by the original in env, service and args
// (RES-08: with its original process counts and tags). On any error every
// step is undone: the names go back, the rewritten release is stopped, and
// both apps are scaled back to what they ran. It returns the retired name and
// next's adopted identity; on error or when there is nothing to do (no
// client, an empty or equal name) retired is "" and adopted is next. The
// retired app is stamped for RetiredReaper.
func (a Adoption) Adopt(c AppController, previous, next Identity) (retired string, adopted Identity, err error) {
	adopted = next
	original := strings.TrimSpace(previous.App)
	temp := strings.TrimSpace(next.App)
	if c == nil || original == "" || temp == "" || original == temp {
		return "", next, nil
	}
	oldApp, err := c.GetApp(original)
	if err != nil || oldApp == nil {
		return "", next, notFound(err, "app %s not found", original)
	}
	tempApp, err := c.GetApp(temp)
	if err != nil || tempApp == nil {
		return "", next, notFound(err, "app %s not found", temp)
	}
	running, err := c.GetAppRelease(tempApp.ID)
	if err != nil || running == nil {
		return "", next, notFound(err, "app %s has no release", temp)
	}
	retired = original + retiredSuffix
	if existing, lookupErr := c.GetApp(retired); lookupErr == nil && existing != nil {
		retired = fmt.Sprintf("%s%s-%d", original, retiredSuffix, time.Now().Unix()%100000)
	}
	stop := stopTimeout
	zeros := func(procs map[string]int) ct.ScaleOptions {
		z := map[string]int{}
		for name := range procs {
			z[name] = 0
		}
		if len(z) == 0 {
			z[a.ProcessName] = 0
		}
		return ct.ScaleOptions{Processes: z, Timeout: &stop}
	}
	releaseProcs := func(rel *ct.Release) map[string]int {
		p := map[string]int{}
		for name := range rel.Processes {
			p[name] = 0
		}
		return p
	}
	// Remember how each side was scaled so a failure, or the switch itself,
	// can bring it back. A replacement left at zero processes is an outage.
	var restore []func()
	defer func() {
		if err == nil {
			return
		}
		for i := len(restore) - 1; i >= 0; i-- {
			restore[i]()
		}
		retired, adopted = "", next
	}()
	if oldRel, relErr := c.GetAppRelease(oldApp.ID); relErr == nil && oldRel != nil && oldRel.ID != "" {
		up := a.originalScale(c, oldApp.ID, oldRel.ID)
		if err = c.ScaleAppRelease(oldApp.ID, oldRel.ID, zeros(releaseProcs(oldRel))); err != nil {
			return
		}
		restore = append(restore, func() { _ = c.ScaleAppRelease(oldApp.ID, oldRel.ID, up) })
	}
	if a.Stopped != nil {
		if err = a.Stopped(); err != nil {
			return
		}
	}
	tempUp := a.originalScale(c, tempApp.ID, running.ID)
	if err = c.ScaleAppRelease(tempApp.ID, running.ID, zeros(releaseProcs(running))); err != nil {
		return
	}
	restore = append(restore, func() { _ = c.ScaleAppRelease(tempApp.ID, running.ID, tempUp) })
	meta := oldApp.Meta
	oldApp.Name, oldApp.Meta = retired, retiredMeta(meta, time.Now())
	if err = c.UpdateApp(oldApp); err != nil {
		oldApp.Name, oldApp.Meta = original, meta
		return
	}
	restore = append(restore, func() {
		oldApp.Name, oldApp.Meta = original, meta
		_ = c.UpdateApp(oldApp)
	})
	rewritten, err := a.RewriteRelease(running, temp, original)
	if err != nil {
		return
	}
	adopted = a.adopted(next, rewritten, temp, original)
	if a.Prepare != nil {
		if err = a.Prepare(rewritten, adopted); err != nil {
			return
		}
	}
	if err = c.CreateRelease(tempApp.ID, rewritten); err != nil {
		return
	}
	if err = c.SetAppRelease(tempApp.ID, rewritten.ID); err != nil {
		return
	}
	restore = append(restore, func() { _ = c.SetAppRelease(tempApp.ID, running.ID) })
	tempApp.Name = original
	if err = c.UpdateApp(tempApp); err != nil {
		tempApp.Name = temp
		return
	}
	restore = append(restore, func() {
		tempApp.Name = temp
		_ = c.UpdateApp(tempApp)
	})
	// The replacement was stopped above and the new release has no formation
	// yet, so bring it up on the rewritten release. On a later failure it
	// must stop again: it registers under the original service name.
	restore = append(restore, func() { _ = c.ScaleAppRelease(tempApp.ID, rewritten.ID, zeros(tempUp.Processes)) })
	if err = c.ScaleAppRelease(tempApp.ID, rewritten.ID, tempUp); err != nil {
		return
	}
	if a.Verify != nil {
		if err = a.Verify(adopted); err != nil {
			return
		}
	}
	return retired, adopted, nil
}

// adopted is next's identity once it runs on rel under the original name.
func (a Adoption) adopted(next Identity, rel *ct.Release, temp, original string) Identity {
	id := next
	id.App = original
	if strings.TrimSpace(id.ServiceHost) == "" {
		id.ServiceHost = "leader." + original + ".discoverd"
	} else {
		id.ServiceHost = strings.ReplaceAll(id.ServiceHost, temp, original)
	}
	if a.TLS != nil {
		if ca := strings.TrimSpace(rel.Env[a.TLS.CAEnv]); ca != "" {
			id.TLSCA = ca
		}
	}
	return id
}

func notFound(err error, format string, args ...any) error {
	if err != nil {
		return err
	}
	return fmt.Errorf(format, args...)
}

// originalScale is the scale to restore for an app's release: its current
// formation when it has running processes, else DefaultScale.
func (a Adoption) originalScale(c AppController, appID, releaseID string) ct.ScaleOptions {
	opts := a.DefaultScale
	f, err := c.GetFormation(appID, releaseID)
	if err != nil || f == nil {
		return opts
	}
	procs := make(map[string]int, len(f.Processes))
	total := 0
	for name, n := range f.Processes {
		procs[name] = n
		total += n
	}
	if total == 0 {
		return opts
	}
	opts.Processes = procs
	if len(f.Tags) > 0 {
		opts.Tags = f.Tags
	}
	return opts
}

// RewriteRelease returns a copy of rel (no ID) with from replaced by to in
// env values, process args and a matching process service. With TLS set
// and server TLS material in the env it carries a new CA, certificate and
// key issued for to: the old certificate names the temporary app and the
// plugin verifies the host it dials (leader.<to>.discoverd).
func (a Adoption) RewriteRelease(rel *ct.Release, from, to string) (*ct.Release, error) {
	next := *rel
	next.ID = ""
	next.Env = make(map[string]string, len(rel.Env))
	for k, v := range rel.Env {
		next.Env[k] = strings.ReplaceAll(v, from, to)
	}
	next.Processes = make(map[string]ct.ProcessType, len(rel.Processes))
	for name, proc := range rel.Processes {
		if proc.Service == from {
			proc.Service = to
		}
		if len(proc.Args) > 0 {
			args := append([]string(nil), proc.Args...)
			for i := range args {
				args[i] = strings.ReplaceAll(args[i], from, to)
			}
			proc.Args = args
		}
		next.Processes[name] = proc
	}
	if a.TLS != nil && a.TLS.Issue != nil && strings.TrimSpace(next.Env[a.TLS.CertEnv]) != "" {
		ca, cert, key, err := a.TLS.Issue(to)
		if err != nil {
			return nil, err
		}
		next.Env[a.TLS.CAEnv] = ca
		next.Env[a.TLS.CertEnv] = cert
		next.Env[a.TLS.KeyEnv] = key
	}
	return &next, nil
}
