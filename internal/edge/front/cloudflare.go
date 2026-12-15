package front

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"
)

// CloudflareIPsURL is where Cloudflare publishes the addresses its proxy
// connects to origins from.
const CloudflareIPsURL = "https://api.cloudflare.com/client/v4/ips"

// cloudflareSeed is Cloudflare's list as of 2026-12-15, what the edge starts
// from until it has read one itself.
var cloudflareSeed = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
	"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

// Bounds on a list of Cloudflare's addresses, past which it is taken as
// wrong rather than believed: every address in it gets the higher limits.
// Cloudflare's widest networks are an IPv4 /13 and an IPv6 /29.
const (
	cloudflareMaxPrefixes = 256
	cloudflareMinBits4    = 12
	cloudflareMinBits6    = 24
)

// notPublic are the networks no list of Cloudflare's may reach into: what
// is not a public unicast source, the host's machines' transit range
// included.
var notPublic = mustPrefixes([]string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3",
	"::/8", "64:ff9b::/96", "100::/64", "2001::/23", "2001:db8::/32", "fc00::/7",
	"fe80::/10", "ff00::/8",
})

// CloudflareConfig configures a CloudflareRanges.
type CloudflareConfig struct {
	// URL is where the list is read, as CloudflareIPsURL answers it; empty,
	// it is never read and the list stays as it starts.
	URL string
	// Cache is the file the last list read is kept in, across restarts;
	// empty, none is kept.
	Cache string
	// Every is how often the list is read again; Retry, how soon after a
	// read that failed.
	Every, Retry time.Duration
	Client       *http.Client
	Log          *slog.Logger
}

// CloudflareRanges are the networks Cloudflare's proxy connects from, kept
// current by Run (docs/decisions/front-door.md). The zero value holds no
// network.
type CloudflareRanges struct {
	cfg  CloudflareConfig
	nets atomic.Pointer[[]netip.Prefix]
}

// NewCloudflareRanges returns the ranges cfg's cache holds, or the seed when
// it holds none that passes the checks.
func NewCloudflareRanges(cfg CloudflareConfig) *CloudflareRanges {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Every <= 0 {
		cfg.Every = 24 * time.Hour
	}
	if cfg.Retry <= 0 {
		cfg.Retry = time.Hour
	}
	r := &CloudflareRanges{cfg: cfg}
	nets := mustPrefixes(cloudflareSeed)
	if cfg.Cache != "" {
		b, err := os.ReadFile(cfg.Cache)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			cfg.Log.Warn("reading the cached list of Cloudflare's addresses failed; starting from the built-in one", "file", cfg.Cache, "error", err)
		default:
			if cached, err := parseCloudflareIPs(b); err != nil {
				cfg.Log.Warn("the cached list of Cloudflare's addresses is not usable; starting from the built-in one", "file", cfg.Cache, "error", err)
			} else {
				nets = cached
			}
		}
	}
	r.nets.Store(&nets)
	return r
}

// NewCloudflareRangesOf returns ranges that are nets and never change, for
// tests.
func NewCloudflareRangesOf(nets ...netip.Prefix) *CloudflareRanges {
	r := &CloudflareRanges{}
	r.nets.Store(&nets)
	return r
}

func mustPrefixes(ss []string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// Contains reports whether addr is one of Cloudflare's; false for a nil r.
func (r *CloudflareRanges) Contains(addr netip.Addr) bool {
	if r == nil {
		return false
	}
	nets := r.nets.Load()
	if nets == nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range *nets {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// Prefixes are the networks now.
func (r *CloudflareRanges) Prefixes() []netip.Prefix {
	if nets := r.nets.Load(); nets != nil {
		return slices.Clone(*nets)
	}
	return nil
}

// Run reads the list now and every cfg.Every until ctx is done, sooner
// again after a read that failed. A list that fails the checks is not
// taken; the one before it stays.
func (r *CloudflareRanges) Run(ctx context.Context) {
	if r.cfg.URL == "" {
		return
	}
	for {
		wait := r.cfg.Every
		if err := r.refresh(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			r.cfg.Log.Warn("reading Cloudflare's addresses failed; keeping the list the edge has", "url", r.cfg.URL, "error", err, "retry_in", r.cfg.Retry)
			wait = r.cfg.Retry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (r *CloudflareRanges) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.cfg.URL, nil)
	if err != nil {
		return err
	}
	resp, err := r.cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	nets, err := parseCloudflareIPs(b)
	if err != nil {
		return err
	}
	if old := r.nets.Load(); old == nil || !slices.Equal(*old, nets) {
		r.cfg.Log.Info("Cloudflare's addresses changed", "networks", len(nets))
	}
	r.nets.Store(&nets)
	if r.cfg.Cache != "" {
		if err := writeFileAtomic(r.cfg.Cache, b); err != nil {
			r.cfg.Log.Warn("keeping the list of Cloudflare's addresses failed; the edge starts from an older one next time", "file", r.cfg.Cache, "error", err)
		}
	}
	return nil
}

// cloudflareIPs is CloudflareIPsURL's answer, as much of it as is read.
type cloudflareIPs struct {
	Success bool `json:"success"`
	Result  struct {
		IPv4 []string `json:"ipv4_cidrs"`
		IPv6 []string `json:"ipv6_cidrs"`
	} `json:"result"`
}

// parseCloudflareIPs reads a list as CloudflareIPsURL answers it, and
// refuses one that cannot be Cloudflare's: empty, or missing a family,
// too long, with a network not in canonical form, too wide, or in an
// address space that never reaches the host from Cloudflare.
func parseCloudflareIPs(b []byte) ([]netip.Prefix, error) {
	var a cloudflareIPs
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, err
	}
	if !a.Success {
		return nil, errors.New("the answer says it did not succeed")
	}
	if len(a.Result.IPv4) == 0 || len(a.Result.IPv6) == 0 {
		return nil, errors.New("the answer lacks IPv4 or IPv6 networks")
	}
	if n := len(a.Result.IPv4) + len(a.Result.IPv6); n > cloudflareMaxPrefixes {
		return nil, fmt.Errorf("the answer has %d networks, more than %d", n, cloudflareMaxPrefixes)
	}
	var nets []netip.Prefix
	for _, fam := range []struct {
		list    []string
		is4     bool
		minBits int
	}{{a.Result.IPv4, true, cloudflareMinBits4}, {a.Result.IPv6, false, cloudflareMinBits6}} {
		for _, s := range fam.list {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, err
			}
			addr := p.Addr()
			switch {
			case p != p.Masked():
				return nil, fmt.Errorf("%s is not a network's first address", s)
			case addr.Is4() != fam.is4 || addr.Is4In6():
				return nil, fmt.Errorf("%s is listed in the other family", s)
			case p.Bits() < fam.minBits:
				return nil, fmt.Errorf("%s is wider than /%d", s, fam.minBits)
			case slices.ContainsFunc(notPublic, p.Overlaps):
				return nil, fmt.Errorf("%s reaches into addresses that are not public unicast", s)
			}
			nets = append(nets, p)
		}
	}
	return nets, nil
}

// writeFileAtomic replaces path with b, never leaving a part of it.
func writeFileAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
