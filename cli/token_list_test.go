package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	ct "github.com/randy-girard/flynn/controller/types"
)

// token:list says which tokens still work: a revoked or expired token is
// listed with its state, not exactly like a live one (CORE-44-F3).
func TestTokenListShowsState(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	recs := []ct.AccessTokenRecord{
		{ID: "t-live", Name: "laptop", Scopes: "user", ExpiresAt: at(48 * time.Hour)},
		{ID: "t-revoked", Name: "ci", Scopes: "user", ExpiresAt: at(48 * time.Hour), RevokedAt: at(-time.Hour)},
		{ID: "t-expired", Name: "old", Scopes: "user", ExpiresAt: at(-time.Minute)},
		{ID: "t-both", Name: "gone", Scopes: "user", ExpiresAt: at(-time.Minute), RevokedAt: at(-time.Hour)},
		{ID: "t-forever", Name: "legacy", Scopes: "user"},
		{ID: "t-plain", ExpiresAt: at(time.Hour)},
	}
	var out bytes.Buffer
	if err := writeTokenList(&out, recs, now); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != len(recs)+1 {
		t.Fatalf("%d lines, want %d:\n%s", len(lines), len(recs)+1, out.String())
	}
	if got := strings.Fields(lines[0]); strings.Join(got, " ") != "ID NAME SCOPES EXPIRES STATE" {
		t.Fatalf("header %q", lines[0])
	}
	want := map[string][]string{
		"t-live":    {"laptop", "user", "2026-12-27T12:00:00Z", "active"},
		"t-revoked": {"ci", "user", "2026-12-27T12:00:00Z", "revoked"},
		"t-expired": {"old", "user", "2026-12-25T11:59:00Z", "expired"},
		"t-both":    {"gone", "user", "2026-12-25T11:59:00Z", "revoked"},
		"t-forever": {"legacy", "user", "never", "active"},
		"t-plain":   {"-", "-", "2026-12-25T13:00:00Z", "active"},
	}
	for _, line := range lines[1:] {
		f := strings.Fields(line)
		w, ok := want[f[0]]
		if !ok || strings.Join(f[1:], " ") != strings.Join(w, " ") {
			t.Errorf("row %q, want %s %v", line, f[0], w)
		}
	}
}

func TestTokenState(t *testing.T) {
	now := time.Now()
	exact := now
	if got := tokenState(ct.AccessTokenRecord{ExpiresAt: &exact}, now); got != "expired" {
		t.Errorf("a token that expires now is %q, want expired", got)
	}
}
