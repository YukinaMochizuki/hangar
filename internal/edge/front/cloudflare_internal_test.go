package front

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// cloudflareAnswer is an answer of CloudflareIPsURL's listing v4 and v6.
func cloudflareAnswer(v4, v6 []string) string {
	q := func(ss []string) string {
		if len(ss) == 0 {
			return "[]"
		}
		return `["` + strings.Join(ss, `","`) + `"]`
	}
	return fmt.Sprintf(`{"result":{"ipv4_cidrs":%s,"ipv6_cidrs":%s,"etag":"x"},"success":true,"errors":[],"messages":[]}`, q(v4), q(v6))
}

func TestTheSeedIsAListCloudflareCouldAnswer(t *testing.T) {
	var v4, v6 []string
	for _, s := range cloudflareSeed {
		if strings.Contains(s, ":") {
			v6 = append(v6, s)
		} else {
			v4 = append(v4, s)
		}
	}
	if _, err := parseCloudflareIPs([]byte(cloudflareAnswer(v4, v6))); err != nil {
		t.Fatal(err)
	}
}

// TestAListThatCannotBeCloudflaresIsRefused: every address in the list gets
// Cloudflare's limits, so one that is wrong is not believed.
func TestAListThatCannotBeCloudflaresIsRefused(t *testing.T) {
	v4, v6 := []string{"104.16.0.0/13"}, []string{"2606:4700::/32"}
	if nets, err := parseCloudflareIPs([]byte(cloudflareAnswer(v4, v6))); err != nil || len(nets) != 2 {
		t.Fatalf("a good list: %v %v", nets, err)
	}
	many := make([]string, cloudflareMaxPrefixes)
	for i := range many {
		many[i] = fmt.Sprintf("104.%d.%d.0/24", 16+i/256, i%256)
	}
	for name, body := range map[string]string{
		"not JSON":            "<html>",
		"not a success":       strings.Replace(cloudflareAnswer(v4, v6), `"success":true`, `"success":false`, 1),
		"no IPv4":             cloudflareAnswer(nil, v6),
		"no IPv6":             cloudflareAnswer(v4, nil),
		"too many":            cloudflareAnswer(many, v6),
		"not a network":       cloudflareAnswer([]string{"104.16.0.0"}, v6),
		"not its first":       cloudflareAnswer([]string{"104.16.0.1/13"}, v6),
		"IPv6 among IPv4":     cloudflareAnswer([]string{"2606:4700::/32"}, v6),
		"IPv4 among IPv6":     cloudflareAnswer(v4, []string{"104.16.0.0/13"}),
		"IPv4 too wide":       cloudflareAnswer([]string{"0.0.0.0/0"}, v6),
		"IPv4 wider than /12": cloudflareAnswer([]string{"104.0.0.0/11"}, v6),
		"IPv6 wider than /24": cloudflareAnswer(v4, []string{"2606::/23"}),
		"private":             cloudflareAnswer([]string{"10.0.0.0/16"}, v6),
		"over private":        cloudflareAnswer([]string{"192.160.0.0/12"}, v6),
		"the host's machines": cloudflareAnswer([]string{"100.64.0.0/16"}, v6),
		"loopback":            cloudflareAnswer([]string{"127.0.0.0/16"}, v6),
		"multicast":           cloudflareAnswer([]string{"224.0.0.0/16"}, v6),
		"IPv6 unique local":   cloudflareAnswer(v4, []string{"fd00::/32"}),
		"IPv6 link local":     cloudflareAnswer(v4, []string{"fe80::/32"}),
		"IPv6 over special":   cloudflareAnswer(v4, []string{"2001::/24"}),
		"IPv6 documentation":  cloudflareAnswer(v4, []string{"2001:db8::/32"}),
	} {
		if nets, err := parseCloudflareIPs([]byte(body)); err == nil {
			t.Errorf("%s: taken as %v", name, nets)
		}
	}
}

// TestCloudflareRangesStartFromTheirCache: a usable cache, else the seed.
func TestCloudflareRangesStartFromTheirCache(t *testing.T) {
	dir := t.TempDir()
	seed := mustPrefixes(cloudflareSeed)
	cache := filepath.Join(dir, "cloudflare-ips.json")
	if got := NewCloudflareRanges(CloudflareConfig{Cache: cache}).Prefixes(); !slices.Equal(got, seed) {
		t.Errorf("no cache: %v; want the seed", got)
	}
	if err := os.WriteFile(cache, []byte(cloudflareAnswer([]string{"104.16.0.0/13"}, []string{"2606:4700::/32"})), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewCloudflareRanges(CloudflareConfig{Cache: cache})
	if got := r.Prefixes(); len(got) != 2 || !r.Contains(netip.MustParseAddr("104.16.1.1")) || r.Contains(netip.MustParseAddr("172.64.1.1")) {
		t.Errorf("from the cache: %v", got)
	}
	if err := os.WriteFile(cache, []byte(cloudflareAnswer([]string{"0.0.0.0/0"}, []string{"2606:4700::/32"})), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := NewCloudflareRanges(CloudflareConfig{Cache: cache}).Prefixes(); !slices.Equal(got, seed) {
		t.Errorf("a cache not usable: %v; want the seed", got)
	}
	var none *CloudflareRanges
	if none.Contains(netip.MustParseAddr("104.16.1.1")) || (&CloudflareRanges{}).Contains(netip.MustParseAddr("104.16.1.1")) {
		t.Error("no ranges hold an address")
	}
}

// TestCloudflareRangesKeepCurrent: Run takes a good list and keeps it in the
// cache, and keeps the list it has through an answer it cannot take or a
// read that fails, reading again soon after.
func TestCloudflareRangesKeepCurrent(t *testing.T) {
	var answer atomic.Value
	var reads atomic.Int32
	answer.Store(cloudflareAnswer([]string{"104.16.0.0/13"}, []string{"2606:4700::/32"}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		a := answer.Load().(string)
		if a == "" {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(a))
	}))
	defer srv.Close()
	cache := filepath.Join(t.TempDir(), "cloudflare-ips.json")
	r := NewCloudflareRanges(CloudflareConfig{URL: srv.URL, Cache: cache, Every: time.Hour, Retry: 10 * time.Millisecond, Log: slog.New(slog.DiscardHandler)})
	// run runs r until the returned stop.
	run := func() (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		return func() { cancel(); <-done }
	}
	stop := run()

	eventually := func(what string, ok func() bool) {
		t.Helper()
		testutil.EventuallyWithin(t, 5*time.Second, what, func() (bool, string) { return ok(), "not yet" })
	}
	eventually("the list read", func() bool { return len(r.Prefixes()) == 2 })
	eventually("the list cached", func() bool {
		b, err := os.ReadFile(cache)
		return err == nil && strings.Contains(string(b), "104.16.0.0/13")
	})

	// A read that fails, then an answer that cannot be Cloudflare's: each
	// read again after Retry, the list kept.
	stop()
	answer.Store("")
	stop = run()
	defer stop()
	n := reads.Load()
	eventually("reading again after a failure", func() bool { return reads.Load() >= n+2 })
	answer.Store(cloudflareAnswer([]string{"0.0.0.0/0"}, []string{"2606:4700::/32"}))
	n = reads.Load()
	eventually("reading again after a bad answer", func() bool { return reads.Load() >= n+2 })
	if got := r.Prefixes(); len(got) != 2 || !r.Contains(netip.MustParseAddr("104.16.1.1")) {
		t.Errorf("after failures: %v; want the last good list", got)
	}
	if b, _ := os.ReadFile(cache); !strings.Contains(string(b), "104.16.0.0/13") {
		t.Errorf("the cache after failures: %s", b)
	}
}

// TestCloudflareIsCappedTogether: each of Cloudflare's addresses is a client
// of its own with Cloudflare's limits, outside the network caps, and all of
// them together are capped, leaving the rest to everyone else.
func TestCloudflareIsCappedTogether(t *testing.T) {
	l := DefaultLimits
	l.Cloudflare = NewCloudflareRangesOf(netip.MustParsePrefix("172.64.0.0/13"), netip.MustParsePrefix("2606:4700::/32"))
	l.CloudflareConns, l.CloudflareConnsPerClient = 6, 4
	l.CloudflareConnRate, l.CloudflareConnBurst = 1000, 1000
	l.ConnsPerClient, l.ConnsPer24 = 2, 3
	l.ConnRate, l.ConnBurst = 1000, 1000

	if got := l.client(netip.MustParseAddr("2606:4700::1")).String(); got != "2606:4700::1/128" {
		t.Errorf("an IPv6 address of Cloudflare's is the client %s", got)
	}
	if l.bucket(netip.MustParseAddr("172.64.1.1")) != l.bucket(netip.MustParseAddr("2606:4700::1")) {
		t.Error("Cloudflare's addresses are weighed apart by fair eviction")
	}

	k := newCounts(l)
	// One address: four, past ConnsPerClient and ConnsPer24, then no more.
	admitted, _, whys := open(k, "172.64.1.1", "172.64.1.1", "172.64.1.1", "172.64.1.1", "172.64.1.1")
	if !slices.Equal(admitted, []bool{true, true, true, true, false}) || whys[4] != "too many connections from one of Cloudflare's addresses" {
		t.Errorf("one address of Cloudflare's: %v %q", admitted, whys[4])
	}
	// Another of its /24, and one of IPv6: two more, then all of Cloudflare
	// is full.
	admitted, _, whys = open(k, "172.64.1.2", "2606:4700::1", "172.64.1.3")
	if !slices.Equal(admitted, []bool{true, true, false}) || whys[2] != "too many connections from Cloudflare" {
		t.Errorf("all of Cloudflare: %v %q", admitted, whys[2])
	}
	// Everyone else still has their own.
	if admitted, _, _ := open(k, "192.0.2.1", "192.0.2.1"); !slices.Equal(admitted, []bool{true, true}) {
		t.Errorf("a client not Cloudflare's, with Cloudflare full: %v", admitted)
	}
	// Outside Cloudflare's ranges the limits are as they were.
	if admitted, _, _ := open(k, "172.72.0.1", "172.72.0.1", "172.72.0.1"); !slices.Equal(admitted, []bool{true, true, false}) {
		t.Errorf("an address next to Cloudflare's: %v", admitted)
	}
	// Past its own rate, one of Cloudflare's addresses is refused as
	// Cloudflare's.
	l.CloudflareConnRate, l.CloudflareConnBurst, l.CloudflareConnsPerClient = 0.001, 2, 100
	k = newCounts(l)
	if admitted, _, whys := open(k, "172.64.9.9", "172.64.9.9", "172.64.9.9"); !slices.Equal(admitted, []bool{true, true, false}) || whys[2] != "one of Cloudflare's addresses opens connections too fast" {
		t.Errorf("one of Cloudflare's addresses past its rate: %v %q", admitted, whys[2])
	}

	// The host's own sources are never Cloudflare's, whatever the list says.
	l.OwnPrefixes = []netip.Prefix{netip.MustParsePrefix("2606:4700:0:1::/64")}
	for _, a := range []string{"2606:4700:0:1::5", "100.64.0.1"} {
		if l.Cloudflare = NewCloudflareRangesOf(netip.MustParsePrefix("2606:4700::/32"), netip.MustParsePrefix("100.64.0.0/10")); l.cloudflare(netip.MustParseAddr(a)) {
			t.Errorf("the host's own %s taken as Cloudflare's", a)
		}
	}

	if err := l.Validate(); err != nil {
		t.Fatal(err)
	}
	l.CloudflareConnBurst = 0
	if l.Validate() == nil {
		t.Error("a Cloudflare limit of 0 accepted")
	}
}
