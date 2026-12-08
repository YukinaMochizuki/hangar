//go:build testbed

package network

import (
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/hostnet"
	"github.com/YukinaMochizuki/hangar/internal/secgroup"
)

// routedPort is where a routed guest serves, for the company router to
// reach.
const routedPort = 7070

// upstreamConnects says whether a new TCP connection from the upstream to
// addr gets its echo, within a few tries: a proxy ARP answer comes after a
// random delay of up to the uplink's proxy_delay.
func upstreamConnects(addr netip.Addr, port int) bool {
	script := fmt.Sprintf(`import socket
s=socket.create_connection((%q,%d),timeout=1.5); s.sendall(b"hi"); assert s.recv(2)==b"hi"`, addr, port)
	for range 3 {
		if exec.Command("ip", "netns", "exec", upstreamNS, "python3", "-c", script).Run() == nil {
			return true
		}
	}
	return false
}

// TestRoutedNetworksReachTheCompanyNetwork: the upstream stands in for a
// company router, which reaches a pool announced by static route by its
// route to the host, and one announced by proxy ARP, carved from the
// subnet it shares with the host, by asking for each address. In both, a
// guest on a routed network holds its pool address: it reaches the router
// as that address, and the router reaches it once its groups let the
// router in, and not before; the host answers ARP for a proxy ARP pool's
// live address alone; and a released address stops answering, its route
// and proxy entry gone.
func TestRoutedNetworksReachTheCompanyNetwork(t *testing.T) {
	t.Cleanup(func() {
		// The upstream counts the routed guests' addresses as foreign; the
		// tests after this one start from none.
		count(t, upstreamNS, "foreign")
	})
	static := driver.RoutedPool{Prefixes: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/27")}, Announce: driver.StaticRoute}
	proxied := driver.RoutedPool{Prefixes: []netip.Prefix{netip.MustParsePrefix("198.51.100.128/26")}, Announce: driver.ProxyARP}
	// The company router routes the static pool to the host.
	run(t, "ip", "-n", upstreamNS, "route", "add", static.Prefixes[0].String(), "via", hostAddr)
	t.Cleanup(func() {
		_ = exec.Command("ip", "-n", upstreamNS, "route", "del", static.Prefixes[0].String()).Run()
	})

	d := newDriver(t, hostnet.Config{Uplink: upstreamLink, PublicIPv4: netip.MustParseAddr(hostAddr)})
	if err := d.EnsureRoutedPools(t.Context(), []driver.RoutedPool{static, proxied}); err != nil {
		t.Fatal(err)
	}
	up, err := netlink.LinkByName(upstreamLink)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		net  driver.NetworkSpec
		pool driver.RoutedPool
	}{
		{"static route", driver.NetworkSpec{UID: "routed-s", CIDR: netip.MustParsePrefix("203.0.113.0/28"),
			Transit: netip.MustParsePrefix("100.64.0.0/31"), Routed: true}, static},
		{"proxy ARP", driver.NetworkSpec{UID: "routed-p", CIDR: netip.MustParsePrefix("198.51.100.128/28"),
			Transit: netip.MustParsePrefix("100.64.0.2/31"), Routed: true}, proxied},
	} {
		t.Run(c.name, func(t *testing.T) {
			nic := ensure(t, d, []driver.NetworkSpec{c.net}, nic("r1", c.net, 2))[0]
			addr := nic.Address.Addr()
			// Out as anything; in, nothing yet.
			if err := d.EnsureFirewall(t.Context(), c.net.UID, []driver.InterfacePolicy{
				{MachineUID: nic.MachineUID, Name: nic.Name, Policy: secgroup.Policy{EgressAll: true}},
			}); err != nil {
				t.Fatal(err)
			}
			g := newGuest(t, nic)
			echoServer(t, g, routedPort)
			run(t, "ip", "-n", upstreamNS, "neigh", "flush", "dev", "tbupx")

			if got, err := g.seenAs(); err != nil || got != addr.String() {
				t.Errorf("the guest reaches the router as %q (%v), want its own %s", got, err, addr)
			}
			if upstreamConnects(addr, routedPort) {
				t.Errorf("the router reaches %s:%d with no group letting it in", addr, routedPort)
			}
			if err := d.EnsureFirewall(t.Context(), c.net.UID, []driver.InterfacePolicy{{
				MachineUID: nic.MachineUID, Name: nic.Name, Policy: secgroup.Policy{EgressAll: true, Ingress: []secgroup.Rule{{
					Protocol: secgroup.TCP, Ports: []secgroup.PortRange{{From: routedPort, To: routedPort}},
					Peers: []netip.Prefix{netip.MustParsePrefix(upstreamAddr + "/32")},
				}}},
			}}); err != nil {
				t.Fatal(err)
			}
			if !upstreamConnects(addr, routedPort) {
				t.Errorf("the router does not reach %s:%d once a group lets it in", addr, routedPort)
			}
			r := routing(t, d)
			if r.Routes[addr] != c.net.UID {
				t.Errorf("%s is routed to %q, want %s", addr, r.Routes[addr], c.net.UID)
			}
			if c.pool.Announce == driver.ProxyARP {
				// The router learnt the address at the host's MAC, from the
				// host's proxy answer.
				out := run(t, "ip", "-n", upstreamNS, "neigh", "show", addr.String(), "dev", "tbupx")
				if !strings.Contains(out, up.Attrs().HardwareAddr.String()) {
					t.Errorf("the router holds %s as %q, want the host's MAC %s", addr, out, up.Attrs().HardwareAddr)
				}
				if !slices.Contains(r.ProxyARP, addr) {
					t.Errorf("no proxy entry for %s: %v", addr, r.ProxyARP)
				}
			} else if !slices.Contains(r.Unreachable, static.Prefixes[0]) {
				t.Errorf("no unreachable route of %s: %v", static.Prefixes[0], r.Unreachable)
			}

			// Released, the address answers no more.
			g.unplug()
			if err := d.DeleteInterfaces(t.Context(), nic.MachineUID); err != nil {
				t.Fatal(err)
			}
			r = routing(t, d)
			if _, ok := r.Routes[addr]; ok || slices.Contains(r.ProxyARP, addr) {
				t.Errorf("%s still routed (%v) or answered for (%v)", addr, r.Routes, r.ProxyARP)
			}
			run(t, "ip", "-n", upstreamNS, "neigh", "flush", "dev", "tbupx")
			time.Sleep(time.Second)
			if upstreamConnects(addr, routedPort) {
				t.Errorf("the router still reaches %s once released", addr)
			}
			if err := d.DeleteNetwork(t.Context(), c.net.UID); err != nil {
				t.Fatal(err)
			}
		})
	}
	if err := d.EnsureRoutedPools(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if r := routing(t, d); len(r.Unreachable) != 0 || len(r.ProxyARP) != 0 {
		t.Errorf("with no pools the host still has unreachable routes %v and proxy entries %v", r.Unreachable, r.ProxyARP)
	}
}

// routedNet is a routed network of the static pool of the tests below.
var routedNet = driver.NetworkSpec{UID: "routed-r", CIDR: netip.MustParsePrefix("203.0.113.0/28"),
	Transit: netip.MustParsePrefix("100.64.0.6/31"), Routed: true}

// routedDriver is a driver with routedNet's pool routed to the host by the
// upstream.
func routedDriver(t *testing.T) *hostnet.Driver {
	t.Helper()
	pool := netip.MustParsePrefix("203.0.113.0/27")
	run(t, "ip", "-n", upstreamNS, "route", "add", pool.String(), "via", hostAddr)
	t.Cleanup(func() { _ = exec.Command("ip", "-n", upstreamNS, "route", "del", pool.String()).Run() })
	d := newDriver(t, hostnet.Config{Uplink: upstreamLink, PublicIPv4: netip.MustParseAddr(hostAddr)})
	if err := d.EnsureRoutedPools(t.Context(), []driver.RoutedPool{{Prefixes: []netip.Prefix{pool}, Announce: driver.StaticRoute}}); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestARoutedNetworksEndpointIsSeenFromItsTransit: a guest of a routed
// network reaches another network's guest through an endpoint, over TCP and
// UDP, seen from its network's transit address as from a NAT network's, and
// its open flows outlive the same endpoints ensured again.
func TestARoutedNetworksEndpointIsSeenFromItsTransit(t *testing.T) {
	d := routedDriver(t)
	made := ensure(t, d, []driver.NetworkSpec{netA, routedNet}, nic("a1", netA, 2), nic("r1", routedNet, 2))
	a1, r1 := newGuest(t, made[0]), newGuest(t, made[1])
	whoServer(t, a1, "a1", "tcp/22", "udp/53")
	es := []driver.Endpoint{endpointTo(routedNet, driver.TCP, "203.0.113.7", a1, 22, 1024), endpointTo(routedNet, driver.UDP, "203.0.113.7", a1, 53, 1025)}
	ensureEndpoints(t, d, es...)
	t.Cleanup(func() {
		// What NATs the connection on its way: every table of the host and
		// of both namespaces.
		if t.Failed() {
			t.Logf("root:\n%s", run(t, "nft", "list", "ruleset"))
			for _, n := range []driver.NetworkSpec{routedNet, netA} {
				t.Logf("%s:\n%s", n.UID, run(t, "ip", "netns", "exec", hostnet.NamespaceOf(n.UID), "nft", "list", "ruleset"))
			}
		}
	})
	ep := netip.MustParseAddr("203.0.113.7")
	for _, proto := range []string{"tcp", "udp"} {
		port := map[string]uint16{"tcp": 22, "udp": 53}[proto]
		label, seen, ok := fromGuest(r1, proto, ep, port)
		if !ok || label != "a1" || seen.Addr() != nsTransit(routedNet) {
			t.Errorf("%s %s:%d from r1: answered %t by %q seeing %s, want a1 seeing %s", proto, ep, port, ok, label, seen, nsTransit(routedNet))
		}
	}
	tcp, udp := holdGuestClient(t, r1, "tcp", ep, 22), holdGuestClient(t, r1, "udp", ep, 53)
	for _, c := range []*heldClient{tcp, udp} {
		if got := c.ask(); got != "a1" {
			t.Fatalf("%s answered by %q, want a1", c.what, got)
		}
	}
	ensureEndpoints(t, d, es...)
	for _, c := range []*heldClient{tcp, udp} {
		if got := c.ask(); got != "a1" {
			t.Errorf("%s answered by %q after the same endpoints were ensured again, want a1", c.what, got)
		}
	}
}

// TestNoRoutedSourceComesInByTheUplink: a datagram from the company network
// forging a live routed address does not reach another routed guest whose
// groups let that address in, where the router's own does.
func TestNoRoutedSourceComesInByTheUplink(t *testing.T) {
	d := routedDriver(t)
	made := ensure(t, d, []driver.NetworkSpec{routedNet}, nic("r1", routedNet, 2), nic("r2", routedNet, 3))
	r1 := newGuest(t, made[0])
	forged := made[1].Address.Addr().String()
	peer := func(a string) netip.Prefix { return netip.PrefixFrom(netip.MustParseAddr(a), 32) }
	if err := d.EnsureFirewall(t.Context(), routedNet.UID, []driver.InterfacePolicy{{MachineUID: "r1", Name: "eth0", Policy: secgroup.Policy{
		Ingress: []secgroup.Rule{{Protocol: secgroup.UDP, Ports: []secgroup.PortRange{{From: 5353, To: 5353}},
			Peers: []netip.Prefix{peer(forged), peer(upstreamAddr)}}},
		EgressAll: true,
	}}}); err != nil {
		t.Fatal(err)
	}
	stop := udpSources(t, r1, 5353)
	run(t, "ip", "-n", upstreamNS, "addr", "add", forged+"/32", "dev", "tbupx")
	t.Cleanup(func() { _ = exec.Command("ip", "-n", upstreamNS, "addr", "del", forged+"/32", "dev", "tbupx").Run() })
	to := made[0].Address.Addr().String()
	sendUDPFrom(t, forged, to, 5353)
	sendUDPFrom(t, upstreamAddr, to, 5353)
	got := stop()
	if slices.Contains(got, forged) || !slices.Contains(got, upstreamAddr) {
		t.Errorf("r1 took datagrams from %v: want %s's, the control, and none from the forged %s", got, upstreamAddr, forged)
	}
}

// TestARoutedAddressIsNoGatewayOfTheHosts: an interface of a routed network
// at the address of a gateway the host routes through by its uplink is
// refused, as one at the host's own address is.
func TestARoutedAddressIsNoGatewayOfTheHosts(t *testing.T) {
	d := newDriver(t, hostnet.Config{Uplink: upstreamLink, PublicIPv4: netip.MustParseAddr(hostAddr)})
	n := driver.NetworkSpec{UID: "routed-g", CIDR: netip.MustParsePrefix("198.51.100.128/28"),
		Transit: netip.MustParsePrefix("100.64.0.8/31"), Routed: true}
	gw := nic("g1", n, 12)
	run(t, "ip", "route", "add", "192.0.2.0/24", "via", gw.Address.Addr().String(), "dev", upstreamLink)
	t.Cleanup(func() { _ = exec.Command("ip", "route", "del", "192.0.2.0/24").Run() })
	if err := d.EnsureNetwork(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EnsureInterface(t.Context(), gw); err == nil || !strings.Contains(err.Error(), "gateway") {
		t.Errorf("an interface at the gateway %s: %v, want it refused", gw.Address.Addr(), err)
	}
	if _, err := d.EnsureInterface(t.Context(), nic("g2", n, 2)); err != nil {
		t.Errorf("an interface at no gateway: %v", err)
	}
}
