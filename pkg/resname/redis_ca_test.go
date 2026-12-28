package resname

import "testing"

const redisCA = "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----"

func redisAnswer(name, color string) map[string]string {
	url := "rediss://:pw@leader." + name + ".discoverd:16379"
	return map[string]string{
		"FLYNN_REDIS": name, "FLYNN_REDIS_ROLE": "primary", "REDIS_URL": url, "FLYNN_REDIS_" + color + "_URL": url,
		"FLYNN_REDIS_TRUSTED_CERT": redisCA, "REDIS_HOST": "leader." + name + ".discoverd", "REDIS_PASSWORD": "pw",
	}
}

// DATA-36: an app connects to redis over TLS only, so every app that a redis is attached
// to needs its CA. The record is all that an attach of an existing one has.
func TestAttachOfAnExistingRedisGivesItsCA(t *testing.T) {
	rec := ResourceEnv(nil, redisAnswer("redis-kelp-20218", "RED"), "")
	if rec["FLYNN_REDIS_TRUSTED_CERT"] != redisCA {
		t.Fatalf("the record has no CA: %v", rec)
	}
	if rec["REDIS_HOST"] != "" {
		t.Fatalf("the record has a split credential: %v", rec)
	}
	app := MergeAttachment(nil, rec, "", false)
	if app["FLYNN_REDIS_TRUSTED_CERT"] != redisCA {
		t.Fatalf("the app has no CA: %v", app)
	}
}

// Every redis has the CA of the plugin. The app keeps it when one of two goes.
func TestDetachOfOneRedisKeepsTheCAOfTheOther(t *testing.T) {
	first := ResourceEnv(nil, redisAnswer("redis-kelp-20218", "RED"), "")
	app := MergeAttachment(nil, first, "", true)
	second := ResourceEnv(app, redisAnswer("redis-oak-10000", "BLUE"), "")
	for k, v := range MergeAttachment(app, second, "", true) {
		app[k] = v
	}
	if v, ok := UnsetAttachmentDetaching(app, second, []map[string]string{first})["FLYNN_REDIS_TRUSTED_CERT"]; ok {
		t.Fatalf("the detach changes the CA to %v", v)
	}
	if v, ok := UnsetAttachmentDetaching(app, first, nil)["FLYNN_REDIS_TRUSTED_CERT"]; !ok || v != nil {
		t.Fatalf("the CA stays without a redis: %v %v", v, ok)
	}
}
