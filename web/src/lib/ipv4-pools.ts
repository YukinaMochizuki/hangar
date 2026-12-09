// The platform's IPv4 pools, ranges of the company network that routed
// networks draw from (docs/decisions/routed-networks.md), and what the
// console works out of them: the free blocks of a pool, the first free
// block of a size, and, for a platform administrator, whose each allocated
// range is. A pool's status lists its allocated ranges alone, never whose,
// so that is read from every project's networks, which only the platform's
// administrators list.

import { Code, ConnectError, createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { skipToken, useMutation, useQueryClient } from "@tanstack/react-query";
import { toJson, type JsonValue } from "@bufbuild/protobuf";
import { MachineService } from "@hangar/api/hangar/compute/v1alpha1/machine_pb";
import { IPv4PoolSchema, IPv4PoolService, Ipv4PoolAnnounce, type IPv4Pool } from "@hangar/api/hangar/network/v1alpha1/ipv4_pool_pb";
import { NetworkRouting, NetworkService, type Network } from "@hangar/api/hangar/network/v1alpha1/network_pb";
import { refetchInterval } from "@/lib/machines";
import { toYaml } from "@/lib/manifest";
import { usePlatformCan } from "@/lib/permissions";

/** What the IPv4 pools pages need at the platform: the list to read them, apply for New and Edit, delete. */
export const poolPerms = { list: "network.ipv4pools.list", apply: "network.ipv4pools.apply", delete: "network.ipv4pools.delete" } as const;

/** Whether the caller may list the platform's pools, for the sidebar and the palette; false while unknown. */
export function useMayListPools(): boolean {
  return usePlatformCan([poolPerms.list]).can(poolPerms.list);
}

export const poolName = (p: IPv4Pool) => p.metadata?.name ?? "";

/** A pool's display name, or its name when it has none. */
export const poolLabel = (p: IPv4Pool) => p.spec?.displayName || poolName(p);

/**
 * The pools the caller reads: every pool for a platform administrator, and
 * for anyone else those listing one of their tenants, with no tenant list.
 * Nothing is asked while not enabled.
 */
export function usePools(enabled = true) {
  const q = useQuery(IPv4PoolService.method.listIPv4Pools, enabled ? { pageSize: 1000 } : skipToken, { refetchInterval });
  const items = [...(q.data?.items ?? [])].sort((a, b) => poolName(a).localeCompare(poolName(b)));
  return { items, loading: enabled && q.isPending, error: q.error ?? null, refetch: () => void q.refetch() };
}

export const announceLabel: Record<Ipv4PoolAnnounce, string> = {
  [Ipv4PoolAnnounce.UNSPECIFIED]: "–",
  [Ipv4PoolAnnounce.STATIC_ROUTE]: "Static route",
  [Ipv4PoolAnnounce.PROXY_ARP]: "Proxy ARP",
};

/** What each way of reaching a pool means, in a line. */
export const announceText: Record<Ipv4PoolAnnounce, string> = {
  [Ipv4PoolAnnounce.UNSPECIFIED]: "",
  [Ipv4PoolAnnounce.STATIC_ROUTE]: "the company router routes the range to one node",
  [Ipv4PoolAnnounce.PROXY_ARP]: "the nodes answer ARP on the company LAN",
};

/** A pool's nodes as a person reads them: "All nodes" for none. */
export const nodesLabel = (p: IPv4Pool) => (p.spec?.nodes.length ? p.spec.nodes.join(", ") : "All nodes");

// IPv4 ranges, as numbers.

type Block = { base: number; bits: number };

/** A range such as 10.20.0.0/22, its base its first address; undefined when it is not one. */
export function parseCidr(cidr: string): Block | undefined {
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\/(\d{1,2})$/.exec(cidr.trim());
  if (!m) return undefined;
  const parts = m.slice(1, 5).map(Number);
  const bits = Number(m[5]);
  if (parts.some((p) => p > 255) || bits > 32) return undefined;
  const n = ((parts[0] << 24) | (parts[1] << 16) | (parts[2] << 8) | parts[3]) >>> 0;
  const size = 2 ** (32 - bits);
  return { base: n - (n % size), bits };
}

const sizeOfBlock = (b: Block) => 2 ** (32 - b.bits);
const addr = (n: number) => [n >>> 24, (n >>> 16) & 255, (n >>> 8) & 255, n & 255].join(".");
const text = (b: Block) => `${addr(b.base)}/${b.bits}`;
const contains = (outer: Block, inner: Block) => inner.base >= outer.base && inner.base + sizeOfBlock(inner) <= outer.base + sizeOfBlock(outer);
const overlaps = (a: Block, b: Block) => a.base < b.base + sizeOfBlock(b) && b.base < a.base + sizeOfBlock(a);

/** How many addresses a range holds; 0 when it is not one. */
export function sizeOf(cidr: string): number {
  const b = parseCidr(cidr);
  return b ? sizeOfBlock(b) : 0;
}

/** Whether a range lies inside one of the ranges named. */
export function insideAny(cidr: string, ranges: string[]): boolean {
  const b = parseCidr(cidr);
  return !!b && ranges.some((r) => {
    const o = parseCidr(r);
    return !!o && contains(o, b);
  });
}

/** Whether a range overlaps any of the ranges named. */
export function overlapsAny(cidr: string, ranges: string[]): boolean {
  const b = parseCidr(cidr);
  return !!b && ranges.some((r) => {
    const o = parseCidr(r);
    return !!o && overlaps(o, b);
  });
}

/**
 * The free blocks of a pool's ranges, what no allocated range touches, each
 * as large as its alignment allows, in address order.
 */
export function freeBlocks(cidrs: string[], allocated: string[]): string[] {
  const held = allocated.map(parseCidr).filter((b): b is Block => !!b);
  const out: Block[] = [];
  const walk = (b: Block) => {
    const touching = held.filter((h) => overlaps(h, b));
    if (touching.length === 0) return void out.push(b);
    if (touching.some((h) => contains(h, b)) || b.bits >= 32) return;
    const half = { base: b.base, bits: b.bits + 1 };
    walk(half);
    walk({ base: b.base + sizeOfBlock(half), bits: b.bits + 1 });
  };
  for (const c of cidrs) {
    const b = parseCidr(c);
    if (b) walk(b);
  }
  return out.sort((a, b) => a.base - b.base || a.bits - b.bits).map(text);
}

/** The first free block of a size in a pool, as New network suggests it; undefined when none is free. */
export function firstFree(cidrs: string[], allocated: string[], bits: number): string | undefined {
  for (const f of freeBlocks(cidrs, allocated)) {
    const b = parseCidr(f)!;
    if (b.bits <= bits) return text({ base: b.base, bits });
  }
  return undefined;
}

/** A pool's addresses: all its ranges hold, those routed networks hold, and what is left. */
export function usageOf(p: IPv4Pool): { total: number; used: number; free: number } {
  const total = (p.spec?.cidrs ?? []).reduce((s, c) => s + sizeOf(c), 0);
  const used = (p.status?.allocated ?? []).reduce((s, c) => s + sizeOf(c), 0);
  return { total, used, free: Math.max(total - used, 0) };
}

export const fmt = (n: number) => n.toLocaleString("en-US");

/** A pool as `hangar apply -f` takes it: enum values by their full names, as apply reads them. */
export function poolYaml(p: IPv4Pool): string {
  const json = toJson(IPv4PoolSchema, p) as { [k: string]: JsonValue };
  const meta = (json.metadata ?? {}) as { [k: string]: JsonValue };
  return toYaml({ apiVersion: "network.hangarlab.cloud/v1alpha1", kind: "IPv4Pool", metadata: { name: meta.name ?? "" }, spec: json.spec ?? {} });
}

/** Whether a network is routed, drawn from a pool. */
export const isRouted = (n: Network) => n.spec?.routing === NetworkRouting.ROUTED;

/** One routed network of a pool, as the pool's page lists it: whose it is and how many machines are on it. */
export type Allocation = { cidr: string; tenant: string; project: string; network: string; deleting: boolean; machines?: number };

/**
 * Whose each range of a pool is: every project's routed networks drawn from
 * it, with the project's tenant and the machines on each counted as a
 * network's page counts them, one per container or virtual machine with an
 * interface there. Asked only while enabled, which needs the platform's
 * administrator: anyone else lists only their own projects.
 */
export function useAllocations(pool: string, tenantOf: (project: string) => string, enabled = true) {
  const nets = useQuery(NetworkService.method.listNetworks, enabled ? { project: "", pageSize: 1000 } : skipToken, { refetchInterval });
  const machines = useQuery(MachineService.method.listMachines, enabled ? { project: "", pageSize: 1000 } : skipToken, { refetchInterval });
  const on = new Map<string, Set<string>>();
  for (const m of machines.data?.items ?? []) {
    const project = m.metadata?.project ?? "";
    const owner = m.metadata?.ownerReferences.find((r) => r.controller);
    const who = owner ? `${owner.kind}/${owner.name}` : `Machine/${m.metadata?.name}`;
    for (const i of m.spec?.interfaces ?? []) {
      const key = `${project}/${i.network}`;
      if (!on.has(key)) on.set(key, new Set());
      on.get(key)!.add(who);
    }
  }
  const counted = machines.data !== undefined;
  const items: Allocation[] = (nets.data?.items ?? [])
    .filter((n) => isRouted(n) && n.spec?.ipv4Pool === pool)
    .map((n) => {
      const project = n.metadata?.project ?? "";
      const network = n.metadata?.name ?? "";
      return {
        cidr: n.spec?.ipv4Cidr ?? "",
        tenant: tenantOf(project),
        project,
        network,
        deleting: !!n.metadata?.deleteTime,
        machines: counted ? (on.get(`${project}/${network}`)?.size ?? 0) : undefined,
      };
    })
    .sort((a, b) => (parseCidr(a.cidr)?.base ?? 0) - (parseCidr(b.cidr)?.base ?? 0));
  return {
    items,
    loading: enabled && nets.isPending,
    error: nets.error ?? null,
    machinesError: machines.error ?? null,
    refetch: () => {
      void nets.refetch();
      void machines.refetch();
    },
  };
}

/** A create-only Apply's AlreadyExists, in the form's words. */
function createPoolError(err: unknown, name: string): unknown {
  if (err instanceof ConnectError && err.code === Code.AlreadyExists) return new ConnectError(`An IPv4 pool named ${name} exists.`, Code.AlreadyExists);
  return err;
}

/** Creates the pool handed to mutate with one create-only Apply, so a pool of its name is refused rather than replaced. */
export function useCreatePool() {
  const transport = useTransport();
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (p: IPv4Pool) => {
      try {
        await createClient(IPv4PoolService, transport).applyIPv4Pool({ ipv4Pool: p, createOnly: true });
      } catch (err) {
        throw createPoolError(err, poolName(p));
      }
    },
    onSettled: () => queryClient.invalidateQueries(),
  });
}

/**
 * Applies the pool handed to mutate as it is, at the resource version it
 * carries: an edit made on the pool as the form read it, which a newer pool
 * refuses with Aborted (isStale in lib/network-actions.ts).
 */
export function useApplyPoolAt() {
  const transport = useTransport();
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (p: IPv4Pool) => createClient(IPv4PoolService, transport).applyIPv4Pool({ ipv4Pool: p }),
    onSettled: () => queryClient.invalidateQueries(),
  });
}

/** Reads the pool as it is now, for the edit form to start again from. */
export function useReloadPool(name: string) {
  const transport = useTransport();
  return useMutation({
    mutationFn: async () => {
      const { ipv4Pool } = await createClient(IPv4PoolService, transport).getIPv4Pool({ name });
      if (!ipv4Pool) throw new Error(`${name} is gone.`);
      return ipv4Pool;
    },
  });
}

export function useDeletePool(name: string) {
  const transport = useTransport();
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () => createClient(IPv4PoolService, transport).deleteIPv4Pool({ name }),
    onSettled: () => void queryClient.invalidateQueries(),
  });
}
