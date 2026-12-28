package productioncheck

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
)

type secretsAPI struct {
	APIError
	st *ct.SecretsStatus
}

func (a secretsAPI) Get(path string, out interface{}) error {
	if a.Err != nil || path != "/secrets" {
		return a.Err
	}
	raw, _ := json.Marshal(a.st)
	return json.Unmarshal(raw, out)
}

// CORE-69: the warning stays until the key is confirmed as saved.
func TestSecretsLine(t *testing.T) {
	on := func(change func(*ct.SecretsStatus)) secretsAPI {
		st := &ct.SecretsStatus{State: ct.SecretsOn, MasterKeyID: "k1", KeySaved: true,
			Tables:      []*ct.SecretsTable{{Table: "releases", Bytes: 10, Progress: 1}, {Table: "events", Bytes: 30, Progress: 1}},
			Controllers: []*ct.SecretsController{{Name: "web", MasterKeyIDs: []string{"k0", "k1"}}}}
		if change != nil {
			change(st)
		}
		return secretsAPI{st: st}
	}
	for _, c := range []struct {
		name                   string
		api                    API
		status, detail, action string
	}{
		{"on", on(nil), "ok", "k1", "backups"},
		{"not saved", on(func(st *ct.SecretsStatus) { st.KeySaved = false }), "warn", "saved", "flynn-host secrets:export-key"},
		{"off", secretsAPI{st: &ct.SecretsStatus{State: ct.SecretsOff, Controllers: []*ct.SecretsController{{Name: "web"}}}}, "warn", "clear text", "flynn-host secrets:enable"},
		{"half", on(func(st *ct.SecretsStatus) {
			st.State = "enabling"
			st.Tables[1].Progress = 0.5
		}), "warn", "enabling, 62% done", "secrets:status"},
		{"a value that cannot be read", on(func(st *ct.SecretsStatus) { st.State = "enabling"; st.Tables[1].Failed = 2 }), "fail", "2 values", "secrets:status"},
		{"a controller without the key", on(func(st *ct.SecretsStatus) {
			st.Controllers = append(st.Controllers, &ct.SecretsController{Name: "worker", MasterKeyIDs: []string{"k0"}})
		}), "fail", "without the key k1: worker", "secrets:status"},
		{"an older controller", secretsAPI{APIError: APIError{ct.ErrNotFound}}, "warn", "cannot encrypt", "flynn-host update"},
		{"no answer", secretsAPI{APIError: APIError{errors.New("refused")}}, "fail", "error=refused", "controller"},
	} {
		var rows []Row
		addSecretsLine(func(r Row) { rows = append(rows, r) }, c.api)
		if len(rows) != 1 || rows[0].Check != "secrets" || rows[0].Status != c.status || !strings.Contains(rows[0].Detail, c.detail) || !strings.Contains(rows[0].Action, c.action) {
			t.Errorf("%s: %+v, want %s %q %q", c.name, rows, c.status, c.detail, c.action)
		}
	}
}
