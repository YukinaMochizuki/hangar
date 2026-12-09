# Routed networks: machines hold a company network's IPv4 directly

Status: accepted, 2026-12.

## Context

Hangar may run inside a company network. People there want a machine's
eth0 to hold an address of that network directly, with no NAT, so the
company's other hosts reach it as they reach any other, and want to set
this up from the console.

Every network so far is NATed (`networking.md`): each has its own
namespace, IPv4 leaves through two NATs (the namespace maps the range to
its transit address, the root namespace maps 100.64.0.0/10 to the host's
address), and the root table `ip hangar` drops everything into a network
but replies. Public IPv6 is the one path with no NAT that the outside may
open connections on: the apiserver hands out a /128, the root namespace
routes each /128 to its network's `hnv*` and answers neighbour
solicitations for it on the uplink (proxy NDP), and the receiving
interface's security groups decide on a new connection. This decision
carries that shape over to IPv4, as a new kind of network: **routed**.

Not taken:

- **Bridging the uplink, or a VLAN of it, into `hn-br`.** It goes around
  the root table's default deny; Hangar's DHCP would answer on the
  company's L2 beside the company's own; the guarantee that a tap only
  receives its own unicast would need rethinking; and the company's
  switches, with port security or 802.1X, are likely to refuse many MACs
  behind one port.
- **One-to-one NAT**, as an Elastic IP: the machine does not see the
  address, so it does not hold it.
- **The ranges as a field of `Node`**, beside its IPv6 prefix: a node is
  written by the system alone, one range used by many nodes would be
  written on each, and there would be no place for who may draw from it.

## Decision

- **A `Network` is NAT or ROUTED**, by `spec.routing`
  (`NETWORK_ROUTING_NAT`, `NETWORK_ROUTING_ROUTED`; unset is NAT, so every
  network made before is unchanged). A ROUTED network names the
  `IPv4Pool` its range is drawn from in `spec.ipv4_pool`, which only a
  ROUTED network sets. Both are immutable, as `spec.ipv4_cidr` is; NAT
  and unset count as one routing there, so an older network applied again
  with `NETWORK_ROUTING_NAT`, or a NAT one with routing left out, is
  accepted, stored as applied. The
  `default` network is always NAT.
- **A routed network's range is its pool's.** It is a range of /16 to /29
  inside one of the pool's `spec.cidrs`, private or not, and overlaps no
  other routed network's, in any project, those being deleted included,
  since one keeps its range until it is gone. The user chooses the range,
  as for a NAT network; the apiserver checks and never picks one (the
  console suggests the first free block of the size asked for). NAT
  networks keep their rules: a private range of /16 to /28, which may
  overlap any other. IPv6 is unchanged: a routed network's interfaces get a
  public /128 as any other's. A project move, which stays in its tenant,
  takes routed networks as it takes NAT ones.
- **`IPv4Pool` is a global kind of group `network`**, the platform
  administrator's, as `MachineSize` and `Image` are: `display_name`;
  `cidrs`, what the company set aside for Hangar; `announce`, how the
  company network reaches them (below); `nodes`, those whose uplink reaches
  it; `tenants`, those that may draw from it; and `allow_mail`. Its status
  lists the ranges routed networks hold (`allocated`, ranges alone, never
  whose), counts `free_addresses`, and carries a `Ready` condition. No
  pool exists until an
  administrator applies one, and the console offers routed networks only
  while one is usable.
- **Only `platform.root` applies or deletes a pool**
  (`network.ipv4pools.apply`, `.delete`, held at the platform as
  `MachineSize`'s are). The people of a tenant a pool lists, anywhere in
  the tenant, get, list and watch it, which the console's create form needs
  to suggest free ranges (the kind's `readableBy`). Of `spec.tenants`
  they read only the tenants through which they read the pool, those
  they are in: a person of two tenants sees which of theirs a pool
  serves, and no one learns of a tenant not theirs that shares it. Root
  and node agents read the whole list, and node agents read every pool.
- **A pool's admission**: each range is an IPv4 range of /8 to /29; no two
  pools' ranges overlap; none touches 0.0.0.0/8, 100.64.0.0/10 (the
  transit links), 127.0.0.0/8, 169.254.0.0/16 (the metadata service) or
  224.0.0.0/3 (multicast and above); `announce` is set, and a STATIC_ROUTE
  pool names exactly one node; a tenant newly listed exists.
- **A pool in use neither shrinks nor goes.** A change that would leave any
  routed network's range outside the pool, or deleting a pool any routed
  network draws from, being deleted or not, is refused, naming the
  project/network of each, as a network with machines on it cannot be
  deleted. To shrink a pool, delete those networks first. Likewise its
  `nodes` may not leave out the node of a placed machine, live or being
  deleted, with an interface on one of its routed networks, as naming
  nodes where it named none, or moving a STATIC_ROUTE pool to another
  node, would: the refusal names each machine (project/kind/name) and its
  node, and the machine goes first, since a machine never moves. Taking a
  tenant off `tenants` leaves its networks as they are; it only makes no
  more.
- **Who may make a routed network is the pool's to say.** `tenant.owner`
  holds every permission in its tenant, so a permission of its own at the
  tenant would stop no one. Instead, whoever may apply networks in a
  project whose tenant the pool lists may make a routed network from it,
  and `platform.root` from any pool; an empty list lets only
  `platform.root`. Anyone else is refused with PermissionDenied naming the
  pool, whether or not it exists. No plan limits routed addresses for now.
- **Pool, network and machine checks hold one lock.** Every apply and
  delete of a pool, every apply of a ROUTED network and of a placed
  machine, and every project move hold the apiserver's `ipv4Pools` lock
  from their checks to their write, so no two routed networks take one
  range, none is made from a pool being deleted, no pool shrinks from
  under one being made, and no pool leaves out a node as a machine of its
  networks is placed or lands there.
- **Routed machines run on the pool's nodes.** A machine with any
  interface on a routed network is placed only on a node every such
  network's pool names; a PROXY_ARP pool naming none leaves every node.
  With no fit its `MachineScheduled` condition is False and says which pool
  and which nodes. A machine already placed never moves, so admission
  refuses it an interface on a routed network whose pool leaves out its
  node, naming the pool and the node: its Container or VirtualMachine
  reports `MachineRefused`, as for a disk on another node
  (`container-volumes.md`). A project move refuses a placed machine whose
  interfaces would land on such a network of the target project.
- **How the company network reaches a pool is the pool's `announce`**:
  - **STATIC_ROUTE**: the company router routes the pool's ranges to one
    node's uplink address. That node adds an `unreachable` route in the
    root namespace for each range, of route protocol 104, by which the
    driver knows its own, so a packet for an address in no use is
    answered with ICMP unreachable rather than looping between the node and
    the router. One pool is one node; more nodes take a pool each. The
    node reports that address, the router's next hop, as
    `NodeStatus.uplink_ipv4`: its `--public-ipv4` when its uplink holds
    it, else the uplink's first global IPv4, never the shared address nor
    any other no longer preferred; read at each heartbeat and as soon as
    the network driver sees it change, empty while there is none.
  - **PROXY_ARP**: the ranges are part of the company LAN the nodes'
    uplinks are on, kept out of its DHCP range. A node adds an uplink proxy
    neighbour entry (`ip neigh add proxy`, by netlink) for each live /32 on
    it, re-checked every 5 s as proxy NDP is. Nodes on one L2 share a pool.
    It has no `unreachable` routes, which would keep the host from routed
    addresses on another node.
- **On the node**, the agent watches the pools that name it, or name no
  node, and hands their ranges, `announce` and `allow_mail` to the driver.
  The driver keeps no state, so a network's routing is read back from the
  host, from its veth's link alias, and the pools in force from the root
  table's rules, which stays while it holds any; pools of the same
  `announce` and `allow_mail` read back as one:
  - A routed network's namespace does not SNAT its range out of `hn-up`:
    its one SNAT rule takes what its endpoint table marked to its transit
    address, so a service sees a routed network's endpoint connections as
    a NAT network's (`endpoint-services.md`); its prerouting rules and
    `inet hangar_limit` stay.
  - In the root namespace each live routed /32 is routed through the
    network's transit address to its `hnv*`, derived from the taps' aliases
    as each /128 is; with PROXY_ARP it also has an uplink proxy entry.
  - Root `ip hangar` stays bounded by the pools' ranges, never by
    networks: forward accepts a new connection from the uplink into `hnv*`
    for a pool address, one rule a range, before "only replies into a
    network", so only live addresses, the only ones routed to a `hnv*`,
    are let in, and their security groups decide, as for IPv6; from
    `hnv*` into `hnv*` it jumps to the regular chain `routed_across`,
    which returns what is not from a pool address, returns what is not to
    one, and accepts the rest, so routed networks on one host reach each
    other as their groups allow; the mail rules drop TCP 25 and 465
    from `hnv*` unless the source is in a pool that sets `allow_mail`; and
    the NAT log's mark is set only for a source in 100.64.0.0/10, since
    routed traffic is not NATed, as IPv6 is not logged. Postrouting and
    input are unchanged: the SNATs match only 100.64.0.0/10. In
    prerouting the strict reverse-path check passes on the /32 routes, a
    source of 100.64.0.0/10 from the uplink is still dropped, and so is a
    source from the uplink that is routed back out of an `hnv*` link, a
    live routed address, which a group's peer trusts as its machine's: a
    company host cannot send as one. Public IPv6 has no such check yet: a
    host on the uplink's link can send as a live /128.
  - A pool must hold no company host's address, the router's least: the
    driver refuses an interface at the host's own uplink address or at a
    gateway of its routes by the uplink, whose /32 would take the host's
    way to it; any other company host in a pool is out of reach of the
    host and its machines, a static route's pool being routed nowhere but
    to the addresses in use, and an address in use to its machine.
  - A NAT network still cannot reach a routed address on the same host:
    its traffic arrives from a transit address, which a group's `network`
    peer trusts as a network endpoint's (`endpoint-services.md`), so letting
    it in would let it past groups that trust only the project. It is the
    same kind of gap as a host's machines not reaching a port forward at
    their own host's shared address.
  - The host needs IPv4 forwarding, which it has. PROXY_ARP needs no
    sysctl for the uplink's proxy entries: the kernel answers ARP from one
    with forwarding on, as the testbed's routed test checks.
- **The rest is unchanged.** DHCP hands out the address and gateway as for
  any network; the resolver forwards to the node's `--dns-upstreams`, which
  a company deployment points at the company's DNS; metadata, bindings and
  security groups are as before. The `default` security group admits only
  its own members, so the company's hosts reach a routed machine only once
  a rule lets them, such as `10.0.0.0/8 TCP 22`; the console says so where
  routed networks are made and shown.
- **The console** adds Platform › IPv4 pools (a list, a pool's page, which
  shows the administrator whose each allocated range is, and a form), an
  addressing choice on New network (Private, NAT, the default, or Company
  network, routed, with a pool and a size and the first free block
  suggested) shown only when the project's tenant may use a pool, a
  "Routed · <pool>" mark on networks, and a "company network" tag beside a
  routed interface's IPv4.

## Consequences

- A company deployment gets addresses its other hosts reach, with no NAT,
  and the same default deny: nothing reaches a routed machine but what its
  security groups admit.
- A routed network lives on one node, as every network does; on-link
  traffic between parts of one routed network on several nodes is not
  built. DNS upstreams stay a node flag rather than a console setting, and
  plans do not limit routed addresses.
- An admin who must shrink a pool first deletes the networks in the way,
  which means their machines first.
- The API, admission, pool status and scheduling are proven by the
  apiserver's tests (`internal/apiserver/ipv4pools_test.go`); the node side
  by the driver's rule tests, the driver conformance, and the L4 testbed
  against an emulated company router in both modes: the machine holds its
  LAN address, both sides reach each other, its groups decide what comes
  in, and an address given back stops answering (`testing-strategy.md`).
