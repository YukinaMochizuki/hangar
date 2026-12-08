// The platform's IPv4 pools, ranges of the company network that routed
// networks draw from (docs/decisions/routed-networks.md): every pool in a
// list, one pool's page with whose each allocated range is and what the
// company network needs to reach it, and a form that makes or edits one.
// Only the platform's administrators write a pool; the pages are gated at
// the platform on network.ipv4pools.list, New and Edit on .apply, Delete on
// .delete.

import { clone, create } from "@bufbuild/protobuf";
import { Link, useNavigate } from "@tanstack/react-router";
import { IPv4PoolSchema, IPv4PoolSpecSchema, Ipv4PoolAnnounce, type IPv4Pool } from "@hangar/api/hangar/network/v1alpha1/ipv4_pool_pb";
import { Pencil, Plus, Trash2, X } from "lucide-react";
import { useState, type ReactNode } from "react";
import { ConfirmDeleteDialog } from "@/components/delete-dialog";
import { CommandLine, Input, Select } from "@/components/form";
import { Choice, FormManifest, FormPage, FormSection, FormSummary } from "@/components/form-page";
import { Meter } from "@/components/meter";
import { ConditionsCard, EquivalentCard } from "@/components/object";
import { DetailBody, DetailHead, DetailSkeleton, LoadingTable, PageHead } from "@/components/page";
import { StaleNotice } from "@/components/resource";
import { Topbar } from "@/components/shell";
import { EmptyState, ErrorNotice, SkeletonRows } from "@/components/states";
import { tbodyRow, Th, theadRow } from "@/components/table";
import { Badge, Button, buttonVariants, Card, CardEmpty, CardHeader, Field } from "@/components/ui";
import {
  announceLabel,
  announceText,
  fmt,
  freeBlocks,
  insideAny,
  nodesLabel,
  parseCidr,
  poolLabel,
  poolName,
  poolPerms,
  poolYaml,
  sizeOf,
  useAllocations,
  useApplyPoolAt,
  useCreatePool,
  useDeletePool,
  usePools,
  useReloadPool,
  usageOf,
} from "@/lib/ipv4-pools";
import { date } from "@/lib/machines";
import { isStale } from "@/lib/network-actions";
import { nodePerms, useNodes, type NodeView } from "@/lib/nodes";
import { usePlatformCan } from "@/lib/permissions";
import { useProjects } from "@/lib/projects";

/** What a pools page may do beside reading them: make or change a pool, delete one, and read the nodes. */
type May = { apply: boolean; delete: boolean; nodes: boolean };

/**
 * A platform page that needs network.ipv4pools.list: nothing while unknown,
 * the refusal or the failure. What else the page may do is asked in the
 * same call and handed to it.
 */
function Gate({ title, crumbs, children }: { title: string; crumbs: ReactNode[]; children: (may: May) => ReactNode }) {
  const p = usePlatformCan([poolPerms.list, poolPerms.apply, poolPerms.delete, nodePerms.list]);
  const top = <Topbar platform crumbs={crumbs} />;
  if (!p.settled) return top;
  if (p.error) {
    return (
      <>
        {top}
        <PageHead title={title} description="Whether this account may read the platform's IPv4 pools is not known." />
        <div className="px-4 md:px-8">
          <Card>
            <ErrorNotice error={p.error} title="TestPermissions failed" />
          </Card>
        </div>
      </>
    );
  }
  if (!p.can(poolPerms.list)) {
    return (
      <>
        {top}
        <PageHead title={title} description="This account's roles do not include reading the platform's IPv4 pools." />
      </>
    );
  }
  return (
    <>
      {top}
      {children({ apply: p.can(poolPerms.apply), delete: p.can(poolPerms.delete), nodes: p.can(nodePerms.list) })}
    </>
  );
}

const newButton = (
  <Link to="/platform/new/ipv4-pool" className={buttonVariants({ variant: "primary" })}>
    <Plus /> New IPv4 pool
  </Link>
);

/** A pool's addresses: allocated of all, a bar of them, and what is free under it. */
function Usage({ p, wide }: { p: IPv4Pool; wide?: boolean }) {
  const { total, used, free } = usageOf(p);
  return (
    <div className={wide ? "w-full" : "w-36"}>
      <div className="flex items-baseline justify-between gap-2">
        <span className="font-medium tabular">
          {fmt(used)} <span className="font-normal text-muted">/ {fmt(total)}</span>
        </span>
        <span className="text-[11.5px] text-subtle tabular">{total > 0 ? Math.round((used / total) * 100) : 0}%</span>
      </div>
      <Meter used={used} limit={total} className="mt-1.5" />
      <div className="mt-1 text-[11.5px] text-muted tabular">{fmt(free)} free</div>
    </div>
  );
}

const tenantsCount = (n: number) => `${n} ${n === 1 ? "tenant" : "tenants"}`;

function TenantsText({ p }: { p: IPv4Pool }) {
  const tenants = p.spec?.tenants ?? [];
  if (tenants.length === 0) return <span className="text-subtle">Platform administrators only</span>;
  return (
    <span className="block">
      <span className="block tabular">{tenantsCount(tenants.length)}</span>
      <span className="block max-w-56 truncate font-mono text-[11.5px] text-subtle">{tenants.join(", ")}</span>
    </span>
  );
}

/** Every IPv4 pool, each row opening its page. */
export function IPv4PoolList() {
  return (
    <Gate title="IPv4 pools" crumbs={["Platform", "IPv4 pools"]}>
      {(may) => <PoolListBody may={may} />}
    </Gate>
  );
}

function PoolListBody({ may }: { may: May }) {
  const pools = usePools();
  const action = may.apply ? newButton : undefined;
  return (
    <>
      <PageHead
        title="IPv4 pools"
        description="Ranges of the company network that routed networks take their addresses from"
        action={pools.items.length > 0 ? action : undefined}
      />
      <div className="px-4 pb-8 md:px-8">
        {pools.loading ? (
          <LoadingTable />
        ) : pools.error ? (
          <Card>
            <ErrorNotice error={pools.error} title="The IPv4 pools did not load" onRetry={pools.refetch} />
          </Card>
        ) : pools.items.length === 0 ? (
          <Card>
            <EmptyState title="No IPv4 pools" action={action}>
              A pool is a range of the company network that routed networks draw from. Until one exists, every network is private (NAT).
              <CommandLine command="hangar apply --create-only -f pool.yaml" className="text-left" />
            </EmptyState>
          </Card>
        ) : (
          <>
            <Card className="md:hidden">
              <ul className="divide-y">
                {pools.items.map((p) => (
                  <li key={poolName(p)}>
                    <Link to="/platform/ipv4-pools/$pool" params={{ pool: poolName(p) }} className="block px-4 py-3 text-[13px]">
                      <div className="flex items-baseline justify-between gap-3">
                        <span className="min-w-0">
                          <span className="block truncate font-medium">{poolLabel(p)}</span>
                          <span className="block truncate font-mono text-[11.5px] text-subtle">{poolName(p)}</span>
                        </span>
                        <span className="shrink-0 text-muted">{announceLabel[p.spec?.announce ?? 0]}</span>
                      </div>
                      <div className="mt-1.5 font-mono text-[12px]">{p.spec?.cidrs.join(", ")}</div>
                      <div className="mt-1 text-[12px] text-muted">
                        {nodesLabel(p)} · {p.spec?.tenants.length ? tenantsCount(p.spec.tenants.length) : "administrators only"}
                      </div>
                      <div className="mt-2">
                        <Usage p={p} wide />
                      </div>
                    </Link>
                  </li>
                ))}
              </ul>
            </Card>
            <Card className="hidden overflow-x-auto md:block">
              <table className="w-full min-w-[860px] text-[13px]">
                <thead>
                  <tr className={theadRow}>
                    <Th>Pool</Th>
                    <Th>Ranges</Th>
                    <Th>Reached by</Th>
                    <Th>Nodes</Th>
                    <Th>Tenants</Th>
                    <Th>Addresses allocated</Th>
                  </tr>
                </thead>
                <tbody>
                  {pools.items.map((p) => (
                    <tr key={poolName(p)} className={tbodyRow}>
                      <td className="px-4 py-2.5">
                        <Link to="/platform/ipv4-pools/$pool" params={{ pool: poolName(p) }} className="block whitespace-nowrap">
                          <span className="block font-medium group-hover:text-accent">{poolLabel(p)}</span>
                          <span className="block font-mono text-[11.5px] text-subtle">{poolName(p)}</span>
                        </Link>
                      </td>
                      <td className="whitespace-nowrap px-4 py-2.5 font-mono text-[12px]">
                        {p.spec?.cidrs.map((c) => (
                          <span key={c} className="block">
                            {c}
                          </span>
                        ))}
                      </td>
                      <td className="whitespace-nowrap px-4 py-2.5">{announceLabel[p.spec?.announce ?? 0]}</td>
                      <td className="whitespace-nowrap px-4 py-2.5">
                        {p.spec?.nodes.length ? <span className="font-mono text-[12px]">{p.spec.nodes.join(", ")}</span> : <span className="text-muted">All nodes</span>}
                      </td>
                      <td className="px-4 py-2.5">
                        <TenantsText p={p} />
                      </td>
                      <td className="whitespace-nowrap px-3 py-3">
                        <Usage p={p} />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </Card>
            <p className="mt-3 px-4 text-[12px] text-subtle tabular">
              {pools.items.length} of {pools.items.length}
            </p>
          </>
        )}
      </div>
    </>
  );
}

/** A node's own address on its uplink, as its Node reports it; empty when it does not. */
const uplinkOf = (nodes: NodeView[], name: string) => nodes.find((n) => n.name === name)?.uplinkIpv4 || "";

const notReported = "uplink address not reported";

function Uplink({ address }: { address: string }) {
  return address ? <>{address}</> : <span className="font-sans text-subtle">{notReported}</span>;
}

/** What the company's side needs for a pool to reach its nodes, as facts of its mode. */
function CompanySideCard({ p, nodes }: { p: IPv4Pool; nodes: ReturnType<typeof useNodes> }) {
  const named = p.spec?.nodes ?? [];
  const on = named.length ? named : nodes.items.map((n) => n.name);
  const cidrs = p.spec?.cidrs ?? [];
  return (
    <Card>
      <CardHeader title="What the company network needs" />
      {p.spec?.announce === Ipv4PoolAnnounce.STATIC_ROUTE ? (
        <div className="px-4 py-3 text-[13px]">
          <p className="text-muted">A route on the company router for each range, to the node's uplink address.</p>
          <table className="mt-3 w-full text-[12.5px]">
            <thead>
              <tr className="border-b text-left text-[11.5px] text-subtle">
                <th className="py-1.5 pr-4 font-medium">Destination</th>
                <th className="py-1.5 pr-4 font-medium">Next hop</th>
                <th className="py-1.5 font-medium">Node</th>
              </tr>
            </thead>
            <tbody>
              {cidrs.map((c) => (
                <tr key={c} className="border-b last:border-0">
                  <td className="py-2 pr-4 font-mono">{c}</td>
                  <td className="py-2 pr-4 font-mono">
                    <Uplink address={uplinkOf(nodes.items, on[0] ?? "")} />
                  </td>
                  <td className="py-2 font-mono text-muted">{on[0] ?? "–"}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <div className="px-4 py-3 text-[13px]">
          <p className="text-muted">
            The range is part of the LAN the nodes' uplinks are on, kept out of the company DHCP range. Each node answers ARP for the addresses in use on it.
          </p>
          <dl className="mt-1 divide-y">
            <Field label="Outside DHCP" mono>
              {cidrs.join(", ")}
            </Field>
            <Field label="Answering ARP">
              <span className="font-mono text-[12.5px]">
                {on.length === 0 ? (
                  <span className="font-sans text-subtle">{named.length ? "–" : "every node"}</span>
                ) : (
                  on.map((n) => (
                    <span key={n} className="block">
                      {n} <span className="text-subtle">· {uplinkOf(nodes.items, n) || <span className="font-sans">{notReported}</span>}</span>
                    </span>
                  ))
                )}
              </span>
            </Field>
          </dl>
        </div>
      )}
    </Card>
  );
}

/** Each routed network drawn from the pool, whose it is, and the free blocks left. */
function AllocationsCard({ p }: { p: IPv4Pool }) {
  const { tenantName, projects } = useProjects();
  const tenantOf = (project: string) => tenantName(projects.find((x) => x.metadata?.name === project)?.spec?.tenant ?? "");
  const a = useAllocations(poolName(p), tenantOf);
  const { free } = usageOf(p);
  const blocks = freeBlocks(p.spec?.cidrs ?? [], p.status?.allocated ?? []);
  return (
    <Card>
      <CardHeader
        title={
          <>
            Allocations {!a.loading && !a.error && <span className="ml-1 font-mono text-[11.5px] font-normal text-subtle">{a.items.length}</span>}
          </>
        }
      />
      {a.loading ? (
        <SkeletonRows rows={2} />
      ) : a.error ? (
        <ErrorNotice error={a.error} title="The projects' networks did not load" onRetry={a.refetch} />
      ) : a.items.length === 0 ? (
        <CardEmpty>No routed network draws from this pool.</CardEmpty>
      ) : (
        <div className="overflow-x-auto">
          <table className="w-full min-w-[560px] text-[13px]">
            <thead>
              <tr className="border-b text-left text-[11.5px] text-subtle">
                <Th>Range</Th>
                <Th>Project</Th>
                <Th>Network</Th>
                <Th>Machines</Th>
              </tr>
            </thead>
            <tbody>
              {a.items.map((x) => (
                <tr key={`${x.project}/${x.network}`} className="border-b">
                  <td className="whitespace-nowrap px-4 py-2.5 font-mono text-[12.5px]">
                    {x.cidr} <span className="font-sans text-[11.5px] text-subtle">· {fmt(sizeOf(x.cidr))}</span>
                  </td>
                  <td className="px-4 py-2.5">
                    {x.tenant && <span className="text-muted">{x.tenant} / </span>}
                    {x.project}
                  </td>
                  <td className="px-4 py-2.5">
                    <Link to="/projects/$project/networks/$name" params={{ project: x.project, name: x.network }} className="text-accent hover:underline">
                      {x.network}
                    </Link>
                    {x.deleting && <span className="ml-2 text-[11.5px] text-subtle">being deleted</span>}
                  </td>
                  <td className="px-4 py-2.5 tabular text-muted">{x.machines ?? (a.machinesError ? "?" : "—")}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      <div className="px-4 py-3 text-[12.5px]">
        <div className="text-[11.5px] text-subtle">
          Free · <span className="tabular">{fmt(free)} addresses</span>
        </div>
        <div className="mt-1 flex flex-wrap gap-x-3 gap-y-0.5 font-mono text-[12px] text-muted">
          {blocks.length === 0 ? <span className="font-sans text-subtle">none</span> : blocks.map((f) => <span key={f}>{f}</span>)}
        </div>
      </div>
    </Card>
  );
}

/** One pool's page. */
export function IPv4PoolDetail({ name }: { name: string }) {
  return (
    <Gate title={name} crumbs={["Platform", <Link key="l" to="/platform/ipv4-pools">IPv4 pools</Link>, name]}>
      {(may) => <PoolDetailBody name={name} may={may} />}
    </Gate>
  );
}

function PoolDetailBody({ name, may }: { name: string; may: May }) {
  const pools = usePools();
  const p = pools.items.find((x) => poolName(x) === name);
  if (pools.loading) return <DetailSkeleton />;
  if (pools.error) {
    return (
      <div className="px-4 py-6 md:px-8">
        <Card>
          <ErrorNotice error={pools.error} title="The IPv4 pool did not load" onRetry={pools.refetch} />
        </Card>
      </div>
    );
  }
  if (!p) {
    return (
      <div className="px-4 md:px-8">
        <EmptyState title="No such IPv4 pool">
          The platform has no IPv4 pool named <span className="font-mono">{name}</span>.
        </EmptyState>
      </div>
    );
  }
  return <PoolPage p={p} may={may} />;
}

function PoolPage({ p, may }: { p: IPv4Pool; may: May }) {
  const name = poolName(p);
  const navigate = useNavigate();
  const nodes = useNodes(may.nodes);
  const del = useDeletePool(name);
  const [deleting, setDeleting] = useState(false);
  const nets = p.status?.allocated.length ?? 0;
  const tenants = p.spec?.tenants ?? [];
  const announce = p.spec?.announce ?? Ipv4PoolAnnounce.UNSPECIFIED;
  return (
    <>
      <DetailHead
        name={poolLabel(p)}
        kind="IPv4 pool"
        facts={
          <>
            <span className="font-mono text-[12px]">{name}</span>
            <span className="font-mono text-[12px]">{p.spec?.cidrs.join(", ")}</span>
            <span>
              {announceLabel[announce]} · {p.spec?.nodes.length ? p.spec.nodes.join(", ") : "all nodes"}
            </span>
            <span className="tabular">
              {nets} {nets === 1 ? "network" : "networks"}
            </span>
          </>
        }
        actions={
          (may.apply || may.delete) && (
            <>
              {may.apply && (
                <Link to="/platform/ipv4-pools/$pool/edit" params={{ pool: name }} className={buttonVariants()}>
                  <Pencil /> Edit
                </Link>
              )}
              {may.delete && (
                <Button variant="danger" onClick={() => setDeleting(true)}>
                  <Trash2 /> Delete
                </Button>
              )}
            </>
          )
        }
      />
      <DetailBody
        main={
          <>
            <Card>
              <CardHeader title="Summary" />
              <dl className="divide-y px-4">
                <Field label="Ranges" mono>
                  {p.spec?.cidrs.join(", ")}
                </Field>
                <Field label="Reached by">
                  {announceLabel[announce]}
                  {announceText[announce] && <span className="text-[12px] text-subtle"> · {announceText[announce]}</span>}
                </Field>
                <Field label="Nodes">{p.spec?.nodes.length ? <span className="font-mono text-[12.5px]">{p.spec.nodes.join(", ")}</span> : "All nodes"}</Field>
                <Field label="Tenants">
                  {tenants.length === 0 ? (
                    <span className="text-muted">Platform administrators only</span>
                  ) : (
                    <span className="flex flex-wrap gap-1">
                      {tenants.map((t) => (
                        <Badge key={t} className="font-mono">
                          {t}
                        </Badge>
                      ))}
                    </span>
                  )}
                </Field>
                <Field label="Outbound mail">{p.spec?.allowMail ? "TCP 25 and 465 open" : "TCP 25 and 465 blocked"}</Field>
                <Field label="Created">{date(p.metadata?.createTime)?.toISOString().replace("T", " ").slice(0, 16)} UTC</Field>
                <Field label="UID" mono>
                  <span className="text-muted">{p.metadata?.uid}</span>
                </Field>
              </dl>
            </Card>
            <CompanySideCard p={p} nodes={nodes} />
            <AllocationsCard p={p} />
            <ConditionsCard conditions={p.status?.conditions ?? []} />
          </>
        }
        side={
          <>
            <Card>
              <CardHeader title="Addresses" />
              <div className="px-4 py-3 text-[13px]">
                <Usage p={p} wide />
                <div className="mt-2 text-[11.5px] text-subtle">Allocated to routed networks, of every range of the pool.</div>
              </div>
            </Card>
            <EquivalentCard cli={[`hangar get ipv4pool ${name}`, `hangar delete ipv4pool ${name}`]} yaml={poolYaml(p)} />
          </>
        }
      />
      <ConfirmDeleteDialog
        open={deleting}
        onClose={() => setDeleting(false)}
        title={`Delete IPv4 pool ${name}`}
        name={name}
        consequence="Routed networks can no longer be made from its ranges."
        cli={`hangar delete ipv4pool ${name}`}
        blocked={nets > 0 ? `${nets} ${nets === 1 ? "network uses" : "networks use"} this pool.` : undefined}
        del={del}
        after={() => void navigate({ to: "/platform/ipv4-pools" })}
      />
    </>
  );
}

const modes: { id: Ipv4PoolAnnounce; text: string }[] = [
  { id: Ipv4PoolAnnounce.STATIC_ROUTE, text: "The company router routes the whole range to one node's uplink address." },
  { id: Ipv4PoolAnnounce.PROXY_ARP, text: "The range is part of the LAN the nodes are on; each node answers ARP for the addresses in use on it." },
];

/** A labelled box to tick, as Move's "Move what points at them" is drawn. */
function Tick({ checked, onChange, children }: { checked: boolean; onChange: (v: boolean) => void; children: ReactNode }) {
  return (
    <label className="flex cursor-pointer items-start gap-2.5 rounded-md border px-3 py-2.5">
      <input type="checkbox" checked={checked} onChange={(e) => onChange(e.target.checked)} className="mt-0.5 accent-[var(--accent)]" />
      <span className="min-w-0 text-[12.5px]">{children}</span>
    </label>
  );
}

const dnsLabel = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

/** New IPv4 pool. */
export function NewIPv4Pool() {
  const crumbs = ["Platform", <Link key="l" to="/platform/ipv4-pools">IPv4 pools</Link>, "New IPv4 pool"];
  return (
    <Gate title="New IPv4 pool" crumbs={crumbs}>
      {(may) =>
        may.apply ? (
          <PoolForm may={may} />
        ) : (
          <PageHead title="New IPv4 pool" description="This account's roles do not include creating IPv4 pools." />
        )
      }
    </Gate>
  );
}

/** Editing a pool: the form, from the pool as it is when the page opens. */
export function EditIPv4Pool({ name }: { name: string }) {
  const crumbs = ["Platform", <Link key="l" to="/platform/ipv4-pools">IPv4 pools</Link>, <Link key="p" to="/platform/ipv4-pools/$pool" params={{ pool: name }}>{name}</Link>, "Edit"];
  return (
    <Gate title={`Edit ${name}`} crumbs={crumbs}>
      {(may) => (may.apply ? <EditBody name={name} may={may} /> : <PageHead title={`Edit ${name}`} description="This account's roles do not include changing IPv4 pools." />)}
    </Gate>
  );
}

function EditBody({ name, may }: { name: string; may: May }) {
  const pools = usePools();
  const p = pools.items.find((x) => poolName(x) === name);
  // The form keeps the pool it opened on while the list refreshes: what is applied depends on what was seen.
  const [base, setBase] = useState<IPv4Pool | undefined>(undefined);
  if (!base && p) setBase(p);
  if (base) return <PoolForm key={String(base.metadata?.resourceVersion)} may={may} base={base} onReloaded={setBase} />;
  if (pools.loading) return <DetailSkeleton />;
  if (pools.error) {
    return (
      <div className="px-4 py-6 md:px-8">
        <Card>
          <ErrorNotice error={pools.error} title="The IPv4 pool did not load" onRetry={pools.refetch} />
        </Card>
      </div>
    );
  }
  return (
    <div className="px-4 md:px-8">
      <EmptyState title="No such IPv4 pool">
        The platform has no IPv4 pool named <span className="font-mono">{name}</span>.
      </EmptyState>
    </div>
  );
}

/** The pool form: new when no base is given, else an edit of base applied at its resource version. */
function PoolForm({ may, base, onReloaded }: { may: May; base?: IPv4Pool; onReloaded?: (p: IPv4Pool) => void }) {
  const navigate = useNavigate();
  const pools = usePools();
  const nodeList = useNodes(may.nodes);
  const { tenantNames } = useProjects();
  const createPool = useCreatePool();
  const applyAt = useApplyPoolAt();
  const reload = useReloadPool(base ? poolName(base) : "");
  const submit = base ? applyAt : createPool;
  const [displayName, setDisplayName] = useState(base?.spec?.displayName ?? "");
  const [name, setName] = useState(base ? poolName(base) : "");
  const [cidrs, setCidrs] = useState<string[]>(base?.spec?.cidrs.length ? [...base.spec.cidrs] : [""]);
  const [announce, setAnnounce] = useState<Ipv4PoolAnnounce>(base?.spec?.announce || Ipv4PoolAnnounce.STATIC_ROUTE);
  const [nodes, setNodes] = useState<string[]>(base?.spec?.nodes ? [...base.spec.nodes] : []);
  const [tenants, setTenants] = useState<string[]>(base?.spec?.tenants ? [...base.spec.tenants] : []);
  const [mail, setMail] = useState(base?.spec?.allowMail ?? false);
  const ranges = cidrs.map((c) => c.trim()).filter(Boolean);
  const total = ranges.reduce((s, c) => s + sizeOf(c), 0);
  const held = base?.status?.allocated ?? [];
  const outside = held.filter((c) => !insideAny(c, ranges));
  const static1 = announce === Ipv4PoolAnnounce.STATIC_ROUTE;
  const problems = [
    ...(ranges.length === 0 ? ["No range is given."] : []),
    ...ranges.filter((c) => !parseCidr(c)).map((c) => `${c} is not an IPv4 range such as 10.20.0.0/22.`),
    ...(outside.length ? [`${outside.join(", ")} ${outside.length === 1 ? "is a routed network's range, which would" : "are routed networks' ranges, which would"} be outside the pool.`] : []),
    ...(static1 && nodes.length !== 1 ? ["A static route goes to exactly one node."] : []),
    ...(base
      ? []
      : !name
        ? ["The pool's name is empty."]
        : !dnsLabel.test(name)
          ? ["The name is not a DNS label: lowercase letters, digits and “-”, at most 63."]
          : pools.loading
            ? ["The pools are still loading."]
            : pools.error
              ? ["The list of pools did not load, so which names are taken is not known."]
              : pools.items.some((x) => poolName(x) === name)
                ? [`An IPv4 pool named ${name} exists.`]
                : []),
  ];
  const spec = create(IPv4PoolSpecSchema, { displayName, cidrs: ranges, announce, nodes, tenants, allowMail: mail });
  // An edit is the pool as read, at its resource version, with the spec the form holds.
  const obj = base ? clone(IPv4PoolSchema, base) : create(IPv4PoolSchema, { metadata: { name } });
  obj.status = undefined;
  obj.spec = spec;
  const manifest = create(IPv4PoolSchema, { metadata: { name }, spec });
  const stale = !!base && isStale(applyAt.error);
  const send = () => {
    if (problems.length > 0 || stale) return;
    const done = { onSuccess: () => void navigate({ to: "/platform/ipv4-pools/$pool", params: { pool: name }, replace: !!base }) };
    if (base) applyAt.mutate(obj, done);
    else createPool.mutate(obj, done);
  };
  const startAgain = () => reload.mutate(undefined, { onSuccess: (p) => onReloaded?.(p) });
  const toggleNode = (n: string) => {
    if (static1) setNodes([n]);
    else setNodes(nodes.includes(n) ? nodes.filter((x) => x !== n) : [...nodes, n]);
  };
  const addable = tenantNames.filter((t) => !tenants.includes(t));
  const title = base ? `Edit ${poolName(base)}` : "New IPv4 pool";
  return (
    <FormPage
      title={title}
      onSubmit={send}
      side={
        <>
          <FormSummary
            summary={
              <>
                <div className="text-[15px] font-medium">{displayName || name || "–"}</div>
                <div className="mt-0.5 font-mono text-[12.5px]">{ranges.join(", ") || "–"}</div>
                <div className="mt-0.5 text-[12px] text-muted">
                  {fmt(total)} addresses · {announceLabel[announce]}
                  {static1 ? (nodes[0] ? ` to ${nodes[0]}` : "") : nodes.length === 0 ? " on every node" : ` on ${nodes.join(", ")}`}
                </div>
              </>
            }
            notices={stale && <StaleNotice title="The pool changed after this page opened." reloading={reload.isPending} error={reload.error} onReload={startAgain} />}
            problems={problems}
            error={stale ? null : submit.error}
            failed={base ? "Applying the change failed" : "Creating the pool failed"}
            pending={submit.isPending}
            pendingLabel={base ? "Applying…" : "Creating…"}
            label={base ? "Apply changes" : "Create IPv4 pool"}
            blocked={stale}
            cancelTo={base ? `/platform/ipv4-pools/${poolName(base)}` : "/platform/ipv4-pools"}
          />
          <FormManifest yaml={poolYaml(manifest)} cli={[base ? `hangar apply -f ${name}.yaml` : `hangar apply --create-only -f ${name || "pool"}.yaml`]} />
        </>
      }
    >
      <FormSection n={1} title="Ranges" hint="Not overlapping another pool, 100.64.0.0/10 or 169.254.0.0/16.">
        <div className="max-w-xl space-y-2">
          {cidrs.map((c, i) => (
            <div key={i} className="flex items-center gap-2">
              <Input
                value={c}
                placeholder="10.20.0.0/22"
                onChange={(e) => setCidrs(cidrs.map((x, j) => (j === i ? e.target.value : x)))}
                aria-label={`Range ${i + 1}`}
                spellCheck={false}
                className="w-56"
              />
              {parseCidr(c) && <span className="text-[12px] text-subtle tabular">{fmt(sizeOf(c))} addresses</span>}
              {cidrs.length > 1 && (
                <button
                  type="button"
                  aria-label={`Remove range ${i + 1}`}
                  onClick={() => setCidrs(cidrs.filter((_, j) => j !== i))}
                  className="ml-auto flex size-8 items-center justify-center rounded text-subtle hover:bg-surface-2 hover:text-foreground"
                >
                  <X className="size-3.5" />
                </button>
              )}
            </div>
          ))}
          <Button type="button" size="sm" onClick={() => setCidrs([...cidrs, ""])}>
            <Plus /> Range
          </Button>
          {base && <p className="text-[12px] text-subtle">A range a network has addresses in cannot be removed or narrowed.</p>}
        </div>
      </FormSection>
      <FormSection n={2} title="How the company network reaches it">
        <div role="radiogroup" aria-label="How the company network reaches it" className="grid max-w-xl grid-cols-1 gap-3 sm:grid-cols-2">
          {modes.map((m) => (
            <Choice
              key={m.id}
              selected={announce === m.id}
              onClick={() => {
                setAnnounce(m.id);
                if (m.id === Ipv4PoolAnnounce.STATIC_ROUTE) setNodes(nodes.slice(0, 1));
              }}
              label={announceLabel[m.id]}
            >
              <div className="text-[13.5px] font-medium">{announceLabel[m.id]}</div>
              <div className="mt-0.5 text-[12.5px] leading-snug text-muted">{m.text}</div>
            </Choice>
          ))}
        </div>
      </FormSection>
      <FormSection n={3} title="Nodes" hint={static1 ? "Exactly one: the node the route goes to." : "Those on the LAN; none chosen is every node."}>
        {nodeList.loading ? (
          <SkeletonRows rows={1} />
        ) : nodeList.error ? (
          <ErrorNotice error={nodeList.error} title="The nodes did not load" onRetry={nodeList.refetch} />
        ) : !may.nodes ? (
          <p className="text-[12.5px] text-muted">This account's roles do not include reading the platform's nodes.</p>
        ) : nodeList.items.length === 0 ? (
          <p className="text-[12.5px] text-muted">The platform has no nodes yet.</p>
        ) : (
          <div role={static1 ? "radiogroup" : "group"} aria-label="Nodes" className="grid max-w-xl grid-cols-2 gap-3 sm:grid-cols-3">
            {nodeList.items.map((n) => (
              <Choice key={n.name} role={static1 ? "radio" : "checkbox"} selected={nodes.includes(n.name)} onClick={() => toggleNode(n.name)} label={n.name} className="p-3">
                <div className="pr-5 font-mono text-[12.5px] font-medium">{n.name}</div>
                <div className="mt-0.5 text-[12px] text-muted">{[n.host?.region, n.host?.site].filter(Boolean).join(" · ") || "place not reported"}</div>
                <div className="mt-1.5 font-mono text-[11.5px] text-subtle">{n.uplinkIpv4 ? `uplink ${n.uplinkIpv4}` : <span className="font-sans">{notReported}</span>}</div>
              </Choice>
            ))}
          </div>
        )}
      </FormSection>
      <FormSection n={4} title="Tenants" hint="Their projects may make routed networks from the pool; none is platform administrators only.">
        <div className="max-w-xl">
          <div className="flex min-h-9 flex-wrap items-center gap-1.5 rounded-md border border-border-strong bg-background px-1.5 py-1">
            {tenants.map((t) => (
              <span key={t} className="inline-flex h-6 items-center gap-1 rounded border bg-surface-2 pl-2 pr-0.5 font-mono text-[12px]">
                {t}
                <button type="button" aria-label={`Remove ${t}`} onClick={() => setTenants(tenants.filter((x) => x !== t))} className="flex size-5 items-center justify-center rounded text-subtle hover:text-foreground">
                  <X className="size-3" />
                </button>
              </span>
            ))}
            {tenants.length === 0 && <span className="px-1 text-[12.5px] text-subtle">Platform administrators only</span>}
          </div>
          {addable.length > 0 && (
            <Select aria-label="Add a tenant" value="" onChange={(e) => e.target.value && setTenants([...tenants, e.target.value])} className="mt-2 w-56">
              <option value="">Add a tenant…</option>
              {addable.map((t) => (
                <option key={t} value={t}>
                  {t}
                </option>
              ))}
            </Select>
          )}
        </div>
      </FormSection>
      <FormSection n={5} title="Outbound mail">
        <div className="max-w-xl">
          <Tick checked={mail} onChange={setMail}>
            <span className="font-medium">Allow outbound mail (TCP 25 and 465)</span>
            <span className="mt-0.5 block text-muted">From machines with an address in this pool. Blocked on every other network.</span>
          </Tick>
        </div>
      </FormSection>
      <FormSection n={6} title="IPv4 pool name">
        <div className="grid max-w-xl grid-cols-1 gap-3 sm:grid-cols-2">
          <label className="block">
            <span className="text-[12.5px]">Display name</span>
            <Input value={displayName} onChange={(e) => setDisplayName(e.target.value)} aria-label="Display name" className="mt-1.5 font-sans" />
          </label>
          <label className="block">
            <span className="text-[12.5px]">Name</span>
            <Input value={name} onChange={(e) => setName(e.target.value.toLowerCase())} aria-label="Name" spellCheck={false} disabled={!!base} className="mt-1.5 disabled:opacity-60" />
          </label>
        </div>
      </FormSection>
    </FormPage>
  );
}
