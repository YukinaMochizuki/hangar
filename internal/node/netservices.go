package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/client"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/dhcp"
	"github.com/YukinaMochizuki/hangar/internal/node/dhcp6"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/metadata"
	"github.com/YukinaMochizuki/hangar/internal/node/natlog"
	"github.com/YukinaMochizuki/hangar/internal/node/netsvc"
	"github.com/YukinaMochizuki/hangar/internal/node/ra"
	"github.com/YukinaMochizuki/hangar/internal/node/resolver"
	"github.com/YukinaMochizuki/hangar/internal/secgroup"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// resolverPort is where a network's resolver listens, on its gateway.
const resolverPort = 53

// dhcpAddr is where a network's DHCP server listens: any address of its
// bridge, as requests come from clients without one, to the broadcast.
var dhcpAddr = netip.AddrPortFrom(netip.IPv4Unspecified(), 67)

// netServices are the services the node serves the networks on its host:
// each network's resolver, its DHCP and its metadata service, and where the
// host has an IPv6 prefix, its router advertisements and DHCPv6.
type netServices struct {
	resolver *resolver.Resolver
	dhcp     *dhcp.Server
	dhcp6    *dhcp6.Server
	metadata *metadata.Server
	services *netsvc.Manager
	// nat names the networks' machines in the NAT log.
	nat *natlog.Names

	mu sync.Mutex
	// named is, by machine uid, the networks whose records name the
	// machine, so a machine leaving a network has that network's records
	// made again too.
	named map[string]map[controller.Key]bool
}

func newNetServices(n driver.Network, upstreams []netip.AddrPort, md *metadata.Server, log *slog.Logger) *netServices {
	r := resolver.New(resolver.Config{Upstreams: upstreams, Log: log})
	dns := netsvc.Service{
		Name: "resolver",
		Addr: func(n netsvc.Network) netip.AddrPort { return netip.AddrPortFrom(n.Gateway, resolverPort) },
		ServeUDP: func(ctx context.Context, n netsvc.Network, c *net.UDPConn) {
			if err := r.ServeUDP(ctx, n.UID, c); err != nil {
				log.Error("a network's resolver stopped", "network_uid", n.UID, "error", err)
			}
		},
		ServeTCP: func(ctx context.Context, n netsvc.Network, l *net.TCPListener) {
			if err := r.ServeTCP(ctx, n.UID, l); err != nil {
				log.Error("a network's resolver stopped", "network_uid", n.UID, "error", err)
			}
		},
	}
	d := dhcp.New(log)
	dhcpService := netsvc.Service{
		Name: "dhcp",
		Addr: func(netsvc.Network) netip.AddrPort { return dhcpAddr },
		ServeUDP: func(ctx context.Context, n netsvc.Network, c *net.UDPConn) {
			if err := d.Serve(ctx, n.UID, c); err != nil {
				log.Error("a network's DHCP stopped", "network_uid", n.UID, "error", err)
			}
		},
	}
	if md == nil {
		md = metadata.New(metadata.Config{Log: log})
	}
	mdService := netsvc.Service{
		Name: "metadata",
		Addr: func(netsvc.Network) netip.AddrPort { return netip.AddrPortFrom(driver.MetadataAddr, 80) },
		ServeTCP: func(ctx context.Context, n netsvc.Network, l *net.TCPListener) {
			if err := md.Serve(ctx, n.UID, l); err != nil {
				log.Error("a network's metadata service stopped", "network_uid", n.UID, "error", err)
			}
		},
	}
	raService := netsvc.Service{
		Name:    "router advertisements",
		Packets: driver.RouterSolicitations,
		ServePackets: func(ctx context.Context, n netsvc.Network, c driver.PacketConn) {
			if err := ra.Serve(ctx, c, log); err != nil {
				log.Error("a network's router advertisements stopped", "network_uid", n.UID, "error", err)
			}
		},
	}
	d6 := dhcp6.New(log)
	dhcp6Service := netsvc.Service{
		Name:    "dhcpv6",
		Packets: driver.DHCPv6,
		ServePackets: func(ctx context.Context, n netsvc.Network, c driver.PacketConn) {
			if err := d6.Serve(ctx, n.UID, c); err != nil {
				log.Error("a network's DHCPv6 stopped", "network_uid", n.UID, "error", err)
			}
		},
	}
	return &netServices{
		resolver: r, dhcp: d, dhcp6: d6, metadata: md,
		services: netsvc.New(n, log, dns, dhcpService, mdService, raService, dhcp6Service),
		named:    map[string]map[controller.Key]bool{},
		nat:      natlog.NewNames(),
	}
}

// networkController keeps each network on the host served: its records made
// from every machine on it, whichever node runs them, and its services
// listening in its namespace as it is now.
func (a *Agent) networkController() *controller.Controller {
	return &controller.Controller{
		Name:       "network services",
		Source:     controller.APISource{Client: a.api},
		Reconciler: controller.ReconcilerFunc(a.reconcileNetworkServices),
		Watches: []controller.Watch{
			{Kind: registry.Network.Kind, Map: controller.Self},
			// Another network's transit address is what a group's network
			// peer stands for.
			{Kind: registry.Network.Kind, Map: a.networksInProject, SkipResync: true},
			// A network endpoint is a name the network's resolver answers.
			{Kind: registry.NetworkEndpoint.Kind, Map: networkOfEndpoint, SkipResync: true},
			{Kind: registry.Machine.Kind, Map: a.networksOfMachine},
			{Kind: registry.SecurityGroup.Kind, Map: networkOfGroup},
			// A public endpoint opens its machine's port to the edge.
			{Kind: registry.PublicEndpoint.Kind, Map: a.networksOfEndpointObject, SkipResync: true},
			// A file share's server takes its clients, and they reach it.
			{Kind: registry.FileShare.Kind, Map: networksOfShare, SkipResync: true},
		},
		// The network driver's changes, its own included, are when a
		// namespace comes, goes or is made again.
		Trigger: a.netTrigger,
		Clock:   a.cfg.Clock,
		Log:     a.cfg.Log,
	}
}

// networksOfMachine maps a machine to the networks it has an interface on,
// and those whose records still name it.
func (a *Agent) networksOfMachine(_ context.Context, o store.Object) []controller.Key {
	var m computev1alpha1.Machine
	if proto.Unmarshal(o.Data, &m) != nil {
		return nil
	}
	keys := map[controller.Key]bool{}
	for _, nic := range m.GetSpec().GetInterfaces() {
		keys[controller.Key{Project: o.Project, Name: nic.GetNetwork()}] = true
	}
	s := a.netsvc
	s.mu.Lock()
	for k := range s.named[m.GetMetadata().GetUid()] {
		keys[k] = true
	}
	s.mu.Unlock()
	out := make([]controller.Key, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	return out
}

// reconcileNetworkServices has a network's services listen, if the network
// is on the host, then makes its records and leases from the API; one not on
// the host is neither served nor named. Listening first is what makes a
// guest asking before the records are read get SERVFAIL rather than
// nothing. A network gone from the API is the sweep's to stop serving, as
// it is the sweep's to remove.
func (a *Agent) reconcileNetworkServices(ctx context.Context, k controller.Key) error {
	n, err := a.getNetwork(ctx, k.Project, k.Name)
	if err != nil {
		var s *stuck
		if errors.As(err, &s) { // not found
			a.netsvc.name(k, nil)
			return nil
		}
		return err
	}
	uid := n.GetMetadata().GetUid()
	// Admission refuses a network without a range; one read without a uid
	// is not stored yet. Neither has anything to serve.
	cidr, ok := parsePrefix(n.GetSpec().GetIpv4Cidr())
	if uid == "" || !ok {
		return nil
	}
	s := a.netsvc
	if err := s.services.Ensure(ctx, netsvc.Network{UID: uid, Gateway: cidr.Addr().Next(), IPv6: a.cfg.IPv6Prefix.IsValid()}); err != nil {
		return err
	}
	if !slices.Contains(s.services.Serving(), uid) {
		s.forget(uid)
		s.name(k, nil)
		return nil
	}
	objs, _, err := a.api.ListAll(ctx, registry.Machine, client.ListOptions{Project: k.Project})
	if err != nil {
		return err
	}
	shareObjs, _, err := a.api.ListAll(ctx, registry.FileShare, client.ListOptions{Project: k.Project})
	if err != nil {
		return err
	}
	shares := newProjectShares(shareObjs, objs)
	names := map[string][]netip.Addr{}
	leases := dhcp.Leases{Gateway: cidr.Addr().Next(), Search: []string{resolver.Search(k.Project)}, ByMAC: map[string]dhcp.Lease{}}
	instances := map[netip.Addr]metadata.Instance{}
	nat := natlog.Network{Project: k.Project, Name: k.Name, Machines: map[netip.Addr]natlog.Machine{}}
	leases6 := map[string]netip.Addr{}
	var on []string
	// Every interface on the network is a member, whichever node runs it;
	// the policies ensured here are those of this node's, at mineAt.
	var members []secgroup.Member
	var mine []driver.InterfacePolicy
	var mineAt []int
	var mineNames []string
	var mineAddrs []netip.Addr
	owners := map[netip.Addr]string{}
	for _, o := range objs {
		m := o.(*computev1alpha1.Machine)
		for _, nic := range m.GetSpec().GetInterfaces() {
			addr, err := netip.ParsePrefix(nic.GetIpv4())
			if nic.GetNetwork() != k.Name || err != nil {
				continue
			}
			addrs := []netip.Addr{addr.Addr()}
			owners[addr.Addr()] = ifaceID(m.GetMetadata().GetUid(), nic.GetName())
			name, served := servedAs(m)
			if served {
				if v6, ok := ipv6Of(nic); ok {
					addrs = append(addrs, v6)
					leases6[mac(m.GetMetadata().GetUid(), nic.GetName())] = v6
				}
				// Admission refuses an alias that another machine of the
				// network holds, as an alias or a name, by its owner's
				// spec or by its Machine, so no name is two machines'.
				for _, n := range append([]string{name}, nic.GetAliases()...) {
					for _, a := range addrs {
						if !slices.Contains(names[n], a) {
							names[n] = append(names[n], a)
						}
					}
				}
				leases.ByMAC[mac(m.GetMetadata().GetUid(), nic.GetName())] = dhcp.Lease{Addr: addr, Hostname: name}
				instances[addr.Addr()] = a.instance(m, name)
			}
			nat.Machines[addr.Addr()] = natlog.Machine{Name: name, UID: m.GetMetadata().GetUid()}
			on = append(on, m.GetMetadata().GetUid())
			if m.GetSpec().GetNode() == a.cfg.Name {
				clients, servers := shares.sharePolicy(m, k.Name)
				mine = append(mine, driver.InterfacePolicy{MachineUID: m.GetMetadata().GetUid(), Name: nic.GetName(), ShareClients: clients, Shares: servers})
				mineAt = append(mineAt, len(members))
				mineNames = append(mineNames, m.GetMetadata().GetName())
				mineAddrs = append(mineAddrs, addr.Addr())
			}
			members = append(members, secgroup.Member{Addrs: addrs, Groups: nic.GetSecurityGroups(), Isolated: !served})
		}
	}
	groups, err := a.groupsOf(ctx, k)
	if err != nil {
		return err
	}
	transits, err := a.transitsOf(ctx, k.Project)
	if err != nil {
		return err
	}
	if err := a.nameEndpoints(ctx, k, names); err != nil {
		return err
	}
	edge, err := a.edgePortsOf(ctx, k.Project)
	if err != nil {
		return err
	}
	policies := secgroup.Resolve(groups, members, transits)
	for i, at := range mineAt {
		mine[i].Policy = policies[at]
		// Endpoints reach a machine on its first interface alone.
		if mine[i].Name == "eth0" {
			mine[i].EdgePorts = edge[mineNames[i]]
		}
	}
	a.keepRevoked(ctx, k, cidr, shares, mine, mineAddrs, owners)
	// The network's services follow its machines whatever becomes of the
	// firewall, which lets them through in any case.
	s.name(k, on)
	s.resolver.Set(uid, resolver.Records{Project: k.Project, Names: names})
	s.dhcp.Set(uid, leases)
	s.dhcp6.Set(uid, leases6)
	s.metadata.Set(uid, instances)
	s.nat.Set(uid, nat)
	if err := a.cfg.Drivers.Network.EnsureFirewall(ctx, uid, mine); err != nil {
		// Rules that cannot be written must not leave older, perhaps
		// wider, ones in force: the interfaces get nothing but their
		// network's services until they can be.
		closed := make([]driver.InterfacePolicy, len(mine))
		for i, p := range mine {
			// Nothing reaches a file share's server given none.
			closed[i] = driver.InterfacePolicy{MachineUID: p.MachineUID, Name: p.Name}
		}
		if cerr := a.cfg.Drivers.Network.EnsureFirewall(ctx, uid, closed); cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing the firewall: %w", cerr))
		}
		return blocked(computeapi.ReasonNetworkFailed, err)
	}
	// Containers waiting for their shares' rules to be in force.
	a.requeueShareWaiters()
	return nil
}

// instance is what the metadata service tells machine m's guest: with a
// firmware machine's cloud-init data, its own instance id among it, and the
// Secrets it names, if the machine is this node's, the only node that reads
// them. A container's machine reads no Secret there: its own come over its
// guest agent.
func (a *Agent) instance(m *computev1alpha1.Machine, name string) metadata.Instance {
	inst := metadata.Instance{UID: m.GetMetadata().GetUid(), Hostname: name}
	fw := m.GetSpec().GetFirmware()
	if fw == nil || m.GetSpec().GetNode() != a.cfg.Name {
		return inst
	}
	inst.Project, inst.Machine = m.GetMetadata().GetProject(), m.GetMetadata().GetName()
	inst.Secrets = metadata.JoinSecrets(fw.GetSecrets())
	ci := fw.GetCloudInit()
	if ci == nil {
		return inst
	}
	if id := ci.GetInstanceId(); id != "" {
		inst.UID = id
	}
	inst.UserData, inst.VendorData = ci.GetUserData(), ci.GetVendorData()
	return inst
}

// name records that the network's records name exactly the machines on.
func (s *netServices) name(network controller.Key, on []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for uid, nets := range s.named {
		if delete(nets, network); len(nets) == 0 {
			delete(s.named, uid)
		}
	}
	for _, uid := range on {
		if s.named[uid] == nil {
			s.named[uid] = map[controller.Key]bool{}
		}
		s.named[uid][network] = true
	}
}

// keep stops serving every network not on the host, and forgets its
// records and leases.
func (s *netServices) keep(onHost map[string]bool) {
	s.services.Keep(func(uid string) bool {
		if !onHost[uid] {
			s.forget(uid)
		}
		return onHost[uid]
	})
}

func (s *netServices) forget(networkUID string) {
	s.resolver.Forget(networkUID)
	s.dhcp.Forget(networkUID)
	s.dhcp6.Forget(networkUID)
	s.metadata.Forget(networkUID)
	s.nat.Forget(networkUID)
}

// servedAs is m's name on its networks, its owner's or its own, and
// whether it gets a DNS name, leases and metadata: a file share's server
// does not, and is named fs-<share> in NAT logs alone (file-shares.md).
func servedAs(m *computev1alpha1.Machine) (name string, served bool) {
	if m.GetSpec().GetFileShareServer() != nil {
		return m.GetMetadata().GetName(), false
	}
	for _, ref := range m.GetMetadata().GetOwnerReferences() {
		if ref.GetController() {
			return ref.GetName(), true
		}
	}
	return m.GetMetadata().GetName(), true
}

// guestDNS is what a machine's guest resolves with: the resolver of its first
// interface's network, and its project's search domain. A resolver knows
// only its own network, and a guest does not ask the next one after a
// NXDOMAIN, so listing the others would answer nothing more.
func guestDNS(project string, ifaces []driver.Interface) (nameservers, search []string) {
	if len(ifaces) > 0 && ifaces[0].Gateway.IsValid() {
		nameservers = []string{ifaces[0].Gateway.String()}
	}
	return nameservers, []string{resolver.Search(project)}
}

// ipv6Of is an interface's public IPv6 address, if it has one.
func ipv6Of(nic *computev1alpha1.MachineInterface) (netip.Addr, bool) {
	p, err := netip.ParsePrefix(nic.GetIpv6())
	if err != nil || !p.Addr().Is6() || p.Bits() != 128 {
		return netip.Addr{}, false
	}
	return p.Addr(), true
}

func parsePrefix(s string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(s)
	return p, err == nil
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// networksOfEndpointObject maps a public endpoint to the networks of its
// project (networksOfEndpoint).
func (a *Agent) networksOfEndpointObject(ctx context.Context, o store.Object) []controller.Key {
	var keys []controller.Key
	for _, n := range a.networksOfEndpoint(ctx, o.Project) {
		keys = append(keys, controller.Key{Project: o.Project, Name: n})
	}
	return keys
}

// networkOfGroup maps a SecurityGroup to the network it is of.
func networkOfGroup(_ context.Context, o store.Object) []controller.Key {
	var g networkv1alpha1.SecurityGroup
	if proto.Unmarshal(o.Data, &g) != nil {
		return nil
	}
	return []controller.Key{{Project: o.Project, Name: g.GetSpec().GetNetwork()}}
}

// networksInProject maps a network to every network of its project.
func (a *Agent) networksInProject(ctx context.Context, o store.Object) []controller.Key {
	objs, _, err := a.api.ListAll(ctx, registry.Network, client.ListOptions{Project: o.Project})
	if err != nil {
		a.cfg.Log.Warn("listing networks", "project", o.Project, "error", err)
		return nil
	}
	keys := make([]controller.Key, 0, len(objs))
	for _, obj := range objs {
		keys = append(keys, controller.Key{Project: o.Project, Name: obj.(*networkv1alpha1.Network).GetMetadata().GetName()})
	}
	return keys
}

// networkOfEndpoint maps a NetworkEndpoint to its network.
func networkOfEndpoint(_ context.Context, o store.Object) []controller.Key {
	var ne networkv1alpha1.NetworkEndpoint
	if proto.Unmarshal(o.Data, &ne) != nil {
		return nil
	}
	return []controller.Key{{Project: o.Project, Name: ne.GetSpec().GetNetwork()}}
}

// transitsOf reads, by name, the address each network of a project comes
// from through a NetworkEndpoint: the namespace end of its transit link,
// where its traffic leaves its namespace as.
func (a *Agent) transitsOf(ctx context.Context, project string) (map[string]netip.Addr, error) {
	objs, _, err := a.api.ListAll(ctx, registry.Network, client.ListOptions{Project: project})
	if err != nil {
		return nil, err
	}
	out := map[string]netip.Addr{}
	for _, obj := range objs {
		n := obj.(*networkv1alpha1.Network)
		if p, err := netip.ParsePrefix(n.GetStatus().GetTransitIpv4()); err == nil && p.Addr().Is4() && p.Bits() == 31 {
			out[n.GetMetadata().GetName()] = p.Addr().Next()
		}
	}
	return out, nil
}

// nameEndpoints adds to names the network's NetworkEndpoints with an address
// and a hostname: one whose name a machine of the network has has none, and
// the machine keeps the name.
func (a *Agent) nameEndpoints(ctx context.Context, network controller.Key, names map[string][]netip.Addr) error {
	objs, _, err := a.api.ListAll(ctx, registry.NetworkEndpoint, client.ListOptions{Project: network.Project})
	if err != nil {
		return err
	}
	for _, obj := range objs {
		ne := obj.(*networkv1alpha1.NetworkEndpoint)
		addr, err := netip.ParseAddr(ne.GetStatus().GetIpv4())
		name := ne.GetMetadata().GetName()
		if ne.GetSpec().GetNetwork() != network.Name || err != nil || ne.GetStatus().GetHostname() == "" ||
			ne.GetMetadata().GetDeleteTime() != nil || len(names[name]) > 0 {
			continue
		}
		names[name] = []netip.Addr{addr}
	}
	return nil
}

// groupsOf reads the SecurityGroups of a network, by name. One the agent
// cannot read as admitted, which admission makes unlikely, is left out, and
// its members are then no more open for it.
func (a *Agent) groupsOf(ctx context.Context, network controller.Key) (map[string]secgroup.Group, error) {
	objs, _, err := a.api.ListAll(ctx, registry.SecurityGroup, client.ListOptions{Project: network.Project})
	if err != nil {
		return nil, err
	}
	groups := map[string]secgroup.Group{}
	for _, o := range objs {
		sg := o.(*networkv1alpha1.SecurityGroup)
		if sg.GetSpec().GetNetwork() != network.Name {
			continue
		}
		g, err := secgroup.FromSpec(sg.GetSpec())
		if err != nil {
			a.cfg.Log.Warn("a security group the agent cannot read", "group", sg.GetMetadata().GetName(), "error", err)
			continue
		}
		groups[sg.GetMetadata().GetName()] = g
	}
	return groups, nil
}

// keepRevoked adds to mine, the policies of this node's interfaces at
// addrs on network k, each removed client's rules to a server still
// answering it (revocations); none if the VMs cannot be listed.
func (a *Agent) keepRevoked(ctx context.Context, k controller.Key, cidr netip.Prefix, shares *projectShares,
	mine []driver.InterfacePolicy, addrs []netip.Addr, owners map[netip.Addr]string) {
	servers := map[string]bool{}
	for _, m := range shares.servers {
		servers[m.GetMetadata().GetUid()] = true
	}
	var vms []driver.VM
	listed := false
	toServers := map[netip.Addr][]netip.Addr{}
	for i, p := range mine {
		if !servers[p.MachineUID] {
			continue
		}
		if !listed {
			var err error
			if vms, err = a.cfg.Drivers.Hypervisor.VMs(ctx); err != nil {
				// Fail closed: as if no server ran, every removal cut.
				a.cfg.Log.Warn("listing VMs; removed file share clients are cut at once", "network", k.Name, "error", err)
				vms = nil
			}
			listed = true
		}
		var boot time.Time
		if j := slices.IndexFunc(vms, func(v driver.VM) bool { return v.MachineUID == p.MachineUID }); j >= 0 && vms[j].State == driver.VMRunning {
			boot = vms[j].Started
		}
		kept := a.revoking.lingering(k, p.MachineUID, boot, cidr, p.ShareClients, owners, a.cfg.Clock.Now(), a.scheduleNetwork)
		mine[i].ShareClients = append(mine[i].ShareClients, kept...)
		for _, c := range kept {
			toServers[c] = append(toServers[c], addrs[i])
		}
	}
	for i := range mine {
		for _, srv := range toServers[addrs[i]] {
			if !slices.Contains(mine[i].Shares, srv) {
				mine[i].Shares = append(mine[i].Shares, srv)
			}
		}
	}
}

// scheduleNetwork queues network k again after d.
func (a *Agent) scheduleNetwork(k controller.Key, d time.Duration) {
	a.cfg.Clock.AfterFunc(d, func() { a.requeueNetworksOf([]controller.Key{k}) })
}
