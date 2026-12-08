package e2e

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"testing"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/apiserver/apiservertest"
	"github.com/YukinaMochizuki/hangar/internal/client"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// applyPool applies IPv4Pool name of cidrs, announced as announce, reaching
// nodes.
func (w *world) applyPool(name string, announce networkv1alpha1.Ipv4PoolAnnounce, mail bool, nodes []string, cidrs ...string) {
	w.t.Helper()
	if _, err := w.root.Apply(context.Background(), registry.IPv4Pool, &networkv1alpha1.IPv4Pool{
		Metadata: &metav1.ObjectMeta{Name: name},
		Spec: &networkv1alpha1.IPv4PoolSpec{
			DisplayName: name, Cidrs: cidrs, Announce: announce, Nodes: nodes, AllowMail: mail,
		},
	}); err != nil {
		w.t.Fatal(err)
	}
}

// waitPools waits until the host's routed pools are exactly want, in the
// form NormalRoutedPools puts them.
func (w *world) waitPools(what string, want ...driver.RoutedPool) {
	w.t.Helper()
	testutil.Eventually(w.t, what, func() (bool, string) {
		got, err := w.host.Network().RoutedPools(context.Background())
		return err == nil && slices.EqualFunc(got, want, func(a, b driver.RoutedPool) bool {
			return slices.Equal(a.Prefixes, b.Prefixes) && a.Announce == b.Announce && a.AllowMail == b.AllowMail
		}), fmt.Sprintf("%+v %v", got, err)
	})
}

// machineInterface is the host's eth0 of container ctr's machine.
func (w *world) machineInterface(ctr string) driver.Interface {
	w.t.Helper()
	uid := w.machine(ctr).GetMetadata().GetUid()
	ifs, err := w.host.Network().Interfaces(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	i := slices.IndexFunc(ifs, func(i driver.Interface) bool { return i.MachineUID == uid && i.Name == "eth0" })
	if i < 0 {
		w.t.Fatalf("no eth0 of %s on the host", ctr)
	}
	return ifs[i]
}

// TestRoutedPoolsReachTheHost: the pools naming this node, and a PROXY_ARP
// pool naming none, reach its host, and one naming only another node does
// not; a pool deleted goes from the host.
func TestRoutedPoolsReachTheHost(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	static := networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_STATIC_ROUTE
	proxy := networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_PROXY_ARP
	w.applyPool("office", static, true, []string{apiservertest.Node}, "203.0.113.0/24")
	w.applyPool("lan", proxy, false, nil, "198.19.0.0/24")
	w.applyPool("elsewhere", proxy, false, []string{"other-node"}, "198.18.0.0/24")
	office := driver.RoutedPool{Prefixes: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}, Announce: driver.StaticRoute, AllowMail: true}
	lan := driver.RoutedPool{Prefixes: []netip.Prefix{netip.MustParsePrefix("198.19.0.0/24")}, Announce: driver.ProxyARP}
	w.waitPools("this node's pools on the host", office, lan)
	w.waitSettled()
	if got, _ := w.host.Network().RoutedPools(context.Background()); slices.ContainsFunc(got, func(p driver.RoutedPool) bool {
		return slices.Contains(p.Prefixes, netip.MustParsePrefix("198.18.0.0/24"))
	}) {
		t.Errorf("a pool of another node reached the host: %+v", got)
	}

	if _, err := w.root.Delete(context.Background(), registry.IPv4Pool, client.Key{Name: "lan"}); err != nil {
		t.Fatal(err)
	}
	w.waitPools("the deleted pool gone", office)
}

// TestTheNodeReportsItsUplinkAddress: the node reports the address its
// host holds on its uplink, follows it when it changes, and reports none
// once the host has none.
func TestTheNodeReportsItsUplinkAddress(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	reported := func(want string) {
		t.Helper()
		testutil.Eventually(t, "the node reporting uplink address "+want, func() (bool, string) {
			n, ok := get[*computev1alpha1.Node](w, registry.Node, apiservertest.Node)
			return ok && n.GetStatus().GetUplinkIpv4() == want, fmt.Sprint(n.GetStatus().GetUplinkIpv4())
		})
	}
	reported("")
	w.host.SetUplinkIPv4(netip.MustParseAddr("10.20.0.5"))
	reported("10.20.0.5")
	w.host.SetUplinkIPv4(netip.MustParseAddr("10.20.0.6"))
	reported("10.20.0.6")
	w.host.SetUplinkIPv4(netip.Addr{})
	reported("")
}

// TestARoutedNetworkIsNotNATed: a container on a ROUTED network has the
// host route its address to its network, which the host makes routed, and
// what it sends leaves as that address; one on a NAT network is NATed.
func TestARoutedNetworkIsNotNATed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.applyPool("office", networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_STATIC_ROUTE, false, []string{apiservertest.Node}, "203.0.113.0/24")
	if _, err := w.root.Apply(context.Background(), registry.Network, &networkv1alpha1.Network{
		Metadata: &metav1.ObjectMeta{Project: project, Name: "corp"},
		Spec: &networkv1alpha1.NetworkSpec{
			Ipv4Cidr: "203.0.113.0/28", Routing: networkv1alpha1.NetworkRouting_NETWORK_ROUTING_ROUTED, Ipv4Pool: "office",
		},
	}); err != nil {
		t.Fatal(err)
	}
	w.apply(aliased("api", "corp"))
	w.apply(container("web", "nginx"))
	w.waitReason("api", "Running")
	w.waitReason("web", "Running")
	corp, def := w.networkUID("corp"), w.networkUID("default")
	if n := w.host.Snapshot().Networks; !n[corp].Routed || n[def].Routed {
		t.Errorf("routed on the host: corp %t, default %t; want corp alone", n[corp].Routed, n[def].Routed)
	}
	addr := w.ipv4Of("api")
	testutil.Eventually(t, "the routed address routed to its network", func() (bool, string) {
		r := w.host.Routing()
		return r.Routes[addr] == corp && len(r.Routes) == 1 && !r.SNAT[corp] && r.SNAT[def], fmt.Sprintf("%+v", r)
	})
	dst := netip.MustParseAddrPort("192.0.2.7:443")
	if seen, err := w.host.Connect(w.machineInterface("api"), 40000, dst); err != nil || seen != netip.AddrPortFrom(addr, 40000) {
		t.Errorf("the routed container is seen from %s (%v), want %s:40000", seen, err, addr)
	}
	if seen, err := w.host.Connect(w.machineInterface("web"), 40000, dst); err != nil || seen.Addr() == w.ipv4Of("web") {
		t.Errorf("the NAT container is seen from %s (%v), its own address", seen, err)
	}
}
