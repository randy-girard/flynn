package certgen

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"time"
)

// Authority is a CA that is made from a secret. Whoever has the secret has the
// same CA, now and after an update, so nobody has to store it or to agree on it.
//
// A datastore plugin has one for all its instances. An app that trusts it can
// connect to each of them, also after a failover or an upgrade put another
// instance behind the name in its URL.
type Authority struct {
	// PEM is the certificate of the CA. It is no secret.
	PEM string

	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// minSecret is the length of plugin generate_env values (random.Hex(16)). Every
// app has the CA, and can use it to check a guess.
const minSecret = 32

// issuedFor is how long an issued certificate is valid. An instance can run for
// years without a new one.
const issuedFor = 10 * 365 * 24 * time.Hour

// The dates are part of the CA, so they are fixed.
var (
	authorityFrom = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	authorityTo   = time.Date(2049, 12, 31, 0, 0, 0, 0, time.UTC)
)

// NewAuthority is the CA of name, for example the name of a plugin, for secret.
func NewAuthority(secret, name string) (*Authority, error) {
	if len(strings.TrimSpace(secret)) < minSecret {
		return nil, fmt.Errorf("the secret for the CA has less than %d characters", minSecret)
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("a CA needs a name")
	}
	key, err := deriveKey(strings.TrimSpace(secret), name)
	if err != nil {
		return nil, err
	}
	point, err := key.PublicKey.ECDH()
	if err != nil {
		return nil, err
	}
	id := sha256.Sum256(point.Bytes())
	template := &x509.Certificate{
		SerialNumber: new(big.Int).SetBytes(append([]byte{1}, id[:15]...)),
		Subject: pkix.Name{
			Organization: []string{"Flynn"}, OrganizationalUnit: []string{"Flynn datastore CA"}, CommonName: "Flynn " + name + " CA",
		},
		NotBefore: authorityFrom, NotAfter: authorityTo,
		BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
		KeyUsage:     x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		SubjectKeyId: id[:20],
	}
	// Without a source of randomness the signature is always the same one (RFC 6979).
	der, err := x509.CreateCertificate(nil, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &Authority{PEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), cert: cert, key: key}, nil
}

// deriveKey is a P-256 key from secret: 384 bits of HKDF, reduced to the order of
// the curve (FIPS 186-5, A.2.1).
func deriveKey(secret, name string) (*ecdsa.PrivateKey, error) {
	raw, err := hkdf.Key(sha256.New, []byte(secret), nil, "flynn certgen authority v1 "+name, 48)
	if err != nil {
		return nil, err
	}
	one := big.NewInt(1)
	d := new(big.Int).SetBytes(raw)
	d.Mod(d, new(big.Int).Sub(elliptic.P256().Params().N, one)).Add(d, one)
	key, err := ecdh.P256().NewPrivateKey(d.FillBytes(make([]byte, 32)))
	if err != nil {
		return nil, err
	}
	point := key.PublicKey().Bytes() // 4, x, y
	return &ecdsa.PrivateKey{
		D: d,
		PublicKey: ecdsa.PublicKey{
			Curve: elliptic.P256(), X: new(big.Int).SetBytes(point[1:33]), Y: new(big.Int).SetBytes(point[33:]),
		},
	}, nil
}

// Issue makes a server certificate and its key for hosts, names or addresses. The
// first one is the common name too: it says whose certificate it is, when two
// instances have certificates for one name.
func (a *Authority) Issue(hosts []string, now time.Time) (certPEM, keyPEM string, err error) {
	if len(hosts) == 0 || hosts[0] == "" {
		return "", "", errors.New("a certificate needs a name")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return "", "", err
	}
	template := &x509.Certificate{
		SerialNumber: serial.Add(serial, big.NewInt(1)),
		Subject:      pkix.Name{Organization: []string{"Flynn"}, CommonName: hosts[0]},
		// The clock of another host can be behind.
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(issuedFor),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		return "", "", err
	}
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})), nil
}

// Covers is whether the certificate and the key are a pair that this CA issued to
// hosts[0], and are valid for every one of hosts at that time.
func (a *Authority) Covers(certPEM, keyPEM string, hosts []string, at time.Time) bool {
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil || len(hosts) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || leaf.Subject.CommonName != hosts[0] {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(a.cert)
	for _, host := range hosts {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: host, CurrentTime: at}); err != nil {
			return false
		}
	}
	return true
}

// JoinPEM is every certificate in bundles once, in that order, and nothing else
// that is in them.
func JoinPEM(bundles ...string) string {
	var out strings.Builder
	var seen [][]byte
	for _, bundle := range bundles {
		for rest := []byte(bundle); ; {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			if block.Type != "CERTIFICATE" || containsBytes(seen, block.Bytes) {
				continue
			}
			seen = append(seen, block.Bytes)
			out.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}))
		}
	}
	return out.String()
}

func containsBytes(list [][]byte, b []byte) bool {
	for _, have := range list {
		if bytes.Equal(have, b) {
			return true
		}
	}
	return false
}
