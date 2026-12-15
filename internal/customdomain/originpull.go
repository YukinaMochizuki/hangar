package customdomain

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"fmt"
	"strings"
)

// Bounds on a CustomDomain's spec.origin_pull_ca.
const (
	MaxOriginPullBytes = 32 << 10
	MaxOriginPullCerts = 8
)

// cloudflareSharedPEM is the CA of the certificate Cloudflare presents with
// global Authenticated Origin Pulls, which any zone of any account may turn
// on, from developers.cloudflare.com/ssl/static/authenticated_origin_pull_ca.pem.
//
//go:embed cloudflare-origin-pull-ca.pem
var cloudflareSharedPEM []byte

var cloudflareShared = func() *x509.Certificate {
	b, _ := pem.Decode(cloudflareSharedPEM)
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		panic(err)
	}
	return c
}()

// ParseOriginPullCA reads a CustomDomain's spec.origin_pull_ca: none for
// "", else one certificate or more, CERTIFICATE blocks of PEM and nothing
// else, within MaxOriginPullBytes and MaxOriginPullCerts.
func ParseOriginPullCA(s string) ([]*x509.Certificate, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	if len(s) > MaxOriginPullBytes {
		return nil, fmt.Errorf("is %d bytes, more than %d", len(s), MaxOriginPullBytes)
	}
	var out []*x509.Certificate
	rest := []byte(s)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("holds a %s; only certificates belong here, never a key", b.Type)
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, fmt.Errorf("certificate %d: %w", len(out)+1, err)
		}
		out = append(out, c)
		if len(out) > MaxOriginPullCerts {
			return nil, fmt.Errorf("holds more than %d certificates", MaxOriginPullCerts)
		}
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, fmt.Errorf("holds something that is not a PEM block after certificate %d", len(out))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("holds no PEM certificate")
	}
	return out, nil
}

// CheckOriginPullCA is ParseOriginPullCA, refusing besides a certificate
// that proves nothing of the domain's owner: Cloudflare's shared one, one
// it issued, and one that verifies against public, the publicly trusted
// roots, whose holders are anyone a public CA issues a certificate to.
func CheckOriginPullCA(s string, public *x509.CertPool) ([]*x509.Certificate, error) {
	certs, err := ParseOriginPullCA(s)
	if err != nil {
		return nil, err
	}
	for i, c := range certs {
		if IsCloudflareShared(c) {
			return nil, fmt.Errorf("certificate %d is Cloudflare's shared Authenticated Origin Pulls certificate, which every Cloudflare zone may present; upload a certificate of your own to the zone and give it here", i+1)
		}
		if public != nil {
			if _, err := c.Verify(x509.VerifyOptions{Roots: public, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err == nil {
				return nil, fmt.Errorf("certificate %d (%s) is publicly trusted, so anyone a public CA issues a certificate to would pass; use a certificate or CA of your own", i+1, c.Subject)
			}
		}
	}
	return certs, nil
}

// IsCloudflareShared reports whether c is the CA of Cloudflare's shared
// origin-pull certificate, has its key, or is issued by it.
func IsCloudflareShared(c *x509.Certificate) bool {
	return bytes.Equal(c.RawSubjectPublicKeyInfo, cloudflareShared.RawSubjectPublicKeyInfo) ||
		c.CheckSignatureFrom(cloudflareShared) == nil
}

// Fingerprint is the SHA-256 of c, as openssl x509 -fingerprint -sha256
// prints it: upper-case hex bytes joined by colons.
func Fingerprint(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	var b strings.Builder
	for i, x := range sum {
		if i > 0 {
			b.WriteByte(':')
		}
		fmt.Fprintf(&b, "%02X", x)
	}
	return b.String()
}
