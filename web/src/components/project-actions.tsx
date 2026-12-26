// A project's actions, Rename, Usage sampling and Delete
// (lib/project-actions.ts), on its Overview's head and in its row's menu on
// its tenant's Overview, beside Edit limits, which its tenant gates
// (components/project-limits-dialog.tsx).

import { useNavigate } from "@tanstack/react-router";
import type { Project } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { Activity, FolderInput, Pencil, Trash2 } from "lucide-react";
import { useState } from "react";
import { ConfirmDeleteDialog } from "@/components/delete-dialog";
import { Dialog } from "@/components/dialog";
import { FormEquivalent, Input } from "@/components/form";
import { Choice } from "@/components/form-page";
import type { ActionSet, Can, ObjectAction } from "@/components/object-actions";
import { FormFooter, StaleNotice } from "@/components/resource";
import { useCustomImages } from "@/lib/custom-images";
import { isLive, useMachines } from "@/lib/machines";
import { useQuery } from "@connectrpc/connect-query";
import { EndpointServiceService } from "@hangar/api/hangar/network/v1alpha1/endpoint_service_pb";
import { useCan, usePlatformCan } from "@/lib/permissions";
import {
  deleteProjectCommand,
  displayNameYaml,
  isFast,
  projectPerms,
  RenamedMeanwhile,
  SamplingChangedMeanwhile,
  samplingPermission,
  samplingYaml,
  useApplyDisplayName,
  useApplySampling,
  useDeleteProject,
} from "@/lib/project-actions";
import { useProjectCounts } from "@/lib/project-counts";
import { useReadProject } from "@/lib/project-limits";

/** projectPerms, asked of TestPermissions at the project: one answer for its head or its row. */
export function useProjectCan(project: string | undefined) {
  return useCan(project ? { level: "project", name: project } : undefined, [projectPerms.apply, projectPerms.delete]);
}

/**
 * A project's actions, by `can`, the answer of useProjectCan: Rename where
 * it may apply the project, Usage sampling where it is a platform
 * administrator besides, Delete where it may delete it. A project being
 * deleted offers none.
 */
export function useProjectActions(p: Project | undefined, can: Can): ActionSet {
  const [open, setOpen] = useState<"rename" | "sampling" | "delete" | null>(null);
  const navigate = useNavigate();
  const atPlatform = usePlatformCan([samplingPermission]);
  const actions: ObjectAction[] = [];
  // All seldom used, so the head keeps them in its "...".
  if (p && can(projectPerms.apply)) {
    const link = { to: "/projects/$project/move", params: { project: p.metadata?.name ?? "" } };
    actions.push({ label: "Move to project…", icon: FolderInput, more: true, link, onSelect: () => void navigate(link) });
  }
  if (p && can(projectPerms.apply)) actions.push({ label: "Rename", icon: Pencil, more: true, onSelect: () => setOpen("rename") });
  if (p && can(projectPerms.apply) && atPlatform.can(samplingPermission)) actions.push({ label: "Usage sampling…", icon: Activity, more: true, onSelect: () => setOpen("sampling") });
  if (p && can(projectPerms.delete)) actions.push({ label: "Delete", icon: Trash2, danger: true, more: true, onSelect: () => setOpen("delete") });
  const close = () => setOpen(null);
  return {
    actions,
    deleting: !!p?.metadata?.deleteTime,
    dialogs: p && (
      <>
        {open === "rename" && <RenameProjectDialog project={p} onClose={close} />}
        {open === "sampling" && <SamplingDialog project={p} onClose={close} />}
        {/* Mounted only while open: it lists every kind the project holds, too many lists to ask of every row. */}
        {open === "delete" && <DeleteProjectDialog project={p} onClose={close} />}
      </>
    ),
  };
}

/**
 * Rename: the project's display name, the name people read. Its name is its
 * ID, global and never changed, and is shown where the display name is
 * empty. It applies the project as it opened on with the display name alone
 * changed; when someone renamed it meanwhile, Reload starts again from that.
 */
export function RenameProjectDialog({ project, onClose }: { project: Project; onClose: () => void }) {
  const [base, setBase] = useState(project);
  const name = base.metadata?.name ?? "";
  const was = base.spec?.displayName ?? "";
  const [typed, setTyped] = useState(was);
  const next = typed.trim();
  const apply = useApplyDisplayName();
  const reload = useReadProject(name);
  const stale = apply.error instanceof RenamedMeanwhile;
  const changed = next !== was;
  const startAgain = () =>
    reload.mutate(undefined, {
      onSuccess: (fresh) => {
        setBase(fresh);
        setTyped(fresh.spec?.displayName ?? "");
        apply.reset();
      },
    });
  return (
    <Dialog open onClose={onClose} title={`Rename ${was || name}`}>
      <p>
        The display name is what people read. The project's ID, <span className="font-mono">{name}</span>, stays as it is: it is in every
        command, manifest and address, and never changes.
      </p>
      <label className="mt-4 block">
        <span className="text-[12.5px] text-foreground">Display name</span>
        <Input value={typed} onChange={(e) => setTyped(e.target.value)} autoFocus placeholder={name} className="mt-1.5 font-sans" />
      </label>
      <div className="mt-3 text-[12.5px] text-foreground">
        {!changed ? "No change" : next ? `${was || name} → ${next}` : `${was} → no display name (its ID is shown)`}
      </div>
      {changed && <FormEquivalent yaml={displayNameYaml(base, next)} cli={[`hangar apply -f ${name}.yaml`]} />}
      {stale && <StaleNotice title={`${name} was renamed since this dialog opened.`} reloading={reload.isPending} error={reload.error} onReload={startAgain} />}
      <FormFooter
        problems={[]}
        blocked={!changed || stale}
        error={stale ? null : apply.error}
        failed="Renaming failed"
        pending={apply.isPending}
        pendingLabel="Renaming…"
        label={
          <>
            <Pencil /> Rename
          </>
        }
        onCancel={onClose}
        onSubmit={() => apply.mutate({ project: base, displayName: next }, { onSuccess: onClose })}
      />
    </Dialog>
  );
}

const samplings = [
  { fast: false, title: "Every 10 s", text: "As every other project." },
  { fast: true, title: "Every 2 s", text: "While someone has the Usage page open. Uses more CPU on the hosts." },
];

/**
 * How often the project's usage is sampled, a platform administrator's to
 * change. It applies the project as it opened on with the sampling alone
 * changed; when someone changed it meanwhile, Reload starts again from that.
 */
export function SamplingDialog({ project, onClose }: { project: Project; onClose: () => void }) {
  const [base, setBase] = useState(project);
  const name = base.metadata?.name ?? "";
  const was = isFast(base);
  const [fast, setFast] = useState(was);
  const apply = useApplySampling();
  const reload = useReadProject(name);
  const stale = apply.error instanceof SamplingChangedMeanwhile;
  const changed = fast !== was;
  const startAgain = () =>
    reload.mutate(undefined, {
      onSuccess: (fresh) => {
        setBase(fresh);
        setFast(isFast(fresh));
        apply.reset();
      },
    });
  return (
    <Dialog open onClose={onClose} title={`Usage sampling of ${base.spec?.displayName || name}`}>
      <p>For everyone who watches this project. Only platform administrators can change it.</p>
      <div role="radiogroup" aria-label="Usage sampling" className="mt-4 space-y-2">
        {samplings.map((o) => (
          <Choice key={o.title} selected={fast === o.fast} onClick={() => setFast(o.fast)} className="w-full px-3 py-2.5">
            <span className="text-[13px] font-medium text-foreground">{o.title}</span>
            <span className="pr-5 text-[12px] text-muted">{o.text}</span>
          </Choice>
        ))}
      </div>
      {changed && <FormEquivalent yaml={samplingYaml(base, fast)} cli={[`hangar apply -f ${name}.yaml`]} />}
      {stale && <StaleNotice title={`The usage sampling of ${name} changed since this dialog opened.`} reloading={reload.isPending} error={reload.error} onReload={startAgain} />}
      <FormFooter
        problems={[]}
        blocked={!changed || stale}
        error={stale ? null : apply.error}
        failed="Changing the sampling failed"
        pending={apply.isPending}
        pendingLabel="Applying…"
        label="Apply"
        onCancel={onClose}
        onSubmit={() => apply.mutate({ project: base, fast }, { onSuccess: onClose })}
      />
    </Dialog>
  );
}

/** The kinds the project counts, by its page's label, as the dialog names one and more of them. */
const counted: [label: string, one: string, many: string][] = [
  ["Containers", "container", "containers"],
  ["Virtual machines", "virtual machine", "virtual machines"],
  ["Disks", "disk", "disks"],
  ["File shares", "file share", "file shares"],
  ["Networks", "network", "networks"],
  ["Security groups", "security group", "security groups"],
  ["Addresses", "address", "addresses"],
  ["Public endpoints", "public endpoint", "public endpoints"],
  ["Port forwards", "port forward", "port forwards"],
  ["Secrets", "secret", "secrets"],
  ["Service tokens", "service token", "service tokens"],
  ["Custom images", "custom image", "custom images"],
  ["Endpoint services", "endpoint service", "endpoint services"],
];

/**
 * "2 containers, 1 disk and every role held in it": the kinds it holds any
 * of, then anything not counted, as a count unknown may hold more, then the
 * roles, which every project has.
 */
export function holdingsText(counts: Record<string, number | undefined>): string {
  const parts = counted.filter(([l]) => (counts[l] ?? 0) > 0).map(([l, one, many]) => `${counts[l]} ${counts[l] === 1 ? one : many}`);
  if (counted.some(([l]) => counts[l] === undefined)) parts.push(parts.length ? "anything else in it" : "anything in it");
  parts.push("every role held in it");
  if (parts.length === 1) return parts[0];
  return `${parts.slice(0, -1).join(", ")} and ${parts.at(-1)}`;
}

/**
 * Delete: the project and all it holds, which go with it: the dialog
 * counts them, and warns of the machines running, which are stopped. The
 * API deletes it as it is, so nothing but not knowing yet which machines run
 * holds the delete back. Once taken, the console goes to the tenant's
 * Overview, where it shows until it is gone.
 */
function DeleteProjectDialog({ project, onClose }: { project: Project; onClose: () => void }) {
  const name = project.metadata?.name ?? "";
  const tenant = project.spec?.tenant ?? "";
  const navigate = useNavigate();
  const del = useDeleteProject(name);
  const endpointServices = useQuery(EndpointServiceService.method.listEndpointServices, { project: name, pageSize: 1000 });
  const counts = {
    ...useProjectCounts(name),
    "Custom images": countOf(useCustomImages(name)),
    "Endpoint services": endpointServices.isSuccess ? endpointServices.data.items.length : undefined,
  };
  const machines = useMachines(name);
  const running = machines.items.filter(isLive).length;
  const warning = machines.error
    ? "Which of its machines are running could not be read: any that are, are stopped."
    : running > 0 && `${running === 1 ? "1 machine is" : `${running} machines are`} running or starting, and will be stopped.`;
  return (
    <ConfirmDeleteDialog
      open
      onClose={onClose}
      title={`Delete project ${project.spec?.displayName || name}`}
      name={name}
      consequence={
        <>
          Deleted with it: {holdingsText(counts)}.
          Its disks' data cannot be recovered, and its ID <span className="font-mono">{name}</span> can never be used again.
        </>
      }
      warning={warning}
      blocked={machines.loading && "Reading which of its machines are running…"}
      cli={deleteProjectCommand(name)}
      del={del}
      after={() => void navigate({ to: "/tenants/$tenant", params: { tenant } })}
    />
  );
}

const countOf = (l: { loading: boolean; error: unknown; items: unknown[] }) => (l.loading || l.error ? undefined : l.items.length);
