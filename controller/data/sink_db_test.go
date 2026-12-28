package data

import (
	"encoding/json"
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/secretbox"
)

// CORE-90: the prefix of a log sink is often the key of a log service. Nobody can see it after
// the sink is gone, so it does not stay in the database either.
func TestADeletedSinkKeepsNoSecret(t *testing.T) {
	const dbname = "controllertest_secrets_sinks"
	secretsDB(t, dbname)
	key := newMasterKey(t)
	db := newController(t, dbname, secretbox.Keys{key})
	f := newSecretsFixture(t, db)
	sinks, secrets := NewSinkRepo(db), NewSecretsRepo(db)
	app := &ct.App{Name: "with-sinks"}
	must(t, f.apps.Add(app))

	check := func(when string) {
		t.Helper()
		var made []*ct.Sink
		for _, appID := range []string{"", app.ID, app.ID} {
			config := json.RawMessage(`{"url":"syslog://logs.example.com:514","template":"hunter2"}`)
			sink := &ct.Sink{Kind: ct.SinkKindSyslog, AppID: appID, Config: &config}
			must(t, sinks.Add(sink))
			made = append(made, sink)
		}
		must(t, sinks.Remove(made[0].ID))
		tx, err := db.Begin()
		must(t, err)
		if err := DeleteAppSinks(tx, app.ID); err != nil {
			tx.Rollback()
			t.Fatalf("%s: %s", when, err)
		}
		must(t, tx.Commit())
		for _, sink := range made {
			var cleared bool
			must(t, db.QueryRow(`SELECT config IS NULL FROM sinks WHERE sink_id = $1 AND deleted_at IS NOT NULL`, sink.ID).Scan(&cleared))
			if !cleared {
				t.Errorf("%s: a deleted sink still has its config", when)
			}
			// GET /sinks/:id finds a deleted sink.
			if got, err := sinks.Get(sink.ID); err != nil || got.Config != nil || got.Kind != sink.Kind {
				t.Errorf("%s: the deleted sink is %+v, %v", when, got, err)
			}
		}
		left, err := sinks.List()
		if err != nil || len(left) != 1 || left[0].ID != f.sink.ID || left[0].Config == nil {
			t.Errorf("%s: %d sinks are left, %v", when, len(left), err)
		}
	}
	check("clear")
	must(t, secrets.Enable(key.ID()))
	check("while the secrets are encrypted")
	rewriteAll(t, db)
	if st := secretsStatus(t, db); st.State != ct.SecretsOn {
		t.Fatalf("a deleted sink holds the encryption up: %s", describe(st))
	}
	check("encrypted")
	must(t, secrets.Disable())
	rewriteAll(t, db)
	if st := secretsStatus(t, db); st.State != ct.SecretsOff {
		t.Fatalf("a deleted sink holds the decryption up: %s", describe(st))
	}

	// Only a deleted sink can be without a config: a host cannot do anything with it.
	if err := sinks.Add(&ct.Sink{Kind: ct.SinkKindSyslog}); err == nil || !strings.Contains(err.Error(), "config") {
		t.Errorf("a sink without a config: %v", err)
	}
	if err := db.Exec(`UPDATE sinks SET config = NULL WHERE sink_id = $1`, f.sink.ID); err == nil {
		t.Error("a sink lost its config")
	}
}
