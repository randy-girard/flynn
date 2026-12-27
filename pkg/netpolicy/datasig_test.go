package netpolicy

import (
	"net"
	"testing"
	"time"
)

func TestDatastoreSignature(t *testing.T) {
	ip, since := net.ParseIP("100.64.2.3"), time.UnixMilli(1234)
	signed := func() map[string]string {
		meta := map[string]string{MetaDatastoreApp: "a", MetaDatastorePorts: "7654", "job.id": "x"}
		SignDatastore(meta, "k", ip, since)
		return meta
	}
	if at, ok := DatastoreSigned(signed(), "k", ip.To4()); !ok || at != 1234 {
		t.Fatalf("signed %v at %d", ok, at)
	}
	for _, key := range []string{MetaDatastoreApp, MetaDatastoreSystem, MetaDatastorePorts, MetaDatastoreSince, MetaDatastoreSig} {
		for _, v := range []string{"", "true", "5678"} {
			meta := signed()
			if meta[key] == v {
				continue
			}
			meta[key] = v
			if _, ok := DatastoreSigned(meta, "k", ip); ok {
				t.Errorf("%s changed to %q and the signature still counts", key, v)
			}
		}
	}
	// A value cannot move from one key to the next.
	meta := map[string]string{MetaDatastoreApp: `a" "true`}
	SignDatastore(meta, "k", ip, since)
	meta[MetaDatastoreApp], meta[MetaDatastoreSystem], meta[MetaDatastorePorts] = "a", "true", `" "`
	if _, ok := DatastoreSigned(meta, "k", ip); ok {
		t.Error("two registrations have one signature")
	}
	// Everybody can sign with no key.
	meta = signed()
	meta[MetaDatastoreSig] = datastoreSig(meta, "", ip)
	if _, ok := DatastoreSigned(meta, "", ip); ok {
		t.Error("a host without a key took a signature without a key")
	}
	// A signature without a time is none.
	meta = map[string]string{MetaDatastoreApp: "a"}
	meta[MetaDatastoreSig] = datastoreSig(meta, "k", ip)
	if _, ok := DatastoreSigned(meta, "k", ip); ok {
		t.Error("a signature without a time counts")
	}
	if _, ok := DatastoreSigned(nil, "k", ip); ok {
		t.Error("no registration is signed")
	}
}

// The end of an engine is signed for one address and one time, and is no registration.
func TestDatastoreEndSignature(t *testing.T) {
	ip, since := net.ParseIP("100.64.2.3"), time.UnixMilli(1234)
	meta := map[string]string{MetaDatastoreApp: "a", "job.id": "x"}
	if EndedDatastoreMeta(meta, "k", ip) != nil {
		t.Error("the end of an engine that nobody signed is signed")
	}
	SignDatastore(meta, "k", ip, since)
	if _, ok := DatastoreEnded(meta, "k", ip); ok {
		t.Error("an engine that runs has ended")
	}
	if EndedDatastoreMeta(meta, "", ip) != nil {
		t.Error("signed without a key")
	}
	ended := EndedDatastoreMeta(meta, "k", ip)
	if at, ok := DatastoreEnded(ended, "k", ip.To4()); !ok || at != 1234 {
		t.Fatalf("ended %v, since %d", ok, at)
	}
	if meta[MetaDatastoreEnded] != "" || ended["job.id"] != "x" {
		t.Errorf("registered %v, ended %v", meta, ended)
	}
	// A flynn-host from before this one still reads the registration.
	if _, ok := DatastoreSigned(ended, "k", ip); !ok {
		t.Error("the registration is not signed any more")
	}
	for name, bad := range map[string]func(m map[string]string) (string, net.IP){
		"another key":     func(m map[string]string) (string, net.IP) { return "other", ip },
		"no key":          func(m map[string]string) (string, net.IP) { return "", ip },
		"another address": func(m map[string]string) (string, net.IP) { return "k", net.ParseIP("100.64.2.4") },
		"another time":    func(m map[string]string) (string, net.IP) { m[MetaDatastoreSince] = "1235"; return "k", ip },
		"the signature of the registration": func(m map[string]string) (string, net.IP) {
			m[MetaDatastoreEnded] = m[MetaDatastoreSig]
			return "k", ip
		},
	} {
		m := EndedDatastoreMeta(meta, "k", ip)
		key, at := bad(m)
		if _, ok := DatastoreEnded(m, key, at); ok {
			t.Errorf("%s: the end counts", name)
		}
	}
	if _, ok := DatastoreEnded(nil, "k", ip); ok {
		t.Error("no registration is an end")
	}
	bad := map[string]string{MetaDatastoreEnded: datastoreEndSig("", "k", ip)}
	if _, ok := DatastoreEnded(bad, "k", ip); ok {
		t.Error("an end without a time counts")
	}
}

func TestBelievedPeers(t *testing.T) {
	ip, other := net.ParseIP("100.64.2.3"), net.ParseIP("100.64.2.4")
	legacy := DatastorePeer{IP: ip}
	wrote := func(app string, system bool) DatastorePeer {
		return DatastorePeer{IP: ip, App: app, Known: true, System: system}
	}
	signed := func(app string, since int64) DatastorePeer {
		return DatastorePeer{IP: ip, App: app, Known: true, Signed: true, Since: since}
	}
	for name, tc := range map[string]struct {
		in     []DatastorePeer
		app    string
		system bool
	}{
		"one":                               {[]DatastorePeer{legacy}, "", false},
		"written over legacy":               {[]DatastorePeer{legacy, wrote("a", false)}, "a", false},
		"legacy after written":              {[]DatastorePeer{wrote("a", false), legacy}, "a", false},
		"the first written":                 {[]DatastorePeer{wrote("a", false), wrote("b", false)}, "a", false},
		"written, one of them the platform": {[]DatastorePeer{wrote("a", false), wrote("b", true)}, "a", true},
		"the platform before legacy":        {[]DatastorePeer{wrote("a", true), legacy}, "a", true},
		"signed after written":              {[]DatastorePeer{wrote("b", true), signed("a", 1)}, "a", false},
		"signed before written":             {[]DatastorePeer{signed("a", 1), wrote("b", true)}, "a", false},
		"the newest signed":                 {[]DatastorePeer{signed("b", 1), signed("a", 2)}, "a", false},
		"the newest signed, first":          {[]DatastorePeer{signed("a", 2), signed("b", 1)}, "a", false},
	} {
		got := BelievedPeers(append(tc.in, DatastorePeer{IP: other, App: "z"}, DatastorePeer{IP: net.ParseIP("fd00::1")}))
		if len(got) != 2 || !got[0].IP.Equal(ip) || got[0].App != tc.app || got[0].System != tc.system || got[1].App != "z" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
