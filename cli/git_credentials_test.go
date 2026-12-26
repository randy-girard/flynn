package main

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// EDGE-104: git 2.41 and later keep a stored credential no longer than this.
func TestGitCredentialSaysWhenALoginTokenExpires(t *testing.T) {
	exp := time.Unix(1766750400, 0)
	got := gitCredential("git.flynn.example", &oauth2.Token{AccessToken: "tok", TokenType: "bearer", Expiry: exp})
	want := "protocol=https\nusername=Bearer\nhost=git.flynn.example\npassword=tok\npassword_expiry_utc=1766750400\n"
	if got != want {
		t.Fatalf("got %q", got)
	}
	// A personal access token does not say when it expires.
	got = gitCredential("git.flynn.example", &oauth2.Token{AccessToken: "flynn_pat_x", TokenType: "user"})
	if !strings.Contains(got, "username=user\n") || strings.Contains(got, "expiry") {
		t.Fatalf("got %q", got)
	}
}
