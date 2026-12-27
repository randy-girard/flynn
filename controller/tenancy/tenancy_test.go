package tenancy

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestHandleRules(t *testing.T) {
	for _, ok := range []string{"ab", "a1", "user-name", "a01234567890123456789012345678901234567"} {
		if err := ValidateHandle(ok); err != nil {
			t.Fatalf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "A", "a", "-ab", "HasCaps", "a_b", "a.b"} {
		if err := ValidateHandle(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	// 40 chars is over the 39 limit (1 + 38).
	if err := ValidateHandle("a012345678901234567890123456789012345678"); err == nil {
		t.Fatal("40 char handle")
	}
}

func TestHandleFromEmail(t *testing.T) {
	if got := HandleFromEmail("Ada@Example.com"); got != "ada" {
		t.Fatalf("%s", got)
	}
	if got := HandleFromEmail("grace.hopper@example.com"); got != "grace-hopper" {
		t.Fatalf("%s", got)
	}
	if err := ValidateHandle(HandleFromEmail("a@example.com")); err != nil {
		t.Fatal(err)
	}
}

func TestQuotas(t *testing.T) {
	hosted, err := EffectiveLimits(ModeHosted, nil)
	if err != nil || *hosted.MaxApps != 5 || *hosted.MaxMemoryMB != 512 || *hosted.MaxCollaborators != 2 {
		t.Fatalf("%+v %v", hosted, err)
	}
	self, err := EffectiveLimits(ModeSelfHosted, nil)
	if err != nil || self.MaxApps != nil || Exceeds(self.MaxApps, 1000) {
		t.Fatalf("self-hosted unlimited: %+v %v", self, err)
	}
	zero := 0
	if _, err := EffectiveLimits(ModeSelfHosted, &Limits{MaxApps: &zero}); err == nil {
		t.Fatal("zero must be rejected")
	}
	neg := -1
	if _, err := EffectiveLimits(ModeHosted, &Limits{MaxResources: &neg}); err == nil {
		t.Fatal("negative must be rejected")
	}
	n := 3
	got, err := EffectiveLimits(ModeHosted, &Limits{MaxApps: &n})
	if err != nil || Exceeds(got.MaxApps, 3) || !Exceeds(got.MaxApps, 4) {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestPasswordRoundTrip(t *testing.T) {
	hash, err := HashPassword("s3cret-pass")
	if err != nil {
		t.Fatal(err)
	}
	if !CheckPassword(hash, "s3cret-pass") || CheckPassword(hash, "nope") {
		t.Fatal("password check")
	}
	if _, err := HashPassword(""); err == nil {
		t.Fatal("empty password")
	}
}

// A user without a password, and none at all, must take as long as a wrong
// password. The time would tell who has an account.
func TestCheckPasswordWithoutAHashTakesAsLong(t *testing.T) {
	good, err := HashPassword("s3cret-pass")
	if err != nil {
		t.Fatal(err)
	}
	real, derived := deriveKey, 0
	defer func() { deriveKey = real }()
	deriveKey = func(password, salt []byte, N, r, p, keyLen int) ([]byte, error) {
		derived++
		if len(salt) != 16 || N != 1<<14 || r != 8 || p != 1 || keyLen != 32 {
			t.Errorf("salt of %d bytes, N %d, r %d, p %d, %d bytes", len(salt), N, r, p, keyLen)
		}
		return real(password, salt, N, r, p, keyLen)
	}
	noSalt, err := real([]byte("nope"), make([]byte, 16), 1<<14, 8, 1, 32)
	if err != nil {
		t.Fatal(err)
	}
	for i, hash := range []string{good, "scrypt$16384$8$1$?$" + base64.RawURLEncoding.EncodeToString(noSalt), "", "!", "bcrypt$16384$8$1$c2FsdA$a2V5", "scrypt$16384$8$1$?$a2V5", "scrypt$16384$8$1$c2FsdA$?", "scrypt$16384$8$1$$"} {
		if CheckPassword(hash, "nope") || CheckPassword(hash, "") {
			t.Errorf("%q accepts a wrong password", hash)
		}
		if derived != 2*(i+1) {
			t.Errorf("%q: %d keys derived, want %d", hash, derived, 2*(i+1))
		}
	}
}

func TestHostnamesAndTXT(t *testing.T) {
	verified := []string{"example.com"}
	if err := HostnameAllowed(ModeSelfHosted, "dashboard.example.com", "app", "cluster.test", nil); err != nil {
		t.Fatal(err)
	}
	if err := HostnameAllowed(ModeHosted, "myapp.cluster.test", "myapp", "cluster.test", nil); err != nil {
		t.Fatal(err)
	}
	for _, reserved := range []string{"dashboard.cluster.test", "controller.cluster.test", "auth.cluster.test", "status.cluster.test", "blobstore.cluster.test", "git.cluster.test", "www.cluster.test", "cluster.test"} {
		if err := HostnameAllowed(ModeHosted, reserved, "myapp", "cluster.test", verified); err == nil {
			t.Fatalf("reserved %s", reserved)
		}
	}
	if err := HostnameAllowed(ModeHosted, "api.example.com", "myapp", "cluster.test", verified); err != nil {
		t.Fatal(err)
	}
	if err := HostnameAllowed(ModeHosted, "other.test", "myapp", "cluster.test", verified); err == nil {
		t.Fatal("unverified custom domain")
	}
	if !VerifyTXT([]string{"a", "tok"}, "tok") || VerifyTXT([]string{"a"}, "tok") {
		t.Fatal("txt")
	}
	if TXTName("Example.COM.") != "_flynn-verify.example.com" {
		t.Fatal(TXTName("Example.COM."))
	}
}

func TestScaleIncreases(t *testing.T) {
	old := map[string]int{"web": 1}
	if ScaleIncreases(old, map[string]int{"web": 1}) || !ScaleIncreases(old, map[string]int{"web": 2}) {
		t.Fatal("scale direction")
	}
	if ScaleIncreases(old, map[string]int{"web": 0}) {
		t.Fatal("scale down is not an increase")
	}
}

// TestValidateDomainClaim: a hosted account may only claim a registrable name
// it could prove with DNS. Public suffixes (ICANN and private, such as
// github.io), single labels, IP literals, wildcards, special-use names and
// the cluster's own domains are refused before a token is issued.
func TestValidateDomainClaim(t *testing.T) {
	platform := []string{"cluster.test", "apps.example.net"}
	bad := []string{
		"", "com", "COM.", "uk", "co.uk", "github.io", "herokuapp.com",
		"localhost", "foo.localhost", "printer.local", "db.internal", "x.invalid", "site.test", "site.example", "x.onion", "router.home.arpa",
		"1.2.3.4", "::1", "[::1]", "*.example.com", "exa mple.com", "-bad.example.com",
		"bad-.example.com", "ex_ample.com", "a..example.com", ".example.com",
		"cluster.test", "controller.cluster.test", "myapp.cluster.test",
		"apps.example.net", "x.apps.example.net", "example.net",
		strings.Repeat("a", 64) + ".example.com",
	}
	for _, h := range bad {
		if err := ValidateDomainClaim(h, platform); err == nil {
			t.Errorf("ValidateDomainClaim(%q) = nil, want error", h)
		}
	}
	good := []string{"example.com", "shop.example.com", "Example.CO.UK.", "me.github.io", "xn--bcher-kva.ch"}
	for _, h := range good {
		if err := ValidateDomainClaim(h, platform); err != nil {
			t.Errorf("ValidateDomainClaim(%q) = %v, want nil", h, err)
		}
	}
	if err := ValidateDomainClaim("example.com", nil); err != nil {
		t.Fatalf("no platform domains: %v", err)
	}
}

// TestHostnameAllowedIgnoresInvalidVerifiedRows: a verified row stored before
// claim validation (for example "com") must not open every *.com hostname.
func TestHostnameAllowedIgnoresInvalidVerifiedRows(t *testing.T) {
	for _, v := range []string{"com", "co.uk", "github.io", "cluster.test"} {
		if err := HostnameAllowed(ModeHosted, "victim."+v, "myapp", "cluster.test", []string{v}); err == nil {
			t.Errorf("verified %q must not allow victim.%s", v, v)
		}
	}
	if err := HostnameAllowed(ModeHosted, "www.shop.example.com", "myapp", "cluster.test", []string{"com", "shop.example.com"}); err != nil {
		t.Fatalf("valid verified row must still apply: %v", err)
	}
}
