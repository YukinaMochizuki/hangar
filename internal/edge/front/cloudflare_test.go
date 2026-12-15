package front_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/edge/front"
)

// Cloudflare's addresses in these tests: two of one /24, as a Cloudflare
// data centre's are, and the networks they are in.
var (
	cloudflarePeers = []net.IP{net.IPv4(172, 64, 1, 1), net.IPv4(172, 64, 1, 2)}
	cloudflareNets  = []netip.Prefix{netip.MustParsePrefix("172.64.0.0/13"), netip.MustParsePrefix("2606:4700::/32")}
)

// Hostnames the endpoints serve under custom domains: one behind
// Cloudflare, one not.
const (
	proxiedHost = "app." + tenantDomain
	directHost  = "www." + tenantDomain
)

// cloudflareDoor runs a pipeDoor with TLS and limits l, whose endpoints are
// endpoints, serving proxiedHost and directHost, proxiedHost behind
// Cloudflare.
func cloudflareDoor(t *testing.T, l front.Limits, endpoints http.Handler) *pipeDoor {
	t.Helper()
	return startPipeDoorWith(t, pipeOptions{
		limits: l, endpoints: endpoints, tls: true,
		customHost: func(h string) bool { return h == proxiedHost || h == directHost },
		// The endpoint domain's names too, which the door alone keeps out.
		behindCloudflare: func(h string) (*x509.CertPool, bool) {
			return nil, h == proxiedHost || strings.HasSuffix(h, "."+userDomain)
		},
	})
}

// cloudflareLimits are the default limits, with cloudflareNets as
// Cloudflare's.
func cloudflareLimits() front.Limits {
	l := front.DefaultLimits
	l.Cloudflare = front.NewCloudflareRangesOf(cloudflareNets...)
	return l
}

// clientFrom is an HTTP/1.1 client of d whose connections come from ip, as
// a proxy's to an origin do, each for the name the request's Host has under
// the endpoint domain's certificate.
func (d *pipeDoor) clientFrom(t *testing.T, ip net.IP) *http.Client {
	t.Helper()
	tr := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return d.https.dialFrom(ip) },
		// The door's certificate is for *.user.test; Host names the site.
		TLSClientConfig: d.tlsConfig("cert." + userDomain),
		TLSNextProto:    map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

// get sends a GET for host with headers h, and returns its status and body.
func get(c *http.Client, host string, h http.Header) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, "https://door.invalid/", nil)
	if err != nil {
		return 0, "", err
	}
	req.Host = host
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// whoAsked is an endpoint that answers with the address the request came
// from and the CF-Connecting-IP it still carries.
var whoAsked = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = fmt.Fprintf(w, "%s cf=%q", ap.Addr(), r.Header.Get("Cf-Connecting-Ip"))
})

// TestCloudflareVisitor: the visitor CF-Connecting-IP names is a request's
// client only for a hostname behind Cloudflare, from Cloudflare's address,
// naming one address; every other request is from its connection's peer,
// and none carries the header on.
func TestCloudflareVisitor(t *testing.T) {
	d := cloudflareDoor(t, cloudflareLimits(), whoAsked)
	cf, direct := d.clientFrom(t, cloudflarePeers[0]), d.clientFrom(t, client)
	one := func(v ...string) http.Header { return http.Header{"Cf-Connecting-Ip": v} }
	for _, tt := range []struct {
		name string
		c    *http.Client
		host string
		h    http.Header
		want string
	}{
		{"behind Cloudflare, from Cloudflare", cf, proxiedHost, one("198.51.100.7"), "198.51.100.7"},
		{"an IPv6 visitor", cf, proxiedHost, one("2001:db8::7"), "2001:db8::7"},
		{"an IPv4-mapped visitor", cf, proxiedHost, one("::ffff:198.51.100.7"), "198.51.100.7"},
		{"behind Cloudflare, not from it", direct, proxiedHost, one("198.51.100.7"), "192.0.2.1"},
		{"not behind Cloudflare", cf, directHost, one("198.51.100.7"), "172.64.1.1"},
		{"the endpoint domain", cf, "web." + userDomain, one("198.51.100.7"), "172.64.1.1"},
		{"no visitor named", cf, proxiedHost, nil, "172.64.1.1"},
		{"not an address", cf, proxiedHost, one("visitor"), "172.64.1.1"},
		{"a list", cf, proxiedHost, one("198.51.100.7, 198.51.100.8"), "172.64.1.1"},
		{"two headers", cf, proxiedHost, one("198.51.100.7", "198.51.100.8"), "172.64.1.1"},
		{"a zone", cf, proxiedHost, one("fe80::1%eth0"), "172.64.1.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, body, err := get(tt.c, tt.host, tt.h)
			if err != nil {
				t.Fatal(err)
			}
			if want := tt.want + ` cf=""`; code != http.StatusOK || body != want {
				t.Errorf("got %d %q; want 200 %q", code, body, want)
			}
		})
	}
}

// TestCloudflareCarriesManyVisitors is what a domain behind Cloudflare
// meets under load: 252 requests at once, each from a visitor of its own,
// through two of Cloudflare's addresses, each request on a connection of
// its own as Cloudflare's to an origin are. Behind Cloudflare, every one is
// answered; else the visitors share the two addresses' limits and some are
// refused, and more without Cloudflare's addresses known.
func TestCloudflareCarriesManyVisitors(t *testing.T) {
	const n = 252
	for _, tt := range []struct {
		name  string
		known bool
		host  string
		// wantFailed is how requests fail: none, or each way in it, at
		// least once.
		wantFailed []string
	}{
		{"behind Cloudflare", true, proxiedHost, nil},
		// Connections are Cloudflare's to have; the requests are limited
		// per Cloudflare address.
		{"not behind Cloudflare", true, directHost, []string{"429"}},
		{"Cloudflare's addresses unknown", false, proxiedHost, []string{"connection failed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := front.DefaultLimits
			if tt.known {
				l = cloudflareLimits()
			}
			// Each request is held until all have come in, or for long
			// enough that every one admitted is in flight together.
			var arrived atomic.Int32
			all := make(chan struct{})
			endpoint := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if arrived.Add(1) == n {
					close(all)
				}
				select {
				case <-all:
				case <-time.After(3 * time.Second):
				}
				_, _ = io.WriteString(w, "ok")
			})
			d := cloudflareDoor(t, l, endpoint)
			clients := []*http.Client{d.clientFrom(t, cloudflarePeers[0]), d.clientFrom(t, cloudflarePeers[1])}
			var (
				wg     sync.WaitGroup
				mu     sync.Mutex
				failed = map[string]int{}
			)
			for i := range n {
				wg.Go(func() {
					visitor := fmt.Sprintf("198.51.%d.%d", 100+i/200, i%200+1)
					code, _, err := get(clients[i%2], tt.host, http.Header{"Cf-Connecting-Ip": {visitor}})
					if err == nil && code == http.StatusOK {
						return
					}
					why := fmt.Sprint(code)
					if err != nil {
						why = "connection failed"
					}
					mu.Lock()
					failed[why]++
					mu.Unlock()
				})
			}
			wg.Wait()
			t.Logf("%d requests, failed: %v", n, failed)
			if got := slices.Sorted(maps.Keys(failed)); !slices.Equal(got, tt.wantFailed) {
				t.Errorf("failed %v; want failures of %v", failed, tt.wantFailed)
			}
		})
	}
}
