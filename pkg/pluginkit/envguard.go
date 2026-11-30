package pluginkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/julienschmidt/httprouter"
)

// ErrAttachedEnv is returned for a change to an env var a resource
// attachment injects.
var ErrAttachedEnv = errors.New("cannot change an attached env var while the resource is attached")

// RejectAttachedEnvChange is the one rule for env vars an attachment
// injects: while the resource is attached such a key can be neither set nor
// unset, whatever its name (a *_URL or e.g. FLYNN_POSTGRES_ROLE). attached
// is the attachment's env, updates is env:set (a value) or env:unset (nil).
// Detach removes the keys, after which they are free again. `flynn
// env:set`/`env:unset` apply the same rule in the CLI.
func RejectAttachedEnvChange(attached map[string]string, updates map[string]*string) error {
	var blocked []string
	for k := range updates {
		if _, ok := attached[k]; ok {
			blocked = append(blocked, k)
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	sort.Strings(blocked)
	return fmt.Errorf("%w: %s", ErrAttachedEnv, strings.Join(blocked, ", "))
}

// EnvSetCheck checks env updates for an app attached to resource id;
// plugins pass their Store.CheckEnvSet.
type EnvSetCheck func(id, app string, updates map[string]*string) error

// maxEnvSetBody bounds the POST body.
const maxEnvSetBody = 1 << 20

// EnvSetHandler is the plugin API's POST /<resources>/:id/env-set: it
// answers 200 when the change is allowed and otherwise hands the error to
// writeErr. The body is {"app": "...", "vars": {"K": "v"}, "unset": ["K"]};
// an empty body is no change.
func EnvSetHandler(check EnvSetCheck, writeErr func(http.ResponseWriter, error)) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
		var body struct {
			App   string            `json:"app"`
			Vars  map[string]string `json:"vars"`
			Unset []string          `json:"unset"`
		}
		if r.Body != nil {
			defer r.Body.Close()
			dec := json.NewDecoder(io.LimitReader(r.Body, maxEnvSetBody))
			if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
				writeErr(w, fmt.Errorf("invalid env-set body: %w", err))
				return
			}
		}
		updates := make(map[string]*string, len(body.Vars)+len(body.Unset))
		for k, v := range body.Vars {
			val := v
			updates[k] = &val
		}
		for _, k := range body.Unset {
			updates[k] = nil
		}
		if err := check(p.ByName("id"), body.App, updates); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}
