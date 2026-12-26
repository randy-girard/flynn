package resname

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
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

// sharedURL is the one conventional name that several engines have.
const sharedURL = "DATABASE_URL"

// platformEnvPrefixes start the variables that Flynn itself sets or reads. A
// name in front of _URL counts too: BUILDPACK_URL picks the buildpack.
var platformEnvPrefixes = func() []string {
	words := strings.Fields(`ADMIN ALLOWED APP APT BACKUP BLOBSTORE BUILD
		BUILDER BUILDPACK CACHE CLUSTER CONTROL CONTROLLER DASHBOARD DB DEV
		DISCOVERD EXTERNAL GIT GITHUB GITRECEIVE GITRECEIVED HOST HTTP HTTPS
		IMAGE INSTALL INSTANCE JOB LOCK LOG MAX METRICS NO PLUGIN PROCESS
		RECEIVE RECEIVER RELEASE REMOTE ROOT ROUTER SKIP STACK STATUS TEST
		UPDATE USER VERSION`)
	for i, w := range words {
		words[i] = "FLYNN_" + w + "_"
	}
	return words
}()

var (
	engineEnvName = regexp.MustCompile(`^FLYNN_[A-Z][A-Z0-9]*(_[A-Z0-9]+)*$`)
	engineURLName = regexp.MustCompile(`^[A-Z][A-Z0-9]*(_[A-Z0-9]+)*_URL$`)
)

// NewEngines are the engines of list whose names are valid and their own. Of
// two that claim the same names neither is used.
func NewEngines(list ...Engine) Engines {
	var es Engines
	for i, e := range list {
		if e.Check() != nil {
			continue
		}
		if slices.ContainsFunc(list[:i], e.Overlaps) || slices.ContainsFunc(list[i+1:], e.Overlaps) {
			continue
		}
		es = append(es, e)
	}
	return es
}

// BuiltIn is whether prefix starts the attachment URLs of an engine that this
// package has rules for.
func BuiltIn(prefix string) bool {
	return slices.ContainsFunc(identityEnv, func(id struct{ name, url, attach string }) bool { return id.attach == prefix })
}

// Check refuses names of another form, of a built-in engine and of Flynn.
func (e Engine) Check() error {
	if !strings.HasSuffix(e.Prefix, "_") || !engineEnvName.MatchString(strings.TrimSuffix(e.Prefix, "_")) {
		return fmt.Errorf("prefix %q must be FLYNN_<NAME>_", e.Prefix)
	}
	if len(e.Instance) == 0 {
		return fmt.Errorf("the name of the instance variable is missing")
	}
	for _, name := range e.Instance {
		if !engineEnvName.MatchString(name) {
			return fmt.Errorf("instance %q must be FLYNN_<NAME>", name)
		}
	}
	if e.URL != "" && (!engineURLName.MatchString(e.URL) || strings.HasPrefix(e.URL, "FLYNN_")) {
		return fmt.Errorf("conventional %q must be <NAME>_URL", e.URL)
	}
	for _, own := range append(e.prefixes(), e.urlPrefix()...) {
		if overlaps(own, attachmentEnvPrefixes) {
			return fmt.Errorf("%s belongs to another datastore", e.named(own))
		}
		if overlaps(own, platformEnvPrefixes) {
			return fmt.Errorf("%s belongs to Flynn", e.named(own))
		}
	}
	for _, name := range e.Client {
		if !engineEnvName.MatchString(name) || !slices.ContainsFunc(e.prefixes(), func(p string) bool { return strings.HasPrefix(name, p) }) {
			return fmt.Errorf("client %q must start with %s", name, strings.Join(e.prefixes(), " or "))
		}
	}
	return nil
}

// Overlaps is whether one of the two engines claims names of the other. Two
// engines can have the same conventional URL, such as AMQP_URL: it is set only
// when it is free.
func (e Engine) Overlaps(other Engine) bool {
	mine, theirs := e.prefixes(), other.prefixes()
	return slices.ContainsFunc(append(mine, e.urlPrefix()...), func(p string) bool { return overlaps(p, theirs) }) ||
		slices.ContainsFunc(other.urlPrefix(), func(p string) bool { return overlaps(p, mine) })
}

// prefixes start every name that is the engine's own.
func (e Engine) prefixes() []string {
	out := []string{e.Prefix}
	for _, name := range e.Instance {
		out = append(out, name+"_")
	}
	return out
}

// urlPrefix is the prefix of the engine that a conventional URL is named after:
// FLYNN_RABBITMQ_ for RABBITMQ_URL.
func (e Engine) urlPrefix() []string {
	if e.URL == "" || e.URL == sharedURL {
		return nil
	}
	return []string{"FLYNN_" + strings.TrimSuffix(e.URL, "URL")}
}

// named is prefix as the manifest has it.
func (e Engine) named(prefix string) string {
	if slices.Contains(e.prefixes(), prefix) {
		return prefix + "*"
	}
	return e.URL
}

func overlaps(prefix string, others []string) bool {
	return slices.ContainsFunc(others, func(o string) bool {
		return strings.HasPrefix(prefix, o) || strings.HasPrefix(o, prefix)
	})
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
	url := e.connectionURL(incoming)
	if url == "" {
		return out
	}
	mergeURL(out, existing, incoming, e.Prefix, e.URL, url, as, newProvision)
	if len(out) == 0 {
		return out
	}
	for _, key := range e.Client {
		if v := strings.TrimSpace(incoming[key]); v != "" {
			out[key] = v
		}
	}
	return out
}

// connectionURL is the URL of a provision response, or of the resource record
// that ResourceEnv made of it.
func (e *Engine) connectionURL(env map[string]string) string {
	if v := strings.TrimSpace(env[e.URL]); v != "" {
		return v
	}
	var keys []string
	for k, v := range env {
		if strings.HasSuffix(k, "_URL") && strings.Contains(v, "://") && !slices.Contains(e.Client, k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Slice(keys, func(i, j int) bool {
		if a, b := colorURLKey(e.Prefix, keys[i]), colorURLKey(e.Prefix, keys[j]); a != b {
			return a
		}
		return keys[i] < keys[j]
	})
	return strings.TrimSpace(env[keys[0]])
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

// attachmentKey is whether Flynn gives key to an app for an attachment.
func (es Engines) attachmentKey(key string) bool {
	return isAttachmentEnvKey(key) || slices.ContainsFunc(es, func(e Engine) bool {
		return colorURLKey(e.Prefix, key) || slices.Contains(e.Client, key)
	})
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
