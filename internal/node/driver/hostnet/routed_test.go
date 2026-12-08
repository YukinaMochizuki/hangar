package hostnet

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// testPools are a pool announced by static route and one of two prefixes
// announced by proxy ARP that sends mail.
var testPools = []driver.RoutedPool{
	{Prefixes: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/27")}, Announce: driver.StaticRoute},
	{Prefixes: []netip.Prefix{netip.MustParsePrefix("198.18.1.0/24"), netip.MustParsePrefix("198.18.0.0/24")}, Announce: driver.ProxyARP, AllowMail: true},
}

// forwarded is what the root forward chain reads of an IPv4 packet.
type forwarded struct {
	iif, oif     string
	saddr, daddr string
	l4           byte
	dport        uint16
	state        uint32
}

// forward runs p through the forward chain of chains as nftables would,
// jumps included, and says whether it is accepted, by a rule or the
// chain's policy, and whether its connection is marked as a network's.
func forward(t *testing.T, chains []chainSpec, p forwarded) (accepted, marked bool) {
	t.Helper()
	byName := map[string]chainSpec{}
	for _, c := range chains {
		byName[c.name] = c
	}
	name := func(n string) []byte {
		b := make([]byte, unix.IFNAMSIZ)
		copy(b, n)
		return b
	}
	// run runs a chain: done says a verdict ended the packet's way.
	var run func(c chainSpec) (accept, done bool)
	run = func(c chainSpec) (accept, done bool) {
	rules:
		for _, r := range c.rules {
			var reg []byte
			for _, e := range r.exprs {
				switch e := e.(type) {
				case *expr.Meta:
					switch e.Key {
					case expr.MetaKeyIIFNAME:
						reg = name(p.iif)
					case expr.MetaKeyOIFNAME:
						reg = name(p.oif)
					case expr.MetaKeyL4PROTO:
						reg = []byte{p.l4}
					case expr.MetaKeyIIF:
						reg = make([]byte, 4)
					default:
						t.Fatalf("%q: meta %v", r.says, e.Key)
					}
				case *expr.Ct:
					switch {
					case e.SourceRegister && e.Key == expr.CtKeyMARK:
						marked = true
					case e.Key == expr.CtKeySTATE:
						reg = binary.NativeEndian.AppendUint32(nil, p.state)
					case e.Key == expr.CtKeySTATUS, e.Key == expr.CtKeyMARK:
						reg = make([]byte, 4)
					default:
						t.Fatalf("%q: ct %v", r.says, e.Key)
					}
				case *expr.Payload:
					switch {
					case e.Base == expr.PayloadBaseNetworkHeader && e.Offset == 12 && e.Len == 4:
						reg = netip.MustParseAddr(p.saddr).AsSlice()
					case e.Base == expr.PayloadBaseNetworkHeader && e.Offset == 16 && e.Len == 4:
						reg = netip.MustParseAddr(p.daddr).AsSlice()
					case e.Base == expr.PayloadBaseTransportHeader && e.Offset == 2 && e.Len == 2:
						reg = binary.BigEndian.AppendUint16(nil, p.dport)
					default:
						t.Fatalf("%q: payload %+v", r.says, e)
					}
				case *expr.Bitwise:
					out := make([]byte, len(reg))
					for i := range reg {
						out[i] = reg[i]&e.Mask[i] ^ e.Xor[i]
					}
					reg = out
				case *expr.Cmp:
					if eq := bytes.Equal(reg[:len(e.Data)], e.Data); (e.Op == expr.CmpOpEq) != eq {
						continue rules
					}
				case *expr.Range:
					if in := bytes.Compare(reg, e.FromData) >= 0 && bytes.Compare(reg, e.ToData) <= 0; (e.Op == expr.CmpOpEq) != in {
						continue rules
					}
				case *expr.Verdict:
					switch e.Kind {
					case expr.VerdictAccept:
						return true, true
					case expr.VerdictDrop:
						return false, true
					case expr.VerdictReturn:
						return false, false
					case expr.VerdictJump:
						if accept, done := run(byName[e.Chain]); done {
							return accept, true
						}
						continue rules
					}
				case *expr.Immediate:
				default:
					t.Fatalf("%q: expression %T", r.says, e)
				}
			}
		}
		return false, false
	}
	accept, done := run(byName["forward"])
	return accept || !done, marked
}

// TestTheRootLetsRoutedAddressesIn: with pools, a new connection from the
// uplink into a network to a pool's address is let in, for the security
// groups to judge, and to no other; from a network into another, only from
// a pool's address to a pool's, so a NAT network, which comes from its
// transit address, stays out of routed ones; mail leaves only from a pool
// that may send it; and only what leaves from the transit range is marked
// for the NAT log. Without pools, nothing of it.
func TestTheRootLetsRoutedAddressesIn(t *testing.T) {
	with := rootChains("eth0", netip.Addr{}, netip.Addr{}, testPools)
	without := rootChains("eth0", netip.Addr{}, netip.Addr{}, nil)
	const (
		veth, other = vethPrefix + "000000000001", vethPrefix + "000000000002"
		tcp         = unix.IPPROTO_TCP
		isNew       = expr.CtStateBitNEW
		reply       = expr.CtStateBitESTABLISHED
	)
	for _, c := range []struct {
		what                string
		p                   forwarded
		withPools, noPools  bool
		markedWith, marked0 bool
	}{
		{"new from the uplink to a pool's address", forwarded{"eth0", veth, "192.0.2.9", "203.0.113.5", tcp, 22, isNew}, true, false, false, false},
		{"new from the uplink to another pool's", forwarded{"eth0", veth, "192.0.2.9", "198.18.1.5", tcp, 22, isNew}, true, false, false, false},
		{"new from the uplink to no pool's address", forwarded{"eth0", veth, "192.0.2.9", "10.0.0.5", tcp, 22, isNew}, false, false, false, false},
		{"new from another link to a pool's address", forwarded{"eth1", veth, "192.0.2.9", "203.0.113.5", tcp, 22, isNew}, false, false, false, false},
		{"a reply from the uplink", forwarded{"eth0", veth, "192.0.2.9", "10.0.0.5", tcp, 22, reply}, true, true, false, false},
		{"from a pool's address to another's", forwarded{veth, other, "203.0.113.5", "198.18.0.9", tcp, 22, isNew}, true, false, false, false},
		{"from a transit address to a pool's", forwarded{veth, other, "100.64.0.3", "203.0.113.5", tcp, 22, isNew}, false, false, false, false},
		{"from a pool's address to a NAT network", forwarded{veth, other, "203.0.113.5", "10.1.0.5", tcp, 22, isNew}, false, false, false, false},
		{"a pool's out of the uplink", forwarded{veth, "eth0", "203.0.113.5", "192.0.2.9", tcp, 443, isNew}, true, true, false, false},
		{"a NAT network's out of the uplink", forwarded{veth, "eth0", "100.64.0.3", "192.0.2.9", tcp, 443, isNew}, true, true, true, true},
		{"mail from a pool without mail", forwarded{veth, "eth0", "203.0.113.5", "192.0.2.9", tcp, 25, isNew}, false, false, false, false},
		{"mail from a pool with mail", forwarded{veth, "eth0", "198.18.0.9", "192.0.2.9", tcp, 465, isNew}, true, false, false, false},
		{"mail from a NAT network", forwarded{veth, "eth0", "100.64.0.3", "192.0.2.9", tcp, 25, isNew}, false, false, false, false},
	} {
		if got, marked := forward(t, with, c.p); got != c.withPools || marked != c.markedWith {
			t.Errorf("with pools, %s: accepted %t, marked %t; want %t, %t", c.what, got, marked, c.withPools, c.markedWith)
		}
		if got, marked := forward(t, without, c.p); got != c.noPools || marked != c.marked0 {
			t.Errorf("without pools, %s: accepted %t, marked %t; want %t, %t", c.what, got, marked, c.noPools, c.marked0)
		}
	}
}

// TestRoutedRootRulesAreBounded: the root table grows by a rule a pool
// prefix and four more, whatever the networks; its other chains are as
// without pools; and another pool, announce or mail is another comment,
// so the table is written again.
func TestRoutedRootRulesAreBounded(t *testing.T) {
	without := rootChains("eth0", netip.Addr{}, netip.Addr{}, nil)
	with := rootChains("eth0", netip.Addr{}, netip.Addr{}, testPools)
	if n, m := len(comments(t, with)), len(comments(t, without)); n != m+3+4 {
		t.Errorf("%d root rules with three pool prefixes, want %d", n, m+3+4)
	}
	for _, name := range []string{"prerouting", "postrouting", "input"} {
		of := func(cs []chainSpec) []string {
			i := slices.IndexFunc(cs, func(c chainSpec) bool { return c.name == name })
			return comments(t, []chainSpec{cs[i]})
		}
		if !slices.Equal(of(with), of(without)) {
			t.Errorf("%s changes with pools: %q", name, of(with))
		}
	}
	rules := forwardOf(t, with).rules
	replies := slices.IndexFunc(rules, func(r ruleSpec) bool { return r.says == "only replies into a network" })
	jump := slices.IndexFunc(rules, func(r ruleSpec) bool { return strings.Contains(r.says, routedAcross) })
	if jump < 0 || jump > replies {
		t.Errorf("the jump to %s is rule %d, after %d, the drop of all but replies", routedAcross, jump, replies)
	}

	base := comments(t, with)
	for what, pools := range map[string][]driver.RoutedPool{
		"another prefix":   {testPools[0], {Prefixes: []netip.Prefix{netip.MustParsePrefix("198.18.2.0/24")}, Announce: driver.ProxyARP, AllowMail: true}},
		"another announce": {testPools[0], {Prefixes: testPools[1].Prefixes, Announce: driver.StaticRoute, AllowMail: true}},
		"no mail":          {testPools[0], {Prefixes: testPools[1].Prefixes, Announce: driver.ProxyARP}},
	} {
		other := comments(t, rootChains("eth0", netip.Addr{}, netip.Addr{}, pools))
		if slices.Equal(other, base) {
			t.Errorf("pools of %s share every comment", what)
		}
	}
}

// snatOut runs a packet from saddr leaving by oif, on a connection marked
// mark, through the postrouting chain of chains, and says what source it
// is NATed to, if any.
func snatOut(t *testing.T, chains []chainSpec, oif, saddr string, mark uint32) (netip.Addr, bool) {
	t.Helper()
	i := slices.IndexFunc(chains, func(c chainSpec) bool { return c.name == "postrouting" })
	if i < 0 {
		return netip.Addr{}, false
	}
rules:
	for _, r := range chains[i].rules {
		var reg []byte
		regs := map[uint32][]byte{}
		for _, e := range r.exprs {
			switch e := e.(type) {
			case *expr.Meta:
				if e.Key != expr.MetaKeyOIFNAME {
					t.Fatalf("%q: meta %v", r.says, e.Key)
				}
				reg = make([]byte, unix.IFNAMSIZ)
				copy(reg, oif)
			case *expr.Ct:
				if e.Key != expr.CtKeyMARK || e.SourceRegister {
					t.Fatalf("%q: ct %v", r.says, e.Key)
				}
				reg = binary.NativeEndian.AppendUint32(nil, mark)
			case *expr.Payload:
				if e.Offset != 12 {
					t.Fatalf("%q: payload %+v", r.says, e)
				}
				reg = netip.MustParseAddr(saddr).AsSlice()
			case *expr.Bitwise:
				out := make([]byte, len(reg))
				for i := range reg {
					out[i] = reg[i]&e.Mask[i] ^ e.Xor[i]
				}
				reg = out
			case *expr.Cmp:
				if eq := bytes.Equal(reg[:len(e.Data)], e.Data); (e.Op == expr.CmpOpEq) != eq {
					continue rules
				}
			case *expr.Immediate:
				regs[e.Register] = e.Data
			case *expr.NAT:
				a, _ := netip.AddrFromSlice(regs[e.RegAddrMin])
				return a, e.Type == expr.NATTypeSourceNAT
			default:
				t.Fatalf("%q: expression %T", r.says, e)
			}
		}
	}
	return netip.Addr{}, false
}

// TestARoutedNamespaceNATsOnlyEndpoints: a routed network's namespace has
// the same filter as a NAT network's, and NATs to its transit address only
// what its endpoint table marked, so a service sees an endpoint's
// connection from a routed network as from a NAT one; what else leaves it
// keeps the machine's address.
func TestARoutedNamespaceNATsOnlyEndpoints(t *testing.T) {
	cidr, transit := netip.MustParsePrefix("203.0.113.0/28"), netip.MustParseAddr("100.64.0.1")
	routed, nat := nsChains(cidr, transit, true), nsChains(cidr, transit, false)
	if !slices.Equal(comments(t, routed[:1]), comments(t, nat[:1])) {
		t.Errorf("a routed namespace filters %q, a NAT one %q", comments(t, routed[:1]), comments(t, nat[:1]))
	}
	if n := len(comments(t, routed)); n != 4 {
		t.Errorf("%d rules in a routed namespace, want 4", n)
	}
	for _, c := range []struct {
		what     string
		chains   []chainSpec
		oif      string
		mark     uint32
		natsToIt bool
	}{
		{"a routed network's own connection", routed, nsUplink, 0, false},
		{"a routed network's connection with the forwards' mark", routed, nsUplink, forwardMark, false},
		{"a routed network's endpoint connection", routed, nsUplink, endpointMark, true},
		{"a routed network's endpoint connection to the bridge", routed, nsBridge, endpointMark, false},
		{"a NAT network's own connection", nat, nsUplink, 0, true},
		{"a NAT network's endpoint connection", nat, nsUplink, endpointMark, true},
	} {
		to, ok := snatOut(t, c.chains, c.oif, "203.0.113.2", c.mark)
		if ok != c.natsToIt || (ok && to != transit) {
			t.Errorf("%s: NATed %t to %s, want %t to %s", c.what, ok, to, c.natsToIt, transit)
		}
	}
	// Another transit address is another rule, so the table is written again.
	if slices.Equal(comments(t, routed), comments(t, nsChains(cidr, netip.MustParseAddr("100.64.0.3"), true))) {
		t.Error("routed namespace rules for two transit addresses share every comment")
	}
}

// TestRoutedPoolsReadBack: the pools written into the root table are read
// back from it as NormalRoutedPools puts them; with none, none.
func TestRoutedPoolsReadBack(t *testing.T) {
	k := &fakeKernel{commits: true}
	conn, err := nftables.New(nftables.WithTestDial(k.dial(t)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := routedPoolsOf(conn); err != nil || got != nil {
		t.Errorf("no table reads back as %+v (%v)", got, err)
	}
	for _, pools := range [][]driver.RoutedPool{testPools, nil, {testPools[1]}} {
		if err := ensureTable(conn, nftables.TableFamilyIPv4, rootChains("eth0", netip.Addr{}, netip.Addr{}, pools)); err != nil {
			t.Fatal(err)
		}
		got, err := routedPoolsOf(conn)
		if err != nil {
			t.Fatal(err)
		}
		if want := driver.NormalRoutedPools(pools); !slices.EqualFunc(got, want, func(a, b driver.RoutedPool) bool {
			return slices.Equal(a.Prefixes, b.Prefixes) && a.Announce == b.Announce && a.AllowMail == b.AllowMail
		}) {
			t.Errorf("pools %+v read back as %+v", want, got)
		}
	}
}

// TestRoutedAddrs: only a routed network's interfaces' addresses are
// routed, and one two of them hold goes to neither.
func TestRoutedAddrs(t *testing.T) {
	at := func(network, addr string) tap {
		return tap{network: network, ok: true, meta: tapMeta{Machine: "m-" + addr, Name: "eth0", Address: netip.MustParsePrefix(addr + "/24")}}
	}
	got := routedAddrs(map[string]bool{"r1": true, "r2": true}, []tap{
		at("r1", "203.0.113.2"), at("r1", "203.0.113.3"), at("r2", "203.0.113.3"), at("r2", "198.18.0.2"),
		at("nat", "10.0.0.2"), {network: "r1", meta: tapMeta{Address: netip.MustParsePrefix("203.0.113.9/24")}},
	})
	want := map[string][]netip.Addr{"r1": {netip.MustParseAddr("203.0.113.2")}, "r2": {netip.MustParseAddr("198.18.0.2")}}
	if len(got) != len(want) || !slices.Equal(got["r1"], want["r1"]) || !slices.Equal(got["r2"], want["r2"]) {
		t.Errorf("routed addresses %v, want %v", got, want)
	}
}

// TestARoutedVethReadsBack: a routed network's veth alias says so, and one
// of a NAT network, as written before networks could be routed, reads as
// not routed.
func TestARoutedVethReadsBack(t *testing.T) {
	a, err := encodeAlias(vethMeta{Network: "n1", Routed: true})
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := decodeVethMeta(a); !ok || m != (vethMeta{Network: "n1", Routed: true}) {
		t.Errorf("alias %s reads back as %+v %t", a, m, ok)
	}
	if m, ok := decodeVethMeta(`{"network":"n1"}`); !ok || m.Routed {
		t.Errorf("a NAT network's alias reads back as %+v %t", m, ok)
	}
	if uid, ok := decodeVeth(a); !ok || uid != "n1" {
		t.Errorf("alias %s reads as network %q %t", a, uid, ok)
	}
}

// prerouted runs a packet in by iif from saddr, whose route back goes out
// by back, through the prerouting chain of chains, and says whether it is
// dropped.
func prerouted(t *testing.T, chains []chainSpec, iif, saddr, back string) bool {
	t.Helper()
	i := slices.IndexFunc(chains, func(c chainSpec) bool { return c.name == "prerouting" })
rules:
	for _, r := range chains[i].rules {
		var reg []byte
		for _, e := range r.exprs {
			switch e := e.(type) {
			case *expr.Meta:
				if e.Key != expr.MetaKeyIIFNAME {
					t.Fatalf("%q: meta %v", r.says, e.Key)
				}
				reg = make([]byte, unix.IFNAMSIZ)
				copy(reg, iif)
			case *expr.Fib:
				switch {
				case e.ResultOIFNAME:
					reg = make([]byte, unix.IFNAMSIZ)
					copy(reg, back)
				case e.ResultOIF:
					// The strict reverse-path check of what comes in by a
					// network: only routed back out of iif passes.
					reg = make([]byte, 4)
					if back == iif {
						reg[0] = 1
					}
				}
			case *expr.Payload:
				reg = netip.MustParseAddr(saddr).AsSlice()
			case *expr.Bitwise:
				out := make([]byte, len(reg))
				for i := range reg {
					out[i] = reg[i]&e.Mask[i] ^ e.Xor[i]
				}
				reg = out
			case *expr.Cmp:
				if eq := bytes.Equal(reg[:len(e.Data)], e.Data); (e.Op == expr.CmpOpEq) != eq {
					continue rules
				}
			case *expr.Verdict:
				if e.Kind == expr.VerdictDrop {
					return true
				}
				continue rules
			default:
				t.Fatalf("%q: expression %T", r.says, e)
			}
		}
	}
	return false
}

// TestNoRoutedSourceComesInByTheUplink: what comes in by the uplink from
// an address routed back into a network, a routed interface's, is dropped
// before conntrack, as one from the transit range is, so no host of the
// company network passes as a routed machine in a group's peers; what is
// routed back out of the uplink passes, and a network's own sends are
// judged by the reverse-path check alone.
func TestNoRoutedSourceComesInByTheUplink(t *testing.T) {
	veth := vethPrefix + "000000000001"
	for _, pools := range [][]driver.RoutedPool{nil, testPools} {
		chains := rootChains("eth0", netip.Addr{}, netip.Addr{}, pools)
		for _, c := range []struct {
			what, iif, saddr, back string
			dropped                bool
		}{
			{"a routed address in by the uplink", "eth0", "203.0.113.5", veth, true},
			{"a company host in by the uplink", "eth0", "192.0.2.9", "eth0", false},
			{"a transit address in by the uplink", "eth0", "100.64.0.3", veth, true},
			{"a routed address from its own network", veth, "203.0.113.5", veth, false},
			{"a routed address from another network", vethPrefix + "000000000002", "203.0.113.5", veth, true},
			{"a routed address in by another link", "eth1", "203.0.113.5", veth, false},
		} {
			if got := prerouted(t, chains, c.iif, c.saddr, c.back); got != c.dropped {
				t.Errorf("pools %v, %s: dropped %t, want %t", pools, c.what, got, c.dropped)
			}
		}
	}
}

// TestUplinkGateways: the gateways of the routes by the uplink, multipath
// ones' included, and none of another link's.
func TestUplinkGateways(t *testing.T) {
	got := gatewaysBy([]netlink.Route{
		{LinkIndex: 2, Gw: net.ParseIP("192.0.2.1")},
		{LinkIndex: 2},
		{LinkIndex: 3, Gw: net.ParseIP("192.0.2.9")},
		{MultiPath: []*netlink.NexthopInfo{{LinkIndex: 2, Gw: net.ParseIP("192.0.2.2")}, {LinkIndex: 3, Gw: net.ParseIP("192.0.2.3")}}},
		{LinkIndex: 2, Gw: net.ParseIP("192.0.2.1"), Table: 100},
	}, 2)
	want := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}
	if !slices.Equal(got, want) {
		t.Errorf("gateways %v, want %v", got, want)
	}
}
