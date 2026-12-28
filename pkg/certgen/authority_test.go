package certgen

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"strings"
	"testing"
	"time"
)

const testSecret = "0123456789abcdef0123456789abcdef"

func authority(t *testing.T, secret, name string) *Authority {
	t.Helper()
	a, err := NewAuthority(secret, name)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func parse(t *testing.T, text string) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		t.Fatal("no PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// Two API processes and each later version of a plugin have only the secret in common.
func TestAuthorityIsTheSameForTheSameSecret(t *testing.T) {
	a, b := authority(t, testSecret, "redis"), authority(t, testSecret, "redis")
	if a.PEM != b.PEM {
		t.Fatal("the same secret gives two CAs")
	}
	if a.PEM == authority(t, testSecret, "mysql").PEM {
		t.Fatal("two plugins with one secret have the same CA")
	}
	if a.PEM == authority(t, strings.Repeat("f", 32), "redis").PEM {
		t.Fatal("another secret gives the same CA")
	}
	cert, key, err := b.Issue([]string{"leader.redis-oak-1.discoverd"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !a.Covers(cert, key, []string{"leader.redis-oak-1.discoverd"}, time.Now()) {
		t.Fatal("a does not know the certificate that b issued")
	}
}

// The certificate and the CA of a release stay valid only when nobody can make them anew:
// a short secret can be guessed from the CA, which every app has.
func TestAuthorityRefusesAWeakSecret(t *testing.T) {
	for _, secret := range []string{"", "   ", "short", strings.Repeat("a", 31)} {
		if _, err := NewAuthority(secret, "redis"); err == nil {
			t.Errorf("secret of %d characters is accepted", len(secret))
		}
	}
	if _, err := NewAuthority(testSecret, ""); err == nil {
		t.Error("a CA without a name is accepted")
	}
}

// Python 3.13 and OpenSSL with X509_V_FLAG_X509_STRICT refuse a chain without these.
func TestAuthorityIsStrictX509(t *testing.T) {
	a := authority(t, testSecret, "redis")
	ca := parse(t, a.PEM)
	if !ca.IsCA || !ca.BasicConstraintsValid || ca.KeyUsage&x509.KeyUsageCertSign == 0 || len(ca.SubjectKeyId) == 0 {
		t.Fatalf("CA: IsCA %v, basic constraints %v, key usage %v, %d bytes of key ID", ca.IsCA, ca.BasicConstraintsValid, ca.KeyUsage, len(ca.SubjectKeyId))
	}
	if ca.SerialNumber.Sign() <= 0 {
		t.Fatal("the serial number of the CA is not positive")
	}
	text, _, err := a.Issue([]string{"db.example", "10.0.0.1"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	leaf := parse(t, text)
	if string(leaf.AuthorityKeyId) != string(ca.SubjectKeyId) {
		t.Fatal("the certificate does not name the key of its CA")
	}
	if leaf.IsCA || leaf.Subject.CommonName != "db.example" {
		t.Fatalf("leaf: IsCA %v, CN %q", leaf.IsCA, leaf.Subject.CommonName)
	}
	if len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Fatalf("leaf is for %v", leaf.ExtKeyUsage)
	}
	if other, _, _ := a.Issue([]string{"db.example"}, time.Now()); parse(t, other).SerialNumber.Cmp(leaf.SerialNumber) == 0 {
		t.Fatal("two certificates of one CA have the same serial number")
	}
}

func TestAuthorityCovers(t *testing.T) {
	a, now := authority(t, testSecret, "redis"), time.Now()
	hosts := []string{"leader.a.discoverd", "leader.b.discoverd", "127.0.0.1"}
	cert, key, err := a.Issue(hosts, now)
	if err != nil {
		t.Fatal(err)
	}
	_, otherKey, err := a.Issue(hosts, now)
	if err != nil {
		t.Fatal(err)
	}
	end := parse(t, cert).NotAfter
	for name, tc := range map[string]struct {
		a         *Authority
		cert, key string
		hosts     []string
		at        time.Time
		want      bool
	}{
		"all names":                {a, cert, key, hosts, now, true},
		"some names":               {a, cert, key, hosts[1:2], now, true},
		"one name more":            {a, cert, key, append([]string{"leader.c.discoverd"}, hosts...), now, false},
		"one address more":         {a, cert, key, []string{"127.0.0.2"}, now, false},
		"another instance's first": {a, cert, key, []string{"leader.b.discoverd", "leader.a.discoverd"}, now, false},
		"the last day":             {a, cert, key, hosts, end.Add(-time.Hour), true},
		"after its end":            {a, cert, key, hosts, end.Add(time.Hour), false},
		"another CA":               {authority(t, testSecret, "mysql"), cert, key, hosts, now, false},
		"another key":              {a, cert, otherKey, hosts, now, false},
		"no certificate":           {a, "", "", hosts, now, false},
	} {
		if name == "some names" || name == "one address more" {
			// The first name says whose certificate it is (see Covers).
			tc.hosts = append([]string{hosts[0]}, tc.hosts...)
		}
		if got := tc.a.Covers(tc.cert, tc.key, tc.hosts, tc.at); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if a.Covers(cert, key, nil, now) {
		t.Error("no name at all is covered")
	}
	if _, _, err := a.Issue(nil, now); err == nil {
		t.Error("a certificate without a name is issued")
	}
}

func TestAuthorityCertificateServesTLS(t *testing.T) {
	a := authority(t, testSecret, "redis")
	certPEM, keyPEM, err := a.Issue([]string{"db.example"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(a.PEM))
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{pair}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.(*tls.Conn).Handshake()
			conn.Close()
		}
	}()
	for name, want := range map[string]bool{"db.example": true, "other.example": false} {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", ln.Addr().String(), &tls.Config{RootCAs: roots, ServerName: name})
		if (err == nil) != want {
			t.Errorf("%s: %v", name, err)
		}
		if err == nil {
			conn.Close()
		}
	}
}

// An app with two databases of one plugin can have an old CA and the new one.
func TestJoinPEM(t *testing.T) {
	a, b := authority(t, testSecret, "redis").PEM, authority(t, testSecret, "mysql").PEM
	for name, tc := range map[string]struct {
		in   []string
		want string
	}{
		"one":              {[]string{a}, a},
		"two":              {[]string{a, b}, a + b},
		"the same twice":   {[]string{a, b, a}, a + b},
		"a bundle has it":  {[]string{a + b, strings.TrimSpace(b)}, a + b},
		"empty":            {[]string{"", " \n"}, ""},
		"no PEM":           {[]string{"x", a}, a},
		"text around it":   {[]string{"# comment\n" + a + "\nend"}, a},
		"no private parts": {[]string{"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n" + a}, a},
	} {
		if got := JoinPEM(tc.in...); got != tc.want {
			t.Errorf("%s: %d bytes, want %d", name, len(got), len(tc.want))
		}
	}
}
