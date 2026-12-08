package hostnet

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

var _ driver.Uplink = (*Driver)(nil)

func (d *Driver) UplinkIPv4(context.Context) (netip.Addr, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	up, err := d.root.LinkByName(d.cfg.Uplink)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("uplink %s: %w", d.cfg.Uplink, err)
	}
	addrs, err := dumped(func() ([]netlink.Addr, error) { return d.root.AddrList(up, unix.AF_INET) })
	if err != nil {
		return netip.Addr{}, err
	}
	return uplinkIPv4(addrs, d.cfg.PublicIPv4, d.cfg.SharedIPv4), nil
}

// uplinkIPv4 picks the host's own address of the uplink's addrs: public
// when the uplink holds it, else the first global one; never shared, which
// deploy/host adds with a preferred lifetime of 0 so the host never sends
// from it, nor any other address no longer preferred.
func uplinkIPv4(addrs []netlink.Addr, public, shared netip.Addr) netip.Addr {
	var first netip.Addr
	for _, x := range addrs {
		a, ok := netip.AddrFromSlice(x.IP)
		if !ok {
			continue
		}
		a = a.Unmap()
		if !a.Is4() || !a.IsGlobalUnicast() || a == shared || x.PreferedLft == 0 {
			continue
		}
		if a == public {
			return a
		}
		if !first.IsValid() {
			first = a
		}
	}
	return first
}
