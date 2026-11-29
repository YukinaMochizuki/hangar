// What a project or a tenant holds against its limits, as the Overview of
// each shows it: the four that size machines as tiles, the counted kinds as a
// list. A limit left unset reads "no limit".

import type { Limits, Usage } from "@hangar/api/hangar/tenancy/v1alpha1/plan_pb";
import { FittingText } from "@/components/fitting-text";
import { Meter } from "@/components/meter";
import { Skeleton } from "@/components/states";
import { Card, CardHeader } from "@/components/ui";
import { cn } from "@/lib/cn";
import { formatNumber, quantityCPU, quantityGiB } from "@/lib/quantity";

/** A limit and what is held of it; left, on a project's tiles, what the project may still add (ProjectStatus.available). */
export type Tile = { key: string; label: string; used: number; limit?: number; unit?: string; left?: number };

/**
 * The four tiles; available, a project's status.available, adds what is
 * left of each, which the tenant's other projects may make less than what
 * its limit leaves.
 */
export function computeTiles(limits: Limits | undefined, usage: Usage | undefined, available?: Limits): Tile[] {
  const opt = (n: number) => (Number.isFinite(n) ? n : undefined);
  return [
    { key: "machines", label: "Machines", used: usage?.machines ?? 0, limit: limits?.machines, left: available?.machines },
    { key: "cpu", label: "vCPU", used: quantityCPU(usage?.cpu || "0"), limit: opt(quantityCPU(limits?.cpu)), left: opt(quantityCPU(available?.cpu)) },
    { key: "memory", label: "Memory", used: quantityGiB(usage?.memory || "0"), limit: opt(quantityGiB(limits?.memory)), unit: "GiB", left: opt(quantityGiB(available?.memory)) },
    { key: "disk", label: "Disk", used: quantityGiB(usage?.disk || "0"), limit: opt(quantityGiB(limits?.disk)), unit: "GiB", left: opt(quantityGiB(available?.disk)) },
  ];
}

/**
 * What a tile says of what is left: taken, what the tenant's other projects
 * hold of the tile's limit; notes, the note beside the number, longest first,
 * down to none on a narrow screen; title, the whole sentence. Nothing without
 * a limit or without left.
 */
export function leftOf(q: Tile): { taken: number; notes: string[]; title: string } | undefined {
  if (q.left === undefined || q.limit === undefined) return undefined;
  const left = formatNumber(q.left);
  const unit = q.unit ? ` ${q.unit}` : "";
  const taken = Math.max(q.limit - q.used - q.left, 0);
  // Three figures in tenths of a GiB subtract to a float's remainder, not zero.
  if (taken < 0.01) {
    return { taken: 0, notes: [`${left}${unit} left`, `${left} left`, ""], title: `This project may add ${left}${unit} more.` };
  }
  return {
    taken,
    notes: [`${left}${unit} left · shared`, `${left} left`, ""],
    title: `This project may add ${left}${unit} more of its ${formatNumber(q.limit)}${unit}: its tenant's other projects use part of the plan they share with it.`,
  };
}

/** The note's colour: amber once a fifth or less of the limit is left, red at none. */
function leftTone(q: Tile): string {
  if (q.left === undefined) return "text-muted";
  if (q.left <= 0) return "text-fail";
  return q.limit !== undefined && q.left <= q.limit * 0.2 ? "text-pending" : "text-muted";
}

/** The counted kinds; a tenant's list starts with its projects and ends with its custom domains, which are the tenant's alone. */
export function otherTiles(limits: Limits | undefined, usage: Usage | undefined, withProjects = false): Tile[] {
  return [
    ...(withProjects ? [{ key: "projects", label: "Projects", used: usage?.projects ?? 0, limit: limits?.projects }] : []),
    { key: "networks", label: "Networks", used: usage?.networks ?? 0, limit: limits?.networks },
    { key: "addresses", label: "Addresses", used: usage?.addresses ?? 0, limit: limits?.addresses },
    { key: "publicEndpoints", label: "Public endpoints", used: usage?.publicEndpoints ?? 0, limit: limits?.publicEndpoints },
    { key: "portForwards", label: "Port forwards", used: usage?.portForwards ?? 0, limit: limits?.portForwards },
    { key: "serviceTokens", label: "Service tokens", used: usage?.serviceTokens ?? 0, limit: limits?.serviceTokens },
    { key: "fileShares", label: "File shares", used: usage?.fileShares ?? 0, limit: limits?.fileShares },
    { key: "customImages", label: "Custom images", used: usage?.customImages ?? 0, limit: limits?.customImages },
    { key: "networkEndpoints", label: "Network endpoints", used: usage?.networkEndpoints ?? 0, limit: limits?.networkEndpoints },
    ...(withProjects ? [{ key: "domains", label: "Domains", used: usage?.domains ?? 0, limit: limits?.domains }] : []),
  ];
}

/** The memory tile's figures for a tenant with a pool (lib/memory-pool.ts poolFigures). */
export type PoolTile = { planGi: number; ceilingGi: number; capGi: number };

/**
 * The vCPU tile's figures for a tenant whose machines share its CPUs
 * (lib/cpu-pool.ts cpuPoolFigures): the plan's CPUs, its machines' vCPUs,
 * what those may come to, and how often in the last hour the pool held them
 * back, in percent, when known.
 */
export type CpuPoolTile = { planCPU: number; vcpus: number; capCPU: number; slowedPercent?: number };

/**
 * The memory tile of a tenant whose machines share its memory as a pool
 * (docs/decisions/memory-pool.md): the memory of its machines asked to run
 * against the plan's memory, as the other tiles count, which it may pass.
 * Past it, the bar is full and a note beside the number says by how much,
 * in the shortest words that fit; the bar's colour follows the real cap, the
 * plan's memory times its percent, which no figure here names. Within it,
 * on a project's Overview, the note says what the project may still add
 * (left).
 */
function MemoryPoolTile({ pool, left }: { pool: PoolTile; left?: number }) {
  const over = pool.ceilingGi - pool.planGi;
  const ratio = pool.capGi > 0 ? pool.ceilingGi / pool.capGi : 0;
  const tone = ratio >= 1 ? "bg-fail" : ratio >= 0.8 ? "bg-pending" : "bg-foreground/70";
  const o = formatNumber(over);
  const notes = over > 0 ? [`${o} GiB over plan · shared`, `+${o} GiB shared`, `+${o} GiB`] : poolLeftNotes(left, "GiB");
  return (
    <Card className="px-4 py-3.5" title={over <= 0 && left !== undefined ? `This project may add ${formatNumber(left)} GiB more.` : undefined}>
      <div className="text-[12px] text-muted">Memory</div>
      <div className="mt-1 flex items-baseline gap-1.5">
        <span className="font-mono text-[22px] font-medium tabular tracking-tight">{formatNumber(pool.ceilingGi)}</span>
        <span className="whitespace-nowrap font-mono text-[13px] text-subtle tabular">/ {formatNumber(pool.planGi)} GiB</span>
        {notes.length > 0 && (
          <FittingText texts={notes} className={cn("ml-1 min-w-0 truncate whitespace-nowrap text-[11.5px]", over > 0 ? "text-pending" : left !== undefined && left <= 0 ? "text-fail" : "text-muted")} />
        )}
      </div>
      <div className="mt-3 h-1 overflow-hidden rounded-full bg-surface-2">
        <div className={cn("h-full rounded-full", tone)} style={{ width: `${pool.planGi > 0 ? Math.min(pool.ceilingGi / pool.planGi, 1) * 100 : 0}%` }} />
      </div>
    </Card>
  );
}

/**
 * The vCPU tile of a tenant whose machines share its CPUs as a pool
 * (docs/decisions/cpu-pool.md): its machines' vCPUs against the plan's CPUs,
 * which they may pass. A note beside the number says by how much, and how
 * often the pool slowed them in the last hour, in the shortest words that
 * fit, so the tile is no taller than its neighbours; the whole sentence is
 * its title. The bar's colour follows the real cap, as the memory tile's.
 */
function CpuPoolQuotaTile({ pool, left }: { pool: CpuPoolTile; left?: number }) {
  const over = pool.vcpus - pool.planCPU;
  const ratio = pool.capCPU > 0 ? pool.vcpus / pool.capCPU : 0;
  const tone = ratio >= 1 ? "bg-fail" : ratio >= 0.8 ? "bg-pending" : "bg-foreground/70";
  const o = formatNumber(over);
  const slowed = pool.slowedPercent !== undefined && pool.slowedPercent >= 1 ? `slowed ${Math.round(pool.slowedPercent)}%` : undefined;
  // Calm and within the plan, what a project may still add (poolLeftNotes).
  const notes = over > 0
    ? slowed
      ? [`${o} over plan · shared · ${slowed}`, `${o} over plan · ${slowed}`, `+${o} · ${slowed}`, slowed]
      : [`${o} over plan · shared`, `+${o} shared`, `+${o}`]
    : slowed ? [slowed] : poolLeftNotes(left);
  const calm = over <= 0 && !slowed;
  const cpus = formatNumber(pool.planCPU);
  const title = slowed
    ? `Your machines used all ${cpus} CPUs of your plan for ${Math.round(pool.slowedPercent ?? 0)}% of the last hour, so they ran slower.`
    : over > 0 ? `Your machines share the ${cpus} CPUs of your plan.` : left !== undefined ? `This project may add ${formatNumber(left)} vCPUs more.` : undefined;
  return (
    <Card className="px-4 py-3.5" title={title}>
      <div className="text-[12px] text-muted">vCPU</div>
      <div className="mt-1 flex items-baseline gap-1.5">
        <span className="font-mono text-[22px] font-medium tabular tracking-tight">{formatNumber(pool.vcpus)}</span>
        <span className="whitespace-nowrap font-mono text-[13px] text-subtle tabular">/ {cpus}</span>
        {notes.length > 0 && (
          <FittingText texts={notes} className={cn("ml-1 min-w-0 truncate whitespace-nowrap text-[11.5px]", !calm ? "text-pending" : left !== undefined && left <= 0 ? "text-fail" : "text-muted")} />
        )}
      </div>
      <div className="mt-3 h-1 overflow-hidden rounded-full bg-surface-2">
        <div className={cn("h-full rounded-full", tone)} style={{ width: `${pool.planCPU > 0 ? Math.min(pool.vcpus / pool.planCPU, 1) * 100 : 0}%` }} />
      </div>
    </Card>
  );
}

/**
 * A pool tile's note of what a project may still add, while it is within its
 * plan: the pool's bar counts something else, so it is not hatched.
 */
function poolLeftNotes(left: number | undefined, unit?: string): string[] {
  if (left === undefined) return [];
  const l = formatNumber(left);
  return unit ? [`${l} ${unit} left`, `${l} left`, ""] : [`${l} left`, ""];
}

export function QuotaTiles({ tiles, loading, pool, cpuPool }: { tiles: Tile[]; loading: boolean; pool?: PoolTile; cpuPool?: CpuPoolTile }) {
  return (
    <div className="grid grid-cols-2 gap-4 lg:grid-cols-4">
      {tiles.map((q) => {
        if (q.key === "memory" && pool && !loading) return <MemoryPoolTile key={q.key} pool={pool} left={q.left} />;
        if (q.key === "cpu" && cpuPool && !loading) return <CpuPoolQuotaTile key={q.key} pool={cpuPool} left={q.left} />;
        const left = leftOf(q);
        return (
          <Card key={q.key} className="px-4 py-3.5" title={left?.title}>
            <div className="text-[12px] text-muted">{q.label}</div>
            {loading ? (
              <Skeleton className="mt-2 h-6 w-20" />
            ) : (
              <div className="mt-1 flex items-baseline gap-1.5">
                <span className="font-mono text-[22px] font-medium tabular tracking-tight">{formatNumber(q.used)}</span>
                <span className="whitespace-nowrap font-mono text-[13px] text-subtle tabular">
                  {q.limit === undefined ? "no limit" : `/ ${formatNumber(q.limit)}`}
                  {q.limit !== undefined && q.unit && ` ${q.unit}`}
                </span>
                {left && <FittingText texts={left.notes} className={cn("ml-1 min-w-0 truncate whitespace-nowrap text-[11.5px]", leftTone(q))} />}
              </div>
            )}
            <Meter used={q.used} limit={q.limit ?? 0} taken={loading ? 0 : left?.taken} className="mt-3" />
          </Card>
        );
      })}
    </div>
  );
}

export function OtherLimits({ tiles, loading, title = "Other limits" }: { tiles: Tile[]; loading: boolean; title?: string }) {
  return (
    <Card>
      <CardHeader title={title} />
      <ul className="space-y-3 px-4 py-3.5">
        {tiles.map((q) => (
          <li key={q.key} className="text-[13px]">
            <div className="flex justify-between">
              <span className="text-muted">{q.label}</span>
              {loading ? (
                <Skeleton className="h-3 w-10" />
              ) : (
                <span className="font-mono text-[12px] tabular">
                  {q.used} / {q.limit ?? "no limit"}
                </span>
              )}
            </div>
            <Meter used={q.used} limit={q.limit ?? 0} className="mt-1.5" />
          </li>
        ))}
      </ul>
    </Card>
  );
}
