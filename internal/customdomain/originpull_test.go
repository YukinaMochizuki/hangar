package customdomain_test

import (
	"os"
	"strings"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/customdomain"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

func TestCheckOriginPullCA(t *testing.T) {
	owner, rotated := testutil.NewCA(t, "owner"), testutil.NewCA(t, "owner, next")
	self := testutil.SelfSignedClient(t, "zone")
	shared, err := os.ReadFile("cloudflare-origin-pull-ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	// A CA the host trusts stands for a public one.
	public := testutil.NewCA(t, "public CA")
	publicRoots := public.Pool()
	publicLeaf := public.Client(t, "anyone")

	for _, tt := range []struct {
		name string
		in   string
		want int
	}{
		{"unset", "", 0},
		{"blank", " \n", 0},
		{"one CA", owner.PEM(), 1},
		{"two, to rotate", owner.PEM() + "\n" + rotated.PEM(), 2},
		{"a self-signed certificate", testutil.CertPEM(self.Leaf), 1},
	} {
		certs, err := customdomain.CheckOriginPullCA(tt.in, publicRoots)
		if err != nil || len(certs) != tt.want {
			t.Errorf("%s: %d certificates, %v; want %d", tt.name, len(certs), err, tt.want)
		}
	}

	key := "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIA==\n-----END PRIVATE KEY-----\n"
	for _, tt := range []struct {
		name, in, want string
	}{
		{"not PEM", "a certificate", "not a PEM block"},
		{"a key beside it", owner.PEM() + key, "never a key"},
		{"trailing text", owner.PEM() + "and more", "not a PEM block"},
		{"not a certificate inside", "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n", "certificate 1"},
		{"too many", strings.Repeat(owner.PEM(), customdomain.MaxOriginPullCerts+1), "more than 8"},
		{"too large", owner.PEM() + strings.Repeat(" ", customdomain.MaxOriginPullBytes), "more than"},
		{"Cloudflare's shared CA", string(shared), "shared"},
		{"Cloudflare's shared CA beside one's own", owner.PEM() + string(shared), "certificate 2 is Cloudflare's shared"},
		{"a public CA", public.PEM(), "publicly trusted"},
		{"issued by a public CA", testutil.CertPEM(publicLeaf.Leaf), "publicly trusted"},
	} {
		_, err := customdomain.CheckOriginPullCA(tt.in, publicRoots)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v; want an error saying %q", tt.name, err, tt.want)
		}
	}
}

func TestFingerprint(t *testing.T) {
	shared, err := os.ReadFile("cloudflare-origin-pull-ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	certs, err := customdomain.ParseOriginPullCA(string(shared))
	if err != nil {
		t.Fatal(err)
	}
	// As openssl x509 -fingerprint -sha256 prints it.
	const want = "9A:1A:C2:B4:BE:15:F9:F2:7E:EE:20:A7:34:CB:A4:E9:89:8F:61:00:1B:3B:D7:C8:4B:69:B5:6A:3E:25:A2:B9"
	if got := customdomain.Fingerprint(certs[0]); got != want {
		t.Errorf("got %s; want %s", got, want)
	}
	if !customdomain.IsCloudflareShared(certs[0]) {
		t.Error("Cloudflare's shared CA is not known as it")
	}
}
