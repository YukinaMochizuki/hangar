// An in-memory API for the IPv4 pools pages' tests, as a platform
// administrator reads it: two pools (corp-tw, a static route to node-1,
// with two routed networks drawn from it in two tenants' projects, and
// lab-lan, proxy ARP on every node, unused), three nodes with their uplink
// addresses, those projects and tenants, and the machines on the routed
// networks. Gets, Applies and Deletes answer from a server copy of the
// pools, which a test may make newer than the list; an Apply at another
// resource version is refused with Aborted, a create-only one of a name
// held with AlreadyExists, as the apiserver does. Documentation addresses
// stand in for the company's.

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError, type ConnectRouter } from "@connectrpc/connect";
import { MachineSchema, MachineService } from "@hangar/api/hangar/compute/v1alpha1/machine_pb";
import { NodeSchema, NodeService } from "@hangar/api/hangar/compute/v1alpha1/node_pb";
import { AccountService } from "@hangar/api/hangar/iam/v1alpha1/account_pb";
import { ConditionStatus } from "@hangar/api/hangar/meta/v1/meta_pb";
import { IPv4PoolSchema, IPv4PoolService, Ipv4PoolAnnounce, type IPv4Pool } from "@hangar/api/hangar/network/v1alpha1/ipv4_pool_pb";
import { NetworkRouting, NetworkSchema, NetworkService, type Network } from "@hangar/api/hangar/network/v1alpha1/network_pb";
import { ProjectSchema, ProjectService } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { TenantSchema, TenantService } from "@hangar/api/hangar/tenancy/v1alpha1/tenant_pb";
import { fakeApi } from "@/test/harness";
import { kindOn } from "@/test/network-api";

export const pools = (): IPv4Pool[] => [
  create(IPv4PoolSchema, {
    metadata: { name: "corp-tw", uid: "p-1", resourceVersion: 5n, createTime: { seconds: 1796720000n } },
    spec: { displayName: "Taipei office", cidrs: ["198.51.100.0/24"], announce: Ipv4PoolAnnounce.STATIC_ROUTE, nodes: ["node-1"], tenants: ["acme", "lab"] },
    status: {
      allocated: ["198.51.100.0/26", "198.51.100.64/27"],
      freeAddresses: 160n,
      conditions: [{ type: "Ready", status: ConditionStatus.TRUE, reason: "Counted", message: "2 routed networks hold 96 of 256 addresses" }],
    },
  }),
  create(IPv4PoolSchema, {
    metadata: { name: "lab-lan", uid: "p-2", resourceVersion: 6n },
    spec: { displayName: "Lab LAN", cidrs: ["192.0.2.64/26"], announce: Ipv4PoolAnnounce.PROXY_ARP, allowMail: true },
    status: { freeAddresses: 64n },
  }),
];

const routed = (project: string, name: string, cidr: string, pool: string) =>
  create(NetworkSchema, { metadata: { name, project }, spec: { ipv4Cidr: cidr, routing: NetworkRouting.ROUTED, ipv4Pool: pool } });

/** Every project's networks: two drawn from corp-tw, a NAT one, and one from another pool. */
export const allNetworks = (): Network[] => [
  routed("acme-web", "office", "198.51.100.0/26", "corp-tw"),
  routed("lab-ci", "runners", "198.51.100.64/27", "corp-tw"),
  create(NetworkSchema, { metadata: { name: "default", project: "acme-web" }, spec: { ipv4Cidr: "10.0.0.0/24" } }),
  routed("lab-ci", "bench", "192.0.2.64/28", "other"),
];

/** A Machine of a container, its interfaces on the networks named. */
const machine = (project: string, owner: string, ...networks: string[]) =>
  create(MachineSchema, {
    metadata: { name: `${owner}-x1`, project, ownerReferences: [{ kind: "Container", name: owner, controller: true }] },
    spec: { interfaces: networks.map((network, i) => ({ name: `eth${i}`, network })) },
  });

/** A node with its own address on its uplink, none for ""; its shared IPv4 is never the next hop. */
const node = (name: string, uplinkIpv4: string, site: string) =>
  create(NodeSchema, { metadata: { name }, status: { uplinkIpv4, sharedIpv4: "192.0.2.250", placement: { region: "Taipei", site }, conditions: [{ type: "Ready", status: ConditionStatus.TRUE }] } });

export type PoolOverrides = Partial<{
  /** TestPermissions' answer at the platform; unset, the caller holds every permission asked. */
  perms: string[];
  listIPv4Pools: () => unknown;
  listNetworks: () => unknown;
  /** What the server holds, when it differs from the list (newer, say). */
  server: IPv4Pool[];
  del: (req: { name: string }) => unknown;
}>;

export type PoolApi = ReturnType<typeof fakeApi> & { server: IPv4Pool[] };

export function poolApi(o: PoolOverrides = {}): PoolApi {
  const server = o.server ?? pools();
  const kind = kindOn(IPv4PoolSchema, server);
  const api = fakeApi((r: ConnectRouter) => {
    r.service(IPv4PoolService, {
      listIPv4Pools: (() => (o.listIPv4Pools ? o.listIPv4Pools() : { items: pools() })) as never,
      getIPv4Pool: (req) => ({ ipv4Pool: kind.get(req.name) }),
      applyIPv4Pool: ((req: { ipv4Pool: IPv4Pool; createOnly: boolean }) => {
        const { stored, created } = kind.apply(req.ipv4Pool, req.createOnly);
        return { ipv4Pool: stored, created };
      }) as never,
      deleteIPv4Pool: ((req: { name: string }) => {
        if (o.del) return o.del(req);
        if (!server.some((p) => p.metadata?.name === req.name)) throw new ConnectError(`${req.name} not found`, Code.NotFound);
        return {};
      }) as never,
    });
    r.service(NetworkService, { listNetworks: (() => (o.listNetworks ? o.listNetworks() : { items: allNetworks() })) as never });
    r.service(MachineService, {
      listMachines: () => ({
        items: [machine("acme-web", "web", "office"), machine("acme-web", "api", "office", "default"), machine("lab-ci", "runner", "runners")],
      }),
    });
    r.service(NodeService, { listNodes: () => ({ items: [node("node-1", "203.0.113.11", "TPE-A"), node("node-2", "203.0.113.12", "TPE-A"), node("node-3", "", "TPE-B")] }) });
    r.service(ProjectService, {
      listProjects: () => ({
        items: [
          create(ProjectSchema, { metadata: { name: "acme-web" }, spec: { tenant: "acme" } }),
          create(ProjectSchema, { metadata: { name: "lab-ci" }, spec: { tenant: "lab" } }),
        ],
      }),
    });
    r.service(TenantService, {
      listTenants: () => ({ items: ["acme", "lab", "studio"].map((name) => create(TenantSchema, { metadata: { name } })) }),
    });
    r.service(AccountService, {
      testPermissions: ((req: { permissions: string[] }) => ({ permissions: o.perms ? req.permissions.filter((p) => o.perms!.includes(p)) : req.permissions })) as never,
    });
  });
  return Object.assign(api, { server });
}
