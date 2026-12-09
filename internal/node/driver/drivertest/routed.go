package drivertest

import (
	"maps"
	"net/netip"
	"slices"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// Routing is how a host routes its routed networks' IPv4, as Host.Routing
// reads it from the host.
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

// The suite's pools: one announced by static route, and one of two
// prefixes announced by proxy ARP that sends mail.
var (
	staticPool = driver.RoutedPool{Prefixes: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/27")}, Announce: driver.StaticRoute}
	proxyPool  = driver.RoutedPool{
		Prefixes: []netip.Prefix{netip.MustParsePrefix("203.0.113.128/28"), netip.MustParsePrefix("203.0.113.64/27")},
		Announce: driver.ProxyARP, AllowMail: true,
	}
)

// wantPools fails t unless the host reads back exactly want, in the form
// NormalRoutedPools puts them.
func wantPools(t *testing.T, h Host, what string, want ...driver.RoutedPool) {
	t.Helper()
	got, err := h.Network.RoutedPools(t.Context())
	must(t, err)
	if !slices.EqualFunc(got, want, func(a, b driver.RoutedPool) bool {
		return slices.Equal(a.Prefixes, b.Prefixes) && a.Announce == b.Announce && a.AllowMail == b.AllowMail
	}) {
		t.Errorf("%s: the host has pools %+v, want %+v", what, got, want)
	}
}

// routedPools: a set of pools is taken whole, read back as
// NormalRoutedPools puts it, ensured again unchanged, and replaced whole;
// a set the host cannot hold is refused whole, leaving the pools as they
// were; and pools stay in force while networks come and go.
func routedPools(t *testing.T, h Host) {
	ctx := t.Context()
	wantPools(t, h, "before any")
	must(t, h.Network.EnsureRoutedPools(ctx, []driver.RoutedPool{proxyPool, staticPool}))
	sortedProxy := driver.RoutedPool{Prefixes: []netip.Prefix{proxyPool.Prefixes[1], proxyPool.Prefixes[0]}, Announce: driver.ProxyARP, AllowMail: true}
	wantPools(t, h, "ensured", staticPool, sortedProxy)
	must(t, h.Network.EnsureRoutedPools(ctx, []driver.RoutedPool{staticPool, proxyPool}))
	wantPools(t, h, "ensured again", staticPool, sortedProxy)

	// Pools of one announce and mail are one to the host.
	more := driver.RoutedPool{Prefixes: []netip.Prefix{netip.MustParsePrefix("203.0.113.32/28")}, Announce: driver.StaticRoute}
	must(t, h.Network.EnsureRoutedPools(ctx, []driver.RoutedPool{staticPool, more}))
	wantPools(t, h, "two pools of a static route",
		driver.RoutedPool{Prefixes: []netip.Prefix{staticPool.Prefixes[0], more.Prefixes[0]}, Announce: driver.StaticRoute})

	pool := func(announce driver.Announce, prefixes ...string) driver.RoutedPool {
		p := driver.RoutedPool{Announce: announce}
		for _, s := range prefixes {
			p.Prefixes = append(p.Prefixes, netip.MustParsePrefix(s))
		}
		return p
	}
	for what, bad := range map[string][]driver.RoutedPool{
		"two overlapping prefixes of one pool": {pool(driver.ProxyARP, "203.0.113.64/27", "203.0.113.64/28")},
		"two pools overlapping":                {staticPool, pool(driver.ProxyARP, "203.0.113.0/24")},
		"an IPv6 prefix":                       {pool(driver.ProxyARP, "2001:db8::/64")},
		"a prefix not masked":                  {pool(driver.ProxyARP, "203.0.113.65/27")},
		"the transit range":                    {pool(driver.StaticRoute, "100.64.0.0/24")},
		"link-local":                           {pool(driver.StaticRoute, "169.254.0.0/24")},
		"multicast":                            {pool(driver.StaticRoute, "224.0.0.0/24")},
		"no prefix":                            {pool(driver.StaticRoute)},
		"no announce":                          {pool(0, "203.0.113.64/27")},
	} {
		// With a pool the host could hold, the set is still refused whole.
		if err := h.Network.EnsureRoutedPools(ctx, append([]driver.RoutedPool{pool(driver.ProxyARP, "192.0.2.0/28")}, bad...)); err == nil {
			t.Errorf("a set with %s was taken: %+v", what, bad)
		}
		wantPools(t, h, "after a set with "+what+" was refused",
			driver.RoutedPool{Prefixes: []netip.Prefix{staticPool.Prefixes[0], more.Prefixes[0]}, Announce: driver.StaticRoute})
	}

	// Replaced whole.
	must(t, h.Network.EnsureRoutedPools(ctx, []driver.RoutedPool{proxyPool}))
	wantPools(t, h, "replaced", sortedProxy)

	// A network made and deleted leaves them in force.
	n := driver.NetworkSpec{UID: "routed-a", CIDR: netip.MustParsePrefix("203.0.113.64/28"), Transit: netip.MustParsePrefix("100.64.0.0/31"), Routed: true}
	must(t, h.Network.EnsureNetwork(ctx, n))
	must(t, h.Network.DeleteNetwork(ctx, n.UID))
	wantPools(t, h, "after a network came and went", sortedProxy)

	must(t, h.Network.EnsureRoutedPools(ctx, nil))
	wantPools(t, h, "none")
}

// wantRouting fails t unless the host routes as want.
func wantRouting(t *testing.T, h Host, what string, want Routing) {
	t.Helper()
	got := h.Routing(t)
	if !maps.Equal(got.Routes, want.Routes) || !slices.Equal(got.ProxyARP, want.ProxyARP) ||
		!slices.Equal(got.Unreachable, want.Unreachable) || !maps.Equal(got.SNAT, want.SNAT) {
		t.Errorf("%s: the host routes %+v, want %+v", what, got, want)
	}
}

// routedNetworks: a routed network is read back as routed and its
// namespace NATs nothing; each of its interfaces' addresses is routed to
// it, following the interface to another network and gone with it; a NAT
// network's are not; the uplink answers ARP for those of pools announced by
// proxy ARP, and the prefixes of pools announced by static route are
// routed nowhere, as the pools in force have it.
func routedNetworks(t *testing.T, h Host) {
	ctx := t.Context()
	ra := driver.NetworkSpec{UID: "routed-a", CIDR: netip.MustParsePrefix("203.0.113.0/28"), Transit: netip.MustParsePrefix("100.64.0.0/31"), Routed: true}
	rb := driver.NetworkSpec{UID: "routed-b", CIDR: netip.MustParsePrefix("203.0.113.64/28"), Transit: netip.MustParsePrefix("100.64.0.2/31"), Routed: true}
	nat := driver.NetworkSpec{UID: "routed-nat", CIDR: netip.MustParsePrefix("10.0.0.0/24"), Transit: netip.MustParsePrefix("100.64.0.4/31")}
	must(t, h.Network.EnsureRoutedPools(ctx, []driver.RoutedPool{staticPool, proxyPool}))
	for _, n := range []driver.NetworkSpec{ra, rb, nat} {
		must(t, h.Network.EnsureNetwork(ctx, n))
	}
	nets, err := h.Network.Networks(ctx)
	must(t, err)
	slices.SortFunc(nets, func(a, b driver.NetworkSpec) int { return a.CIDR.Addr().Compare(b.CIDR.Addr()) })
	if !slices.Equal(nets, []driver.NetworkSpec{nat, ra, rb}) {
		t.Errorf("the host has networks %+v, want %+v", nets, []driver.NetworkSpec{nat, ra, rb})
	}
	snat := map[string]bool{ra.UID: false, rb.UID: false, nat.UID: true}
	unreachable := staticPool.Prefixes
	wantRouting(t, h, "no interface", Routing{Routes: map[netip.Addr]string{}, Unreachable: unreachable, SNAT: snat})

	at := func(machine string, n driver.NetworkSpec, host int, mac string) driver.Interface {
		i := eth0(machine)
		a := n.CIDR.Addr()
		for range host {
			a = a.Next()
		}
		i.NetworkUID, i.MAC, i.Address, i.Gateway = n.UID, mac, netip.PrefixFrom(a, n.CIDR.Bits()), n.CIDR.Addr().Next()
		return i
	}
	ensure := func(i driver.Interface) {
		t.Helper()
		_, err := h.Network.EnsureInterface(ctx, i)
		must(t, err)
	}
	a1, b1, n1 := at("routed-ma", ra, 2, "02:00:00:00:a0:02"), at("routed-mb", rb, 2, "02:00:00:00:b0:02"), at("routed-mn", nat, 2, "02:00:00:00:c0:02")
	ensure(a1)
	ensure(b1)
	ensure(n1)
	wantRouting(t, h, "an interface on each network", Routing{
		Routes:   map[netip.Addr]string{a1.Address.Addr(): ra.UID, b1.Address.Addr(): rb.UID},
		ProxyARP: []netip.Addr{b1.Address.Addr()}, Unreachable: unreachable, SNAT: snat,
	})

	// The interface moves to the other routed network, and its address
	// with it.
	moved := at(b1.MachineUID, ra, 3, b1.MAC)
	ensure(moved)
	wantRouting(t, h, "an interface moved", Routing{
		Routes:      map[netip.Addr]string{a1.Address.Addr(): ra.UID, moved.Address.Addr(): ra.UID},
		Unreachable: unreachable, SNAT: snat,
	})

	// The pools replaced whole: ra's addresses answered for by proxy ARP,
	// and nothing routed nowhere.
	swapped := driver.RoutedPool{Prefixes: staticPool.Prefixes, Announce: driver.ProxyARP}
	must(t, h.Network.EnsureRoutedPools(ctx, []driver.RoutedPool{swapped}))
	wantRouting(t, h, "the pools replaced", Routing{
		Routes:   map[netip.Addr]string{a1.Address.Addr(): ra.UID, moved.Address.Addr(): ra.UID},
		ProxyARP: []netip.Addr{a1.Address.Addr(), moved.Address.Addr()}, SNAT: snat,
	})

	// A released address is routed nowhere and answered for by none.
	must(t, h.Network.DeleteInterfaces(ctx, a1.MachineUID))
	wantRouting(t, h, "an interface deleted", Routing{
		Routes:   map[netip.Addr]string{moved.Address.Addr(): ra.UID},
		ProxyARP: []netip.Addr{moved.Address.Addr()}, SNAT: snat,
	})
	must(t, h.Network.DeleteInterfaces(ctx, moved.MachineUID))
	must(t, h.Network.DeleteInterfaces(ctx, n1.MachineUID))
	for _, n := range []driver.NetworkSpec{ra, rb, nat} {
		must(t, h.Network.DeleteNetwork(ctx, n.UID))
	}
	must(t, h.Network.EnsureRoutedPools(ctx, nil))
	wantRouting(t, h, "all gone", Routing{Routes: map[netip.Addr]string{}, SNAT: map[string]bool{}})
}
