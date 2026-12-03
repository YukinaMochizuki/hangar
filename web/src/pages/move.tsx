// Move to project: a project's virtual machines, containers, disks and file
// shares moved to another project of its tenant, keeping their IDs and
// their data (MoveService, docs/decisions/project-move.md). Opened from an
// object's "..." menu with it picked, or from the project's with nothing
// picked. It previews the move as the request changes, in the CLI's words
// (lib/move.ts), and moves what that preview said, or nothing.

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { Link } from "@tanstack/react-router";
import {
  MoveChangeType,
  MoveFileShareNetworkSchema,
  MoveInterfaceSchema,
  MoveObjectSchema,
  MoveRequestSchema,
  type MoveChange,
  type MoveResponse,
} from "@hangar/api/hangar/tenancy/v1alpha1/move_pb";
import { ArrowRight, Box, ChevronRight, Folders, HardDrive, Server, type LucideIcon } from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { Select } from "@/components/form";
import { Choice, FormManifest, FormPage, FormSection, FormSummary } from "@/components/form-page";
import { Notice } from "@/components/notice";
import { Topbar } from "@/components/shell";
import { ErrorNotice, Skeleton, SkeletonRows } from "@/components/states";
import { buttonVariants, Card, Led } from "@/components/ui";
import { cn } from "@/lib/cn";
import {
  changeValue,
  groupChanges,
  kindWords,
  moveCommand,
  movedCount,
  moveName,
  isStale,
  mustDo,
  secretWords,
  useMove,
  useMovePreview,
  useMoveSources,
  useTargetNetworks,
  type ChangeGroup,
  type MovableKind,
  type MoveSource,
  type TargetNetworks,
} from "@/lib/move";

const kindIcon: Record<MovableKind, LucideIcon> = { VirtualMachine: Server, Container: Box, Disk: HardDrive, FileShare: Folders };
const groupTitle: Record<MovableKind, string> = { VirtualMachine: "Virtual machines", Container: "Containers", Disk: "Disks", FileShare: "File shares" };

/** Where an object of kind is in project, for a link to it; none for a kind with no page. */
function objectPath(kind: string, project: string, name: string): string | undefined {
  const at: Record<string, string> = {
    VirtualMachine: "vms",
    Container: "containers",
    Disk: "disks",
    FileShare: "file-shares",
    Address: "addresses",
    PublicEndpoint: "public-endpoints",
    PortForward: "port-forwards",
    Secret: "secrets",
  };
  return at[kind] && `/projects/${project}/${at[kind]}/${name}`;
}

const key = (o: { kind: string; name: string }) => `${o.kind}/${o.name}`;

const capital = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);

/** The id of the line saying why an object cannot be picked. */
const reasonId = (o: { kind: string; name: string }) => `move-reason-${o.kind}-${o.name}`;

/** Where an interface or a share's network lands, as chosen. */
type Landing = { network: string; groups: string[] };

/** MovePage is the page; picked names the objects it opens with picked, initialTo the project it opens on, dependents whether it opens moving them. */
export function MovePage({
  project,
  picked = [],
  initialTo = "",
  dependents: initialDependents = false,
}: {
  project: string;
  picked?: { kind: MovableKind; name: string }[];
  initialTo?: string;
  dependents?: boolean;
}) {
  const sources = useMoveSources(project);
  const [to, setTo] = useState(initialTo);
  // An object named on entry stays named while the lists load; one that cannot be picked, such as a running machine, is not picked.
  const [chosen, setChosen] = useState<string[]>(() => picked.map(key));
  const [recreate, setRecreate] = useState(initialDependents);
  const [landing, setLanding] = useState<Record<string, Landing>>({});
  const move = useMove();
  const target = sources.targets.find((t) => t.name === to);
  const nets = useTargetNetworks(target ? to : "");
  const picks = sources.objects.filter((o) => chosen.includes(key(o)) && !o.blocked);

  // What is chosen to land elsewhere than "default" in its default group, which the request names.
  const ifaces = picks.flatMap((o) => (o.interfaces ?? []).map((i) => ({ o, i, at: landing[`${key(o)}:${i.name}`] })));
  const shareNets = picks.flatMap((o) => (o.networks ?? []).map((n) => ({ o, n, at: landing[`${key(o)}:${n}`] })));
  const req =
    target && picks.length > 0 && !move.data
      ? create(MoveRequestSchema, {
          sourceProject: project,
          targetProject: to,
          validateOnly: true,
          recreateDependents: recreate,
          objects: picks.map((o) => create(MoveObjectSchema, { kind: o.kind, name: o.name })),
          interfaces: ifaces
            .filter(({ at }) => at && (at.network !== "default" || at.groups.join() !== "default"))
            .map(({ o, i, at }) =>
              create(MoveInterfaceSchema, { machine: create(MoveObjectSchema, { kind: o.kind, name: o.name }), interface: i.name, network: at!.network, securityGroups: at!.groups }),
            ),
          fileShareNetworks: shareNets
            .filter(({ at }) => at && at.network !== "default")
            .map(({ o, n, at }) => create(MoveFileShareNetworkSchema, { fileShare: o.name, network: n, targetNetwork: at!.network })),
        })
      : undefined;
  const preview = useMovePreview(req);
  const res = preview.data;

  const crumbs = [
    <Link key="o" to="/projects/$project" params={{ project }} className="hover:text-foreground">
      Overview
    </Link>,
    "Move to project",
  ];
  if (move.data) return <Moved project={project} to={to} res={move.data} crumbs={crumbs} />;

  const refused = (res?.refusals.length ?? 0) > 0;
  const counts = movedCount(res?.changes ?? []);
  const stale = isStale(move.error);
  const problems: string[] = [];
  if (!target) problems.push("No project is chosen to move to.");
  if (picks.length === 0) problems.push("Nothing is picked to move.");
  if (req && !preview.current && !preview.error) problems.push("The preview is being brought up to date.");
  if (req && preview.current && refused) problems.push("The move is refused; the preview says why.");
  if (preview.error) problems.push("The preview failed.");
  const dependents = picks.flatMap((o) => (o.dependents ?? []).map((d) => ({ ...d, of: o.name })));
  // A change of the choices drops a failed move's message; never a move in flight, whose answer is what moved.
  const resetMove = () => {
    if (!move.isPending) move.reset();
  };
  const toggle = (o: MoveSource) => {
    resetMove();
    setChosen((c) => (c.includes(key(o)) ? c.filter((k) => k !== key(o)) : [...c, key(o)]));
  };
  const choosable = !!target && (nets.networks.length > 1 || nets.networks.some((n) => n.groups.length > 1)) && (ifaces.length > 0 || shareNets.length > 0);
  const submit = () => {
    if (!req || !res || !preview.current || refused) return;
    move.mutate(
      { req, preview: res.preview },
      // Something changed since: what the move would do now is previewed again, and nothing moved.
      { onError: (err) => (isStale(err) || (err instanceof ConnectError && err.code === Code.FailedPrecondition)) && preview.refetch() },
    );
  };
  const label = picks.length === 0 || !target ? "Move" : `Move ${picks.length} ${picks.length === 1 ? "object" : "objects"} to ${to}`;

  return (
    <FormPage
      crumbs={crumbs}
      title="Move to project"
      description="Virtual machines, containers, disks and file shares move to another project of the tenant, keeping their IDs and their data."
      onSubmit={submit}
      side={
        <>
          <FormSummary
            summary={
              <>
                <div className="flex items-center gap-2 font-mono text-[14px]">
                  <span>{project}</span>
                  <ArrowRight className="size-3.5 text-subtle" />
                  <span className={cn(!target && "text-subtle")}>{to || "–"}</span>
                </div>
                <div className="mt-1 space-y-0.5 text-[12px] text-muted">
                  {picks.length === 0 ? (
                    <div>Nothing picked</div>
                  ) : (
                    (["VirtualMachine", "Container", "Disk", "FileShare"] as const).map((k) => {
                      const of = picks.filter((o) => o.kind === k);
                      return (
                        of.length > 0 && (
                          <div key={k}>
                            {of.length} {kindWords(k, of.length > 1)} <span className="font-mono text-foreground">{of.map((o) => o.name).join(", ")}</span>
                          </div>
                        )
                      );
                    })
                  )}
                  {preview.current && !refused && counts.with > 0 && <div>{counts.with} more move with them</div>}
                  {res && preview.current && !refused && mustDo(res.changes).length > 0 && (
                    <div className="text-pending">
                      {mustDo(res.changes).length} {mustDo(res.changes).length === 1 ? "change is" : "changes are"} yours to make by hand
                    </div>
                  )}
                </div>
              </>
            }
            problems={problems}
            notices={
              stale && (
                <Notice tone="warning" title="Nothing moved: something changed since the preview">
                  {preview.current ? "The preview shows what the move would do now." : "The preview is being brought up to date."}
                </Notice>
              )
            }
            error={stale ? null : move.error}
            failed="The move failed; nothing moved"
            pending={move.isPending}
            pendingLabel="Moving…"
            label={label}
            cancelTo={`/projects/${project}`}
          />
          {req && <FormManifest cli={[moveCommand(req)]} />}
        </>
      }
    >
      {/* While the move is in flight nothing can be changed: its answer is what moved, and the page shows it. */}
      <fieldset disabled={move.isPending} className="contents">
        <FormSection n={1} title="Target project" hint="A project of the same tenant.">
          {sources.loading ? (
            <div className="grid max-w-2xl grid-cols-1 gap-3 sm:grid-cols-2">
              <Skeleton className="h-[68px] rounded-lg" />
              <Skeleton className="h-[68px] rounded-lg" />
            </div>
          ) : sources.targets.length === 0 ? (
            <p className="text-[13px] text-muted">The tenant has no other project.</p>
          ) : (
            <div role="radiogroup" aria-label="Target project" className="grid max-w-2xl grid-cols-1 gap-3 sm:grid-cols-2">
              {sources.targets.map((t) => (
                <Choice
                  key={t.name}
                  selected={to === t.name}
                  onClick={() => {
                    resetMove();
                    setTo(t.name);
                    setLanding({});
                  }}
                  label={t.name}
                  className="p-3.5"
                >
                  <div className="pr-6 text-[13.5px] font-medium">{t.displayName || t.name}</div>
                  <div className="mt-0.5 font-mono text-[12px] text-muted">{t.name}</div>
                </Choice>
              ))}
            </div>
          )}
          {nets.error != null && <ErrorNotice error={nets.error} title={`The networks of ${to} did not load`} className="mt-3 max-w-2xl p-0" />}
        </FormSection>

        <FormSection n={2} title="What moves">
          {sources.error != null && <ErrorNotice error={sources.error} title="The project's objects did not load" onRetry={sources.refetch} className="mb-3 max-w-3xl p-0" />}
          {sources.loading ? <SkeletonRows rows={4} className="max-w-3xl" /> : <WhatMoves objects={sources.objects} chosen={chosen} onToggle={toggle} />}
          <label className="mt-4 flex max-w-3xl cursor-pointer items-start gap-2.5 rounded-md border px-3 py-2.5">
            <input
              id="move-dependents"
              type="checkbox"
              checked={recreate}
              onChange={(e) => {
                resetMove();
                setRecreate(e.target.checked);
              }}
              className="mt-0.5 accent-[var(--accent)]"
            />
            <span className="min-w-0 text-[12.5px]">
              <span className="font-medium">Move what points at them with them</span>
              <span className="mt-0.5 block text-muted">
                {dependents.length === 0 ? (
                  "Addresses, port forwards and public endpoints pointing at a moved machine."
                ) : (
                  <>
                    {dependents.map((d, i) => (
                      <span key={key(d)}>
                        {i > 0 && (i === dependents.length - 1 ? " and " : ", ")}
                        {i === 0 ? capital(kindWords(d.kind)) : kindWords(d.kind)} <span className="font-mono text-foreground">{d.name}</span>
                      </span>
                    ))}{" "}
                    {dependents.length === 1 ? "points" : "point"} at {[...new Set(dependents.map((d) => d.of))].join(", ")}.
                  </>
                )}{" "}
                A public endpoint gets a new hostname, and its old URL stops working for good.
              </span>
            </span>
          </label>
        </FormSection>

        {choosable && (
          <FormSection n={3} title="Networks" hint={`Each lands on network default of ${to}, in its default group, unless chosen here.`}>
            <div className="max-w-3xl overflow-hidden rounded-lg border">
              <div className="hidden grid-cols-[minmax(0,13rem)_10rem_minmax(0,1fr)] gap-x-4 border-b bg-surface-2/60 px-3 py-1.5 text-[11.5px] text-subtle md:grid">
                <span>Interface or share network</span>
                <span>Network in {to}</span>
                <span>Security groups in {to}</span>
              </div>
              {ifaces.map(({ o, i }) => {
                const k = `${key(o)}:${i.name}`;
                const at = landing[k] ?? { network: "default", groups: ["default"] };
                return (
                  <LandingRow
                    key={k}
                    kind={o.kind}
                    name={o.name}
                    what={`${i.name}`}
                    from={i.network}
                    networks={nets.networks}
                    value={at}
                    groups
                    onChange={(v) => {
                      resetMove();
                      setLanding({ ...landing, [k]: v });
                    }}
                  />
                );
              })}
              {shareNets.map(({ o, n }) => {
                const k = `${key(o)}:${n}`;
                const at = landing[k] ?? { network: "default", groups: [] };
                return (
                  <LandingRow
                    key={k}
                    kind={o.kind}
                    name={o.name}
                    what={`network ${n}`}
                    from={n}
                    networks={nets.networks}
                    value={at}
                    onChange={(v) => {
                      resetMove();
                      setLanding({ ...landing, [k]: v });
                    }}
                  />
                );
              })}
            </div>
          </FormSection>
        )}

        <FormSection n={choosable ? 4 : 3} title="Preview">
          {!req ? (
            <p className="text-[13px] text-muted">{!target ? "No project is chosen yet." : "Nothing is picked yet."}</p>
          ) : preview.error != null ? (
            <ErrorNotice error={preview.error} title="The preview failed" onRetry={preview.refetch} className="max-w-3xl p-0" />
          ) : !res ? (
            <div className="max-w-3xl space-y-3" aria-busy="true">
              <p className="text-[13px] text-muted">Previewing…</p>
              <SkeletonRows rows={5} />
            </div>
          ) : refused ? (
            <Notice tone="error" title={`The move is refused${res.refusals.length > 1 ? ` for ${res.refusals.length} reasons` : ""}`} className="max-w-3xl">
              <ul className="mt-1 space-y-1.5">
                {res.refusals.map((r) => (
                  <li key={r} className="flex gap-2">
                    <span className="select-none">–</span>
                    <span className="text-foreground">{capital(r)}</span>
                  </li>
                ))}
              </ul>
            </Notice>
          ) : (
            <Preview from={project} to={to} res={res} current={preview.current} />
          )}
        </FormSection>
      </fieldset>
    </FormPage>
  );
}

/** The project's movable objects by kind, each checkable unless what it says keeps it from moving. */
function WhatMoves({ objects, chosen, onToggle }: { objects: MoveSource[]; chosen: string[]; onToggle: (o: MoveSource) => void }) {
  return (
    <div className="max-w-3xl space-y-4">
      {(["VirtualMachine", "Container", "Disk", "FileShare"] as const).map((k) => {
        const of = objects.filter((o) => o.kind === k);
        if (of.length === 0) return null;
        const Icon = kindIcon[k];
        return (
          <div key={k}>
            <div className="mb-1.5 flex items-center gap-1.5 text-[12px] text-subtle">
              <Icon className="size-3.5" /> {groupTitle[k]}
            </div>
            <div role="group" aria-label={groupTitle[k]} className="overflow-hidden rounded-lg border bg-surface">
              {of.map((o) => {
                // Named on entry but not to be picked, as a running machine is: not ticked.
                const on = chosen.includes(key(o)) && !o.blocked;
                return (
                  <label
                    key={o.name}
                    className={cn(
                      "flex items-start gap-3 border-b px-3 py-2.5 last:border-0",
                      o.blocked ? "cursor-default" : "cursor-pointer hover:bg-surface-2",
                      on && "bg-accent-soft hover:bg-accent-soft",
                    )}
                  >
                    <input
                      type="checkbox"
                      checked={on}
                      disabled={!!o.blocked}
                      onChange={() => onToggle(o)}
                      aria-label={`${kindWords(o.kind)} ${o.name}`}
                      aria-describedby={o.blocked ? reasonId(o) : undefined}
                      className="mt-1 accent-[var(--accent)] disabled:opacity-40"
                    />
                    <span className="grid min-w-0 flex-1 grid-cols-[minmax(0,1fr)_auto] items-start gap-x-4 sm:grid-cols-[minmax(0,10rem)_7rem_minmax(0,1fr)]">
                      <span className={cn("truncate font-mono text-[13px] font-medium", o.blocked && "text-muted")}>{o.name}</span>
                      <span className="inline-flex h-5 items-center gap-1.5 text-[12.5px] text-muted">
                        <Led tone={o.state.tone} /> {o.state.label}
                      </span>
                      <span className="col-span-2 min-w-0 text-[12.5px] text-muted sm:col-span-1">
                        <span className="block truncate">{o.detail}</span>
                        {o.blocked && (
                          <span id={reasonId(o)} className="block text-[11.5px] text-subtle">
                            {o.blocked}
                          </span>
                        )}
                      </span>
                    </span>
                  </label>
                );
              })}
            </div>
          </div>
        );
      })}
    </div>
  );
}

/** Where one interface or one share's network lands in the target: its network, and an interface's security groups. */
function LandingRow({
  kind,
  name,
  what,
  from,
  networks,
  value,
  groups,
  onChange,
}: {
  kind: MovableKind;
  name: string;
  what: string;
  from: string;
  networks: TargetNetworks["networks"];
  value: Landing;
  groups?: boolean;
  onChange: (v: Landing) => void;
}) {
  const of = networks.find((n) => n.name === value.network)?.groups ?? ["default"];
  const Icon = kindIcon[kind];
  return (
    <div className="grid grid-cols-1 gap-x-4 gap-y-2 border-b px-3 py-3 last:border-0 md:grid-cols-[minmax(0,13rem)_10rem_minmax(0,1fr)] md:items-start">
      <div className="min-w-0 text-[12.5px]">
        <div className="flex items-center gap-1.5">
          <Icon className="size-3.5 shrink-0 text-subtle" />
          <span className="truncate font-mono font-medium">{name}</span>
          <span className="font-mono text-muted">{what}</span>
        </div>
        <div className="mt-0.5 pl-5 font-mono text-[11.5px] text-subtle">now on {from}</div>
      </div>
      <Select
        value={value.network}
        // A group is of its network: another network starts in its default group.
        onChange={(e) => onChange({ network: e.target.value, groups: value.groups.length > 0 ? ["default"] : [] })}
        aria-label={`Network for ${name} ${what}`}
        className="h-8 text-[12.5px]"
      >
        {networks.map((n) => (
          <option key={n.name} value={n.name}>
            {n.name}
          </option>
        ))}
      </Select>
      {groups ? (
        <div role="group" aria-label={`Security groups for ${name} ${what}`} className="flex flex-wrap gap-1.5">
          {of.map((g) => {
            const on = value.groups.includes(g);
            return (
              <button
                key={g}
                type="button"
                role="checkbox"
                aria-checked={on}
                // An interface is in at least one group: the last one ticked stays.
                disabled={on && value.groups.length === 1}
                title={on && value.groups.length === 1 ? "An interface is in at least one security group." : undefined}
                onClick={() => onChange({ ...value, groups: on ? value.groups.filter((x) => x !== g) : [...value.groups, g] })}
                className={cn(
                  "h-8 rounded-md border px-2.5 font-mono text-[12px] disabled:cursor-default",
                  on ? "border-accent bg-accent-soft text-foreground" : "border-border-strong text-muted hover:text-foreground",
                )}
              >
                {g}
              </button>
            );
          })}
        </div>
      ) : (
        <div className="hidden md:block" />
      )}
    </div>
  );
}

/** An object named as the console names it: its kind in words, its name in the monospace face. */
function ObjectName({ kind, name, first, className }: { kind: string; name: string; first?: boolean; className?: string }) {
  return (
    <span className={className}>
      <span className="text-muted">{first ? capital(kindWords(kind)) : kindWords(kind)} </span>
      <span className="font-mono font-medium text-foreground">{name}</span>
    </span>
  );
}

/** The preview: what the user must do, then each named object with its changes and what moves with it. */
function Preview({ from, to, res, current }: { from: string; to: string; res: MoveResponse; current: boolean }) {
  const groups = groupChanges(res.changes);
  return (
    // An answer to an earlier selection stays, faded, while the new one is asked.
    <div className={cn("max-w-3xl space-y-3 transition-opacity", !current && "opacity-50")} aria-busy={!current}>
      <YouMust changes={res.changes} />
      {groups.map((g) => (
        <Card key={moveName(g.object)} className="overflow-hidden">
          <GroupHead g={g} to={to} />
          <Changes changes={g.changes} />
          {g.owned.length > 0 && (
            <div className="border-t bg-surface-2/40 px-4 py-2">
              {g.owned.map((o) => (
                <div key={moveName(o.object)} className="border-l-2 py-1.5 pl-3">
                  <GroupHead g={o} to={to} owned />
                  <Changes changes={o.changes} owned />
                </div>
              ))}
            </div>
          )}
        </Card>
      ))}
      <p className="text-[12px] text-subtle">
        From project <span className="font-mono">{from}</span> to project <span className="font-mono">{to}</span>. What moves is what this preview says, or nothing: if
        anything it read changes first, nothing moves.
      </p>
    </div>
  );
}

/** A group's head: the object, and how it moves, with its note. */
function GroupHead({ g, to, owned }: { g: ChangeGroup; to: string; owned?: boolean }) {
  const h = g.head;
  const Icon = kindIcon[g.object.kind as MovableKind];
  let how: ReactNode = null;
  if (h?.type === MoveChangeType.MOVES_WITH) how = h.owner ? "moves with it" : <>moves to project <span className="font-mono">{h.newValue}</span></>;
  else if (h) how = secretWords(h.type, to);
  const missing = h?.type === MoveChangeType.MISSING;
  return (
    <div className={cn(owned ? "" : "border-b px-4 py-2.5")}>
      <WithNote note={h?.note ?? ""} lineClass="items-center gap-x-2 gap-y-0.5 text-[13px]" noteClass={cn("mt-0.5 text-[12px] text-subtle", !owned && "pl-5")}>
        {!owned && <Icon className="size-3.5 text-subtle" />}
        <ObjectName kind={g.object.kind} name={g.object.name} first />
        <span className={cn("text-[12.5px]", missing ? "text-fail" : "text-muted")}>{how}</span>
      </WithNote>
    </div>
  );
}

/**
 * A line with its note, which is folded behind a Note toggle unless open:
 * a preview shows what changes, and why or what to do on asking; what the
 * user must act on is shown whole.
 */
function WithNote({ note, open, lineClass, noteClass, children }: { note: string; open?: boolean; lineClass: string; noteClass: string; children: ReactNode }) {
  const [shown, setShown] = useState(false);
  const id = useId();
  return (
    <>
      <div className={cn("flex flex-wrap items-baseline", lineClass)}>
        {children}
        {note && !open && (
          <button
            type="button"
            aria-expanded={shown}
            aria-controls={shown ? id : undefined}
            onClick={() => setShown(!shown)}
            className="inline-flex items-center gap-0.5 self-center rounded px-1 font-sans text-[11.5px] text-subtle hover:bg-surface-2 hover:text-foreground"
          >
            <ChevronRight className={cn("size-3 transition-transform", shown && "rotate-90")} />
            Note
          </button>
        )}
      </div>
      {note && (open || shown) && (
        <p id={id} className={noteClass}>
          {note}
        </p>
      )}
    </>
  );
}

/** A group's own changes: what, then old → new or the value kept, each with its note; one the user must act on is marked. */
function Changes({ changes, owned }: { changes: MoveChange[]; owned?: boolean }) {
  if (changes.length === 0) return null;
  return (
    <dl className={cn("divide-y", owned ? "mt-1" : "px-4")}>
      {changes.map((c) => {
        const v = changeValue(c);
        return (
          // An owned object's sit 14px further in (its rule and padding), so its values line up with its owner's.
          <div key={c.what} className={cn("grid grid-cols-1 gap-x-4 py-2", owned ? "py-1.5 md:grid-cols-[calc(11rem-14px)_minmax(0,1fr)]" : "md:grid-cols-[11rem_minmax(0,1fr)]")}>
            <dt className="text-[12.5px] text-muted">{c.what}</dt>
            <dd className="min-w-0">
              <WithNote
                note={c.note}
                open={c.actionRequired}
                lineClass="gap-x-1.5 font-mono text-[12px] leading-5 [overflow-wrap:anywhere]"
                noteClass="mt-0.5 text-[12px] leading-snug text-subtle"
              >
                {v.old !== undefined && (
                  <>
                    <span className="text-muted">{v.old}</span>
                    <span className="text-subtle">→</span>
                  </>
                )}
                <span className="text-foreground">{v.value}</span>
                {v.kept && <span className="font-sans text-[11.5px] text-subtle">kept</span>}
                {c.actionRequired && (
                  <span className="ml-1 rounded border border-[color-mix(in_oklch,var(--pending)_45%,transparent)] px-1 font-sans text-[10.5px] font-medium text-pending">
                    You must
                  </span>
                )}
              </WithNote>
            </dd>
          </div>
        );
      })}
    </dl>
  );
}

/** What the user must do by hand once the objects have moved, the platform being unable to: each change, and its note. */
function YouMust({ changes }: { changes: MoveChange[] }) {
  const must = mustDo(changes);
  if (must.length === 0) return null;
  return (
    <Notice tone="warning" title="You must">
      <ul className="mt-1 space-y-2.5">
        {must.map((c) => {
          const v = changeValue(c);
          return (
            <li key={moveName(c.object) + c.what}>
              <div className="text-foreground">
                <ObjectName kind={c.object!.kind} name={c.object!.name} first />, {c.what}
              </div>
              <div className="font-mono text-[12px] text-foreground [overflow-wrap:anywhere]">
                {v.old} <span className="text-subtle">→</span> {v.value}
              </div>
              <div className="mt-0.5">{c.note}</div>
            </li>
          );
        })}
      </ul>
    </Notice>
  );
}

/** What a move moved, each linked in its new project, and again what the user must now do. */
function Moved({ project, to, res, crumbs }: { project: string; to: string; res: MoveResponse; crumbs: ReactNode[] }) {
  const groups = groupChanges(res.changes);
  const counts = movedCount(res.changes);
  // Only what is in the target links there: a secret missing in both projects is nowhere.
  const link = (kind: string, name: string, type?: MoveChangeType) => {
    const there = type === MoveChangeType.MOVES_WITH || type === MoveChangeType.COPIED || type === MoveChangeType.REUSED;
    const path = there ? objectPath(kind, to, name) : undefined;
    return path ? (
      <Link to={path} className="font-mono font-medium text-accent hover:underline">
        {name}
      </Link>
    ) : (
      <span className="font-mono font-medium">{name}</span>
    );
  };
  const line = (g: ChangeGroup) => {
    const t = g.head?.type;
    const how =
      t === MoveChangeType.MOVES_WITH
        ? g.head?.owner
          ? "moved with it"
          : `moved to project ${to}`
        : t === MoveChangeType.COPIED
          ? `copied to project ${to}`
          : t === MoveChangeType.MISSING
            ? "is missing in both projects"
            : t === MoveChangeType.REUSED
              ? `not copied: project ${to} has one`
              : "";
    return (
      <span className="text-[13px]">
        <span className="text-muted">{capital(kindWords(g.object.kind))} </span>
        {link(g.object.kind, g.object.name, t)} <span className={cn("text-muted", t === MoveChangeType.MISSING && "text-fail")}>{how}</span>
      </span>
    );
  };
  return (
    <>
      <Topbar crumbs={crumbs} />
      <div className="px-4 pb-2 pt-6 md:px-8">
        <h1 className="text-[22px] font-semibold tracking-tight">
          Moved to <span className="font-mono">{to}</span>
        </h1>
        <p className="mt-1 max-w-2xl text-[13px] text-muted">
          {counts.named} {counts.named === 1 ? "object" : "objects"} moved from project <span className="font-mono">{project}</span>
          {counts.with > 0 ? `, ${counts.with} more with them.` : "."}
        </p>
      </div>
      <div className="max-w-3xl space-y-3 px-4 pb-10 pt-4 md:px-8">
        <YouMust changes={res.changes} />
        <Card>
          {groups.map((g) => (
            <div key={moveName(g.object)} className="border-b px-4 py-2.5 last:border-0">
              {line(g)}
              {g.owned.length > 0 && (
                <ul className="mt-1 space-y-0.5 border-l-2 pl-3">
                  {g.owned.map((o) => (
                    <li key={moveName(o.object)}>{line(o)}</li>
                  ))}
                </ul>
              )}
            </div>
          ))}
        </Card>
        <div className="flex flex-wrap gap-2 pt-1">
          <Link to="/projects/$project" params={{ project: to }} className={buttonVariants({ variant: "primary" })}>
            Open project {to}
          </Link>
          <Link to="/projects/$project" params={{ project }} className={buttonVariants()}>
            Back to {project}
          </Link>
        </div>
      </div>
    </>
  );
}
