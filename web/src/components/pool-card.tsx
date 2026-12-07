// The Overviews' pool card: who uses the tenant's memory pool now, and its
// CPU pool's row (components/cpu-pool-row.tsx), as
// docs/decisions/console-design.md ("Memory pools") says.

import { Link } from "@tanstack/react-router";
import { Ban, ChevronRight, TriangleAlert } from "lucide-react";
import { useEffect, useLayoutEffect, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { CpuPoolRow, CpuPoolRowPlaceholder } from "@/components/cpu-pool-row";
import { FittingText } from "@/components/fitting-text";
import { KilledIcon, StuckIcon } from "@/components/machine-memory";
import { Card, StatusDot, phaseLabel } from "@/components/ui";
import { cn } from "@/lib/cn";
import { useCpuPoolRead } from "@/lib/cpu-pool";
import { ago, machinePath } from "@/lib/machines";
import { usePoolRead, type PoolEntry, type PoolOccupancy } from "@/lib/memory-pool";
import { formatNumber } from "@/lib/quantity";

/**
 * A segment: one machine, a narrow strip's "+N" group, or other projects'
 * machines; in GiB, reserved, used, borrowed past reservations, and its
 * length, reserved plus borrowed.
 */
type Segment = { key: string; e?: PoolEntry; group?: PoolEntry[]; reservedGi: number; useGi: number; borrowedGi: number; lengthGi: number };

/** The least width of a segment on a narrow screen, in px, and the gap between two. */
const minSegmentPx = 26;
const segmentGapPx = 2;

/**
 * The segments as a strip of trackPx holds them on a narrow screen, where
 * each is at least minSegmentPx wide: past what fits, the smallest of the
 * caller's machines, at the end of its own, become one "+N" piece before
 * the other projects'. trackPx zero, unknown, groups nothing.
 */
export function fitSegments(segments: Segment[], trackPx: number): Segment[] {
  if (trackPx <= 0) return segments;
  // The track's padding is a gap wide on each side.
  const fits = Math.max(Math.floor((trackPx - segmentGapPx) / (minSegmentPx + segmentGapPx)), 2);
  if (segments.length <= fits) return segments;
  const other = segments.filter((x) => !x.e);
  const own = segments.filter((x) => x.e);
  const keep = Math.max(fits - 1 - other.length, 0);
  const grouped = own.slice(keep);
  const group: Segment = {
    key: "more",
    group: grouped.map((x) => x.e!),
    reservedGi: grouped.reduce((sum, x) => sum + x.reservedGi, 0),
    useGi: grouped.reduce((sum, x) => sum + x.useGi, 0),
    borrowedGi: grouped.reduce((sum, x) => sum + x.borrowedGi, 0),
    lengthGi: grouped.reduce((sum, x) => sum + x.lengthGi, 0),
  };
  return [...own.slice(0, keep), group, ...other];
}

/** Below this much free, in GiB, the pool reads as full. */
const fullBelowGi = 1 / 8;

/** The width of a machine's card, in px. */
const cardWidth = 260;

const gib = (v: number) => `${formatNumber(+v.toFixed(2))} GiB`;

/**
 * What a machine's guest uses: what it says; what the machine has when its
 * guest does not say; its reservation when its node cannot tell either.
 */
const guestUseOf = (e: PoolEntry) => e.inUseGi ?? e.nowGi ?? e.reservedGi;

/** A machine's figures as its segment draws them. */
const sizesOf = (e: PoolEntry) => {
  const useGi = guestUseOf(e);
  return { reservedGi: e.reservedGi, useGi, borrowedGi: Math.max(useGi - e.reservedGi, 0), lengthGi: Math.max(e.reservedGi, useGi) };
};

const dedicated = (e: PoolEntry) => e.reservedGi >= e.memoryGi;

/** Dedicated machines first, then Shared ones by how long they are drawn, largest first. */
function byPoolOrder(a: PoolEntry, b: PoolEntry): number {
  return Number(!dedicated(a)) - Number(!dedicated(b)) || sizesOf(b).lengthGi - sizesOf(a).lengthGi;
}

/**
 * The segments in order: the project's machines, or all the caller reads,
 * then the rest as one piece, with what the API summed.
 */
export function poolSegments(o: PoolOccupancy, project?: string): Segment[] {
  const own = (project ? o.entries.filter((e) => e.project === project) : o.entries).slice().sort(byPoolOrder);
  const segments: Segment[] = own.map((e) => ({ key: `${e.project}/${e.kind}/${e.name}`, e, ...sizesOf(e) }));
  const rest = project ? o.entries.filter((e) => e.project !== project) : [];
  const other = { reservedGi: 0, useGi: 0, borrowedGi: 0, lengthGi: 0 };
  if (o.other) {
    other.reservedGi = o.other.reservedGi;
    other.useGi = o.other.inUseGi;
    other.borrowedGi = Math.max(o.other.inUseGi - o.other.reservedGi, 0);
    other.lengthGi = Math.max(o.other.reservedGi, o.other.inUseGi);
  }
  for (const e of rest) {
    const s = sizesOf(e);
    other.reservedGi += s.reservedGi;
    other.useGi += s.useGi;
    other.borrowedGi += s.borrowedGi;
    other.lengthGi += s.lengthGi;
  }
  if (other.lengthGi > 0) segments.push({ key: "other", ...other });
  return segments;
}

type Mark = "killed" | "stuck";

const markOf = (e?: PoolEntry): Mark | undefined => (e?.killedAt ? "killed" : e?.stuckSince ? "stuck" : undefined);

/** The state colour a marked segment's fills take a little of. */
const markColour = (mark: Mark) => (mark === "killed" ? "var(--fail)" : "var(--pending)");

/**
 * A segment's label: its name, after the mark's glyph when it has one, the
 * glyph lightened on the dark reserved fill. Where the segment is too narrow
 * for the name the glyph stands alone in its middle; nothing overflows it.
 */
function SegmentLabel({ name, mark, onDark }: { name: string; mark?: Mark; onDark: boolean }) {
  const ink = mark ? (onDark ? `color-mix(in oklab, ${markColour(mark)} 55%, var(--surface))` : markColour(mark)) : undefined;
  const Glyph = mark === "killed" ? Ban : TriangleAlert;
  return (
    <span className="flex w-full min-w-0 items-center justify-center gap-[3px] leading-none @[40px]:justify-start">
      {mark && <Glyph aria-hidden data-mark={mark} className="size-[11px] shrink-0" strokeWidth={2.5} style={{ color: ink }} />}
      <span className={cn("min-w-0 truncate leading-[14px]", mark ? "hidden @[40px]:inline" : "max-w-full")}>{name}</span>
    </span>
  );
}

type Fill = "use" | "borrowed" | "reserved" | "free";

const swatchClass: Record<Fill, string> = {
  use: "bg-foreground/75",
  borrowed: "pool-borrowed",
  reserved: "bg-foreground/25",
  free: "border border-border-strong bg-surface-2",
};

function Swatch({ kind }: { kind: Fill }) {
  return <span aria-hidden className={cn("inline-block h-2 w-3 rounded-[2px]", swatchClass[kind])} />;
}

/** "1 GiB" in the mono figures of the card, the words around it plain. */
function figures(text: string): ReactNode {
  return text.split(/(\d+(?:\.\d+)?(?: GiB)?)/).map((part, i) =>
    i % 2 === 1 ? (
      <span key={i} className="font-mono">
        {part}
      </span>
    ) : (
      part
    ),
  );
}

/** What a machine's card says of its memory, in the longest words that fit. */
function MemoryLine({ e }: { e: PoolEntry }) {
  const s = sizesOf(e);
  const n = (v: number) => formatNumber(+v.toFixed(2));
  const reserved = dedicated(e) ? `${gib(e.memoryGi)} Dedicated` : `${gib(e.reservedGi)} reserved`;
  const borrowed = s.borrowedGi > 0 ? `${gib(s.borrowedGi)} over reserved` : undefined;
  const upTo = dedicated(e) ? undefined : `up to ${gib(e.memoryGi)}`;
  // What its guest uses; what it holds when its guest does not say; nothing when its node cannot tell either.
  const [use, useBare] =
    e.inUseGi !== undefined ? [`${gib(e.inUseGi)} in use`, `${n(e.inUseGi)} in use`] : e.nowGi !== undefined ? [`holds ${gib(e.nowGi)}`, `holds ${n(e.nowGi)}`] : [undefined, undefined];
  const whole = [use, reserved, borrowed, upTo].filter(Boolean).join(" · ");
  // Shorter, the units go but the last's; then a Shared machine keeps what it may grow to past its reserved figure.
  const bare = [useBare, dedicated(e) ? reserved : `${n(e.reservedGi)} reserved`, borrowed && `${n(s.borrowedGi)} over reserved`, upTo]
    .filter(Boolean)
    .join(" · ");
  const texts = upTo
    ? [
        whole,
        bare,
        [useBare, borrowed && `${n(s.borrowedGi)} over reserved`, upTo].filter(Boolean).join(" · "),
        [useBare, upTo].filter(Boolean).join(" · "),
        use ?? reserved,
      ]
    : [whole, bare, [use, reserved].filter(Boolean).join(" · "), use ?? reserved];
  const from = e.inUseGi !== undefined ? undefined : e.nowGi !== undefined ? "Size from what it holds" : "Size from its reservation";
  return (
    <>
      <div className="flex">
        <FittingText texts={texts} render={figures} className="min-w-0 truncate whitespace-nowrap" />
      </div>
      {from && <div className="mt-0.5 text-[11.5px] text-subtle">{from}</div>}
    </>
  );
}

/** A segment's card: the machine's name (a link when pinned), kind, project, state, memory and problem; or the other projects' total. */
function SegmentCard({ s, pinned }: { s: Segment; pinned: boolean }) {
  const e = s.e;
  if (s.group) {
    return (
      <div className="text-[12.5px]">
        <div>
          <span className="font-medium">{s.group.length} more machines</span> · {figures(`${gib(s.useGi)} in use · ${gib(s.reservedGi)} reserved`)}
        </div>
        <div className="mt-1 line-clamp-3 text-[11.5px] text-muted">{s.group.map((g) => g.name).join(", ")}</div>
      </div>
    );
  }
  if (!e) {
    return (
      <div className="text-[12.5px]">
        <span className="font-medium text-muted">Other projects</span> · {figures(`${gib(s.useGi)} in use · ${gib(s.reservedGi)} reserved`)}
      </div>
    );
  }
  const name = pinned ? (
    <Link to={machinePath(e.kind)} params={{ project: e.project, name: e.name }} className="flex min-w-0 items-center gap-0.5 font-medium text-accent">
      <span className="truncate">{e.name}</span>
      <ChevronRight className="size-3.5 shrink-0" />
    </Link>
  ) : (
    <span className="min-w-0 truncate font-medium">{e.name}</span>
  );
  return (
    <div className="text-[12.5px]">
      <div className="flex items-baseline justify-between gap-3">
        {name}
        <span className="shrink-0 text-[11.5px] text-subtle">{e.kind === "Container" ? "Container" : "VM"}</span>
      </div>
      <div className="mt-0.5 flex items-center justify-between gap-3">
        <span className="min-w-0 truncate font-mono text-[11.5px] text-subtle">{e.project}</span>
        <span className="flex shrink-0 items-center gap-1.5 text-[12px] text-muted">
          <StatusDot phase={e.phase} />
          {phaseLabel(e.phase)}
        </span>
      </div>
      <div className="mt-2 border-t pt-2 tabular">
        <MemoryLine e={e} />
      </div>
      {e.killedAt && (
        <div className="mt-1.5 flex items-center gap-1 text-[12px] text-fail">
          <KilledIcon />
          Stopped for memory {ago(e.killedAt)} ago
        </div>
      )}
      {e.stuckSince && (
        <div className="mt-1.5 flex items-center gap-1 text-[12px] text-pending">
          <StuckIcon />
          Not sharing memory
        </div>
      )}
    </div>
  );
}

/** What a segment is called to a screen reader: the machine and its state, or the other projects. */
function segmentLabel(s: Segment): string {
  const sizes = `${gib(s.useGi)} in use, ${gib(s.reservedGi)} reserved${s.borrowedGi > 0 ? `, ${gib(s.borrowedGi)} over reserved` : ""}`;
  if (s.group) return `${s.group.length} more machines, ${sizes}`;
  if (!s.e) return `Other projects, ${sizes}`;
  const state = s.e.killedAt ? ", stopped for memory" : s.e.stuckSince ? ", not sharing memory" : "";
  // Its guest's use only when it says it.
  const use = s.e.inUseGi !== undefined ? `, ${gib(s.e.inUseGi)} in use` : "";
  const upTo = dedicated(s.e) ? "" : `, up to ${gib(s.e.memoryGi)}`;
  return `${s.e.name}${state}${use}, ${gib(s.reservedGi)} reserved${s.borrowedGi > 0 ? `, ${gib(s.borrowedGi)} over reserved` : ""}${upTo}`;
}

/** A segment's fills: muted for other projects, tinted for a marked machine. */
function fills(s: Segment): { use?: CSSProperties; reserved?: CSSProperties; useClass: string; reservedClass: string; borrowedClass: string } {
  const mark = markOf(s.e);
  if (s.group) return { useClass: "bg-foreground/60", reservedClass: "bg-foreground/20", borrowedClass: "pool-borrowed" };
  if (!s.e) return { useClass: "bg-foreground/35", reservedClass: "bg-foreground/12", borrowedClass: "pool-borrowed opacity-60" };
  if (!mark) return { useClass: "bg-foreground/75", reservedClass: "bg-foreground/25", borrowedClass: "pool-borrowed" };
  const c = markColour(mark);
  return {
    use: { background: `color-mix(in oklab, color-mix(in oklab, var(--foreground) 62%, ${c}) 80%, transparent)` },
    reserved: { background: `color-mix(in oklab, color-mix(in oklab, var(--foreground) 45%, ${c}) 32%, transparent)` },
    useClass: "",
    reservedClass: "",
    borrowedClass: "pool-borrowed",
  };
}

/** Whether the screen is narrow (under Tailwind's sm), where segments keep a least width and the pinned card opens above. */
function useNarrow(): boolean {
  const query = "(max-width: 639px)";
  const media = typeof window !== "undefined" && typeof window.matchMedia === "function" ? window.matchMedia(query) : undefined;
  const [narrow, setNarrow] = useState(media?.matches ?? false);
  useEffect(() => {
    if (!media) return;
    const change = () => setNarrow(media.matches);
    media.addEventListener("change", change);
    return () => media.removeEventListener("change", change);
  }, [media]);
  return narrow;
}

/** The card's first line: "Memory", "not current" when the answer is not of now, and the legend. */
function Legend({ current }: { current: boolean }) {
  return (
    <div className="mb-2 flex flex-wrap items-center justify-between gap-x-4 gap-y-1">
      <span className="text-[12px] text-muted">
        Memory
        {!current && <span className="text-pending"> · not current</span>}
      </span>
      <span className="flex items-center gap-3 text-[11px] text-subtle">
        {([
          ["use", "in use"],
          ["borrowed", "over reserved"],
          ["reserved", "reserved"],
          ["free", "free"],
        ] as const).map(([kind, word]) => (
          <span key={kind} className="flex items-center gap-1.5">
            <Swatch kind={kind} />
            {word}
          </span>
        ))}
      </span>
    </div>
  );
}

/**
 * The scale's left end, longest first: use, reservations, what may be used
 * and what nothing reserves; on a project's Overview, the others' too.
 */
export function poolScale(o: PoolOccupancy, segments: Segment[], project?: string): string[] {
  const sum = (xs: Segment[], f: (s: Segment) => number) => xs.reduce((t, s) => t + f(s), 0);
  const mine = segments.filter((s) => s.key !== "other");
  const other = segments.find((s) => s.key === "other");
  const use = sum(mine, (s) => s.useGi);
  const reserved = sum(mine, (s) => s.reservedGi);
  const upTo = (project ? o.entries.filter((e) => e.project === project) : o.entries).reduce((t, e) => t + e.memoryGi, 0) + (project ? 0 : (o.other?.memoryGi ?? 0));
  const free = Math.max(o.sizeGi - reserved - (other?.reservedGi ?? 0), 0);
  if (!other) {
    return [
      `${gib(use)} in use · ${gib(reserved)} reserved · up to ${gib(upTo)} · ${gib(free)} not reserved`,
      `${gib(use)} in use · ${gib(reserved)} reserved · up to ${gib(upTo)}`,
      `${gib(use)} in use · ${gib(reserved)} reserved`,
      `${gib(use)} in use`,
    ];
  }
  return [
    `This project ${gib(use)} in use, ${gib(reserved)} reserved, up to ${gib(upTo)} · other projects ${gib(other.useGi)} in use, ${gib(other.reservedGi)} reserved · ${gib(free)} not reserved`,
    `This project ${gib(use)} in use, ${gib(reserved)} reserved · others ${gib(other.useGi)} in use, ${gib(other.reservedGi)} reserved`,
    `${gib(use)} in use, ${gib(reserved)} reserved here · others ${gib(other.reservedGi)} reserved`,
    `${gib(use)} in use · ${gib(reserved)} reserved here`,
    `${gib(use)} in use here`,
  ];
}

/**
 * The legend, the strip and its card, for a pool's occupancy; project set,
 * that project's machines named and the rest muted. Not current, the strip
 * is dimmed and the legend says so. linked, the machine open in the CPU
 * strip, lights here too; onOpen says which this one opens.
 */
export function PoolStrip({
  occupancy,
  project,
  linked,
  onOpen,
}: {
  occupancy: PoolOccupancy;
  project?: string;
  linked?: string | null;
  onOpen?: (key: string | null) => void;
}) {
  const narrow = useNarrow();
  const track = useRef<HTMLDivElement>(null);
  const [trackPx, setTrackPx] = useState(0);
  useLayoutEffect(() => {
    const el = track.current;
    if (!el) return;
    setTrackPx(el.clientWidth);
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(() => setTrackPx(el.clientWidth));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  const all = poolSegments(occupancy, project);
  const segments = narrow ? fitSegments(all, trackPx) : all;
  const [open, setOpen] = useState<string | null>(null);
  const [pinned, setPinned] = useState(false);
  // Where the open card goes, from its segment as drawn: left, and its bottom above the strip.
  const [place, setPlace] = useState({ left: 0, bottom: 0 });
  // The pointer of the last press: a mouse's click leads on, a touch's pins the card.
  const pointer = useRef("mouse");
  const root = useRef<HTMLDivElement>(null);

  // A pinned card closes on a press anywhere but the strip and the card,
  // which goes on to whatever it pressed.
  useEffect(() => {
    if (!pinned) return;
    const close = (ev: PointerEvent) => {
      if (root.current && ev.target instanceof Node && root.current.contains(ev.target)) return;
      setPinned(false);
      setOpen(null);
    };
    document.addEventListener("pointerdown", close, true);
    return () => document.removeEventListener("pointerdown", close, true);
  }, [pinned]);

  // The open segment, gone when a later answer no longer has it.
  const openSegment = segments.find((s) => s.key === open);
  // What lights: the segment open here; else the machine open in the CPU strip, where it has a segment here.
  const litKey = openSegment ? openSegment.key : linked && segments.some((s) => s.key === linked) ? linked : null;
  // The CPU strip is told the machine open here: a machine's alone, as
  // "more" and "other" hold different machines in each strip; none once it
  // is gone, or this strip is.
  const openMachine = openSegment?.e ? openSegment.key : null;
  useEffect(() => onOpen?.(openMachine), [openMachine, onOpen]);
  useEffect(() => () => onOpen?.(null), [onOpen]);
  useLayoutEffect(() => {
    const r = root.current;
    const el = open ? r?.querySelector<HTMLElement>(`[data-segment="${CSS.escape(open)}"]`) : null;
    if (!r || !el || !track.current) return;
    const middle = el.offsetLeft + el.offsetWidth / 2;
    const left = Math.max(0, Math.min(middle - cardWidth / 2, r.clientWidth - cardWidth));
    setPlace({ left, bottom: r.clientHeight - track.current.offsetTop + 8 });
  }, [open, segments.length, trackPx]);

  // Borrowing takes other machines' idle reservations, so what is drawn may
  // pass the pool; full is all of it reserved, or all of it in use.
  const drawn = segments.reduce((sum, s) => sum + s.lengthGi, 0);
  const freeGi = Math.max(0, occupancy.sizeGi - drawn);
  const total = (f: (s: Segment) => number) => segments.reduce((sum, s) => sum + f(s), 0);
  const full = occupancy.sizeGi - Math.max(total((s) => s.reservedGi), total((s) => s.useGi)) < fullBelowGi;
  const scale = poolScale(occupancy, all, project);

  const handlers = (s: Segment) => ({
    onPointerEnter: (ev: React.PointerEvent) => ev.pointerType === "mouse" && !pinned && setOpen(s.key),
    onPointerLeave: (ev: React.PointerEvent) => ev.pointerType === "mouse" && !pinned && setOpen(null),
    onPointerDown: (ev: React.PointerEvent) => {
      pointer.current = ev.pointerType;
    },
    onFocus: () => !pinned && setOpen(s.key),
    onBlur: () => !pinned && setOpen(null),
    onClick: (ev: React.MouseEvent) => {
      // A touch pins the card; a mouse, or a key (no pointer at all), goes on.
      if (ev.detail !== 0 && pointer.current !== "mouse") {
        ev.preventDefault();
        setOpen(s.key);
        setPinned(true);
      }
    },
  });

  return (
    <div ref={root} className="relative">
      <Legend current={occupancy.current} />
      <div className={cn(!occupancy.current && "opacity-50")} data-current={occupancy.current || undefined}>
        <div
          ref={track}
          data-testid="pool-track"
          data-full={full || undefined}
          className={cn("flex h-6 gap-[2px] overflow-hidden rounded-[3px] bg-surface-2 p-[2px]", full ? "ring-2 ring-foreground/80" : "ring-1 ring-border-strong")}
        >
          {segments.map((s) => {
            const lit = litKey === null || litKey === s.key;
            // Its parts, of its length: in use within reservations, the rest
            // of them, and what is borrowed past them. A summed piece's use
            // within is its use less its borrowing, not the least of its sums.
            const of = (v: number) => (s.lengthGi > 0 ? v / s.lengthGi : 0);
            const within = Math.max(s.useGi - s.borrowedGi, 0);
            const usePart = of(within);
            const reservedPart = of(Math.max(s.reservedGi - within, 0));
            const borrowedPart = of(s.borrowedGi);
            const f = fills(s);
            const label = (onDark: boolean) =>
              s.e ? (
                <SegmentLabel name={s.e.name} mark={markOf(s.e)} onDark={onDark} />
              ) : s.group ? (
                <span className="w-full truncate text-center leading-[14px]">+{s.group.length}</span>
              ) : (
                <span className="hidden w-full truncate leading-[14px] text-foreground/75 @[84px]:block">Other projects</span>
              );
            const className = cn(
              "relative flex min-w-0 cursor-pointer overflow-hidden rounded-[2px] outline-none transition-opacity focus-visible:ring-2 focus-visible:ring-accent max-sm:min-w-[26px]",
              !lit && "opacity-35",
            );
            const body = (
              <>
                {usePart > 0 && <span data-part="use" className={cn("h-full shrink-0", f.useClass)} style={{ width: `${usePart * 100}%`, ...f.use }} />}
                {reservedPart > 0 && <span data-part="reserved" className={cn("h-full shrink-0", f.reservedClass)} style={{ width: `${reservedPart * 100}%`, ...f.reserved }} />}
                {borrowedPart > 0 && <span data-part="borrowed" className={cn("h-full shrink-0", f.borrowedClass)} style={{ width: `${borrowedPart * 100}%` }} />}
                {/* The name twice, each cut to the part it reads on: the
                    surface's colour over what is in use, the foreground's
                    over the rest, in either theme. */}
                {[true, false].map((dark) => (
                  <span
                    key={String(dark)}
                    aria-hidden
                    className={cn("@container absolute inset-0 flex items-center overflow-hidden px-1 text-[10.5px]", dark ? "text-surface" : "text-foreground")}
                    style={{ clipPath: dark ? `inset(0 ${100 - usePart * 100}% 0 0)` : `inset(0 0 0 ${usePart * 100}%)` }}
                  >
                    {label(dark)}
                  </span>
                ))}
              </>
            );
            const common = { "aria-label": segmentLabel(s), "data-segment": s.key, className, style: { flex: `${s.lengthGi} 1 0` }, ...handlers(s) };
            return s.e ? (
              <Link key={s.key} to={machinePath(s.e.kind)} params={{ project: s.e.project, name: s.e.name }} {...common}>
                {body}
              </Link>
            ) : (
              <button key={s.key} type="button" {...common}>
                {body}
              </button>
            );
          })}
          {freeGi > 0 && <span className="min-w-0" style={{ flex: `${freeGi} 1 0` }} />}
        </div>
        <div className="mt-1 flex justify-between gap-3 font-mono text-[10.5px] text-subtle tabular">
          {/* What is in use and reserved, until the pool is full: then only its size, in ink. */}
          {!full ? <FittingText texts={scale} render={figures} className="min-w-0 truncate whitespace-nowrap font-sans" /> : <span />}
          <span className={cn("shrink-0", full && "font-medium text-foreground")}>{gib(occupancy.sizeGi)}</span>
        </div>
      </div>
      {openSegment && (
        <div
          role="tooltip"
          // Over the strip, so the CPU row under it stays in sight; on a
          // narrow screen above the legend too, clear of a finger.
          className="absolute bottom-[var(--pool-card-bottom)] z-20 rounded-lg border bg-surface px-3 py-2.5 shadow-lg max-sm:bottom-[calc(100%+16px)]"
          style={{ width: cardWidth, left: place.left, ["--pool-card-bottom" as string]: `${place.bottom}px` }}
          onPointerEnter={(ev) => ev.pointerType === "mouse" && setOpen(openSegment.key)}
          onPointerLeave={(ev) => ev.pointerType === "mouse" && !pinned && setOpen(null)}
        >
          <SegmentCard s={openSegment} pinned={pinned} />
        </div>
      )}
    </div>
  );
}

/**
 * The card on a tenant's Overview, or a project's (project set), right under
 * the tiles, for a tenant the page knows has a memory pool (enabled), a CPU
 * pool (cpu, with the plan's CPUs), or both: the memory strip, and under it
 * the CPU row. Until its first answer each part holds its place, blank and
 * as tall as it is calm; a part goes only when its answer fails, the tenant
 * turns out to have no memory pool, or its asks keep failing (usePoolRead,
 * useCpuPoolRead). The CPU row opening into its strip, while the pool slows
 * its machines, is the one other change in the card's height.
 */
export function PoolCard({ tenant, project, enabled = true, cpu }: { tenant: string; project?: string; enabled?: boolean; cpu?: { planCPU: number } }) {
  const read = usePoolRead(tenant, enabled);
  const cpuRead = useCpuPoolRead(tenant, !!cpu);
  // The machine open in either strip, which the other lights too.
  const [memoryOpen, setMemoryOpen] = useState<string | null>(null);
  const [cpuOpen, setCpuOpen] = useState<string | null>(null);
  const memory = read && read.state !== "failed" && read.state !== "none" ? read : undefined;
  const cpuShown = cpu && cpuRead && cpuRead.state !== "failed" && cpuRead.state !== "none" ? cpuRead : undefined;
  if (!memory && !cpuShown) return null;
  const cpuPart =
    cpuShown?.state === "read" ? (
      <CpuPoolRow
        o={cpuShown.occupancy}
        throttled={cpuShown.throttled}
        planCPU={cpu!.planCPU}
        project={project}
        linked={memoryOpen}
        onOpen={setCpuOpen}
        divided={!!memory}
      />
    ) : cpuShown ? (
      <CpuPoolRowPlaceholder divided={!!memory} />
    ) : null;
  const label = memory ? "Memory pool" : "CPU pool";
  if (memory?.state === "pending") {
    return (
      <Card className="px-4 pb-3 pt-3" aria-label={label} aria-busy data-loading>
        {/* The same lines as the card's, unseen, so it is as tall. */}
        <div aria-hidden className="invisible">
          <Legend current />
        </div>
        <div aria-hidden data-testid="pool-track-placeholder" className="h-6 animate-pulse rounded-[3px] bg-surface-2 ring-1 ring-border-strong" />
        <div aria-hidden className="invisible mt-1 font-mono text-[10.5px] tabular">
          0 GiB
        </div>
        {cpuPart}
      </Card>
    );
  }
  return (
    <Card className="px-4 pb-3 pt-3" aria-label={label} aria-busy={(!memory && cpuShown?.state === "pending") || undefined}>
      {memory && <PoolStrip occupancy={memory.occupancy} project={project} linked={cpuOpen} onOpen={setMemoryOpen} />}
      {cpuPart}
    </Card>
  );
}
