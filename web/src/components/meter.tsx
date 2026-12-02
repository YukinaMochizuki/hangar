import { cn } from "@/lib/cn";

/**
 * A quota bar: neutral until it nears the limit, then the pending colour,
 * then fail. taken, what others hold of the same limit (a project's tenant's
 * other projects), is hatched after used and counts toward the colour.
 */
export function Meter({ used, limit, taken = 0, className }: { used: number; limit: number; taken?: number; className?: string }) {
  const part = (v: number) => (limit > 0 ? Math.min(Math.max(v, 0) / limit, 1) : 0);
  const ratio = part(used + taken);
  const tone = ratio >= 1 ? "bg-fail-fill" : ratio >= 0.8 ? "bg-pending-fill" : "bg-foreground/70";
  const usedPart = part(used);
  const takenPart = Math.min(part(taken), 1 - usedPart);
  return (
    <div className={cn("flex h-1 overflow-hidden rounded-full bg-surface-2", className)}>
      <div className={cn("h-full", takenPart > 0 ? "rounded-l-full" : "rounded-full", tone)} style={{ width: `${usedPart * 100}%` }} />
      {takenPart > 0 && <div data-testid="meter-taken" className="meter-taken h-full" style={{ width: `${takenPart * 100}%` }} />}
    </div>
  );
}
