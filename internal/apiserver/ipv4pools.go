package apiserver

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/conditions"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// IPv4PoolReady is the IPv4Pool condition saying its status counts its
// current spec and the routed networks drawing from it.
const IPv4PoolReady = "Ready"

// reservedIPv4 are the ranges no pool may touch: "this network", the
// transit links' shared address space, loopback, link-local (the metadata
// service's among them), and multicast and everything above it.
var reservedIPv4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	transitRange,
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/3"),
}

// The sizes of a pool's ranges and of a routed network's range: a pool holds
// at least one smallest network.
const (
	minPoolBits   = 8
	maxPoolBits   = 29
	minRoutedBits = 16
	maxRoutedBits = 29
)

func ipv4PoolsLock(s *Server) *sync.Mutex { return &s.ipv4Pools }

// routedNetworkLock is a Network's applyLocks: only a ROUTED network's
// range is checked against the pools and the other routed networks.
func routedNetworkLock(s *Server, obj proto.Message) []*sync.Mutex {
	if !isRouted(obj.(*networkv1alpha1.Network)) {
		return nil
	}
	return []*sync.Mutex{&s.ipv4Pools}
}

// isRouted reports whether n is a ROUTED network; unset is NAT.
func isRouted(n *networkv1alpha1.Network) bool {
	return n.GetSpec().GetRouting() == networkv1alpha1.NetworkRouting_NETWORK_ROUTING_ROUTED
}

// within reports whether inner lies wholly in outer.
func within(inner, outer netip.Prefix) bool {
	return outer.Bits() <= inner.Bits() && outer.Contains(inner.Addr())
}

// poolPrefixes parses a stored pool's ranges, skipping any that do not
// parse, which admission never lets in.
func poolPrefixes(pool *networkv1alpha1.IPv4Pool) []netip.Prefix {
	var out []netip.Prefix
	for _, c := range pool.GetSpec().GetCidrs() {
		if p, err := netip.ParsePrefix(c); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// validateIPv4Pool checks a pool's own fields, then holds it against the
// other pools and the routed networks drawing from it. The caller holds
// s.ipv4Pools (the kind's writeLocks), which every routed network's apply
// holds too.
func validateIPv4Pool(ctx context.Context, s *Server, _ auth.Principal, old, obj proto.Message) error {
	pool := obj.(*networkv1alpha1.IPv4Pool)
	if path := unknownField(pool.ProtoReflect(), "ipv4_pool"); path != "" {
		return invalid("%s holds a field this apiserver does not know", path)
	}
	spec := pool.GetSpec()
	if n := spec.GetDisplayName(); strings.TrimSpace(n) == "" || len(n) > maxDisplayName {
		return invalid("spec.display_name %q must be 1 to %d characters, not only spaces", n, maxDisplayName)
	}
	cidrs, err := checkPoolCIDRs(spec.GetCidrs())
	if err != nil {
		return err
	}
	switch spec.GetAnnounce() {
	case networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_STATIC_ROUTE:
		if len(spec.GetNodes()) != 1 {
			return invalid("spec.nodes names %d nodes; a STATIC_ROUTE pool is routed to exactly one", len(spec.GetNodes()))
		}
	case networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_PROXY_ARP:
	default:
		return invalid("spec.announce must be IPV4_POOL_ANNOUNCE_STATIC_ROUTE or IPV4_POOL_ANNOUNCE_PROXY_ARP")
	}
	if err := checkNames("spec.nodes", spec.GetNodes()); err != nil {
		return err
	}
	if err := checkNames("spec.tenants", spec.GetTenants()); err != nil {
		return err
	}
	// A tenant's name is never reused, so only one newly listed is checked:
	// a name left by a deleted tenant lets no one in.
	var had []string
	if old != nil {
		had = old.(*networkv1alpha1.IPv4Pool).GetSpec().GetTenants()
	}
	for _, t := range spec.GetTenants() {
		if slices.Contains(had, t) {
			continue
		}
		obj, err := s.get(ctx, registry.Tenant, resource.Key{Name: t})
		if err != nil {
			return err
		}
		if obj == nil || obj.(*tenancyv1alpha1.Tenant).GetMetadata().GetDeleteTime() != nil {
			return failedPrecondition("spec.tenants: tenant %q does not exist", t)
		}
	}
	name := pool.GetMetadata().GetName()
	pools, err := s.listWith(ctx, registry.IPv4Pool, "", nil)
	if err != nil {
		return err
	}
	for _, o := range pools {
		other := o.(*networkv1alpha1.IPv4Pool)
		if other.GetMetadata().GetName() == name {
			continue
		}
		for _, theirs := range poolPrefixes(other) {
			for _, mine := range cidrs {
				if mine.Overlaps(theirs) {
					return failedPrecondition("spec.cidrs: %s overlaps %s of IPv4Pool %q", mine, theirs, other.GetMetadata().GetName())
				}
			}
		}
	}
	if old == nil {
		return nil
	}
	nets, err := s.routedNetworksOf(ctx, name)
	if err != nil {
		return err
	}
	var outside []string
	for _, n := range nets {
		p, err := netip.ParsePrefix(n.GetSpec().GetIpv4Cidr())
		if err != nil || !slices.ContainsFunc(cidrs, func(c netip.Prefix) bool { return within(p, c) }) {
			outside = append(outside, fmt.Sprintf("%s/%s (%s)", n.GetMetadata().GetProject(), n.GetMetadata().GetName(), n.GetSpec().GetIpv4Cidr()))
		}
	}
	if len(outside) > 0 {
		return failedPrecondition("spec.cidrs would leave the ranges of routed networks %s outside the pool; delete those networks first",
			strings.Join(outside, ", "))
	}
	return s.checkPoolNodesKept(ctx, spec.GetNodes(), nets)
}

// checkPoolNodesKept refuses a pool's nodes leaving out the node of a
// placed machine, live or being deleted, with an interface on one of nets,
// the pool's routed networks: a machine never moves. Naming no node leaves
// every one.
func (s *Server) checkPoolNodesKept(ctx context.Context, nodes []string, nets []*networkv1alpha1.Network) error {
	if len(nodes) == 0 || len(nets) == 0 {
		return nil
	}
	ons := map[resource.Key]bool{}
	for _, n := range nets {
		ons[resource.Key{Project: n.GetMetadata().GetProject(), Name: n.GetMetadata().GetName()}] = true
	}
	objs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Machine.Kind})
	if err != nil {
		return err
	}
	var left []string
	for _, o := range objs {
		m, ok := decodeMachine(o)
		if !ok {
			return fmt.Errorf("decode machine %s/%s", o.Project, o.Name)
		}
		node := m.GetSpec().GetNode()
		if node == "" || slices.Contains(nodes, node) {
			continue
		}
		if slices.ContainsFunc(m.GetSpec().GetInterfaces(), func(nic *computev1alpha1.MachineInterface) bool {
			return ons[resource.Key{Project: o.Project, Name: nic.GetNetwork()}]
		}) {
			left = append(left, machineWords(m)+" on node "+node)
		}
	}
	if len(left) > 0 {
		return failedPrecondition("spec.nodes would leave out %s, on its routed networks; a machine never moves, so delete those first",
			strings.Join(left, ", "))
	}
	return nil
}

// machineWords names a machine as project/kind/name of what it runs as,
// the Container, VirtualMachine or FileShare that owns it, or as the
// Machine itself without one.
func machineWords(m *computev1alpha1.Machine) string {
	meta := m.GetMetadata()
	for _, r := range meta.GetOwnerReferences() {
		if r.GetController() {
			return meta.GetProject() + "/" + r.GetKind() + "/" + r.GetName()
		}
	}
	return meta.GetProject() + "/" + registry.Machine.Kind + "/" + meta.GetName()
}

// machinePoolLock is a Machine's applyLocks: a placed machine's networks
// are checked against their pools' nodes (checkRoutedPlacement), and a
// pool's nodes against the placed machines (checkPoolNodesKept).
func machinePoolLock(s *Server, obj proto.Message) []*sync.Mutex {
	if obj.(*computev1alpha1.Machine).GetSpec().GetNode() == "" {
		return nil
	}
	return []*sync.Mutex{&s.ipv4Pools}
}

// checkRoutedPlacement refuses a placed machine an interface on a routed
// network whose pool does not name its node, as it is placed or as it
// joins a network: a machine never moves. old is nil on create. The caller
// holds s.ipv4Pools (machinePoolLock), as every pool's write does.
func (s *Server) checkRoutedPlacement(ctx context.Context, project string, old, spec *computev1alpha1.MachineSpec) error {
	node := spec.GetNode()
	if node == "" {
		return nil
	}
	networks := machineNetworks(spec)
	if old.GetNode() == node && !slices.ContainsFunc(networks, func(n string) bool { return !slices.Contains(machineNetworks(old), n) }) {
		return nil
	}
	r, why, err := s.routedNodes(ctx, project, networks)
	if err != nil {
		return err
	}
	if why != "" {
		return invalid("spec.interfaces: the machine is on node %s, and %s", node, why)
	}
	if !r.keeps(node) {
		return invalid("spec.interfaces: the machine is on node %s, and its routed networks are on %s; a machine never moves", node, r)
	}
	return nil
}

// networkImmutableAlike reads a Network's NAT routing as unset, which it
// means, for comparing immutable fields; what is stored is as applied.
func networkImmutableAlike(obj proto.Message) proto.Message {
	n := obj.(*networkv1alpha1.Network)
	if n.GetSpec().GetRouting() != networkv1alpha1.NetworkRouting_NETWORK_ROUTING_NAT {
		return obj
	}
	n = proto.Clone(n).(*networkv1alpha1.Network)
	n.Spec.Routing = networkv1alpha1.NetworkRouting_NETWORK_ROUTING_UNSPECIFIED
	return n
}

// checkPoolCIDRs parses a pool's ranges, refusing one that is not a
// masked IPv4 range of the sizes a pool takes, touches a reserved range,
// or overlaps another of the list.
func checkPoolCIDRs(cidrs []string) ([]netip.Prefix, error) {
	if len(cidrs) == 0 {
		return nil, invalid("spec.cidrs names no range")
	}
	var out []netip.Prefix
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil || !p.Addr().Is4() {
			return nil, invalid("spec.cidrs: %q is not an IPv4 range such as 10.20.0.0/22", c)
		}
		if p != p.Masked() {
			return nil, invalid("spec.cidrs: %q has host bits set; did you mean %s?", c, p.Masked())
		}
		if p.Bits() < minPoolBits || p.Bits() > maxPoolBits {
			return nil, invalid("spec.cidrs: %q must be between /%d and /%d", c, minPoolBits, maxPoolBits)
		}
		for _, r := range reservedIPv4 {
			if p.Overlaps(r) {
				return nil, invalid("spec.cidrs: %q touches %s, which no pool may", c, r)
			}
		}
		for _, q := range out {
			if p.Overlaps(q) {
				return nil, invalid("spec.cidrs: %s overlaps %s", p, q)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// checkNames refuses a list holding a name that is not a DNS label, or one
// name twice.
func checkNames(field string, names []string) error {
	for i, n := range names {
		if err := ValidName(n); err != nil {
			return invalid("%s: %v", field, err)
		}
		if slices.Contains(names[:i], n) {
			return invalid("%s names %q twice", field, n)
		}
	}
	return nil
}

// routedNetworksOf lists the routed networks, live or being deleted, in
// every project, that draw from the pool: one being deleted still holds
// its range until it is gone.
func (s *Server) routedNetworksOf(ctx context.Context, pool string) ([]*networkv1alpha1.Network, error) {
	all, err := s.routedNetworks(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(n *networkv1alpha1.Network) bool { return n.GetSpec().GetIpv4Pool() != pool }), nil
}

// routedNetworks lists every routed network, live or being deleted, in
// every project.
func (s *Server) routedNetworks(ctx context.Context) ([]*networkv1alpha1.Network, error) {
	objs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Network.Kind})
	if err != nil {
		return nil, err
	}
	var out []*networkv1alpha1.Network
	for _, o := range objs {
		n, ok := decodeNetwork(o)
		if !ok {
			return nil, fmt.Errorf("decode network %s/%s", o.Project, o.Name)
		}
		if isRouted(n) {
			out = append(out, n)
		}
	}
	return out, nil
}

// refuseDeletingPoolInUse keeps a pool while any routed network, live or
// being deleted, draws from it.
func refuseDeletingPoolInUse(ctx context.Context, s *Server, obj proto.Message) error {
	pool := obj.(*networkv1alpha1.IPv4Pool)
	nets, err := s.routedNetworksOf(ctx, pool.GetMetadata().GetName())
	if err != nil || len(nets) == 0 {
		return err
	}
	names := make([]string, 0, len(nets))
	for _, n := range nets {
		names = append(names, n.GetMetadata().GetProject()+"/"+n.GetMetadata().GetName())
	}
	return failedPrecondition("IPv4Pool %q is in use by routed networks %s; delete them first",
		pool.GetMetadata().GetName(), strings.Join(names, ", "))
}

// readsIPv4Pool reports whether p may read a pool as one of the people of
// a tenant it lists, anywhere in that tenant, so they see what they may
// draw from; by the grants as they stood at rev, with ok as
// authz.AllowedAt has it.
func readsIPv4Pool(s *Server, p auth.Principal, permission string, obj proto.Message, rev int64) (allowed, ok bool) {
	for _, t := range obj.(*networkv1alpha1.IPv4Pool).GetSpec().GetTenants() {
		if allowed, ok := s.authz.AllowedInProjectsOfAt(p, permission, t, rev); allowed || !ok {
			return allowed, ok
		}
	}
	return false, true
}

// hidePoolTenants leaves, of the tenants a pool lets in, only those
// through which p reads it (readsIPv4Pool), for whoever reads it but at
// the platform: a person of two tenants sees which of theirs it serves,
// and no one learns of a tenant not theirs.
func hidePoolTenants(s *Server, p auth.Principal, obj proto.Message) {
	pool := obj.(*networkv1alpha1.IPv4Pool)
	get := authz.Permission(registry.IPv4Pool, authz.Get)
	if pool.GetSpec() == nil || s.authz.Allowed(p, get, authz.Target{}) {
		return
	}
	var theirs []string
	for _, t := range pool.GetSpec().GetTenants() {
		if s.authz.AllowedInProjectsOf(p, get, t) {
			theirs = append(theirs, t)
		}
	}
	pool.Spec.Tenants = theirs
}

// mayDrawFromAnyPool reports whether p may make a routed network on any
// pool, whatever its tenants: whoever may write pools.
func (s *Server) mayDrawFromAnyPool(p auth.Principal) bool {
	return s.authz.Allowed(p, authz.Permission(registry.IPv4Pool, authz.Apply), authz.Target{})
}

// validateRoutedNetwork checks what a ROUTED network adds to a NAT one's
// rules: its range is /16 to /29, inside one of its pool's ranges, and
// overlaps no other routed network's, being deleted or not; and its
// project's tenant is one the pool lets in, unless p may write pools. Only
// a new network is checked: its range, routing and pool never change. The
// caller holds s.ipv4Pools (the Network's applyLocks), as every pool's
// write does.
func validateRoutedNetwork(ctx context.Context, s *Server, p auth.Principal, n *networkv1alpha1.Network, cidr netip.Prefix) error {
	poolName := n.GetSpec().GetIpv4Pool()
	if poolName == "" {
		return invalid("spec.ipv4_pool must name the IPv4Pool a ROUTED network draws from")
	}
	if err := ValidName(poolName); err != nil {
		return invalid("spec.ipv4_pool: %v", err)
	}
	if cidr.Bits() < minRoutedBits || cidr.Bits() > maxRoutedBits {
		return invalid("spec.ipv4_cidr %q of a ROUTED network must be between /%d and /%d", cidr, minRoutedBits, maxRoutedBits)
	}
	obj, err := s.get(ctx, registry.IPv4Pool, resource.Key{Name: poolName})
	if err != nil {
		return err
	}
	var pool *networkv1alpha1.IPv4Pool
	if obj != nil {
		pool = obj.(*networkv1alpha1.IPv4Pool)
	}
	if !s.mayDrawFromAnyPool(p) {
		// Whether the pool exists is said only to whom it lets in.
		tenant, err := s.projectTenant(ctx, n.GetMetadata().GetProject())
		if err != nil {
			return err
		}
		if pool == nil || !slices.Contains(pool.GetSpec().GetTenants(), tenant) {
			return denied("tenant %q may not make routed networks from IPv4Pool %q", tenant, poolName)
		}
	}
	if pool == nil {
		return failedPrecondition("IPv4Pool %q does not exist", poolName)
	}
	if pool.GetMetadata().GetDeleteTime() != nil {
		return failedPrecondition("IPv4Pool %q is being deleted", poolName)
	}
	if !slices.ContainsFunc(poolPrefixes(pool), func(c netip.Prefix) bool { return within(cidr, c) }) {
		return invalid("spec.ipv4_cidr %s is not inside a range of IPv4Pool %q (%s)", cidr, poolName, strings.Join(pool.GetSpec().GetCidrs(), ", "))
	}
	others, err := s.routedNetworks(ctx)
	if err != nil {
		return err
	}
	for _, o := range others {
		if o.GetMetadata().GetProject() == n.GetMetadata().GetProject() && o.GetMetadata().GetName() == n.GetMetadata().GetName() {
			continue
		}
		theirs, err := netip.ParsePrefix(o.GetSpec().GetIpv4Cidr())
		if err != nil || !cidr.Overlaps(theirs) {
			continue
		}
		if o.GetMetadata().GetProject() == n.GetMetadata().GetProject() {
			return failedPrecondition("spec.ipv4_cidr %s overlaps routed network %q (%s)", cidr, o.GetMetadata().GetName(), theirs)
		}
		// Another project's network is not named.
		return failedPrecondition("spec.ipv4_cidr %s overlaps a range of IPv4Pool %q another routed network holds; see the pool's status.allocated", cidr, poolName)
	}
	return nil
}

// projectTenant is the tenant a project belongs to.
func (s *Server) projectTenant(ctx context.Context, project string) (string, error) {
	obj, err := s.get(ctx, registry.Project, resource.Key{Name: project})
	if err != nil {
		return "", err
	}
	if obj == nil {
		return "", failedPrecondition("project %q does not exist", project)
	}
	return obj.(*tenancyv1alpha1.Project).GetSpec().GetTenant(), nil
}

// poolOfNetwork maps a routed network to the pool it draws from.
func poolOfNetwork(_ context.Context, o store.Object) []controller.Key {
	n, ok := decodeNetwork(o)
	if !ok || !isRouted(n) || n.GetSpec().GetIpv4Pool() == "" {
		return nil
	}
	return []controller.Key{{Name: n.GetSpec().GetIpv4Pool()}}
}

// reconcileIPv4Pool records the ranges routed networks hold of a pool, and
// how many of its addresses are left.
func (s *Server) reconcileIPv4Pool(ctx context.Context, k controller.Key) error {
	key := resource.Key{Name: k.Name}
	obj, err := s.get(ctx, registry.IPv4Pool, key)
	if err != nil || obj == nil {
		return err
	}
	pool := obj.(*networkv1alpha1.IPv4Pool)
	nets, err := s.routedNetworksOf(ctx, k.Name)
	if err != nil {
		return err
	}
	var held []netip.Prefix
	for _, n := range nets {
		if p, err := netip.ParsePrefix(n.GetSpec().GetIpv4Cidr()); err == nil {
			held = append(held, p)
		}
	}
	slices.SortFunc(held, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	var total, used int64
	for _, p := range poolPrefixes(pool) {
		total += addressesIn(p)
	}
	status := &networkv1alpha1.IPv4PoolStatus{}
	if pool.GetStatus() != nil {
		status = proto.Clone(pool.GetStatus()).(*networkv1alpha1.IPv4PoolStatus)
	}
	status.Allocated = nil
	for _, p := range held {
		status.Allocated = append(status.Allocated, p.String())
		used += addressesIn(p)
	}
	// Admission keeps every held range inside the pool and apart from the
	// others.
	status.FreeAddresses = max(0, total-used)
	status.ObservedGeneration = pool.GetMetadata().GetGeneration()
	status.Conditions = conditions.Set(status.GetConditions(), &metav1.Condition{
		Type: IPv4PoolReady, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: "Counted",
		Message:            fmt.Sprintf("%d routed networks hold %d of %d addresses", len(held), used, total),
		ObservedGeneration: pool.GetMetadata().GetGeneration(),
	}, s.clock.Now())
	if proto.Equal(status, pool.GetStatus()) {
		return nil
	}
	rv := pool.GetMetadata().GetResourceVersion()
	_, err = s.backend(registry.IPv4Pool).UpdateStatus(s.system(ctx), key, status, &rv)
	return err
}

// addressesIn is how many IPv4 addresses p holds.
func addressesIn(p netip.Prefix) int64 { return int64(1) << (32 - p.Bits()) }

// routedPlacement is where a machine with an interface on a routed network
// may run: the nodes every such network's pool names.
type routedPlacement struct {
	// pools are the pools that restrict the machine, by name.
	pools []string
	// nodes are the nodes all of them name.
	nodes []string
}

// keeps reports whether the machine may run on node.
func (r *routedPlacement) keeps(node string) bool { return r == nil || slices.Contains(r.nodes, node) }

// String names the pools and their nodes, for saying why no node fits.
func (r *routedPlacement) String() string {
	which := "IPv4Pool " + r.pools[0]
	if len(r.pools) > 1 {
		which = "IPv4Pools " + strings.Join(r.pools, " and ")
	}
	if len(r.nodes) == 0 {
		return which + ", whose nodes are none in common"
	}
	return fmt.Sprintf("%s, on node %s", which, strings.Join(r.nodes, ", "))
}

// routedNodes is where a machine of project may run, given its networks:
// nil if none of them restricts it, as a NAT network or a PROXY_ARP pool
// naming no node does. why says why it may run nowhere, as when a pool is
// gone.
func (s *Server) routedNodes(ctx context.Context, project string, networks []string) (r *routedPlacement, why string, err error) {
	for _, name := range networks {
		obj, err := s.get(ctx, registry.Network, resource.Key{Project: project, Name: name})
		if err != nil {
			return nil, "", err
		}
		if obj == nil || !isRouted(obj.(*networkv1alpha1.Network)) {
			continue
		}
		poolName := obj.(*networkv1alpha1.Network).GetSpec().GetIpv4Pool()
		pobj, err := s.get(ctx, registry.IPv4Pool, resource.Key{Name: poolName})
		if err != nil {
			return nil, "", err
		}
		if pobj == nil {
			return nil, fmt.Sprintf("its network %s is routed through IPv4Pool %s, which does not exist", name, poolName), nil
		}
		nodes := pobj.(*networkv1alpha1.IPv4Pool).GetSpec().GetNodes()
		if len(nodes) == 0 {
			continue
		}
		if r == nil {
			r = &routedPlacement{nodes: slices.Clone(nodes)}
		} else {
			r.nodes = slices.DeleteFunc(r.nodes, func(n string) bool { return !slices.Contains(nodes, n) })
		}
		if !slices.Contains(r.pools, poolName) {
			r.pools = append(r.pools, poolName)
		}
	}
	if r != nil && len(r.nodes) == 0 {
		return nil, "its routed networks are on " + r.String(), nil
	}
	return r, "", nil
}
