package resname

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Engine is the variable names of a datastore that this package has no rules
// for. They come from the manifest of its plugin (addon.env), so they are the
// input of a plugin author: NewEngines leaves out what is not the engine's.
type Engine struct {
	// Prefix starts the attachment URLs: FLYNN_RABBITMQ_ gives
	// FLYNN_RABBITMQ_<COLOR>_URL.
	Prefix string
	// Instance names hold the name of the instance, the current name first.
	Instance []string
	// URL is set for the first add-on of an app when it is free (RABBITMQ_URL).
	URL string
	// Client names are copied to the app with the URL.
	Client []string
}

// Engines are the engines of the installed plugins. The rules of this package
// for its own engines come first: a method is the function of the same name
// for every env that it knows, and with no Engines at all.
type Engines []Engine

// sharedURL is the one conventional name that several engines have. It is set
// only when it is free. Every other one is named after the engine.
const sharedURL = "DATABASE_URL"

// platformEnvPrefixes start the variables that Flynn itself sets or reads. The
// conventional URL of an engine is named after its prefix, so BUILDPACK_URL and
// SLUG_URL are covered too.
var platformEnvPrefixes = func() []string {
	words := strings.Fields(`ADMIN ALLOWED APP APT BACKUP BLOBSTORE BUILD
		BUILDER BUILDPACK CACHE CLUSTER CONTROL CONTROLLER DASHBOARD DB DEV
		DISCOVERD EXTERNAL GIT GITHUB GITRECEIVE GITRECEIVED HOST HTTP HTTPS
		IMAGE INSTALL INSTANCE JOB LOCK LOG MAX METRICS NO PLUGIN PROCESS
		RECEIVE RECEIVER RELEASE REMOTE ROOT ROUTER SKIP SLUG STACK STATUS TEST
		UPDATE USER VERSION`)
	for i, w := range words {
		words[i] = "FLYNN_" + w + "_"
	}
	return words
}()

var engineEnvName = regexp.MustCompile(`^FLYNN_[A-Z][A-Z0-9]*(_[A-Z0-9]+)*$`)

// NewEngines are the engines of list whose names are valid and their own. Of
// two that claim the same names the first keeps them.
func NewEngines(list ...Engine) Engines {
	var es Engines
	for _, e := range list {
		if e.Check() == nil && !slices.ContainsFunc(es, e.Overlaps) {
			es = append(es, e)
		}
	}
	return es
}

// BuiltIn is whether prefix starts the attachment URLs of an engine that this
// package has rules for.
func BuiltIn(prefix string) bool {
	return slices.ContainsFunc(identityEnv, func(id struct{ name, url, attach string }) bool { return id.attach == prefix })
}

// NameError is a name that an Engine cannot have.
type NameError struct {
	// Field is where a manifest has it below addon.env.
	Field  string
	Reason string
}

func (e *NameError) Error() string { return e.Field + " " + e.Reason }

// Check refuses names of another form, of a built-in engine and of Flynn. The
// error is a *NameError.
func (e Engine) Check() error {
	bad := func(field, format string, args ...any) error {
		return &NameError{Field: field, Reason: fmt.Sprintf(format, args...)}
	}
	owner := func(field, name, prefix string) error {
		switch {
		case overlaps(prefix, attachmentEnvPrefixes):
			return bad(field, "%q belongs to another datastore", name)
		case overlaps(prefix, platformEnvPrefixes):
			return bad(field, "%q belongs to Flynn", name)
		}
		return nil
	}
	word := strings.TrimSuffix(e.Prefix, "_")
	if word == e.Prefix || !engineEnvName.MatchString(word) {
		return bad("prefix", "%q must be FLYNN_<NAME>_", e.Prefix)
	}
	if err := owner("prefix", e.Prefix, e.Prefix); err != nil {
		return err
	}
	if len(e.Instance) == 0 {
		return bad("instance", "is missing")
	}
	for _, name := range e.Instance {
		if !engineEnvName.MatchString(name) {
			return bad("instance", "%q must be FLYNN_<NAME>", name)
		}
		if err := owner("instance", name, name+"_"); err != nil {
			return err
		}
	}
	own := func(name string) bool {
		return engineEnvName.MatchString(name) && slices.ContainsFunc(e.prefixes(), func(p string) bool { return strings.HasPrefix(name, p) })
	}
	if e.URL != "" && e.URL != sharedURL && !(strings.HasSuffix(e.URL, "_URL") && own("FLYNN_"+e.URL)) {
		return bad("conventional", "%q must be %s or %s_URL", e.URL, sharedURL, strings.TrimPrefix(word, "FLYNN_"))
	}
	for _, name := range e.Client {
		if !own(name) {
			return bad("client", "%q must start with %s", name, strings.Join(e.prefixes(), " or "))
		}
		if paletteURL(e.Prefix, name) {
			return bad("client", "%q is the URL of an attachment", name)
		}
	}
	return nil
}

// Overlaps is whether one of the two engines claims names of the other.
func (e Engine) Overlaps(other Engine) bool {
	return slices.ContainsFunc(e.prefixes(), func(p string) bool { return overlaps(p, other.prefixes()) })
}

// prefixes start every name that is the engine's own.
func (e Engine) prefixes() []string {
	out := []string{e.Prefix}
	for _, name := range e.Instance {
		if name += "_"; name != e.Prefix {
			out = append(out, name)
		}
	}
	return out
}

func overlaps(prefix string, others []string) bool {
	return slices.ContainsFunc(others, func(o string) bool {
		return strings.HasPrefix(prefix, o) || strings.HasPrefix(o, prefix)
	})
}

// NeedsEngines is whether env can be of an engine from a manifest: it has a
// FLYNN_ name that is not of an engine that this package has rules for, and no
// instance of one.
func NeedsEngines(env map[string]string) bool {
	if name, _ := Identity(env); name != "" {
		return false
	}
	for k := range env {
		if strings.HasPrefix(k, "FLYNN_") && !overlaps(k+"_", attachmentEnvPrefixes) {
			return true
		}
	}
	return false
}

// of is the engine from a manifest that env is of, with the name of the
// instance. It is nil for a built-in engine.
func (es Engines) of(env map[string]string) (*Engine, string) {
	if name, _ := Identity(env); name != "" {
		return nil, ""
	}
	for i := range es {
		for _, key := range es[i].Instance {
			if name := strings.TrimSpace(env[key]); name != "" {
				return &es[i], name
			}
		}
	}
	return nil, ""
}

// Identity is the function Identity, for the engines of the plugins too.
func (es Engines) Identity(env map[string]string) (name, urlKey string) {
	if e, name := es.of(env); e != nil {
		return name, e.URL
	}
	return Identity(env)
}

// SameInstance is whether two resources' env name the same instance.
func (es Engines) SameInstance(a, b map[string]string) bool {
	name, _ := es.Identity(a)
	other, _ := es.Identity(b)
	return name != "" && strings.EqualFold(name, other)
}

// MergeAttachment is the function MergeAttachment, for the engines of the
// plugins too.
func (es Engines) MergeAttachment(existing, incoming map[string]string, as string, newProvision bool) map[string]string {
	e, _ := es.of(incoming)
	if e == nil {
		return MergeAttachment(existing, incoming, as, newProvision)
	}
	out := map[string]string{}
	url := strings.TrimSpace(incoming[e.URL])
	if url == "" {
		url = e.recordURL(incoming)
	}
	if url == "" {
		return out
	}
	mergeURL(out, existing, incoming, *e, url, as, newProvision)
	if len(out) == 0 {
		return out
	}
	for _, key := range e.Client {
		// The name can be the one of --as.
		if v := strings.TrimSpace(incoming[key]); v != "" && out[key] == "" {
			out[key] = v
		}
	}
	return out
}

// UnsetAttachment is the function UnsetAttachment, for the engines of the
// plugins too. A variable that starts with the prefix of such an engine but
// that Flynn did not set is the tenant's and stays.
func (es Engines) UnsetAttachment(release, resource map[string]string) map[string]*string {
	env := UnsetAttachment(release, resource)
	if e, name := es.of(resource); e != nil {
		for _, key := range e.Client {
			if strings.EqualFold(strings.TrimSpace(release[key]), name) {
				env[key] = nil
			}
		}
	}
	return env
}

// UnsetAttachmentKeeping is the function UnsetAttachmentKeeping, for the
// engines of the plugins too.
func (es Engines) UnsetAttachmentKeeping(release, resource map[string]string, remaining []map[string]string) map[string]*string {
	return es.unsetAttachment(release, resource, remaining, false)
}

// UnsetAttachmentDetaching is the function UnsetAttachmentDetaching, for the
// engines of the plugins too.
func (es Engines) UnsetAttachmentDetaching(release, resource map[string]string, remaining []map[string]string) map[string]*string {
	return es.unsetAttachment(release, resource, remaining, true)
}

// AttachmentNames are the *_URL names under which release has resource, in
// order, and the conventional one (DATABASE_URL, REDIS_URL) if it is one more.
func (es Engines) AttachmentNames(release, resource map[string]string) (names []string, conventional string) {
	_, alias := es.Identity(resource)
	for key := range es.UnsetAttachment(release, resource) {
		switch {
		case strings.TrimSpace(release[key]) == "" || !strings.HasSuffix(key, "_URL") || es.sharedKey(key):
		case key == alias:
			conventional = key
		default:
			names = append(names, key)
		}
	}
	slices.Sort(names)
	return names, conventional
}

// attachmentKey is whether key has the color of one attachment.
func (es Engines) attachmentKey(key string) bool {
	return isAttachmentEnvKey(key) || slices.ContainsFunc(es, func(e Engine) bool { return e.attachmentURL(key) })
}

// sharedKey is whether key is next to the attachment URL. Every add-on of the
// engine has the same names there, so an app has the value of one of them.
func (es Engines) sharedKey(key string) bool {
	return isAttachmentEnvKey(key) && !strings.HasSuffix(key, "_URL") ||
		slices.Contains(attachmentClientURLs, key) ||
		slices.ContainsFunc(es, func(e Engine) bool { return slices.Contains(e.Client, key) })
}

// LockedKeys is the function LockedKeys, for the engines of the plugins too:
// their Client names are locked while an attached resource provides them.
func (es Engines) LockedKeys(release map[string]string, resourceEnvs ...map[string]string) map[string]string {
	locked := LockedKeys(release, resourceEnvs...)
	for _, env := range resourceEnvs {
		e, _ := es.of(env)
		if e == nil {
			continue
		}
		for _, key := range e.Client {
			if strings.TrimSpace(env[key]) != "" && release[key] != "" {
				locked[key] = release[key]
			}
		}
	}
	return locked
}

// ResourceEnv is the function ResourceEnv, for the engines of the plugins too.
func (es Engines) ResourceEnv(existing, incoming map[string]string, as string) map[string]string {
	return resourceEnv(es.MergeAttachment(existing, incoming, as, true), incoming)
}
