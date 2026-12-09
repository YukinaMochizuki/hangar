package node

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/client"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// routedPoolsKey is the routed pool controller's one key: the host's pools
// are ensured as one set.
var routedPoolsKey = controller.Key{Name: "routed-pools"}

// routedPoolController keeps the host's routed pools those of the
// IPv4Pools reaching this node, on changes to them and when the network
// driver notices the host changed.
func (a *Agent) routedPoolController() *controller.Controller {
	all := func(context.Context, store.Object) []controller.Key { return []controller.Key{routedPoolsKey} }
	return &controller.Controller{
		Name:       "routed pools",
		Source:     controller.APISource{Client: a.api},
		Reconciler: controller.ReconcilerFunc(a.reconcileRoutedPools),
		Watches:    []controller.Watch{{Kind: registry.IPv4Pool.Kind, Map: all}},
		Trigger:    a.routedPoolTrigger,
		Clock:      a.cfg.Clock,
		Log:        a.cfg.Log,
	}
}

// reconcileRoutedPools hands the network driver the pools reaching this
// node, unless the host has them already.
func (a *Agent) reconcileRoutedPools(ctx context.Context, _ controller.Key) error {
	objs, _, err := a.api.ListAll(ctx, registry.IPv4Pool, client.ListOptions{})
	if err != nil {
		return err
	}
	var want []driver.RoutedPool
	for _, obj := range objs {
		if p, ok := routedPoolOf(obj.(*networkv1alpha1.IPv4Pool), a.cfg.Name); ok {
			want = append(want, p)
		}
	}
	want = driver.NormalRoutedPools(want)
	a.host.Lock()
	defer a.host.Unlock()
	have, err := a.cfg.Drivers.Network.RoutedPools(ctx)
	if err != nil {
		return fmt.Errorf("reading the routed pools: %w", err)
	}
	if slices.EqualFunc(have, want, sameRoutedPool) {
		return nil
	}
	if err := a.cfg.Drivers.Network.EnsureRoutedPools(ctx, want); err != nil {
		return fmt.Errorf("routing pools: %w", err)
	}
	return nil
}

func sameRoutedPool(a, b driver.RoutedPool) bool {
	return slices.Equal(a.Prefixes, b.Prefixes) && a.Announce == b.Announce && a.AllowMail == b.AllowMail
}

// routedPoolOf is the routed pool an IPv4Pool makes on node: none for a
// pool being deleted, naming other nodes, or of no announce or range the
// host could hold. A PROXY_ARP pool naming no node reaches every node.
func routedPoolOf(p *networkv1alpha1.IPv4Pool, node string) (driver.RoutedPool, bool) {
	spec := p.GetSpec()
	if p.GetMetadata().GetDeleteTime() != nil {
		return driver.RoutedPool{}, false
	}
	out := driver.RoutedPool{AllowMail: spec.GetAllowMail()}
	switch spec.GetAnnounce() {
	case networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_STATIC_ROUTE:
		out.Announce = driver.StaticRoute
	case networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_PROXY_ARP:
		out.Announce = driver.ProxyARP
	default:
		return driver.RoutedPool{}, false
	}
	nodes := spec.GetNodes()
	if !slices.Contains(nodes, node) && (len(nodes) > 0 || out.Announce != driver.ProxyARP) {
		return driver.RoutedPool{}, false
	}
	for _, c := range spec.GetCidrs() {
		x, err := netip.ParsePrefix(c)
		if err != nil {
			return driver.RoutedPool{}, false
		}
		out.Prefixes = append(out.Prefixes, x)
	}
	if driver.CheckRoutedPools([]driver.RoutedPool{out}) != nil {
		return driver.RoutedPool{}, false
	}
	return out, true
}
