package hostnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// routeProto marks the routes the driver adds by no link of its own, the
// unreachable routes of pools announced by static route: every IPv4 route
// of it in the main table is the driver's. iproute2 names none 104.
const routeProto = 104

// routedAcross is the regular chain of the root table that lets a
// connection from a network into another through when both ends are of
// routed pools.
const routedAcross = "routed_across"

// mailPrefixes are the prefixes of the pools that may send mail.
func mailPrefixes(pools []driver.RoutedPool) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range pools {
		if p.AllowMail {
			out = append(out, p.Prefixes...)
		}
	}
	return out
}

// poolPrefixes are every pool's prefixes.
func poolPrefixes(pools []driver.RoutedPool) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range pools {
		out = append(out, p.Prefixes...)
	}
	return out
}

func joinPrefixes(ps []netip.Prefix) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = p.String()
	}
	return strings.Join(s, ", ")
}

// The words a routed pool's rule says of the pool, by which RoutedPools
// reads back what the host keeps nowhere else: how it is announced, and
// whether it sends mail.
const (
	saysStaticRoute = "of a pool announced by static route"
	saysProxyARP    = "of a pool announced by proxy ARP"
	saysMail        = ", sending mail"
)

// routedInRules let new connections from the uplink into a network to the
// pools' addresses, one rule a prefix: only a routed interface's address is
// routed into a network, so only those are let in, and their security
// groups decide. Then, with pools, what goes from a network into another
// jumps to routedAcross.
func routedInRules(uplink string, pools []driver.RoutedPool) []ruleSpec {
	var out []ruleSpec
	for _, p := range driver.NormalRoutedPools(pools) {
		of := saysStaticRoute
		if p.Announce == driver.ProxyARP {
			of = saysProxyARP
		}
		if p.AllowMail {
			of += saysMail
		}
		for _, x := range p.Prefixes {
			out = append(out, ruleSpec{
				says: fmt.Sprintf("new from %s into a network at %s, %s", uplink, x, of),
				exprs: slices.Concat(matchIfname(expr.MetaKeyIIFNAME, uplink), matchIfnamePrefix(expr.MetaKeyOIFNAME, vethPrefix),
					matchCtState(expr.CtStateBitNEW), matchDaddr(x), []expr.Any{&expr.Verdict{Kind: expr.VerdictAccept}}),
			})
		}
	}
	if len(out) > 0 {
		out = append(out, routedJumpRule())
	}
	return out
}

// routedAcrossChains are, with pools, the forward chain's jump for what
// goes from a network into another, and the chain it jumps to, which
// accepts it from a pool's address to a pool's. A NAT network's
// connections come from its transit address, which security groups take
// for the network's own (docs/decisions/endpoint-services.md), so they
// stay out of routed networks.
func routedAcrossChains(pools []driver.RoutedPool) []chainSpec {
	ps := poolPrefixes(driver.NormalRoutedPools(pools))
	if len(ps) == 0 {
		return nil
	}
	var notFrom, notTo []expr.Any
	for _, p := range ps {
		notFrom = append(notFrom, matchSaddrNot(p)...)
		notTo = append(notTo, matchDaddrNot(p)...)
	}
	ret := []expr.Any{&expr.Verdict{Kind: expr.VerdictReturn}}
	return []chainSpec{{
		name: routedAcross, regular: true,
		rules: []ruleSpec{{
			says:  "only from " + joinPrefixes(ps),
			exprs: slices.Concat(notFrom, ret),
		}, {
			says:  "only to " + joinPrefixes(ps),
			exprs: slices.Concat(notTo, ret),
		}, {
			says:  "from a routed pool to a routed pool",
			exprs: []expr.Any{&expr.Verdict{Kind: expr.VerdictAccept}},
		}},
	}}
}

// routedJumpRule sends what goes from a network into another to
// routedAcross.
func routedJumpRule() ruleSpec {
	return ruleSpec{
		says: "from a network into another, to " + routedAcross,
		exprs: slices.Concat(matchIfnamePrefix(expr.MetaKeyIIFNAME, vethPrefix), matchIfnamePrefix(expr.MetaKeyOIFNAME, vethPrefix),
			[]expr.Any{&expr.Verdict{Kind: expr.VerdictJump, Chain: routedAcross}}),
	}
}

// decodeRoutedIn reads a pool's prefix back from a rule of routedInRules,
// and the pool's announce and mail from its comment.
func decodeRoutedIn(r *nftables.Rule) (p netip.Prefix, announce driver.Announce, mail bool, ok bool) {
	c := commentOf(r)
	switch {
	case strings.Contains(c, saysStaticRoute):
		announce = driver.StaticRoute
	case strings.Contains(c, saysProxyARP):
		announce = driver.ProxyARP
	default:
		return netip.Prefix{}, 0, false, false
	}
	mail = strings.Contains(c, saysMail+" [")
	for i, e := range r.Exprs {
		pl, isPayload := e.(*expr.Payload)
		if !isPayload || pl.Base != expr.PayloadBaseNetworkHeader || pl.Offset != 16 || pl.Len != 4 || i+2 >= len(r.Exprs) {
			continue
		}
		b, isBits := r.Exprs[i+1].(*expr.Bitwise)
		cmp, isCmp := r.Exprs[i+2].(*expr.Cmp)
		if !isBits || !isCmp || cmp.Op != expr.CmpOpEq || len(b.Mask) != 4 {
			continue
		}
		a, isAddr := netip.AddrFromSlice(cmp.Data)
		bits, size := net.IPMask(b.Mask).Size()
		if !isAddr || size != 32 {
			continue
		}
		p = netip.PrefixFrom(a, bits)
		return p, announce, mail, p == p.Masked()
	}
	return netip.Prefix{}, 0, false, false
}

// routedPoolsOf reads the pools in force back from conn's root table, none
// without one.
func routedPoolsOf(conn *nftables.Conn) ([]driver.RoutedPool, error) {
	chains, err := conn.ListChainsOfTableFamily(nftables.TableFamilyIPv4)
	if err != nil {
		return nil, fmt.Errorf("listing nft chains: %w", err)
	}
	var pools []driver.RoutedPool
	for _, c := range chains {
		if c.Table.Name != Table || c.Name != "forward" {
			continue
		}
		rules, err := conn.GetRules(c.Table, c)
		if err != nil {
			return nil, fmt.Errorf("listing nft rules: %w", err)
		}
		for _, r := range rules {
			if p, announce, mail, ok := decodeRoutedIn(r); ok {
				pools = append(pools, driver.RoutedPool{Prefixes: []netip.Prefix{p}, Announce: announce, AllowMail: mail})
			}
		}
	}
	return driver.NormalRoutedPools(pools), nil
}

// routedPools reads the pools in force back from the host.
func (d *Driver) routedPools() ([]driver.RoutedPool, error) {
	conn, err := newConn()
	if err != nil {
		return nil, err
	}
	return routedPoolsOf(conn)
}

func (d *Driver) RoutedPools(context.Context) ([]driver.RoutedPool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.routedPools()
}

func (d *Driver) EnsureRoutedPools(_ context.Context, pools []driver.RoutedPool) error {
	if err := driver.CheckRoutedPools(pools); err != nil {
		return err
	}
	pools = driver.NormalRoutedPools(pools)
	d.mu.Lock()
	defer d.mu.Unlock()
	had, err := d.routedPools()
	if err != nil {
		return err
	}
	uids, err := namespaces()
	if err != nil {
		return err
	}
	if len(pools) == 0 && len(uids) == 0 {
		if err := d.deleteRootIfUnused(pools); err != nil {
			return err
		}
	} else {
		if err := d.rewatch(""); err != nil {
			return err
		}
		if err := d.ensureRoot(pools); err != nil {
			return err
		}
	}
	// The proxy entries of the pools gone are the driver's to remove too.
	return d.syncIPv4(pools, poolPrefixes(had))
}

// routedAddrs are the IPv4 addresses of the interfaces on routed networks,
// by network uid; an address two taps hold goes to neither.
func routedAddrs(routed map[string]bool, all []tap) map[string][]netip.Addr {
	holders := map[netip.Addr]int{}
	for _, t := range all {
		if t.ok && routed[t.network] {
			holders[t.meta.Address.Addr()]++
		}
	}
	out := map[string][]netip.Addr{}
	for _, t := range all {
		if a := t.meta.Address.Addr(); t.ok && routed[t.network] && a.Is4() && holders[a] == 1 {
			out[t.network] = append(out[t.network], a)
		}
	}
	return out
}

// routedNetworks are the uids of the routed networks, by their veths'
// aliases.
func (d *Driver) routedNetworks() (map[string]bool, error) {
	links, err := d.root.LinkList()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, l := range links {
		if m, ok := decodeVethMeta(l.Attrs().Alias); ok && isVeth(l) && m.Routed {
			out[m.Network] = true
		}
	}
	return out, nil
}

// syncIPv4 routes each routed interface's IPv4 address from the root
// namespace to its network's veth, via the namespace's end of the transit
// link, has the uplink answer ARP for those of pools announced by proxy
// ARP, and routes the prefixes of pools announced by static route
// nowhere; every other such route and proxy entry goes, those of gone, the
// prefixes of pools no longer in force, too. All of it is derived from
// the veths' and taps' aliases, as syncIPv6's is.
func (d *Driver) syncIPv4(pools []driver.RoutedPool, gone []netip.Prefix) error {
	routed, err := d.routedNetworks()
	if err != nil {
		return err
	}
	var byNet map[string][]netip.Addr
	if len(routed) > 0 {
		all, err := taps()
		if err != nil {
			return err
		}
		byNet = routedAddrs(routed, all)
	}
	links, err := d.root.LinkList()
	if err != nil {
		return err
	}
	for _, l := range links {
		uid, ok := decodeVeth(l.Attrs().Alias)
		if !ok || !isVeth(l) {
			continue
		}
		addrs := byNet[uid]
		p, ok, err := addrOf(d.root, l)
		if err != nil {
			return err
		}
		// A veth with no transit address has no way into its namespace yet.
		if !ok {
			addrs = nil
		}
		if err := ensureRoutes4(d.root, l, addrs, p.Addr().Next()); err != nil {
			return fmt.Errorf("network %s: routes into it: %w", uid, err)
		}
	}
	var static []netip.Prefix
	var proxied []netip.Addr
	for _, p := range pools {
		if p.Announce == driver.StaticRoute {
			static = append(static, p.Prefixes...)
			continue
		}
		for _, addrs := range byNet {
			for _, a := range addrs {
				if slices.ContainsFunc(p.Prefixes, func(x netip.Prefix) bool { return x.Contains(a) }) {
					proxied = append(proxied, a)
				}
			}
		}
	}
	if err := d.ensureUnreachable(static); err != nil {
		return err
	}
	return d.ensureProxies4(proxied, append(poolPrefixes(pools), gone...))
}

// ensureRoutes4 makes the IPv4 /32 routes by link l exactly one to each of
// addrs, via gw.
func ensureRoutes4(h *netlink.Handle, l netlink.Link, addrs []netip.Addr, gw netip.Addr) error {
	routes, err := dumped(func() ([]netlink.Route, error) {
		return h.RouteListFiltered(unix.AF_INET, &netlink.Route{LinkIndex: l.Attrs().Index, Table: unix.RT_TABLE_MAIN},
			netlink.RT_FILTER_OIF|netlink.RT_FILTER_TABLE)
	})
	if err != nil {
		return err
	}
	have := map[netip.Addr]bool{}
	for _, r := range routes {
		p, ok := netip.Prefix{}, false
		if r.Dst != nil {
			p, ok = prefixOf(r.Dst)
		}
		if !ok || p.Bits() != 32 {
			continue
		}
		if slices.Contains(addrs, p.Addr()) && net.IP.Equal(r.Gw, gw.AsSlice()) && !have[p.Addr()] {
			have[p.Addr()] = true
			continue
		}
		if err := h.RouteDel(&r); err != nil && !errors.Is(err, unix.ESRCH) {
			return err
		}
	}
	for _, a := range addrs {
		if have[a] {
			continue
		}
		r := &netlink.Route{LinkIndex: l.Attrs().Index, Dst: ipNet(netip.PrefixFrom(a, 32)), Gw: gw.AsSlice(), Table: unix.RT_TABLE_MAIN}
		if err := h.RouteReplace(r); err != nil {
			return fmt.Errorf("route to %s: %w", a, err)
		}
	}
	return nil
}

// ensureUnreachable makes the root namespace's routes of routeProto exactly
// an unreachable one for each of prefixes.
func (d *Driver) ensureUnreachable(prefixes []netip.Prefix) error {
	have, err := d.unreachable()
	if err != nil {
		return err
	}
	kept := map[netip.Prefix]bool{}
	for _, r := range have {
		p, _ := prefixOf(r.Dst)
		if r.Type == unix.RTN_UNREACHABLE && slices.Contains(prefixes, p) && !kept[p] {
			kept[p] = true
			continue
		}
		if err := d.root.RouteDel(&r); err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("route of %s: %w", p, err)
		}
	}
	for _, p := range prefixes {
		if kept[p] {
			continue
		}
		if err := d.root.RouteReplace(unreachableRoute(p)); err != nil {
			return fmt.Errorf("unreachable route of %s: %w", p, err)
		}
	}
	return nil
}

func unreachableRoute(p netip.Prefix) *netlink.Route {
	return &netlink.Route{Dst: ipNet(p), Type: unix.RTN_UNREACHABLE, Protocol: routeProto, Table: unix.RT_TABLE_MAIN}
}

// unreachable are the root namespace's IPv4 routes of routeProto with a
// destination.
func (d *Driver) unreachable() ([]netlink.Route, error) {
	routes, err := dumped(func() ([]netlink.Route, error) {
		return d.root.RouteListFiltered(unix.AF_INET, &netlink.Route{Table: unix.RT_TABLE_MAIN, Protocol: routeProto},
			netlink.RT_FILTER_TABLE|netlink.RT_FILTER_PROTOCOL)
	})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(routes, func(r netlink.Route) bool { return r.Dst == nil }), nil
}

// ensureProxies4 makes the uplink's IPv4 proxy entries of the prefixes
// exactly one for each of addrs.
func (d *Driver) ensureProxies4(addrs []netip.Addr, prefixes []netip.Prefix) error {
	up, err := d.root.LinkByName(d.cfg.Uplink)
	if err != nil {
		return fmt.Errorf("uplink %s: %w", d.cfg.Uplink, err)
	}
	have, err := d.proxies4(up, prefixes)
	if err != nil {
		return err
	}
	for a := range have {
		if !slices.Contains(addrs, a) {
			if err := d.root.NeighDel(proxyEntry4(up, a)); err != nil && !errors.Is(err, unix.ENOENT) {
				return fmt.Errorf("proxy entry for %s: %w", a, err)
			}
		}
	}
	for _, a := range addrs {
		if !have[a] {
			if err := d.root.NeighAdd(proxyEntry4(up, a)); err != nil && !errors.Is(err, unix.EEXIST) {
				return fmt.Errorf("proxy entry for %s: %w", a, err)
			}
		}
	}
	return nil
}

func proxyEntry4(l netlink.Link, a netip.Addr) *netlink.Neigh {
	return &netlink.Neigh{LinkIndex: l.Attrs().Index, Family: unix.AF_INET, Flags: netlink.NTF_PROXY, IP: a.AsSlice()}
}

// proxies4 are the uplink's IPv4 proxy entries in the prefixes, every one
// of which is the driver's.
func (d *Driver) proxies4(up netlink.Link, prefixes []netip.Prefix) (map[netip.Addr]bool, error) {
	have := map[netip.Addr]bool{}
	if len(prefixes) == 0 {
		return have, nil
	}
	ns, err := dumped(func() ([]netlink.Neigh, error) { return d.root.NeighProxyList(up.Attrs().Index, unix.AF_INET) })
	if err != nil {
		return nil, fmt.Errorf("listing proxy entries of %s: %w", d.cfg.Uplink, err)
	}
	for _, n := range ns {
		a, ok := netip.AddrFromSlice(n.IP)
		if ok && slices.ContainsFunc(prefixes, func(p netip.Prefix) bool { return p.Contains(a.Unmap()) }) {
			have[a.Unmap()] = true
		}
	}
	return have, nil
}

// proxies4Drifted says whether the uplink's IPv4 proxy entries differ from
// the routed interfaces' addresses of pools announced by proxy ARP.
func (d *Driver) proxies4Drifted() (bool, error) {
	pools, err := d.routedPools()
	if err != nil || len(pools) == 0 {
		return false, err
	}
	routed, err := d.routedNetworks()
	if err != nil {
		return false, err
	}
	all, err := taps()
	if err != nil {
		return false, err
	}
	want := map[netip.Addr]bool{}
	for _, addrs := range routedAddrs(routed, all) {
		for _, a := range addrs {
			for _, p := range pools {
				if p.Announce == driver.ProxyARP && slices.ContainsFunc(p.Prefixes, func(x netip.Prefix) bool { return x.Contains(a) }) {
					want[a] = true
				}
			}
		}
	}
	up, err := d.root.LinkByName(d.cfg.Uplink)
	if err != nil {
		return false, err
	}
	have, err := d.proxies4(up, poolPrefixes(pools))
	if err != nil {
		return false, err
	}
	if len(have) != len(want) {
		return true, nil
	}
	for a := range want {
		if !have[a] {
			return true, nil
		}
	}
	return false, nil
}
