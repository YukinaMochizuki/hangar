package hostnet

import (
	"net"
	"net/netip"
	"testing"

	"github.com/vishvananda/netlink"
)

// TestTheUplinksOwnIPv4: the public address when the uplink holds it, else
// its first global address, never the shared one, one no longer preferred,
// a link-local one or none at all.
func TestTheUplinksOwnIPv4(t *testing.T) {
	forever := 0xffffffff
	addr := func(s string, preferred int) netlink.Addr {
		return netlink.Addr{IPNet: &net.IPNet{IP: net.ParseIP(s), Mask: net.CIDRMask(24, 32)}, PreferedLft: preferred}
	}
	public, shared := netip.MustParseAddr("10.20.0.5"), netip.MustParseAddr("10.20.0.9")
	for _, c := range []struct {
		what  string
		addrs []netlink.Addr
		want  string
	}{
		{"the public address, held", []netlink.Addr{addr("10.20.0.4", forever), addr("10.20.0.5", forever)}, "10.20.0.5"},
		{"the first, public not held", []netlink.Addr{addr("169.254.0.1", forever), addr("10.20.0.4", forever), addr("10.20.0.6", forever)}, "10.20.0.4"},
		{"never the shared one", []netlink.Addr{addr("10.20.0.9", forever), addr("10.20.0.6", 3600)}, "10.20.0.6"},
		{"none preferred", []netlink.Addr{addr("10.20.0.5", 0), addr("10.20.0.6", 0)}, ""},
		{"none", nil, ""},
	} {
		got := uplinkIPv4(c.addrs, public, shared)
		if want := c.want; (want == "" && got.IsValid()) || (want != "" && got != netip.MustParseAddr(want)) {
			t.Errorf("%s: %s, want %q", c.what, got, want)
		}
	}
}
