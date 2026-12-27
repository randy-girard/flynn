// Package tenancy holds pure hosted-mode rules: handles, passwords, quotas,
// reserved hostnames, and domain TXT checks. Persistence lives in the
// controller data layer.
package tenancy

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net"
	"runtime"
	"strings"

	"golang.org/x/crypto/scrypt"
	"golang.org/x/net/publicsuffix"
)

const (
	ModeSelfHosted = "self_hosted"
	ModeHosted     = "hosted"

	HostedMaxApps          = 5
	HostedMaxProcesses     = 4
	HostedMaxMemoryMB      = 512
	HostedMaxResources     = 2
	HostedMaxCollaborators = 2
)

// Limits is a quota. A nil field means unlimited.
type Limits struct {
	MaxApps          *int
	MaxProcesses     *int
	MaxMemoryMB      *int
	MaxResources     *int
	MaxCollaborators *int
}

// ValidateMode accepts only the two cluster settings.
func ValidateMode(mode string) error {
	switch mode {
	case ModeSelfHosted, ModeHosted:
		return nil
	default:
		return fmt.Errorf("tenancy mode must be self_hosted or hosted")
	}
}

// ValidateHandle enforces the shared user and org slug namespace.
func ValidateHandle(handle string) error {
	if len(handle) < 2 || len(handle) > 39 {
		return fmt.Errorf("handle must be 2–39 characters")
	}
	for i := 0; i < len(handle); i++ {
		c := handle[i]
		ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || (i > 0 && c == '-')
		if !ok {
			return fmt.Errorf("handle must match [a-z0-9][a-z0-9-]{1,38}")
		}
	}
	return nil
}

// HandleFromEmail derives the internal slug stored for a user. Sign-in is
// email-only; this value is not a login identifier.
func HandleFromEmail(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain, _ := strings.Cut(email, "@")
	s := slugHandlePart(local)
	if err := ValidateHandle(s); err == nil {
		return s
	}
	s = slugHandlePart(local + "-" + domain)
	if err := ValidateHandle(s); err == nil {
		return s
	}
	return "user"
}

func slugHandlePart(s string) string {
	var b strings.Builder
	lastDash := true
	for i := 0; i < len(s) && b.Len() < 39; i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteByte(c)
			lastDash = false
		case c == '.' || c == '_' || c == '-' || c == '+':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 39 {
		out = strings.Trim(out[:39], "-")
	}
	return out
}

// EffectiveLimits applies an explicit row, otherwise hosted free-tier defaults
// or self-hosted unlimited. Zero or negative explicit values are errors.
func EffectiveLimits(mode string, explicit *Limits) (Limits, error) {
	if explicit != nil {
		if err := validateExplicit(*explicit); err != nil {
			return Limits{}, err
		}
		return *explicit, nil
	}
	if mode == ModeHosted {
		return hostedFree(), nil
	}
	return Limits{}, nil
}

func hostedFree() Limits {
	return Limits{
		MaxApps:          intPtr(HostedMaxApps),
		MaxProcesses:     intPtr(HostedMaxProcesses),
		MaxMemoryMB:      intPtr(HostedMaxMemoryMB),
		MaxResources:     intPtr(HostedMaxResources),
		MaxCollaborators: intPtr(HostedMaxCollaborators),
	}
}

func validateExplicit(l Limits) error {
	fields := []struct {
		name string
		v    *int
	}{
		{"max_apps", l.MaxApps},
		{"max_processes", l.MaxProcesses},
		{"max_memory_mb", l.MaxMemoryMB},
		{"max_resources", l.MaxResources},
		{"max_collaborators", l.MaxCollaborators},
	}
	for _, f := range fields {
		if f.v != nil && *f.v <= 0 {
			return fmt.Errorf("%s must be a positive integer or null for unlimited", f.name)
		}
	}
	return nil
}

// Exceeds reports whether used is over limit. A nil limit is unlimited.
func Exceeds(limit *int, used int) bool {
	if limit == nil {
		return false
	}
	return used > *limit
}

func intPtr(n int) *int { return &n }

// HashPassword stores a scrypt hash. The dashboard login plugin checks
// credentials against the controller; this hash is not a dashboard import.
func HashPassword(ctx context.Context, password string) (string, error) {
	if password == "" {
		return "", fmt.Errorf("password is required")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := passwordKey(ctx, password, salt)
	if err != nil {
		return "", err
	}
	return "scrypt$16384$8$1$" + base64.RawURLEncoding.EncodeToString(salt) + "$" + base64.RawURLEncoding.EncodeToString(dk), nil
}

// deriveKey is replaced in tests, to count.
var deriveKey = scrypt.Key

// maxPasswordKeys is how many keys are derived at once, on a machine with as
// many CPUs. Each takes 16 MiB and keeps a CPU busy for about 50 ms.
const maxPasswordKeys = 4

func passwordKeyLimit() int { return min(maxPasswordKeys, runtime.NumCPU()) }

var passwordKeySlots = make(chan struct{}, passwordKeyLimit())

// passwordKey waits for its turn, at most until ctx ends.
func passwordKey(ctx context.Context, password string, salt []byte) ([]byte, error) {
	select {
	case passwordKeySlots <- struct{}{}:
		defer func() { <-passwordKeySlots }()
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return deriveKey([]byte(password), salt, 1<<14, 8, 1, 32)
}

// CheckPassword reports whether password matches a HashPassword value. A hash
// that is none, as of a user without a password, matches nothing and takes as
// long. An error says that the password was not checked,
// as when ctx ended first.
func CheckPassword(ctx context.Context, hash, password string) (bool, error) {
	salt, want, ok := parsePasswordHash(hash)
	if !ok {
		salt = make([]byte, 16)
	}
	dk, err := passwordKey(ctx, password, salt)
	if err != nil {
		return false, err
	}
	return ok && subtle.ConstantTimeCompare(dk, want) == 1, nil
}

func parsePasswordHash(hash string) (salt, key []byte, ok bool) {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[0] != "scrypt" {
		return nil, nil, false
	}
	salt, saltErr := base64.RawURLEncoding.DecodeString(parts[4])
	key, keyErr := base64.RawURLEncoding.DecodeString(parts[5])
	return salt, key, saltErr == nil && keyErr == nil && len(salt) > 0 && len(key) > 0
}

var reservedLabels = map[string]struct{}{
	"dashboard":  {},
	"controller": {},
	"auth":       {},
	"status":     {},
	"blobstore":  {},
	"git":        {},
	"www":        {},
}

// HostnameAllowed enforces hosted custom-domain rules. self_hosted allows
// every hostname. Tenants may use <app>.<cluster-domain>. Other names under
// the cluster domain are reserved. Names outside it need a verified domain
// for the owner (exact or parent).
func HostnameAllowed(mode, hostname, appName, clusterDomain string, verified []string) error {
	if mode != ModeHosted {
		return nil
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	if host == "" {
		return nil
	}
	apex := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(clusterDomain)), ".")
	appName = strings.ToLower(strings.TrimSpace(appName))
	if apex != "" && (host == apex || strings.HasSuffix(host, "."+apex)) {
		if appName != "" && host == appName+"."+apex {
			return nil
		}
		return fmt.Errorf("hostname %s is reserved", host)
	}
	label := host
	if i := strings.IndexByte(host, '.'); i >= 0 {
		label = host[:i]
	}
	if _, ok := reservedLabels[label]; ok && !strings.Contains(host, ".") {
		return fmt.Errorf("hostname %s is reserved", host)
	}
	for _, v := range verified {
		v = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(v)), ".")
		// A row stored before claim validation (for example "com") is
		// not a domain anyone proved, so it allows nothing.
		if ValidateDomainClaim(v, []string{apex}) != nil {
			continue
		}
		if host == v || strings.HasSuffix(host, "."+v) {
			return nil
		}
	}
	return fmt.Errorf("hostname %s requires a verified domain for this account", host)
}

// specialUseTLDs are RFC 6761 / RFC 7686 / RFC 9476 names that never prove
// public DNS control.
var specialUseTLDs = map[string]struct{}{
	"localhost": {}, "local": {}, "internal": {}, "invalid": {},
	"test": {}, "example": {}, "onion": {}, "alt": {}, "arpa": {},
}

// ValidateDomainClaim reports whether hostname may be claimed as a hosted
// custom domain. It must be a syntactically valid DNS name with at least two
// labels, not an IP literal or wildcard, not a special-use name, not itself a
// public suffix (ICANN or private, so "com", "co.uk" and "github.io" are
// refused), and not equal to, under, or a parent of a platform domain.
func ValidateDomainClaim(hostname string, platform []string) error {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	if host == "" {
		return fmt.Errorf("is required")
	}
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		return fmt.Errorf("%s is an IP address", host)
	}
	if len(host) > 253 {
		return fmt.Errorf("%s is too long", host)
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return fmt.Errorf("%s must have at least two labels", host)
	}
	for _, l := range labels {
		if !validDNSLabel(l) {
			return fmt.Errorf("%s is not a valid DNS name", host)
		}
	}
	tld := labels[len(labels)-1]
	if _, ok := specialUseTLDs[tld]; ok {
		return fmt.Errorf("%s is a special-use name", host)
	}
	if suffix, _ := publicsuffix.PublicSuffix(host); suffix == host {
		return fmt.Errorf("%s is a public suffix", host)
	}
	for _, p := range platform {
		p = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(p)), ".")
		if p == "" {
			continue
		}
		if host == p || strings.HasSuffix(host, "."+p) || strings.HasSuffix(p, "."+host) {
			return fmt.Errorf("%s is reserved for the cluster", host)
		}
	}
	return nil
}

func validDNSLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		ch := l[i]
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
			return false
		}
	}
	return true
}

// VerifyTXT reports whether any TXT record equals token.
func VerifyTXT(records []string, token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	for _, r := range records {
		if strings.TrimSpace(r) == token {
			return true
		}
	}
	return false
}

// TXTName is the DNS name operators publish for hostname.
func TXTName(hostname string) string {
	hostname = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
	return "_flynn-verify." + hostname
}

// ScaleIncreases is true when any process count grows.
func ScaleIncreases(oldCounts, newCounts map[string]int) bool {
	for name, n := range newCounts {
		if n > oldCounts[name] {
			return true
		}
	}
	return false
}
