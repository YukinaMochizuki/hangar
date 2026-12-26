// A project's live usage (docs/decisions/project-usage.md): asked every ten
// seconds, or watched on the Usage page of a project sampled fast, its
// answers joined into one hour, and shaped for the Overview's row, the Usage
// page and a machine's Usage card.

import { timestampDate, type Timestamp } from "@bufbuild/protobuf/wkt";
import { createClient, type Client } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  ProjectCapabilityService,
  type ProjectMachine,
  type ProjectMachinePoint,
  type ProjectUsagePoint,
  type ProjectUsageResponse,
  type ProjectUsageTotal,
} from "@hangar/api/hangar/tenancy/v1alpha1/project_capability_pb";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState, useSyncExternalStore } from "react";
import type { MachineKind } from "@/lib/machines";
import type { Point } from "@/lib/monitoring";

/** One value: now, what it is of when it is of anything, and the hour's minutes. Now unset is unknown, never zero. */
export type Measure = {
  now?: number;
  /** When now was sampled. */
  at?: Date;
  of?: number;
  points: Point[];
  /** How many running machines now leaves out. */
  missing?: number;
};

export type Space = { used?: number; size?: number; missing?: number };

/** A machine's disk; a container's root disk has no name. */
export type DiskSpace = { name: string; used: number; size: number };

export type Pressure = { cpu: Measure; memory: Measure; io: Measure };

export type MachineUse = {
  kind: MachineKind;
  name: string;
  /** In CPUs, of its vCPUs. */
  cpu: Measure;
  memory: Measure;
  diskRead: Measure;
  diskWrite: Measure;
  netIn: Measure;
  netOut: Measure;
  /** Unset for a VM, whose guest is not asked. */
  pressure?: Pressure;
  disks: DiskSpace[];
};

export type ProjectUsage = {
  /** The time the hour ends at. */
  at: Date;
  intervalSeconds: number;
  /** Unset while hosts are not read and none says what the machines not listed are. */
  running?: number;
  /** Nothing runs, and nothing did in the last hour, with every node read. */
  idle: boolean;
  nodesUnread: number;
  cpu: Measure;
  /** What containers' guests use, and what VMs hold on the host: never added. Unset when the project had none of the kind in the hour. */
  guestMemory?: Measure;
  hostMemory?: Measure;
  diskRead: Measure;
  diskWrite: Measure;
  netIn: Measure;
  netOut: Measure;
  filesystem?: Space;
  storage?: Space;
  /** The highest of the containers'; unset without a container. */
  pressure?: Pressure;
  /** How many of the containers listed have no pressure now. */
  pressureMissing: number;
  machines: MachineUse[];
  /** The machines the caller may not read, unnamed. */
  other?: { count: number; cpu: Measure };
};

/** The answers joined: the last one, with the hour's points of them all. */
export type Held = {
  usage: ProjectUsageResponse;
  /** How many nodes some of the hour's minutes are without. */
  without: number;
  intervalSeconds: number;
};

const hourMs = 3_600_000;

const ms = (t?: Timestamp) => (t ? timestampDate(t).getTime() : 0);

type Timed = { time?: Timestamp };

/** The minutes of either, oldest first, those after `since` alone; of one in both, again's unless `keep` says otherwise. */
function join<P extends Timed>(have: P[], again: P[], since: number, keep: (have: P, again: P) => boolean = () => false): P[] {
  const minutes = new Map(have.map((p) => [ms(p.time), p]));
  for (const p of again) {
    const old = minutes.get(ms(p.time));
    if (!old || !keep(old, p)) minutes.set(ms(p.time), p);
  }
  return [...minutes.entries()]
    .filter(([t]) => t > since)
    .sort(([a], [b]) => a - b)
    .map(([, p]) => p);
}

const nodesMissing = (p: ProjectUsagePoint) => p.cpus?.nodesMissing ?? 0;

const machineKey = (m: ProjectMachine) => `${m.kind}/${m.name}`;

// A machine's sample now is at most this long after its last whole minute began.
const latestGapMs = 150_000;

/**
 * The machine's minutes. A whole answer has all there are since it last
 * started; those held before a gap, or at another size, are of an earlier run.
 */
function machinePoints(have: ProjectMachine | undefined, m: ProjectMachine, whole: boolean, since: number): ProjectMachinePoint[] {
  if (!have || (whole && (m.points.length > 0 || m.latest))) return m.points;
  const last = ms(have.points.at(-1)?.time);
  const gap = m.points.length > 0 ? ms(m.points[0].time) - last > 90_000 : !!m.latest && ms(m.latest.time) - last > latestGapMs;
  const resized = have.vcpus !== m.vcpus || have.memoryLimitBytes !== m.memoryLimitBytes;
  return gap || resized ? m.points : join(have.points, m.points, since);
}

/**
 * The answer with the hour held before it. A minute in both is the one that
 * leaves out fewer nodes: a node that restarted no longer has what it said.
 */
export function joined(have: ProjectUsageResponse | undefined, r: ProjectUsageResponse, whole = false): ProjectUsageResponse {
  if (!have) return r;
  const end = Math.max(ms(r.points.at(-1)?.time), ms(have.points.at(-1)?.time));
  const since = end - hourMs;
  const before = new Map(have.machines.map((m) => [machineKey(m), m]));
  return {
    ...r,
    points: join(have.points, r.points, since, (a, b) => nodesMissing(a) < nodesMissing(b)),
    machines: r.machines.map((m) => ({ ...m, points: machinePoints(before.get(machineKey(m)), m, whole, since) })),
  };
}

/**
 * What is held after an answer, asking for the whole hour once a node it is
 * without is read again. `held` is read anew as an ask and a watch may overlap.
 */
export async function follow(held: () => Held | undefined, r: ProjectUsageResponse, whole: boolean, intervalSeconds: number, ask: () => Promise<ProjectUsageResponse>): Promise<Held> {
  const have = held();
  if (!have || whole || r.nodesUnread >= have.without) return { usage: joined(have?.usage, r, whole), without: r.nodesUnread, intervalSeconds };
  try {
    const again = await ask();
    return { usage: joined(joined(held()?.usage, r), again, true), without: again.nodesUnread, intervalSeconds };
  } catch {
    return { usage: joined(held()?.usage, r), without: have.without, intervalSeconds };
  }
}

type Total = (p: ProjectUsagePoint) => ProjectUsageTotal | undefined;

const pointsOf = <P extends Timed>(points: P[], value: (p: P) => number | undefined): Point[] =>
  points.flatMap((p) => {
    const v = value(p);
    return p.time && v !== undefined ? [{ time: timestampDate(p.time), value: v }] : [];
  });

function measure<P extends Timed>(points: P[], latest: P | undefined, value: (p: P) => number | undefined): Measure {
  const now = latest && value(latest);
  return { points: pointsOf(points, value), ...(now !== undefined && latest?.time ? { now, at: timestampDate(latest.time) } : {}) };
}

function total(r: ProjectUsageResponse, used: Total, of?: Total): Measure {
  const missing = r.latest && used(r.latest)?.machinesMissing;
  const limit = r.latest && of?.(r.latest)?.value;
  return {
    ...measure(r.points, r.latest, (p) => used(p)?.value),
    ...(limit !== undefined ? { of: limit } : {}),
    ...(missing ? { missing } : {}),
  };
}

/** Whether there is any of what a total counts, now or in the hour: it has a size, or leaves some out. */
const some = (r: ProjectUsageResponse, size: Total) => [...r.points, ...(r.latest ? [r.latest] : [])].some((p) => (size(p)?.value ?? 0) > 0);

function space(r: ProjectUsageResponse, used: Total, size: Total): Space | undefined {
  const u = r.latest && used(r.latest);
  const s = r.latest && size(r.latest);
  if (!s?.value && !u?.machinesMissing) return undefined;
  return { used: u?.value, size: s?.value, ...(u?.machinesMissing ? { missing: u.machinesMissing } : {}) };
}

function toMachine(m: ProjectMachine): MachineUse {
  const of = (value: (p: ProjectMachinePoint) => number | undefined) => measure(m.points, m.latest, value);
  const kind: MachineKind = m.kind === "Container" ? "Container" : "VirtualMachine";
  return {
    kind,
    name: m.name,
    cpu: { ...of((p) => (p.cpu === undefined ? undefined : p.cpu * m.vcpus)), of: m.vcpus },
    memory: { ...of((p) => (p.memoryBytes === undefined ? undefined : Number(p.memoryBytes))), of: Number(m.memoryLimitBytes) },
    diskRead: of((p) => p.disk?.readBytes),
    diskWrite: of((p) => p.disk?.writeBytes),
    netIn: of((p) => p.network?.receiveBytes),
    netOut: of((p) => p.network?.transmitBytes),
    ...(kind === "Container" ? { pressure: { cpu: of((p) => p.pressure?.cpu), memory: of((p) => p.pressure?.memory), io: of((p) => p.pressure?.io) } } : {}),
    disks: (m.latest?.disks ?? []).map((d) => ({ name: d.disk, used: Number(d.usedBytes), size: Number(d.sizeBytes) })),
  };
}

/** The usage as the console draws it; `now` ends the hour when no node has a sample lately. */
export function toProjectUsage({ usage: r, intervalSeconds }: Pick<Held, "usage" | "intervalSeconds">, now = new Date()): ProjectUsage {
  const machines = r.machines.map(toMachine);
  // With no sample from any node, the machines not listed are not told of.
  const running = r.latest || r.nodesUnread === 0 ? machines.length + (r.other?.machines ?? 0) : undefined;
  // A container's memory may be known of none, so its presence is told by the machines too.
  const guest = some(r, (p) => p.guestUsedMemoryLimit) || machines.some((m) => m.kind === "Container");
  const host = some(r, (p) => p.hostHeldMemoryLimit) || machines.some((m) => m.kind === "VirtualMachine");
  const filesystem = space(r, (p) => p.filesystemUsed, (p) => p.filesystemSize);
  const storage = space(r, (p) => p.storageUsed, (p) => p.storageSize);
  return {
    at: r.latest?.time ? timestampDate(r.latest.time) : now,
    intervalSeconds,
    ...(running !== undefined ? { running } : {}),
    idle: running === 0 && r.nodesUnread === 0 && !r.points.some((p) => p.machines > 0),
    nodesUnread: r.nodesUnread,
    cpu: total(r, (p) => p.cpus, (p) => p.vcpus),
    ...(guest ? { guestMemory: total(r, (p) => p.guestUsedMemory, (p) => p.guestUsedMemoryLimit) } : {}),
    ...(host ? { hostMemory: total(r, (p) => p.hostHeldMemory, (p) => p.hostHeldMemoryLimit) } : {}),
    diskRead: total(r, (p) => p.diskReadBytes),
    diskWrite: total(r, (p) => p.diskWriteBytes),
    netIn: total(r, (p) => p.networkReceiveBytes),
    netOut: total(r, (p) => p.networkTransmitBytes),
    ...(filesystem ? { filesystem } : {}),
    ...(storage ? { storage } : {}),
    ...(guest ? { pressure: { cpu: waiting(r, (p) => p.cpuPressure), memory: waiting(r, (p) => p.memoryPressure), io: waiting(r, (p) => p.ioPressure) } } : {}),
    pressureMissing: r.machines.filter((m) => m.kind === "Container" && !m.latest?.pressure).length,
    machines,
    ...(r.other ? { other: { count: r.other.machines, cpu: { points: [], now: r.other.cpus?.value, of: r.other.vcpus?.value } } } : {}),
  };
}

/** A pressure, without how many machines it leaves out, which counts every VM. */
const waiting = (r: ProjectUsageResponse, of: Total): Measure => measure(r.points, r.latest, (p) => of(p)?.value);

/** How often usage is asked for while it is not watched: the nodes sample every 10 s. */
export const usageAskMs = 10_000;

/** How long a watch may say nothing before it counts as lost, and how long until a lost one is tried again. */
export const watchSilentMs = 30_000;
export const watchAgainMs = 30_000;

const usageKey = (project: string) => ["project-usage", project];

type Capability = Client<typeof ProjectCapabilityService>;

async function askUsage(client: Capability, project: string, held: () => Held | undefined, signal: AbortSignal): Promise<Held> {
  const since = held()?.usage.points.at(-1)?.time;
  const r = await client.projectUsage({ project, since }, { signal });
  return follow(held, r, since === undefined, usageAskMs / 1000, () => client.projectUsage({ project }, { signal }));
}

const onVisibility = (changed: () => void) => {
  document.addEventListener("visibilitychange", changed);
  return () => document.removeEventListener("visibilitychange", changed);
};
const useVisible = () => useSyncExternalStore(onVisibility, () => document.visibilityState !== "hidden");

/**
 * Watches the project while `on` holds, and says whether a watch open has
 * answered. One that ends, fails or falls silent is tried again later.
 */
function useWatch(project: string, on: boolean): boolean {
  const transport = useTransport();
  const queryClient = useQueryClient();
  const visible = useVisible();
  const [lost, setLost] = useState<string>();
  const [live, setLive] = useState(false);
  const watching = on && lost !== project;

  useEffect(() => {
    if (lost === undefined) return;
    const t = setTimeout(() => setLost(undefined), watchAgainMs);
    return () => clearTimeout(t);
  }, [lost]);

  useEffect(() => {
    if (!watching || !visible) return;
    const abort = new AbortController();
    const { signal } = abort;
    const letGo = () => {
      if (signal.aborted) return;
      abort.abort();
      setLost(project);
    };
    let silent = setTimeout(letGo, watchSilentMs);
    (async () => {
      const client = createClient(ProjectCapabilityService, transport);
      let first = true;
      for await (const m of client.watchProjectUsage({ project }, { signal })) {
        clearTimeout(silent);
        silent = setTimeout(letGo, watchSilentMs);
        if (!m.usage) continue;
        const seconds = Number(m.interval?.seconds ?? 0n) || usageAskMs / 1000;
        const held = await follow(() => queryClient.getQueryData<Held>(usageKey(project)), m.usage, first, seconds, () => client.projectUsage({ project }, { signal }));
        // An ask still out would put its older answer over this one.
        if (first) await queryClient.cancelQueries({ queryKey: usageKey(project) });
        if (signal.aborted) return;
        queryClient.setQueryData(usageKey(project), held);
        first = false;
        setLive(true);
      }
    })().then(letGo, letGo);
    return () => {
      clearTimeout(silent);
      abort.abort();
      setLive(false);
    };
  }, [watching, visible, project, transport, queryClient]);

  return watching && live;
}

/**
 * The project's usage, asked for every 10 s, or watched when `watch` says it
 * is sampled fast. A failed ask is not retried: the next interval asks again.
 */
export function useProjectUsage(project: string, { ask = true, watch = false }: { ask?: boolean; watch?: boolean } = {}) {
  const transport = useTransport();
  const queryClient = useQueryClient();
  const watched = useWatch(project, ask && watch);
  const q = useQuery({
    queryKey: usageKey(project),
    queryFn: ({ signal }) => askUsage(createClient(ProjectCapabilityService, transport), project, () => queryClient.getQueryData<Held>(usageKey(project)), signal),
    enabled: ask && !watched,
    refetchInterval: usageAskMs,
    retry: false,
    // A watch lost asks at once, however new its last message is.
    staleTime: 0,
    // The answers are joined already, and hold what is not plain data.
    structuralSharing: false,
  });
  const data = useMemo(() => q.data && toProjectUsage(q.data), [q.data]);
  // A failed ask hides the last answer, which would read as the values now.
  const error = q.error;
  return { data: error ? undefined : data, loading: ask && !data && !error, error, refetch: () => void q.refetch() };
}

const KiB = 1024;
const MiB = KiB * 1024;
const GiB = MiB * 1024;

const digits = (v: number) => String(+v.toFixed(v < 10 ? 1 : 0));

/** Bytes a second: "0", "340 B/s", "12 KiB/s", "4.2 MiB/s". */
export function rate(v: number | undefined): string {
  if (v === undefined) return "–";
  if (v < 1) return "0";
  if (v < KiB) return `${Math.round(v)} B/s`;
  if (v < MiB) return `${digits(v / KiB)} KiB/s`;
  if (v < GiB) return `${digits(v / MiB)} MiB/s`;
  return `${digits(v / GiB)} GiB/s`;
}

/** Bytes in GiB, without the unit: "5.3", "0.04", and "<0.01" for less, as only nothing is 0. */
export function gib(v: number | undefined): string {
  if (v === undefined) return "–";
  const n = v / GiB;
  return n > 0 && n < 0.005 ? "<0.01" : n < 1 ? String(+n.toFixed(2)) : digits(n);
}

/** CPUs in use: "3.4", "0.05", "<0.01". */
export function cpusText(v: number | undefined): string {
  if (v === undefined) return "–";
  return v > 0 && v < 0.005 ? "<0.01" : String(+v.toFixed(v < 0.1 ? 2 : 1));
}

/** A share, 0 to 1: "34%", "0.7%", "<0.1%". */
export function percent(v: number | undefined): string {
  if (v === undefined) return "–";
  return v > 0 && v < 0.0005 ? "<0.1%" : `${v < 0.1 ? +(v * 100).toFixed(1) : Math.round(v * 100)}%`;
}

/** A round top for an axis of bytes a second: 1, 2, 5, 10, 20, 50, 100, 200 or 500 of the largest unit under it. */
export function rateMax(vs: number[]): number {
  const top = Math.max(...vs, KiB) * 1.1;
  const unit = top >= GiB ? GiB : top >= MiB ? MiB : KiB;
  const step = [1, 2, 5, 10, 20, 50, 100, 200, 500].find((s) => s * unit >= top);
  return step ? step * unit : unit === GiB ? Math.ceil(top / GiB) * GiB : unit * 1024;
}
