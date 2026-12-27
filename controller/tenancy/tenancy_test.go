package tenancy

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	hash, err := HashPassword(context.Background(), "s3cret-pass")
	if err != nil {
		t.Fatal(err)
	}
	for password, want := range map[string]bool{"s3cret-pass": true, "nope": false} {
		if ok, err := CheckPassword(context.Background(), hash, password); ok != want || err != nil {
			t.Fatalf("%s: %v, %v", password, ok, err)
		}
	}
	if _, err := HashPassword(context.Background(), ""); err == nil {
		t.Fatal("empty password")
	}
}

// A user without a password, and none at all, must take as long as a wrong
// password. The time would tell who has an account.
func TestCheckPasswordWithoutAHashTakesAsLong(t *testing.T) {
	good, err := HashPassword(context.Background(), "s3cret-pass")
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
		for _, password := range []string{"nope", ""} {
			if ok, err := CheckPassword(context.Background(), hash, password); ok || err != nil {
				t.Errorf("%q with the wrong password %q: %v, %v", hash, password, ok, err)
			}
		}
		if derived != 2*(i+1) {
			t.Errorf("%q: %d keys derived, want %d", hash, derived, 2*(i+1))
		}
	}
}

// Each key takes 16 MiB and a CPU, so many sign-ins at once must wait for each
// other. A request that ends meanwhile is not checked (CORE-31-F1).
func TestPasswordsAreCheckedAFewAtATime(t *testing.T) {
	ctx := context.Background()
	good, err := HashPassword(ctx, "right")
	if err != nil {
		t.Fatal(err)
	}
	real := deriveKey
	defer func() { deriveKey = real }()
	var running, most atomic.Int32
	free := make(chan struct{})
	deriveKey = func(password, salt []byte, N, r, p, keyLen int) ([]byte, error) {
		n := running.Add(1)
		defer running.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		<-free
		return real(password, salt, N, r, p, keyLen)
	}
	const each = 4 * maxPasswordKeys
	done := make(chan error, 2*each)
	for i := 0; i < each; i++ {
		go func() {
			ok, err := CheckPassword(ctx, good, "right")
			if err == nil && !ok {
				err = errors.New("the right password was refused")
			}
			done <- err
		}()
		go func() {
			_, err := HashPassword(ctx, "new")
			done <- err
		}()
	}
	for end := time.Now().Add(5 * time.Second); int(running.Load()) < passwordKeyLimit(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d at once, want %d", running.Load(), passwordKeyLimit())
		}
	}

	// The slots are all taken: this one waits until its request ends.
	gone, cancel := context.WithCancel(ctx)
	waited := make(chan error, 1)
	go func() {
		_, err := CheckPassword(gone, good, "right")
		waited <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-waited:
		if err != context.Canceled {
			t.Errorf("the request that ended: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the request that ended still waits")
	}

	close(free)
	for i := 0; i < 2*each; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("a check did not end")
		}
	}
	if n := int(most.Load()); n != passwordKeyLimit() {
		t.Errorf("%d at once, want %d", n, passwordKeyLimit())
	}
	// Not even with a free slot.
	for i := 0; i < 20; i++ {
		if _, err := CheckPassword(gone, good, "right"); err != context.Canceled {
			t.Fatalf("a request that had ended: %v", err)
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
