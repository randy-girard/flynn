package resname

import "testing"

const engineCA = "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----"

// engineAnswers is what the plugins that take connections with TLS only answer for a
// resource, by the key of their CA.
var engineAnswers = map[string]func(name, color string) map[string]string{
	"FLYNN_REDIS_TRUSTED_CERT": func(name, color string) map[string]string {
		url := "rediss://:pw@leader." + name + ".discoverd:16379"
		return map[string]string{
			"FLYNN_REDIS": name, "FLYNN_REDIS_ROLE": "primary", "REDIS_URL": url, "FLYNN_REDIS_" + color + "_URL": url,
			"FLYNN_REDIS_TRUSTED_CERT": engineCA, "REDIS_HOST": "leader." + name + ".discoverd", "REDIS_PASSWORD": "pw",
		}
	},
	"FLYNN_MYSQL_TRUSTED_CERT": func(name, color string) map[string]string {
		url := "mysql://u:pw@leader." + name + ".discoverd:3306/db?tls=skip-verify"
		return map[string]string{
			"FLYNN_MYSQL": name, "FLYNN_MYSQL_ROLE": "primary", "DATABASE_URL": url, "FLYNN_MYSQL_" + color + "_URL": url,
			"FLYNN_MYSQL_TRUSTED_CERT": engineCA, "MYSQL_HOST": "leader." + name + ".discoverd", "MYSQL_PWD": "pw",
		}
	},
}

// DATA-36: most clients need the CA to connect over TLS, so every app that a resource is
// attached to gets it. The record is all that an attach of an existing one has.
func TestAttachOfAnExistingResourceGivesItsCA(t *testing.T) {
	for key, answer := range engineAnswers {
		rec := ResourceEnv(nil, answer("db-kelp-20218", "RED"), "")
		if rec[key] != engineCA {
			t.Errorf("the record has no %s: %v", key, rec)
		}
		if app := MergeAttachment(nil, rec, "", false); app[key] != engineCA {
			t.Errorf("the app has no %s: %v", key, app)
		}
	}
	if rec := ResourceEnv(nil, engineAnswers["FLYNN_REDIS_TRUSTED_CERT"]("redis-kelp-20218", "RED"), ""); rec["REDIS_HOST"] != "" {
		t.Errorf("the record has a split credential: %v", rec)
	}
}

// Every resource of a plugin has the same CA. The app keeps it when one of two goes.
func TestDetachOfOneResourceKeepsTheCAOfTheOther(t *testing.T) {
	for key, answer := range engineAnswers {
		first := ResourceEnv(nil, answer("db-kelp-20218", "RED"), "")
		app := MergeAttachment(nil, first, "", true)
		second := ResourceEnv(app, answer("db-oak-10000", "BLUE"), "")
		for k, v := range MergeAttachment(app, second, "", true) {
			app[k] = v
		}
		if v, ok := UnsetAttachmentDetaching(app, second, []map[string]string{first})[key]; ok {
			t.Errorf("the detach changes %s to %v", key, v)
		}
		if v, ok := UnsetAttachmentDetaching(app, first, nil)[key]; !ok || v != nil {
			t.Errorf("%s stays without a resource: %v %v", key, v, ok)
		}
	}
}
