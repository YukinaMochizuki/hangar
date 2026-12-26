// A project's own actions beside Edit limits: Rename, which changes its
// display name (its name is its global ID and never changes), how often its
// usage is sampled, and Delete, which takes everything in it along
// (docs/decisions/console-design.md).

import { clone, toJson, type JsonValue } from "@bufbuild/protobuf";
import { createClient, type Transport } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { ProjectSchema, ProjectService, type Project, type ProjectSpec } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { toYaml } from "@/lib/manifest";
import { isStale } from "@/lib/network-actions";

/**
 * What the actions need, asked at the project: a project's owner holds
 * both there, and its tenant's owner through the tenant.
 */
export const projectPerms = { apply: "tenancy.projects.apply", delete: "tenancy.projects.delete" } as const;

/** What changing how often a project's usage is sampled takes at the platform, beside the apply at the project. */
export const samplingPermission = "tenancy.tenants.apply";

/** applyDisplayName's refusal when someone renamed the project after the dialog read it. */
export class RenamedMeanwhile extends Error {
  constructor(name: string, cause: unknown) {
    super(`${name} was renamed since this dialog opened.`, { cause });
  }
}

/** applySampling's refusal when someone changed the sampling after the dialog read it. */
export class SamplingChangedMeanwhile extends Error {
  constructor(name: string, cause: unknown) {
    super(`The usage sampling of ${name} changed since this dialog opened.`, { cause });
  }
}

/** How many times applyField reads the project anew before it gives up. */
const tries = 5;

/**
 * Applies the project as the dialog opened on it, with one field of its
 * spec alone replaced, by `set`, at the resource version it was read at. Its
 * limits go back as they were, which needs no grant at the tenant. The usage
 * controller moves that version whenever what its tenant holds changes: when
 * the field, by `get`, is the same in the project read anew, the change is
 * made on it instead. When the field changed, it throws `Meanwhile`, for the
 * dialog to state; any other refusal, an Aborted after the last try too,
 * stands as the API gave it.
 */
async function applyField<T>(
  t: Transport,
  opened: Project,
  get: (p: Project) => T,
  set: (s: ProjectSpec) => void,
  Meanwhile: new (name: string, cause: unknown) => Error,
): Promise<void> {
  const c = createClient(ProjectService, t);
  const name = opened.metadata?.name ?? "";
  const was = get(opened);
  let cur = opened;
  for (let i = 0; ; i++) {
    // Without a version Apply is create-or-update, which would write over whatever is there.
    if (!cur.metadata?.resourceVersion) throw new Error(`${name} carries no resource version to apply at.`);
    const obj = clone(ProjectSchema, cur);
    if (obj.spec) set(obj.spec);
    try {
      await c.applyProject({ project: obj });
      return;
    } catch (err) {
      if (!isStale(err) || i + 1 >= tries) throw err;
      const fresh = (await c.getProject({ name })).project;
      if (!fresh) throw err;
      if (get(fresh) !== was) throw new Meanwhile(name, err);
      cur = fresh;
    }
  }
}

/** Changes the project's display name alone; throws RenamedMeanwhile when it changed since. */
export const applyDisplayName = (t: Transport, opened: Project, displayName: string) =>
  applyField(t, opened, (p) => p.spec?.displayName ?? "", (s) => (s.displayName = displayName), RenamedMeanwhile);

/** Whether the project's usage is sampled every 2 s while someone watches it, rather than every 10 s. */
export const isFast = (p: Project) => p.spec?.fastUsageSampling ?? false;

/** Changes how often the project's usage is sampled alone; throws SamplingChangedMeanwhile when it changed since. */
export const applySampling = (t: Transport, opened: Project, fast: boolean) => applyField(t, opened, isFast, (s) => (s.fastUsageSampling = fast), SamplingChangedMeanwhile);

/** applySampling as a mutation, every query asked again once it settles. */
export function useApplySampling() {
  const transport = useTransport();
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ project, fast }: { project: Project; fast: boolean }) => applySampling(transport, project, fast),
    onSettled: () => queryClient.invalidateQueries(),
  });
}

/** applyDisplayName as a mutation, every query asked again once it settles. */
export function useApplyDisplayName() {
  const transport = useTransport();
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ project, displayName }: { project: Project; displayName: string }) => applyDisplayName(transport, project, displayName),
    onSettled: () => queryClient.invalidateQueries(),
  });
}

/** Deletes the project, every query asked again once it settles. */
export function useDeleteProject(name: string) {
  const transport = useTransport();
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async (_: undefined) => {
      await createClient(ProjectService, transport).deleteProject({ name });
    },
    onSettled: () => queryClient.invalidateQueries(),
  });
}

type Json = { [k: string]: JsonValue };

/** The project as `hangar apply -f` takes it, its spec as `change` leaves it. */
function projectYaml(p: Project, change: (spec: Json) => void): string {
  const json = toJson(ProjectSchema, p) as Json;
  const spec = { ...((json.spec ?? {}) as Json) };
  change(spec);
  return toYaml({ apiVersion: "tenancy.hangarlab.cloud/v1alpha1", kind: "Project", metadata: { name: p.metadata?.name ?? "" }, spec });
}

/** The project's manifest with the display name the dialog holds. */
export const displayNameYaml = (p: Project, displayName: string) =>
  projectYaml(p, (spec) => {
    if (displayName) spec.displayName = displayName;
    else delete spec.displayName;
  });

/** The project's manifest with the sampling the dialog holds. */
export const samplingYaml = (p: Project, fast: boolean) => projectYaml(p, (spec) => (spec.fastUsageSampling = fast));

/** The command that deletes the project. */
export const deleteProjectCommand = (name: string) => `hangar delete project ${name}`;
