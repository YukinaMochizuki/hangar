// Moving objects to another project of their tenant (MoveService,
// docs/decisions/project-move.md): what the page offers, how a preview's
// changes are grouped and worded, the `hangar move` command a request
// amounts to, and the calls. The words are the CLI's (internal/cli/move.go),
// so the console and the CLI say the same things.

import { create, toJsonString } from "@bufbuild/protobuf";
import { Code, ConnectError, createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { keepPreviousData, skipToken, useMutation, useQueryClient } from "@tanstack/react-query";
import type { Container } from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import type { VirtualMachine } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import type { NetworkInterface } from "@hangar/api/hangar/compute/v1alpha1/interface_pb";
import { NetworkService } from "@hangar/api/hangar/network/v1alpha1/network_pb";
import { SecurityGroupService } from "@hangar/api/hangar/network/v1alpha1/security_group_pb";
import type { Disk } from "@hangar/api/hangar/storage/v1alpha1/disk_pb";
import type { FileShare } from "@hangar/api/hangar/storage/v1alpha1/file_share_pb";
import type { Project } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import {
  MoveChangeType,
  MoveRequestSchema,
  MoveService,
  type MoveChange,
  type MoveObject,
  type MoveRequest,
  type MoveResponse,
} from "@hangar/api/hangar/tenancy/v1alpha1/move_pb";
import { useEffect, useState } from "react";
import { phaseState } from "@/components/ui";
import { phaseWords, shareGiB, shareNetworks, useFileShares } from "@/lib/file-shares";
import { isLive, useMachines, type MachineView } from "@/lib/machines";
import { ownerOf, targetOf, useAddresses, usePortForwards, usePublicEndpoints } from "@/lib/network";
import { useProjects } from "@/lib/projects";
import { gib, rootDiskOwner, useDisks, usedAs } from "@/lib/storage";

/** The kinds a move names, as MoveService takes them. */
export type MovableKind = "VirtualMachine" | "Container" | "Disk" | "FileShare";

export const movableKinds: MovableKind[] = ["VirtualMachine", "Container", "Disk", "FileShare"];

/** A kind as the console's copy says it. */
export function kindWords(kind: string, plural = false): string {
  const w: Record<string, [string, string]> = {
    VirtualMachine: ["virtual machine", "virtual machines"],
    Container: ["container", "containers"],
    Disk: ["disk", "disks"],
    FileShare: ["file share", "file shares"],
    Machine: ["machine", "machines"],
    Address: ["address", "addresses"],
    PublicEndpoint: ["public endpoint", "public endpoints"],
    PortForward: ["port forward", "port forwards"],
    Secret: ["secret", "secrets"],
  };
  return w[kind]?.[plural ? 1 : 0] ?? kind.toLowerCase();
}

/** An object as the CLI names it: "virtualmachine/db". */
export const moveName = (o: { kind: string; name: string } | undefined): string => (o ? `${o.kind.toLowerCase()}/${o.name}` : "");

/** The CLI's short name of a kind, as `hangar move` takes it. */
const cliKind: Record<string, string> = { VirtualMachine: "vm", Container: "ct", Disk: "dk", FileShare: "fs" };

/** "virtualmachine/db" as the page's address takes it, to an object; undefined for anything else. */
export function parseMoveName(s: string): { kind: MovableKind; name: string } | undefined {
  const [k, name, more] = s.split("/");
  const kind = movableKinds.find((m) => m.toLowerCase() === k?.toLowerCase() || cliKind[m] === k?.toLowerCase());
  return kind && name && more === undefined ? { kind, name } : undefined;
}

/** One object of the source project the page lists, checkable or not. */
export type MoveSource = {
  kind: MovableKind;
  name: string;
  /** Its state, as its list shows it. */
  state: { label: string; tone: "ok" | "pending" | "fail" | "off"; pulse?: boolean };
  /** What it is, in a few words: its size, its image. */
  detail: string;
  /** Why it cannot be picked, a fact; picked otherwise. */
  blocked?: string;
  /** A machine's interfaces, each on a network of the source with its security groups. */
  interfaces?: { name: string; network: string; securityGroups: string[] }[];
  /** A file share's networks in the source. */
  networks?: string[];
  /** What points at a machine: its addresses, port forwards and public endpoints (the dependents a move may take). */
  dependents?: { kind: string; name: string }[];
};

/** A project the objects may move to. */
export type MoveTarget = { name: string; displayName: string };

/** What can be chosen in the target: its networks, each with its security groups, "default" first. */
export type TargetNetworks = { networks: { name: string; cidr: string; groups: string[] }[]; loading: boolean; error: unknown };

/** What the page reads of the source: its objects, and the tenant's other projects. */
export type MoveSources = { objects: MoveSource[]; targets: MoveTarget[]; loading: boolean; error: unknown; refetch: () => void };

/**
 * One object's changes in a preview: a named object, its own changes, and
 * each object it takes with it, with that object's changes.
 */
export type ChangeGroup = {
  object: MoveObject;
  /** Its MOVES_WITH, COPIED, REUSED or MISSING change, which heads it; none when it does not move itself. */
  head?: MoveChange;
  changes: MoveChange[];
  owned: ChangeGroup[];
};

/**
 * The changes grouped as the answer gives them (MoveResponse.changes): each
 * named object, its changes after it, then each object it owns.
 */
export function groupChanges(changes: MoveChange[]): ChangeGroup[] {
  const out: ChangeGroup[] = [];
  for (let i = 0; i < changes.length; ) {
    let j = i + 1;
    while (j < changes.length && moveName(changes[j].object) === moveName(changes[i].object)) j++;
    const of = changes.slice(i, j);
    const first = of[0];
    const heads = [MoveChangeType.MOVES_WITH, MoveChangeType.COPIED, MoveChangeType.REUSED, MoveChangeType.MISSING];
    const g: ChangeGroup = heads.includes(first.type)
      ? { object: first.object!, head: first, changes: of.slice(1), owned: [] }
      : { object: first.object!, changes: of, owned: [] };
    if (first.owner && out.length > 0) out[out.length - 1].owned.push(g);
    else out.push(g);
    i = j;
  }
  return out;
}

/** What a change does to its value, as the CLI says it: "a → b", or the value kept. */
export function changeValue(c: MoveChange): { old?: string; value: string; kept?: boolean } {
  switch (c.type) {
    case MoveChangeType.KEPT:
      return { value: c.newValue, kept: true };
    case MoveChangeType.MOVES_WITH:
      return { old: `project ${c.oldValue}`, value: `project ${c.newValue}` };
  }
  return { old: c.oldValue || "(none)", value: c.newValue || "(none)" };
}

/** What happens to a Secret a moved container names, as the CLI says it. */
export function secretWords(t: MoveChangeType, target: string): string {
  switch (t) {
    case MoveChangeType.COPIED:
      return `is copied to project ${target}`;
    case MoveChangeType.REUSED:
      return `is not copied: project ${target} has one`;
  }
  return "is missing in both projects";
}

/** The changes the user must act on by hand once the objects have moved. */
export const mustDo = (changes: MoveChange[]): MoveChange[] => changes.filter((c) => c.actionRequired);

/** How many objects a move takes: those named and those that move with them, secrets copied left out. */
export function movedCount(changes: MoveChange[]): { named: number; with: number } {
  const moves = changes.filter((c) => c.type === MoveChangeType.MOVES_WITH);
  return { named: moves.filter((c) => !c.owner).length, with: moves.filter((c) => c.owner).length };
}

/**
 * The `hangar move` command the request amounts to: what it names, --to,
 * where an interface or a share's network lands when not on "default" in
 * its default group, and --recreate-dependents.
 */
export function moveCommand(req: Pick<MoveRequest, "sourceProject" | "targetProject" | "objects" | "interfaces" | "fileShareNetworks" | "recreateDependents">): string {
  const words = ["hangar move", ...req.objects.map((o) => `${cliKind[o.kind] ?? o.kind.toLowerCase()}/${o.name}`), "--to", req.targetProject || "PROJECT"];
  words.push("-p", req.sourceProject);
  for (const i of req.interfaces) {
    const m = i.machine!;
    const groups = i.securityGroups.length > 0 ? `:${i.securityGroups.join(",")}` : "";
    words.push("--interface", `${cliKind[m.kind]}/${m.name}:${i.interface}=${i.network}${groups}`);
  }
  for (const s of req.fileShareNetworks) words.push("--share-network", `${s.fileShare}:${s.network}=${s.targetNetwork}`);
  if (req.recreateDependents) words.push("--recreate-dependents");
  return words.join(" ");
}

/** Why a machine cannot be picked: a move takes it only once stopped, and nothing being deleted. */
export const machineRunning = "Running; a machine moves only once stopped.";
const beingDeleted = "Being deleted.";

/** A VM's or Container's interfaces as its Machine names them: eth0 on "default" when it names none, each in "default" when it names no group. */
export function interfacesOf(nics: NetworkInterface[]): { name: string; network: string; securityGroups: string[] }[] {
  const all = nics.length > 0 ? nics : [{ network: "default", securityGroups: [] as string[] }];
  return all.map((n, i) => ({ name: `eth${i}`, network: n.network || "default", securityGroups: n.securityGroups.length > 0 ? [...n.securityGroups] : ["default"] }));
}

type Pointer = { kind: string; name: string; at?: { kind: string; name: string } };

/**
 * The source project's objects as the page lists them, by kind and name:
 * a machine running or being deleted, and a root disk made for a VM, which
 * moves with it, cannot be picked; a machine lists what points at it.
 */
export function moveSources(machines: MachineView[], disks: Disk[], shares: FileShare[], pointers: Pointer[]): MoveSource[] {
  const out: MoveSource[] = [];
  for (const kind of ["VirtualMachine", "Container"] as const) {
    for (const m of machines.filter((x) => x.kind === kind)) {
      const spec: VirtualMachine["spec"] | Container["spec"] = m.vm?.spec ?? m.container?.spec;
      const size = `${m.cpu} vCPU · ${m.memoryGi} GiB`;
      out.push({
        kind,
        name: m.name,
        state: phaseState(m.phase, !!m.waitingForRoom),
        detail: kind === "VirtualMachine" ? `${size} · ${m.image}` : m.image,
        blocked: m.deleting ? beingDeleted : isLive(m) ? machineRunning : undefined,
        interfaces: interfacesOf(spec?.interfaces ?? []),
        dependents: pointers.filter((p) => p.at?.kind === kind && p.at.name === m.name).map(({ kind, name }) => ({ kind, name })),
      });
    }
  }
  for (const d of disks) {
    const name = d.metadata?.name ?? "";
    const use = usedAs(d);
    const root = rootDiskOwner(d);
    out.push({
      kind: "Disk",
      name,
      state: d.metadata?.deleteTime ? { label: "Deleting", tone: "pending", pulse: true } : use ? { label: "In use", tone: "ok" } : { label: "Available", tone: "off" },
      detail: [gib(d.status?.size || d.spec?.size), use && `${use.role} of ${use.name}`].filter(Boolean).join(" · "),
      blocked: d.metadata?.deleteTime ? beingDeleted : root && machines.some((m) => m.kind === "VirtualMachine" && m.name === root) ? `The root disk made for ${root}: it moves with ${root}.` : undefined,
    });
  }
  for (const s of shares) {
    const networks = shareNetworks(s);
    out.push({
      kind: "FileShare",
      name: s.metadata?.name ?? "",
      state: phaseWords(s),
      detail: `${shareGiB(s)} GiB · on ${networks.join(", ")}`,
      blocked: s.metadata?.deleteTime ? beingDeleted : undefined,
      networks,
    });
  }
  return out;
}

/** The projects of project's tenant it may move to: the others, not being deleted, by display name. */
export function moveTargets(projects: Project[], project: string): MoveTarget[] {
  const tenant = projects.find((p) => p.metadata?.name === project)?.spec?.tenant;
  if (!tenant) return [];
  return projects
    .filter((p) => p.spec?.tenant === tenant && p.metadata?.name !== project && !p.metadata?.deleteTime)
    .map((p) => ({ name: p.metadata?.name ?? "", displayName: p.spec?.displayName ?? "" }));
}

/**
 * The source project's VMs, Containers, Disks and FileShares, what points
 * at its machines, and the tenant's other projects, through the lists the
 * other pages read. What points at a machine only adds words; its list
 * failing is not an error of the page.
 */
export function useMoveSources(project: string): MoveSources {
  const machines = useMachines(project);
  const disks = useDisks(project);
  const shares = useFileShares(project);
  const projects = useProjects();
  const addresses = useAddresses(project);
  const endpoints = usePublicEndpoints(project);
  const forwards = usePortForwards(project);
  const pointers: Pointer[] = [
    ...addresses.items.map((a) => ({ kind: "Address", name: a.metadata?.name ?? "", at: targetOf(a.spec?.target) })),
    ...forwards.items.map((f) => ({ kind: "PortForward", name: f.metadata?.name ?? "", at: targetOf(f.spec?.target) })),
    // A container's own endpoints, of its public ports, move with it whatever is asked.
    ...endpoints.items.filter((e) => !ownerOf(e)).map((e) => ({ kind: "PublicEndpoint", name: e.metadata?.name ?? "", at: targetOf(e.spec?.target) })),
  ];
  const parts = [machines, disks, shares, projects];
  return {
    objects: moveSources(machines.items, disks.items, shares.items, pointers),
    targets: moveTargets(projects.projects, project),
    loading: parts.some((p) => p.loading),
    error: parts.find((p) => p.error)?.error ?? null,
    refetch: () => parts.forEach((p) => p.refetch()),
  };
}

/** The target's networks, each with its security groups ("default" first, the built-in one), once a target is chosen. */
export function useTargetNetworks(project: string): TargetNetworks {
  const input = project ? { project, pageSize: 1000 } : skipToken;
  const nets = useQuery(NetworkService.method.listNetworks, input);
  const groups = useQuery(SecurityGroupService.method.listSecurityGroups, input);
  const names = (nets.data?.items ?? []).map((n) => n.metadata?.name ?? "").sort((a, b) => (a === "default" ? -1 : b === "default" ? 1 : a.localeCompare(b)));
  return {
    networks: names.map((name) => ({
      name,
      cidr: nets.data?.items.find((n) => n.metadata?.name === name)?.spec?.ipv4Cidr ?? "",
      groups: [
        "default",
        ...(groups.data?.items ?? [])
          .filter((g) => g.spec?.network === name)
          .map((g) => g.metadata?.name ?? "")
          .sort(),
      ],
    })),
    loading: !!project && (nets.isPending || groups.isPending),
    error: nets.error ?? groups.error ?? null,
  };
}

/** How long the selection rests before it is previewed. */
export const previewDelay = 300;

/**
 * The preview of req (MoveService.Move with validate_only), asked once req
 * has rested previewDelay: one call at a time, an older one given up when
 * req changes, the latest answer shown. While req changes, the last answer
 * stays, marked not current, so the page neither flickers nor moves on it.
 */
export function useMovePreview(req: MoveRequest | undefined) {
  const key = req ? toJsonString(MoveRequestSchema, req) : "";
  const [rested, setRested] = useState(key);
  useEffect(() => {
    const t = setTimeout(() => setRested(key), previewDelay);
    return () => clearTimeout(t);
  }, [key]);
  const asking = req && rested === key;
  const q = useQuery(MoveService.method.move, asking ? { ...req, validateOnly: true, preview: "" } : skipToken, {
    placeholderData: keepPreviousData,
    retry: false,
    refetchOnWindowFocus: false,
  });
  const current = !!req && rested === key && !q.isPlaceholderData && !q.isFetching && q.data !== undefined;
  return {
    /** The latest answer, of this request or an earlier one; none once nothing is asked. */
    data: req ? q.data : undefined,
    /** Whether data answers req as it is now: only then may the move be held to it. */
    current,
    loading: !!req && !current && q.error == null,
    error: req && rested === key ? q.error : null,
    refetch: () => void q.refetch(),
  };
}

/** A move refused because something it read changed since its preview (ABORTED): nothing moved. */
export const isStale = (err: unknown) => err instanceof ConnectError && err.code === Code.Aborted;

/**
 * The move itself, held to the preview it names: what the preview said, or
 * nothing. Once it has moved, every list is asked again, the source's
 * among them.
 */
export function useMove() {
  const transport = useTransport();
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({ req, preview }: { req: MoveRequest; preview: string }) =>
      (await createClient(MoveService, transport).move(create(MoveRequestSchema, { ...req, validateOnly: false, preview }))) as MoveResponse,
    onSuccess: () => void queryClient.invalidateQueries({ predicate: (q) => !JSON.stringify(q.queryKey).includes("MoveService") }),
  });
}
