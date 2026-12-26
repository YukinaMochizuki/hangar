// A project's live usage (docs/decisions/project-usage.md): the Overview's
// row, and the Usage page's charts, machines and disk space. A machine's own
// card draws its disk, network and pressure with the same pieces.

import { Link } from "@tanstack/react-router";
import { ArrowDown, ArrowRight } from "lucide-react";
import { useState, type ReactNode } from "react";
import { PlotHover } from "@/components/plot-hover";
import { plotPaths } from "@/components/series-chart";
import { Skeleton } from "@/components/states";
import { tbodyRow, Th, theadRow } from "@/components/table";
import { Card, CardEmpty, CardHeader } from "@/components/ui";
import { cn } from "@/lib/cn";
import { machinePath } from "@/lib/machines";
import { axisTime, type Point } from "@/lib/monitoring";
import { cpusText, gib, percent, rate, rateMax, type DiskSpace, type MachineUse, type Measure, type Pressure, type ProjectUsage, type Space } from "@/lib/project-usage";

const W = 300;
const H = 100;

/** The first line's stroke, and the second's where a chart has two. */
const strokes = ["stroke-foreground/80", "stroke-foreground/35"];
const swatches = ["bg-foreground/80", "bg-foreground/35"];

type Line = { label: string; value: ReactNode; measure: Measure };

const hourMs = 3_600_000;

/** The hour's minutes up to `end`, then the value now, so the line reaches the present. */
function drawn(m: Measure, end: Date): Point[] {
  const minutes = m.points.filter((p) => p.time.getTime() >= end.getTime() - hourMs);
  return m.now !== undefined && m.at ? [...minutes, { time: m.at, value: m.now }] : minutes;
}

// The value now lies in the minute after the last point's, which starts 60 s
// after it, and is at most 30 s old.
const paths = (m: Measure, max: number, end: Date) =>
  plotPaths({ unit: "bytes", stepSeconds: 60, points: drawn(m, end), ...(m.now !== undefined ? { lastGapSeconds: 150 } : {}) }, "1h", max, end);

/** The top of an axis: what the value is of, or the hour's highest where that was more. */
const topOf = (...ms: Measure[]) => Math.max(0, ...ms.flatMap((m) => [m.of ?? 0, m.now ?? 0, ...m.points.map((p) => p.value)])) || 1;

/** The hour as bare lines, with no axis: a list's cell, the Overview's row. The first has its area filled. */
export function Spark({ measures, max, end, className }: { measures: Measure[]; max: number; end: Date; className?: string }) {
  return (
    <svg viewBox={`0 0 ${W} ${H}`} preserveAspectRatio="none" className={cn("overflow-visible", className)} aria-hidden>
      <line x1={0} x2={W} y1={H} y2={H} className="stroke-border" vectorEffect="non-scaling-stroke" />
      {measures.map((m, i) => {
        const p = paths(m, max, end);
        return (
          <g key={i}>
            {i === 0 && <path d={p.area} className="fill-foreground/[0.07]" />}
            <path d={p.line} fill="none" className={strokes[i]} strokeWidth={1.25} strokeLinejoin="round" vectorEffect="non-scaling-stroke" />
            {p.dots && <path d={p.dots} fill="none" className={strokes[i]} strokeWidth={3} strokeLinecap="round" vectorEffect="non-scaling-stroke" />}
          </g>
        );
      })}
    </svg>
  );
}

/** A value of a limit, "3.4 / 14 vCPU", the limit lighter. */
function Of({ now, of, unit }: { now: string; of?: string; unit?: string }) {
  return (
    <span className="whitespace-nowrap font-mono tabular">
      {now}
      {of !== undefined && (
        <span data-limit className="text-subtle">
          {" "}
          / {of}
        </span>
      )}
      {unit && <span className="text-subtle"> {unit}</span>}
    </span>
  );
}

const cpuValue = (m: Measure) => <Of now={cpusText(m.now)} of={cpusText(m.of)} unit="vCPU" />;
const memoryValue = (m: Measure) => <Of now={gib(m.now)} of={gib(m.of)} unit="GiB" />;
const rateValue = (m: Measure) => <span className="whitespace-nowrap font-mono tabular">{rate(m.now)}</span>;

/** The chart's lines: the memory of one kind alone is named by its kind too, as the two count different things. */
function memoryLines(u: ProjectUsage): Line[] {
  // Hosts not read may hold machines of either kind.
  if (!u.guestMemory && !u.hostMemory) return [{ label: "", value: memoryValue({ points: [] }), measure: { points: [] } }];
  return [
    ...(u.guestMemory ? [{ label: "Containers", value: memoryValue(u.guestMemory), measure: u.guestMemory }] : []),
    ...(u.hostMemory ? [{ label: "VMs, on host", value: memoryValue(u.hostMemory), measure: u.hostMemory }] : []),
  ];
}
const diskLines = (u: { diskRead: Measure; diskWrite: Measure }): Line[] => [
  { label: "Read", value: rateValue(u.diskRead), measure: u.diskRead },
  { label: "Write", value: rateValue(u.diskWrite), measure: u.diskWrite },
];
const netLines = (u: { netIn: Measure; netOut: Measure }): Line[] => [
  { label: "In", value: rateValue(u.netIn), measure: u.netIn },
  { label: "Out", value: rateValue(u.netOut), measure: u.netOut },
];

const top = (lines: Line[]) => rateMax(lines.flatMap((l) => [l.measure.now ?? 0, ...l.measure.points.map((p) => p.value)]));
const memoryTop = (lines: Line[]) => topOf(...lines.map((l) => l.measure));

/** What each line is, with its value now: the legend and the figures are one. */
function Legend({ lines }: { lines: Line[] }) {
  return (
    <span className="flex min-w-0 flex-wrap items-baseline justify-end gap-x-4 gap-y-0.5 text-[12.5px]">
      {lines.map((l, i) => (
        <span key={l.label || i} className="flex items-baseline gap-1.5 whitespace-nowrap">
          {lines.length > 1 && <span aria-hidden className={cn("h-0.5 w-3 self-center rounded-full", swatches[i])} />}
          {l.label && <span className="text-[11.5px] text-muted">{l.label}</span>}
          {l.value}
        </span>
      ))}
    </span>
  );
}

/** What a card's figures are without, under them. */
function Note({ children }: { children: ReactNode }) {
  return <div className="mt-1 text-[11.5px] text-pending">{children}</div>;
}

function Chart({
  title,
  lines,
  max,
  end,
  axis,
  text = axis,
  note,
}: {
  title: string;
  lines: Line[];
  max: number;
  end: Date;
  /** A value on the axis, and one under the pointer. */
  axis: (v: number) => string;
  text?: (v: number) => string;
  note?: ReactNode;
}) {
  const at = (minutes: number) => axisTime(new Date(end.getTime() - minutes * 60_000), "1h");
  return (
    <Card className="px-4 pb-3 pt-3">
      <div className="flex items-baseline justify-between gap-4">
        <h3 className="text-[13px] font-medium">{title}</h3>
        <Legend lines={lines} />
      </div>
      <div className="relative mt-6 h-24">
        <svg viewBox={`0 0 ${W} ${H}`} preserveAspectRatio="none" className="size-full overflow-visible" role="img" aria-label={`${title}, last hour`}>
          {[0, H / 2, H].map((y) => (
            <line key={y} x1={0} x2={W} y1={y} y2={y} className="stroke-border" vectorEffect="non-scaling-stroke" />
          ))}
          {lines.map((l, i) => {
            const p = paths(l.measure, max, end);
            return (
              <g key={i}>
                {i === 0 && <path d={p.area} className="fill-foreground/[0.06]" />}
                <path d={p.line} fill="none" className={strokes[i]} strokeWidth={1.5} strokeLinejoin="round" vectorEffect="non-scaling-stroke" />
                {p.dots && <path d={p.dots} fill="none" className={strokes[i]} strokeWidth={4} strokeLinecap="round" vectorEffect="non-scaling-stroke" />}
              </g>
            );
          })}
        </svg>
        {/* An axis with nothing on it is not labelled. */}
        <div className={cn("pointer-events-none font-mono text-[10.5px] leading-none text-subtle tabular", lines.every((l) => l.measure.of === undefined && drawn(l.measure, end).length === 0) && "hidden")}>
          <span className="absolute left-0 top-0 -translate-y-full pb-0.5">{axis(max)}</span>
          <span className="absolute left-0 top-1/2 -translate-y-full pb-0.5">{axis(max / 2)}</span>
        </div>
        <PlotHover lines={lines.map((l) => ({ label: l.label, points: drawn(l.measure, end), text }))} start={end.getTime() - hourMs} end={end.getTime()} />
      </div>
      <div className="mt-1 flex justify-between font-mono text-[10.5px] text-subtle tabular">
        <span>{at(60)}</span>
        <span>{at(30)}</span>
        <span>now</span>
      </div>
      {note && <Note>{note}</Note>}
    </Card>
  );
}

const machinesText = (n: number) => `${n} ${n === 1 ? "machine" : "machines"}`;

const leaves = (n: number) => (n > 0 ? `Leaves out ${machinesText(n)}` : undefined);
const memoryMissing = (u: ProjectUsage) => (u.guestMemory?.missing ?? 0) + (u.hostMemory?.missing ?? 0);
const leftOut = (...ms: ({ missing?: number } | undefined)[]) => leaves(Math.max(0, ...ms.map((m) => m?.missing ?? 0)));

/** The Usage page's four charts. */
export function UsageCharts({ u }: { u: ProjectUsage }) {
  const memory = memoryLines(u);
  const disk = diskLines(u);
  const net = netLines(u);
  return (
    <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
      <Chart title="CPU" lines={[{ label: "", value: cpuValue(u.cpu), measure: u.cpu }]} max={topOf(u.cpu)} end={u.at} axis={(v) => `${+v.toFixed(1)} vCPU`} text={(v) => `${cpusText(v)} vCPU`} note={leftOut(u.cpu)} />
      <Chart title="Memory" lines={memory} max={memoryTop(memory)} end={u.at} axis={(v) => `${gib(v)} GiB`} note={leaves(memoryMissing(u))} />
      <Chart title="Disk" lines={disk} max={top(disk)} end={u.at} axis={rate} note={leftOut(u.diskRead, u.diskWrite)} />
      <Chart title="Network" lines={net} max={top(net)} end={u.at} axis={rate} note={leftOut(u.netIn, u.netOut)} />
    </div>
  );
}

/** What the hosts not read are called, on the Overview's row and the Usage page's banner. */
export const unreadText = (n: number) => (n > 0 ? `${n === 1 ? "1 host" : `${n} hosts`} could not be read` : undefined);

/** The Overview's row, the whole of it a link to the Usage page: its values, or the line saying why there are none. */
function RowFrame({ project, unread, children }: { project: string; unread?: string; children: ReactNode }) {
  return (
    <Card>
      <Link to="/projects/$project/usage" params={{ project }} className="group block">
        <div className="flex h-10 items-center justify-between border-b px-4">
          <h3 className="text-[13px] font-medium">
            In use now <span className={cn("ml-1.5 text-[12px] font-normal text-subtle", unread && "max-sm:hidden")}>last hour</span>
            {unread && <span className="ml-1.5 text-[12px] font-normal text-pending">{unread}</span>}
          </h3>
          <span className="flex items-center gap-1 text-[12px] text-muted group-hover:text-foreground">
            Usage <ArrowRight className="size-3" />
          </span>
        </div>
        {children}
      </Link>
    </Card>
  );
}

/** The row while its usage loads or when it failed: as tall as its values, so the page does not move. */
export function UsageRowPlaceholder({ project, children }: { project: string; children?: ReactNode }) {
  return (
    <RowFrame project={project}>
      <div className="flex h-[108px] items-center justify-center px-4 text-[12.5px] text-subtle">{children ?? <Skeleton className="h-3 w-40" />}</div>
    </RowFrame>
  );
}

/** The Overview's row: what the project uses now over a small hour. */
export function UsageRow({ u, project }: { u: ProjectUsage; project: string }) {
  if (u.idle) {
    return (
      <RowFrame project={project}>
        <CardEmpty>No machine is running.</CardEmpty>
      </RowFrame>
    );
  }
  const memory = memoryLines(u);
  const disk = diskLines(u);
  const net = netLines(u);
  const cells: { title: string; lines: Line[]; max: number; note?: string }[] = [
    { title: "CPU", lines: [{ label: "", value: cpuValue(u.cpu), measure: u.cpu }], max: topOf(u.cpu), note: leftOut(u.cpu) },
    { title: "Memory", lines: memory, max: memoryTop(memory), note: leaves(memoryMissing(u)) },
    { title: "Disk", lines: disk, max: top(disk), note: leftOut(u.diskRead, u.diskWrite) },
    { title: "Network", lines: net, max: top(net), note: leftOut(u.netIn, u.netOut) },
  ];
  return (
    <RowFrame project={project} unread={unreadText(u.nodesUnread)}>
      <div className="grid grid-cols-2 lg:grid-cols-4 lg:divide-x max-lg:[&>*:nth-child(even)]:border-l max-lg:[&>*:nth-child(n+3)]:border-t">
        {cells.map((c) => (
          <div key={c.title} className="flex min-w-0 flex-col px-4 py-3">
            <div className="text-[12px] text-muted">{c.title}</div>
            <div className="mt-1 min-h-9 space-y-0.5 text-[12.5px]">
              {c.lines.map((l, i) => (
                <div key={i} className={cn("flex items-baseline gap-1.5", c.lines.length === 1 ? "text-[15px] font-medium" : "max-sm:[&_[data-limit]]:hidden")}>
                  {c.lines.length > 1 && <span aria-hidden className={cn("h-0.5 w-2.5 shrink-0 self-center rounded-full", swatches[i])} />}
                  {l.label && <span className="min-w-0 truncate text-[11.5px] font-normal text-muted">{l.label.replace(", on host", "")}</span>}
                  {l.value}
                </div>
              ))}
            </div>
            <Spark measures={c.lines.map((l) => l.measure)} max={c.max} end={u.at} className="mt-2 h-7 w-full" />
            {c.note && <Note>{c.note}</Note>}
          </div>
        ))}
      </div>
    </RowFrame>
  );
}

const fullest = (disks: DiskSpace[]) => disks.slice().sort((a, b) => b.used / b.size - a.used / a.size)[0] as DiskSpace | undefined;

/** The resource a container's tasks waited for the most. */
function worst(p: Pressure): { name: string; now: number } | undefined {
  return ([["CPU", p.cpu.now], ["memory", p.memory.now], ["IO", p.io.now]] as const)
    .flatMap(([name, now]) => (now === undefined ? [] : [{ name, now }]))
    .sort((a, b) => b.now - a.now)[0];
}

const columns = [
  { id: "cpu", label: "CPU", by: (m: MachineUse) => m.cpu.now },
  { id: "memory", label: "Memory", by: (m: MachineUse) => m.memory.now },
  { id: "disk", label: "Disk", by: (m: MachineUse) => (m.diskRead.now === undefined ? undefined : m.diskRead.now + (m.diskWrite.now ?? 0)) },
  { id: "network", label: "Network", by: (m: MachineUse) => (m.netIn.now === undefined ? undefined : m.netIn.now + (m.netOut.now ?? 0)) },
  { id: "space", label: "Fullest disk", by: (m: MachineUse) => { const d = fullest(m.disks); return d && d.used / d.size; } },
  { id: "pressure", label: "Waiting", by: (m: MachineUse) => m.pressure && worst(m.pressure)?.now },
] as const;

type ColumnId = (typeof columns)[number]["id"];

function Pair({ a, b }: { a: [string, Measure]; b: [string, Measure] }) {
  return (
    <span className="grid grid-cols-[auto_1fr] gap-x-2 text-[12px] leading-[17px]">
      {[a, b].map(([l, m]) => (
        <span key={l} className="contents">
          <span className="text-[11.5px] text-subtle">{l}</span>
          <span className="whitespace-nowrap text-right font-mono tabular">{rate(m.now)}</span>
        </span>
      ))}
    </span>
  );
}

function SpaceCell({ disks }: { disks: DiskSpace[] }) {
  const d = fullest(disks);
  if (!d) return <span className="text-subtle">–</span>;
  const part = d.used / d.size;
  return (
    <span className="block text-[12px]" title={d.name || "Root disk"}>
      <span className={cn("block", part >= 0.8 && "text-pending")}>
        <Of now={gib(d.used)} of={gib(d.size)} unit="GiB" />
      </span>
      <span className="mt-1.5 block h-1 overflow-hidden rounded-full bg-surface-2">
        <span className={cn("block h-full rounded-full", part >= 0.8 ? "bg-pending-fill" : "bg-foreground/60")} style={{ width: `${part * 100}%` }} />
      </span>
    </span>
  );
}

function WaitingCell({ m }: { m: MachineUse }) {
  const w = m.pressure && worst(m.pressure);
  if (!w) return <span className="text-subtle">–</span>;
  if (w.now === 0) return <span className="font-mono text-[12px] text-subtle">0%</span>;
  return (
    <span className="whitespace-nowrap text-[12px]">
      <span className="font-mono tabular">{percent(w.now)}</span> <span className="text-[11.5px] text-muted">on {w.name}</span>
    </span>
  );
}

/** The running machines, the busiest by the chosen column first; one with no value there last. */
export function UsageMachines({ u, project }: { u: ProjectUsage; project: string }) {
  const [sort, setSort] = useState<ColumnId>("cpu");
  const by = columns.find((c) => c.id === sort)!.by;
  const rows = u.machines.slice().sort((a, b) => (by(b) ?? -1) - (by(a) ?? -1));
  const name = (m: MachineUse) => (
    <Link to={machinePath(m.kind)} params={{ project, name: m.name }} className="block min-w-0">
      <span className="block truncate font-medium group-hover:text-accent">{m.name}</span>
      <span className="block text-[11.5px] text-subtle">{m.kind === "Container" ? "Container" : "VM"}</span>
    </Link>
  );
  if (rows.length === 0 && !u.other) {
    return (
      <Card>
        <CardHeader title="Machines" />
        <CardEmpty>{u.running === undefined ? "Which machines are running is not known." : "No machine is running."}</CardEmpty>
      </Card>
    );
  }
  return (
    <section aria-label="Machines">
      <div className="mb-2 flex items-center justify-between gap-4 md:hidden">
        <h2 className="text-[13px] font-medium">Machines</h2>
        <label className="flex items-center gap-2 text-[12px] text-muted">
          Sort by
          <select value={sort} onChange={(e) => setSort(e.target.value as ColumnId)} className="field-select h-8 appearance-none rounded-md border bg-surface pl-2.5 pr-8 text-[12.5px] text-foreground">
            {columns.map((c) => (
              <option key={c.id} value={c.id}>
                {c.label}
              </option>
            ))}
          </select>
        </label>
      </div>
      <Card className="md:hidden">
        <ul className="divide-y">
          {rows.map((m) => (
            <li key={`${m.kind}/${m.name}`} className="group px-4 py-3 text-[13px]">
              <div className="grid grid-cols-[minmax(0,1fr)_auto] items-start gap-3">
                {name(m)}
                <span className="grid grid-cols-[56px_auto] items-center gap-x-2.5 gap-y-1 text-right text-[12px]">
                  <Spark measures={[m.cpu]} max={topOf(m.cpu)} end={u.at} className="h-4 w-14" />
                  {cpuValue(m.cpu)}
                  <Spark measures={[m.memory]} max={topOf(m.memory)} end={u.at} className="h-4 w-14" />
                  {memoryValue(m.memory)}
                </span>
              </div>
              <div className="mt-2 grid grid-cols-2 gap-x-6">
                <Pair a={["Read", m.diskRead]} b={["Write", m.diskWrite]} />
                <Pair a={["In", m.netIn]} b={["Out", m.netOut]} />
              </div>
              {(sort === "space" || sort === "pressure") && (
                <div className="mt-2 flex items-center justify-between text-[12px] text-muted">
                  {columns.find((c) => c.id === sort)!.label}
                  {sort === "space" ? <SpaceCell disks={m.disks} /> : <WaitingCell m={m} />}
                </div>
              )}
            </li>
          ))}
          {u.other && <OtherLine other={u.other} />}
        </ul>
      </Card>
      <Card className="hidden overflow-x-auto md:block">
        <table className="w-full min-w-[900px] text-[13px]">
          <thead>
            <tr className={theadRow}>
              <Th className="w-[17%]">Machine</Th>
              {columns.map((c) => (
                <Th key={c.id} aria-sort={sort === c.id ? "descending" : undefined} className={cn(sort === c.id && "text-foreground")}>
                  <button type="button" onClick={() => setSort(c.id)} className="inline-flex items-center gap-1 hover:text-foreground">
                    {c.label}
                    <ArrowDown className={cn("size-3", sort !== c.id && "invisible")} />
                  </button>
                </Th>
              ))}
            </tr>
          </thead>
          <tbody>
            {rows.map((m) => (
              <tr key={`${m.kind}/${m.name}`} className={tbodyRow}>
                <td className="max-w-0 px-4 py-2.5">{name(m)}</td>
                <td className="px-4 py-2.5">
                  <Spark measures={[m.cpu]} max={topOf(m.cpu)} end={u.at} className="h-4 w-24" />
                  <span className="mt-1 block text-[12px]">{cpuValue(m.cpu)}</span>
                </td>
                <td className="px-4 py-2.5">
                  <Spark measures={[m.memory]} max={topOf(m.memory)} end={u.at} className="h-4 w-24" />
                  <span className="mt-1 block text-[12px]">{memoryValue(m.memory)}</span>
                </td>
                <td className="px-4 py-2.5">
                  <Pair a={["Read", m.diskRead]} b={["Write", m.diskWrite]} />
                </td>
                <td className="px-4 py-2.5">
                  <Pair a={["In", m.netIn]} b={["Out", m.netOut]} />
                </td>
                <td className="px-4 py-2.5">
                  <SpaceCell disks={m.disks} />
                </td>
                <td className="px-4 py-2.5">
                  <WaitingCell m={m} />
                </td>
              </tr>
            ))}
            {u.other && (
              <tr>
                <td colSpan={7} className="p-0">
                  <OtherLine other={u.other} />
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </Card>
    </section>
  );
}

function OtherLine({ other }: { other: NonNullable<ProjectUsage["other"]> }) {
  return (
    <div className="flex items-baseline justify-between gap-4 px-4 py-2.5 text-[12.5px] text-muted">
      <span>{other.count} more {other.count === 1 ? "machine" : "machines"} your role does not show</span>
      <span className="text-[12px]">{cpuValue(other.cpu)}</span>
    </div>
  );
}

function SpaceBar({ label, used, size, missing = 0 }: { label: string } & Space) {
  const part = used !== undefined && size ? used / size : 0;
  return (
    <div className="py-2 text-[13px]">
      <div className="flex items-baseline justify-between gap-3">
        <span className="min-w-0 truncate text-muted">{label}</span>
        <span className="text-[12.5px]">
          <Of now={gib(used)} of={gib(size)} unit="GiB" />
        </span>
      </div>
      <div className="mt-1.5 h-1 overflow-hidden rounded-full bg-surface-2">
        <div className={cn("h-full rounded-full", part >= 0.8 ? "bg-pending-fill" : "bg-foreground/70")} style={{ width: `${part * 100}%` }} />
      </div>
      {missing > 0 && <Note>{leaves(missing)}</Note>}
    </div>
  );
}

/** Disk space, each kind on its own, and what the containers wait for. */
export function UsageSpaceAndWaiting({ u }: { u: ProjectUsage }) {
  return (
    <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
      <Card>
        <CardHeader title="Disk space" />
        <div className="px-4 py-2">
          {u.filesystem && <SpaceBar label="Containers, files" {...u.filesystem} />}
          {u.storage && <SpaceBar label="VMs and other disks, stored" {...u.storage} />}
          {!u.filesystem && !u.storage && <div className="py-1.5 text-[13px] text-muted">{u.nodesUnread > 0 ? "Disk space is not known." : "No disks."}</div>}
        </div>
      </Card>
      {u.pressure && (
        <Card>
          <CardHeader title="Time spent waiting" action={<span className="text-[12px] text-subtle">highest container</span>} />
          <div className="px-4 py-2">
            <PressureRows p={u.pressure} end={u.at} />
            {u.pressureMissing > 0 && <Note>{leaves(u.pressureMissing)}</Note>}
          </div>
        </Card>
      )}
    </div>
  );
}

function PressureRows({ p, end }: { p: Pressure; end: Date }) {
  const rows: [string, Measure][] = [["CPU", p.cpu], ["Memory", p.memory], ["IO", p.io]];
  return (
    <>
      {rows.map(([l, m]) => (
        <div key={l} className="grid grid-cols-[72px_minmax(0,1fr)_56px] items-center gap-3 py-1.5 text-[13px]">
          <span className="text-muted">{l}</span>
          <Spark measures={[m]} max={1} end={end} className="h-5 w-full" />
          <span className="text-right font-mono text-[12.5px] tabular">{percent(m.now)}</span>
        </div>
      ))}
    </>
  );
}

/** What a machine's Usage card has under its CPU and memory: disk and network, its disks' space, and a container's waiting. */
export function MachineMore({ m, end }: { m: MachineUse; end: Date }) {
  const parts: { title: string; lines: Line[] }[] = [
    { title: "Disk", lines: diskLines(m) },
    { title: "Network", lines: netLines(m) },
  ];
  return (
    <>
      {parts.map((p) => (
        <section key={p.title} className="px-4 pb-3 pt-3">
          <div className="flex items-baseline justify-between gap-3 text-[13px]">
            <span className="text-muted">{p.title}</span>
            <Legend lines={p.lines} />
          </div>
          <Spark measures={p.lines.map((l) => l.measure)} max={top(p.lines)} end={end} className="mt-2.5 h-9 w-full" />
        </section>
      ))}
      {m.disks.length > 0 && (
        <section className="px-4 py-2">
          {m.disks.map((d) => (
            <SpaceBar key={d.name} label={d.name ? `Disk ${d.name}` : "Root disk"} used={d.used} size={d.size} />
          ))}
        </section>
      )}
      {m.pressure && (
        <section className="px-4 pb-2.5 pt-3">
          <div className="mb-1 text-[13px] text-muted">Time spent waiting</div>
          <PressureRows p={m.pressure} end={end} />
        </section>
      )}
    </>
  );
}
