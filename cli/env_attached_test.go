package main

import (
	"strings"
	"testing"

	ct "github.com/randy-girard/flynn/controller/types"
	"github.com/randy-girard/flynn/pkg/resname"
)

func TestRejectLockedSet(t *testing.T) {
	locked := map[string]string{
		"DATABASE_URL":                 "postgres://leader.pginst.discoverd:5432/db",
		"PG_DELTA_PCLPEZ_DATABASE_URL": "postgres://leader.pginst.discoverd:5432/db",
	}
	next := "postgres://elsewhere/db"
	err := rejectLockedSet(locked, map[string]*string{"DATABASE_URL": &next})
	if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("env set: %v", err)
	}
	if err := rejectLockedSet(locked, map[string]*string{"PG_DELTA_PCLPEZ_DATABASE_URL": &next}); err == nil || !strings.Contains(err.Error(), "PG_DELTA_PCLPEZ_DATABASE_URL") {
		t.Fatalf("scoped url: %v", err)
	}
	if err := rejectLockedSet(locked, map[string]*string{"DATABASE_URL": nil}); err == nil {
		t.Fatal("unset of a locked key must fail")
	}
	role := resname.LockedKeys(map[string]string{
		"FLYNN_POSTGRES_ROLE": "primary",
		"POSTGRES_ROLE":       "primary",
		"NOTES":               "x",
	}, map[string]string{"FLYNN_POSTGRES_ROLE": "primary", "POSTGRES_ROLE": "primary"})
	if err := rejectLockedSet(role, map[string]*string{"FLYNN_POSTGRES_ROLE": nil}); err == nil || !strings.Contains(err.Error(), "FLYNN_POSTGRES_ROLE") {
		t.Fatalf("unset role: %v", err)
	}
	if err := rejectLockedSet(role, map[string]*string{"POSTGRES_ROLE": nil}); err == nil || !strings.Contains(err.Error(), "POSTGRES_ROLE") {
		t.Fatalf("unset legacy role: %v", err)
	}
	if err := rejectLockedSet(role, map[string]*string{"NOTES": nil}); err != nil {
		t.Fatalf("unset notes: %v", err)
	}
	foo := "ok"
	if err := rejectLockedSet(locked, map[string]*string{"FOO": &foo}); err != nil {
		t.Fatal(err)
	}
	if err := rejectLockedSet(map[string]string{}, map[string]*string{"DATABASE_URL": &next}); err != nil {
		t.Fatalf("detached: %v", err)
	}
}

// The destroy of a database names env:unset for the app that has a copy of its URL (DATA-89).
func TestEnvUnsetOfACopiedAttachmentVariable(t *testing.T) {
	c := newRabbitClient(t, rabbitEnv(t))
	url := "postgres://u:p@leader.postgresql-cove-11111.discoverd/x"
	app := c.addApp("preview", map[string]string{"FLYNN_POSTGRESQL_NAVY_URL": url, "DATABASE_URL": url})
	change := func(value *string) error {
		return rejectEnvSetAttachedURLs(c, "preview", map[string]*string{"FLYNN_POSTGRESQL_NAVY_URL": value, "DATABASE_URL": value})
	}
	if err := change(nil); err != nil {
		t.Errorf("no add-on gives it: %v", err)
	}
	if err := change(&url); err == nil {
		t.Error("env:set of an add-on's name went on")
	}
	c.resources = []*ct.Resource{{ID: "res-a", Apps: []string{app.ID}, Env: map[string]string{"FLYNN_POSTGRES": "postgresql-cove-11111", "FLYNN_POSTGRESQL_NAVY_URL": url}}}
	if err := change(nil); err == nil || !strings.Contains(err.Error(), "FLYNN_POSTGRESQL_NAVY_URL") {
		t.Errorf("an attached add-on gives it: %v", err)
	}
}

func TestLockedKeysFromResourceEnv(t *testing.T) {
	release := map[string]string{"DATABASE_URL": "postgres://a", "NOTES": "x"}
	keys := resname.LockedKeys(release, map[string]string{"ANALYTICS_URL": "postgres://a", "DATABASE_URL": "postgres://a", "NOT_THIS": "x"})
	if keys["DATABASE_URL"] == "" {
		t.Fatalf("keys: %#v", keys)
	}
	if _, ok := keys["NOT_THIS"]; ok {
		t.Fatalf("keys not on the release must stay writable: %#v", keys)
	}
	if _, ok := keys["NOTES"]; ok {
		t.Fatalf("unrelated release env: %#v", keys)
	}
}
