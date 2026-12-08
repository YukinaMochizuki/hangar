// A new network (docs/decisions/networking.md). Nothing is sent until the
// project's networks are known and the name is not among them, and the one
// apply is create-only (lib/create.ts). While the caller reads a pool, the
// network may be routed instead, its range drawn from the pool
// (docs/decisions/routed-networks.md).

import { create } from "@bufbuild/protobuf";
import { Link, useNavigate } from "@tanstack/react-router";
import { NetworkRouting, NetworkSchema } from "@hangar/api/hangar/network/v1alpha1/network_pb";
import { useState, type ReactNode } from "react";
import { Input, Select } from "@/components/form";
import { Choice, CreateGate, FormManifest, FormPage, FormSection, FormSummary } from "@/components/form-page";
import { Notice } from "@/components/notice";
import { firstFree, fmt, insideAny, overlapsAny, parseCidr, poolLabel, poolName, poolPerms, usageOf, usePools } from "@/lib/ipv4-pools";
import { useProjects } from "@/lib/projects";
import { useProjectName } from "@/components/shell";
import { checkName } from "@/lib/create";
import { permission, useCreate } from "@/lib/network-actions";
import { gatewayOf, nameOf, networkYaml, useNetworks } from "@/lib/network";
import { useCan, usePlatformCan } from "@/lib/permissions";

const applyPerm = permission("network", "apply");

/** CreateNetwork is the New network page. */
export function CreateNetwork() {
  const project = useProjectName();
  const perm = useCan({ level: "project", name: project }, [applyPerm]);
  const crumbs = [
    <Link key="list" to="/projects/$project/networks" params={{ project }} className="hover:text-foreground">
      Networks
    </Link>,
    "New network",
  ];
  return (
    <CreateGate crumbs={crumbs} title="New network" perm={perm} may={perm.can(applyPerm)} refusal="creating networks">
      <NetworkForm crumbs={crumbs} project={project} />
    </CreateGate>
  );
}

function NetworkForm({ crumbs, project }: { crumbs: ReactNode[]; project: string }) {
  const navigate = useNavigate();
  const nets = useNetworks(project);
  const submit = useCreate("network", project);
  const [name, setName] = useState("");
  const [privateCidr, setPrivateCidr] = useState("10.1.0.0/24");
  // The pools this project may draw from: those whose tenants include its
  // tenant (a reader sees, of a pool's list, the tenants they are in), or
  // every pool for whoever may write pools, as the API decides. None hides
  // the choice, and the network is private.
  const tenant = useProjects().projects.find((p) => p.metadata?.name === project)?.spec?.tenant ?? "";
  const readable = usePools().items;
  const ours = (p: (typeof readable)[number]) => !!tenant && (p.spec?.tenants ?? []).includes(tenant);
  // The platform is asked only when its answer changes what is offered: a pool not listing the tenant.
  const anyPool = usePlatformCan([poolPerms.apply], readable.some((p) => !ours(p))).can(poolPerms.apply);
  const pools = readable.filter((p) => anyPool || ours(p));
  const [routed, setRouted] = useState(false);
  const [chosen, setChosen] = useState("");
  const pool = pools.find((p) => poolName(p) === chosen) ?? pools[0];
  const [bits, setBits] = useState(26);
  // The range typed over the suggestion, until the pool or size changes.
  const [typed, setTyped] = useState<string | undefined>(undefined);
  const ranges = pool?.spec?.cidrs ?? [];
  const held = pool?.status?.allocated ?? [];
  const suggested = pool ? (firstFree(ranges, held, bits) ?? "") : "";
  const isRouted = routed && !!pool;
  const cidr = isRouted ? (typed ?? suggested) : privateCidr;
  const setCidr = isRouted ? setTyped : setPrivateCidr;
  const choose = (to: string, b: number) => {
    setChosen(to);
    setBits(b);
    setTyped(undefined);
  };
  const obj = create(NetworkSchema, {
    metadata: { name },
    spec: isRouted ? { ipv4Cidr: cidr, routing: NetworkRouting.ROUTED, ipv4Pool: poolName(pool) } : { ipv4Cidr: cidr },
  });
  const check = checkName(name, "network", { loading: nets.loading, error: nets.error, names: nets.items.map(nameOf) });
  const problems = [
    ...(check.ok ? [] : [check.reason]),
    ...(cidr ? [] : ["The IPv4 range is empty."]),
    ...(isRouted && cidr && parseCidr(cidr) && !insideAny(cidr, ranges) ? [`${cidr} is not inside the pool.`] : []),
    ...(isRouted && cidr && parseCidr(cidr) && overlapsAny(cidr, held) ? [`${cidr} overlaps a routed network's range.`] : []),
  ];
  const send = () => {
    if (problems.length > 0) return;
    submit.mutate(obj, { onSuccess: () => void navigate({ to: "/projects/$project/networks/$name", params: { project, name }, replace: true }) });
  };
  const gateway = gatewayOf(cidr);
  return (
    <FormPage
      crumbs={crumbs}
      title="New network"
      onSubmit={send}
      side={
        <>
          <FormSummary
            summary={
              <>
                <div className="font-mono text-[15px] font-medium">{cidr || "–"}</div>
                {gateway && <div className="mt-0.5 text-[12px] text-muted">Gateway <span className="font-mono">{gateway}</span></div>}
                {pools.length > 0 && (
                  <div className="mt-0.5 text-[12px] text-muted">
                    {isRouted ? (
                      <>
                        Company network · <span className="font-mono">{poolName(pool)}</span>
                      </>
                    ) : (
                      "Private (NAT)"
                    )}
                  </div>
                )}
              </>
            }
            problems={problems}
            error={submit.error}
            failed="Creating the network failed"
            pending={submit.isPending}
            pendingLabel="Creating…"
            label={nets.loading ? "Loading names…" : "Create network"}
            cancelTo={`/projects/${project}/networks`}
          />
          <FormManifest yaml={networkYaml(obj)} cli={[`hangar apply --create-only -p ${project} -f ${name || "network"}.yaml`]} />
        </>
      }
    >
      {pools.length > 0 && (
        <FormSection n={1} title="Addressing" hint="Cannot be changed later.">
          <div role="radiogroup" aria-label="Addressing" className="grid max-w-xl grid-cols-1 gap-3 sm:grid-cols-2">
            <Choice selected={!isRouted} onClick={() => setRouted(false)} label="Private (NAT)">
              <div className="text-[13.5px] font-medium">Private (NAT)</div>
              <div className="mt-0.5 text-[12.5px] leading-snug text-muted">A private range of the project's own. Machines reach out through the node's address.</div>
            </Choice>
            <Choice selected={isRouted} onClick={() => setRouted(true)} label="Company network (routed)">
              <div className="text-[13.5px] font-medium">Company network (routed)</div>
              <div className="mt-0.5 text-[12.5px] leading-snug text-muted">Machines hold addresses of the company network, which reaches them directly.</div>
            </Choice>
          </div>
        </FormSection>
      )}
      <FormSection n={pools.length > 0 ? 2 : 1} title="IPv4 range">
        {isRouted ? (
          <div className="max-w-xl">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-[minmax(0,1fr)_200px]">
              <label className="block">
                <span className="text-[12.5px]">Pool</span>
                <Select value={poolName(pool)} onChange={(e) => choose(e.target.value, bits)} aria-label="Pool" className="mt-1.5 font-sans">
                  {pools.map((p) => (
                    <option key={poolName(p)} value={poolName(p)}>
                      {poolLabel(p) === poolName(p) ? poolName(p) : `${poolLabel(p)} (${poolName(p)})`} · {fmt(usageOf(p).free)} free
                    </option>
                  ))}
                </Select>
              </label>
              <label className="block">
                <span className="text-[12.5px]">Size</span>
                <Select value={bits} onChange={(e) => choose(poolName(pool), Number(e.target.value))} aria-label="Size" className="mt-1.5">
                  {[29, 28, 27, 26, 25, 24].map((b) => (
                    <option key={b} value={b} disabled={!firstFree(ranges, held, b)}>
                      /{b} · {2 ** (32 - b) - 3} machines
                    </option>
                  ))}
                </Select>
              </label>
            </div>
            <label className="mt-4 block">
              <span className="text-[12.5px]">Range</span>
              <Input value={cidr} onChange={(e) => setCidr(e.target.value)} aria-label="IPv4 range" spellCheck={false} className="mt-1.5 w-56" />
            </label>
            <p className="mt-1.5 text-[12px] text-subtle">
              {suggested ? (
                <>
                  The first free /{bits} of <span className="font-mono">{ranges.join(", ")}</span>.
                </>
              ) : (
                <>
                  No /{bits} of <span className="font-mono">{ranges.join(", ")}</span> is free.
                </>
              )}{" "}
              Inside the pool, and not overlapping another routed network.
            </p>
            <Notice tone="info" title="The company network reaches these machines only where a security group lets it in" className="mt-4">
              The built-in group <span className="font-mono">default</span> lets in only its own members; a rule such as TCP 22 from{" "}
              <span className="font-mono">10.0.0.0/8</span> lets those addresses in.
            </Notice>
          </div>
        ) : (
          <div className="max-w-xl">
            <Input value={cidr} onChange={(e) => setCidr(e.target.value)} aria-label="IPv4 range" spellCheck={false} className="w-56" />
            <p className="mt-1.5 text-[12px] text-subtle">Private (RFC 1918), /16 to /28. Cannot be changed later.</p>
          </div>
        )}
      </FormSection>
      <FormSection n={pools.length > 0 ? 3 : 2} title="Network name">
        <div className="max-w-xl">
          <Input value={name} onChange={(e) => setName(e.target.value.toLowerCase())} aria-label="Network name" spellCheck={false} />
        </div>
      </FormSection>
    </FormPage>
  );
}
