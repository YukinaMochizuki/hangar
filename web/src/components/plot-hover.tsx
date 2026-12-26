// The value under the pointer on a chart of a time range: a line at the
// nearest point, and a note of its time and values. It lies over a plot in a
// positioned box, so the plot itself is drawn once however the pointer moves.

import { useState, type PointerEvent } from "react";
import { cn } from "@/lib/cn";
import { axisTime, type Point } from "@/lib/monitoring";

/** A line as the note names it; the label is empty when it is the only one. */
export type HoverLine = { label: string; points: Point[]; text: (v: number) => string };

/** The time nearest to `at` that any line has a point at. */
export function nearestTime(lines: HoverLine[], at: number): number | undefined {
  let best: number | undefined;
  for (const l of lines) {
    for (const p of l.points) {
      const t = p.time.getTime();
      if (best === undefined || Math.abs(t - at) < Math.abs(best - at)) best = t;
    }
  }
  return best;
}

/** The note's times are minutes; `end` is the plot's right edge, and a point within the last minute is now. */
export function PlotHover({ lines, start, end }: { lines: HoverLine[]; start: number; end: number }) {
  // Where the pointer is, as a time, so new samples move what it reads.
  const [at, setAt] = useState<number>();
  const shown = lines.map((l) => ({ ...l, points: l.points.filter((p) => p.time.getTime() >= start) }));
  const time = at === undefined ? undefined : nearestTime(shown, at);
  const move = (e: PointerEvent<HTMLDivElement>) => {
    const box = e.currentTarget.getBoundingClientRect();
    const part = box.width > 0 ? Math.min(Math.max((e.clientX - box.left) / box.width, 0), 1) : 0;
    setAt(start + part * (end - start));
  };
  const leave = () => setAt(undefined);
  const x = time === undefined ? 0 : Math.min((time - start) / (end - start), 1) * 100;
  return (
    <div data-testid="plot-hover" className="absolute inset-0 touch-pan-y" onPointerDown={move} onPointerMove={move} onPointerLeave={leave} onPointerCancel={leave}>
      {time !== undefined && (
        <>
          <span className="pointer-events-none absolute inset-y-0 w-px bg-foreground/40" style={{ left: `${x}%` }} />
          <div
            role="tooltip"
            className={cn("pointer-events-none absolute top-1 z-10 whitespace-nowrap rounded-md border bg-surface px-2 py-1 text-[11.5px] shadow-sm", x > 50 ? "-translate-x-[calc(100%+8px)]" : "translate-x-2")}
            style={{ left: `${x}%` }}
          >
            <div className="font-mono text-[10.5px] text-subtle tabular">{end - time < 60_000 ? "now" : axisTime(new Date(time), "1h")}</div>
            {shown.map((l) => {
              const p = l.points.find((q) => q.time.getTime() === time);
              return (
                <div key={l.label} className="flex items-baseline justify-between gap-3">
                  {l.label && <span className="text-muted">{l.label}</span>}
                  <span className="font-mono tabular">{p ? l.text(p.value) : "–"}</span>
                </div>
              );
            })}
          </div>
        </>
      )}
    </div>
  );
}
