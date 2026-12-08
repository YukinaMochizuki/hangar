package fake

import (
	"context"
	"net/netip"
	"slices"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

func (d network) EnsureRoutedPools(_ context.Context, pools []driver.RoutedPool) error {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	if d.h.netErr != nil {
		return d.h.netErr
	}
	if err := driver.CheckRoutedPools(pools); err != nil {
		return err
	}
	d.h.routedPools = driver.NormalRoutedPools(pools)
	return nil
}

func (d network) RoutedPools(context.Context) ([]driver.RoutedPool, error) {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	if d.h.netErr != nil {
		return nil, d.h.netErr
	}
	return slices.Clone(d.h.routedPools), nil
}

// Routing is how a host routes its routed networks' IPv4, as a real one's
// routes, proxy entries and namespace tables have it.
type Routing struct {
	// Routes are the addresses routed into a network, by network uid.
	Routes map[netip.Addr]string
	// ProxyARP are the addresses the uplink answers ARP for, in order.
	ProxyARP []netip.Addr
	// Unreachable are the prefixes routed nowhere, in order.
	Unreachable []netip.Prefix
	// SNAT says, of each network on the host, whether its namespace NATs
	// what leaves it.
	SNAT map[string]bool
}

// Routing reads how the host routes its routed networks' IPv4: each
// routed interface's address, held by no other routed interface, to its
// network; those of pools announced by proxy ARP answered for; and the
// prefixes of pools announced by static route routed nowhere.
func (h *Host) Routing() Routing {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := Routing{Routes: map[netip.Addr]string{}, SNAT: map[string]bool{}}
	for uid, n := range h.networks {
		r.SNAT[uid] = !n.Routed
	}
	holders := map[netip.Addr][]string{}
	for _, ifs := range h.interfaces {
		for _, i := range ifs {
			if h.networks[i.NetworkUID].Routed {
				holders[i.Address.Addr()] = append(holders[i.Address.Addr()], i.NetworkUID)
			}
		}
	}
	for a, nets := range holders {
		if len(nets) == 1 {
			r.Routes[a] = nets[0]
		}
	}
	for _, p := range h.routedPools {
		if p.Announce == driver.StaticRoute {
			r.Unreachable = append(r.Unreachable, p.Prefixes...)
			continue
		}
		for a := range r.Routes {
			if slices.ContainsFunc(p.Prefixes, func(x netip.Prefix) bool { return x.Contains(a) }) {
				r.ProxyARP = append(r.ProxyARP, a)
			}
		}
	}
	slices.SortFunc(r.ProxyARP, netip.Addr.Compare)
	slices.SortFunc(r.Unreachable, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	return r
}
