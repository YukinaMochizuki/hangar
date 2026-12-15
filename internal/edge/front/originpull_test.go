package front_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// originPullName is the server name whose handshakes ask for the client
// certificate of proxiedHost's domain in these tests.
const originPullName = "cert." + userDomain

// originPullDoor is cloudflareDoor with proxiedHost's domain naming roots,
// those roots holds now, and handshakes for originPullName asking for a
// certificate they issued.
func originPullDoor(t *testing.T, roots *atomic.Pointer[x509.CertPool], endpoints http.Handler) *pipeDoor {
	t.Helper()
	return startPipeDoorWith(t, pipeOptions{
		limits: cloudflareLimits(), endpoints: endpoints, tls: true,
		customHost: func(h string) bool { return h == proxiedHost || h == directHost },
		behindCloudflare: func(h string) (*x509.CertPool, bool) {
			if h != proxiedHost {
				return nil, false
			}
			return roots.Load(), true
		},
		originPullFor: func(name string) *x509.CertPool {
			if name != originPullName {
				return nil
			}
			return roots.Load()
		},
	})
}

// originPullClient is a client of d from ip, for serverName, presenting
// cert when the door asks for one (none if nil), over HTTP/2 if h2. asked,
// askedCAs and resumed, if set, count the handshakes that asked for a
// certificate, keep the CAs the last named, and count those resumed.
type originPullClient struct {
	ip         net.IP
	serverName string
	cert       *tls.Certificate
	h2         bool
	cache      tls.ClientSessionCache
	asked      *atomic.Int32
	askedCAs   *atomic.Pointer[[][]byte]
	resumed    *atomic.Int32
	// buffered dials over loopback TCP (pipeListener.dialBufferedFrom).
	buffered bool
}

func (d *pipeDoor) originPullHTTP(t *testing.T, o originPullClient) *http.Client {
	t.Helper()
	tc := d.tlsConfig(o.serverName)
	tc.ClientSessionCache = o.cache
	tc.GetClientCertificate = func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		if o.asked != nil {
			o.asked.Add(1)
		}
		if o.askedCAs != nil {
			cas := cri.AcceptableCAs
			o.askedCAs.Store(&cas)
		}
		if o.cert == nil {
			return &tls.Certificate{}, nil
		}
		return o.cert, nil
	}
	dialTLS := func(ctx context.Context, protos ...string) (net.Conn, error) {
		dial := d.https.dialFrom
		if o.buffered {
			dial = d.https.dialBufferedFrom
		}
		pc, err := dial(o.ip)
		if err != nil {
			return nil, err
		}
		c := tls.Client(pc, func() *tls.Config { c := tc.Clone(); c.NextProtos = protos; return c }())
		if err := c.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		if o.resumed != nil && c.ConnectionState().DidResume {
			o.resumed.Add(1)
		}
		return c, nil
	}
	proto := "http/1.1"
	protocols := &http.Protocols{}
	protocols.SetHTTP1(!o.h2)
	protocols.SetHTTP2(o.h2)
	if o.h2 {
		proto = "h2"
	}
	tr := &http.Transport{
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dialTLS(ctx, proto) },
		Protocols:      protocols,
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

// pull sends a GET for host naming visitor 198.51.100.7, and returns the
// body and the Hangar-Origin-Pull headers of the answer.
func pull(t *testing.T, c *http.Client, host string) (string, []string) {
	t.Helper()
	body, pulled, _ := pullOver(t, c, host)
	return body, pulled
}

// pullOver is pull, saying too the HTTP major version the answer came over.
func pullOver(t *testing.T, c *http.Client, host string) (string, []string, int) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://door.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	req.Header.Set("Cf-Connecting-Ip", "198.51.100.7")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("answered %d %q", resp.StatusCode, b)
	}
	return string(b), resp.Header.Values("Hangar-Origin-Pull"), resp.ProtoMajor
}

// forging is whoAsked, saying itself that the pull was verified.
var forging = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Hangar-Origin-Pull", "verified")
	whoAsked(w, r)
})

// TestOriginPull: for a domain that names the roots of its zone's client
// certificate, the visitor is believed only on a connection that presented
// one they issued, and every answer through Cloudflare says what the
// connection presented, over whatever the endpoint said; without one the
// request is still served, as from Cloudflare's address.
func TestOriginPull(t *testing.T) {
	owner := testutil.NewCA(t, "owner origin pull")
	other := testutil.NewCA(t, "another zone")
	self := testutil.SelfSignedClient(t, "owner self-signed")
	ownerClient, otherClient := owner.Client(t, "zone"), other.Client(t, "zone")
	both := owner.Pool()
	both.AddCert(self.Leaf)
	var roots atomic.Pointer[x509.CertPool]
	roots.Store(both)
	d := originPullDoor(t, &roots, forging)

	for _, h2 := range []bool{false, true} {
		proto := "HTTP/1.1"
		if h2 {
			proto = "HTTP/2"
		}
		for _, tt := range []struct {
			name     string
			ip       net.IP
			cert     *tls.Certificate
			host     string
			want     string
			wantPull []string
		}{
			{"issued by the roots", cloudflarePeers[0], &ownerClient, proxiedHost, "198.51.100.7", []string{"verified"}},
			{"self-signed, among the roots", cloudflarePeers[0], &self, proxiedHost, "198.51.100.7", []string{"verified"}},
			{"issued by another CA", cloudflarePeers[0], &otherClient, proxiedHost, "172.64.1.1", []string{"unverified"}},
			{"no certificate", cloudflarePeers[0], nil, proxiedHost, "172.64.1.1", []string{"none"}},
			// Not through Cloudflare, or not behind it: no word of the pull,
			// not even the endpoint's own.
			{"not from Cloudflare", client, &ownerClient, proxiedHost, "192.0.2.1", nil},
			{"not behind Cloudflare", cloudflarePeers[0], &ownerClient, directHost, "172.64.1.1", nil},
		} {
			t.Run(proto+"/"+tt.name, func(t *testing.T) {
				c := d.originPullHTTP(t, originPullClient{ip: tt.ip, serverName: originPullName, cert: tt.cert, h2: h2})
				body, got, major := pullOver(t, c, tt.host)
				if want := map[bool]int{false: 1, true: 2}[h2]; major != want {
					t.Errorf("answered over HTTP/%d; want HTTP/%d", major, want)
				}
				if want := tt.want + ` cf=""`; body != want {
					t.Errorf("the endpoint saw %q; want %q", body, want)
				}
				if !slices.Equal(got, tt.wantPull) {
					t.Errorf("Hangar-Origin-Pull: %q; want %q", got, tt.wantPull)
				}
			})
		}
	}
}

// TestOriginPullFollowsTheRoots: roots changed are what an open connection's
// next request is checked against.
func TestOriginPullFollowsTheRoots(t *testing.T) {
	owner, next := testutil.NewCA(t, "owner"), testutil.NewCA(t, "owner, next")
	cert := owner.Client(t, "zone")
	var roots atomic.Pointer[x509.CertPool]
	roots.Store(owner.Pool())
	d := originPullDoor(t, &roots, whoAsked)
	c := d.originPullHTTP(t, originPullClient{ip: cloudflarePeers[0], serverName: originPullName, cert: &cert})
	if _, got := pull(t, c, proxiedHost); !slices.Equal(got, []string{"verified"}) {
		t.Fatalf("before: %q", got)
	}
	roots.Store(next.Pool())
	if body, got := pull(t, c, proxiedHost); !slices.Equal(got, []string{"unverified"}) || body != `172.64.1.1 cf=""` {
		t.Errorf("after the roots changed: %q, the endpoint saw %q", got, body)
	}
}

// TestOriginPullAsksOnlyForItsNames: a handshake asks for a client
// certificate only for a name whose domain names roots, naming them; and a
// session resumed keeps what was presented.
func TestOriginPullAsksOnlyForItsNames(t *testing.T) {
	owner := testutil.NewCA(t, "owner origin pull")
	cert := owner.Client(t, "zone")
	var roots atomic.Pointer[x509.CertPool]
	roots.Store(owner.Pool())
	d := originPullDoor(t, &roots, whoAsked)

	var asked, resumed atomic.Int32
	var cas atomic.Pointer[[][]byte]
	o := originPullClient{ip: cloudflarePeers[0], serverName: "other." + userDomain, cert: &cert, asked: &asked}
	if _, got := pull(t, d.originPullHTTP(t, o), "web."+userDomain); asked.Load() != 0 || got != nil {
		t.Errorf("a handshake for another name asked for a certificate %d times; the answer said %q", asked.Load(), got)
	}

	o = originPullClient{ip: cloudflarePeers[0], serverName: originPullName, cert: &cert, asked: &asked, askedCAs: &cas,
		cache: tls.NewLRUClientSessionCache(4), resumed: &resumed, buffered: true}
	for i := range 3 {
		// A client of its own each time, so each request is a handshake.
		if _, got := pull(t, d.originPullHTTP(t, o), proxiedHost); !slices.Equal(got, []string{"verified"}) {
			t.Errorf("handshake %d: %q", i, got)
		}
	}
	if asked.Load() == 0 {
		t.Fatal("no handshake asked for a certificate")
	}
	if p := cas.Load(); p == nil || len(*p) != 1 || !bytes.Equal((*p)[0], owner.Cert.RawSubject) {
		t.Errorf("the handshake named CAs %q; want the owner's alone", *p)
	}
	if resumed.Load() == 0 {
		t.Error("no session was resumed")
	}
}

// TestOriginPullIsTheHostsDomains: a certificate the roots of one domain
// issued counts for that domain's hostnames alone, on a connection that
// carries another's too.
func TestOriginPullIsTheHostsDomains(t *testing.T) {
	const otherHost = "shop.other.test"
	a, b := testutil.NewCA(t, "domain a"), testutil.NewCA(t, "domain b")
	cert := a.Client(t, "zone a")
	d := startPipeDoorWith(t, pipeOptions{
		limits: cloudflareLimits(), endpoints: whoAsked, tls: true,
		customHost: func(h string) bool { return h == proxiedHost || h == otherHost },
		behindCloudflare: func(h string) (*x509.CertPool, bool) {
			switch h {
			case proxiedHost:
				return a.Pool(), true
			case otherHost:
				return b.Pool(), true
			}
			return nil, false
		},
		originPullFor: func(name string) *x509.CertPool {
			if name == originPullName {
				return a.Pool()
			}
			return nil
		},
	})
	for _, h2 := range []bool{false, true} {
		c := d.originPullHTTP(t, originPullClient{ip: cloudflarePeers[0], serverName: originPullName, cert: &cert, h2: h2})
		for _, tt := range []struct {
			host, want, pulled string
		}{
			{proxiedHost, "198.51.100.7", "verified"},
			{otherHost, "172.64.1.1", "unverified"},
			{proxiedHost, "198.51.100.7", "verified"},
		} {
			body, got := pull(t, c, tt.host)
			if body != tt.want+` cf=""` || !slices.Equal(got, []string{tt.pulled}) {
				t.Errorf("h2 %v, %s: the endpoint saw %q, the answer said %q; want %s, %s", h2, tt.host, body, got, tt.want, tt.pulled)
			}
		}
	}
}

// TestOriginPullAsksASessionMadeBeforeTheRoots: a session made without a
// certificate, before the domain named roots or after, is never resumed
// for a name that asks for one, so the next handshake asks; one that
// presented a certificate is.
func TestOriginPullAsksASessionMadeBeforeTheRoots(t *testing.T) {
	owner := testutil.NewCA(t, "owner origin pull")
	cert := owner.Client(t, "zone")
	for _, h2 := range []bool{false, true} {
		var roots atomic.Pointer[x509.CertPool]
		d := originPullDoor(t, &roots, whoAsked)
		var asked, resumed atomic.Int32
		with := originPullClient{ip: cloudflarePeers[0], serverName: originPullName, cert: &cert, h2: h2,
			cache: tls.NewLRUClientSessionCache(4), asked: &asked, resumed: &resumed, buffered: true}
		if body, got := pull(t, d.originPullHTTP(t, with), proxiedHost); got != nil || body != `198.51.100.7 cf=""` {
			t.Fatalf("h2 %v, before the roots: %q, the endpoint saw %q", h2, got, body)
		}
		roots.Store(owner.Pool())
		for i := range 3 {
			if _, got := pull(t, d.originPullHTTP(t, with), proxiedHost); !slices.Equal(got, []string{"verified"}) {
				t.Errorf("h2 %v, handshake %d after the roots: %q", h2, i, got)
			}
		}
		if asked.Load() != 1 || resumed.Load() != 2 {
			t.Errorf("h2 %v: asked for a certificate %d times, resumed %d; want once, then resumed twice", h2, asked.Load(), resumed.Load())
		}

		var none atomic.Int32
		without := originPullClient{ip: cloudflarePeers[0], serverName: originPullName, h2: h2,
			cache: tls.NewLRUClientSessionCache(4), resumed: &none, buffered: true}
		for i := range 2 {
			if _, got := pull(t, d.originPullHTTP(t, without), proxiedHost); !slices.Equal(got, []string{"none"}) {
				t.Errorf("h2 %v, without a certificate, handshake %d: %q", h2, i, got)
			}
		}
		if none.Load() != 0 {
			t.Errorf("h2 %v: a session without a certificate was resumed %d times", h2, none.Load())
		}
	}
}
