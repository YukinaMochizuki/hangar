// A project's own actions beside Edit limits: Rename, which changes its
// display name (its name is its global ID and never changes), and Delete,
// which takes everything in it along (docs/decisions/console-design.md).

import { clone, toJson, type JsonValue } from "@bufbuild/protobuf";
import { createClient, type Transport } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { ProjectSchema, ProjectService, type Project } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { toYaml } from "@/lib/manifest";
import { isStale } from "@/lib/network-actions";

/**
 * What the actions need, asked at the project: a project's owner holds
 * both there, and its tenant's owner through the tenant.
 */
export const projectPerms = { apply: "tenancy.projects.apply", delete: "tenancy.projects.delete" } as const;

/** applyDisplayName's refusal when someone renamed the project after the dialog read it. */
export class RenamedMeanwhile extends Error {
  constructor(name: string, cause: unknown) {
    super(`${name} was renamed since this dialog opened.`, { cause });
  }
}

/** How many times applyDisplayName reads the project anew before it gives up. */
const tries = 5;

/**
 * Applies the project as the dialog opened on it, with its display name
 * alone replaced, at the resource version it was read at. Its limits go back
 * as they were, which needs no grant at the tenant. The usage controller
 * moves that version whenever what its tenant holds changes: when the
 * project read anew has the same display name, the change is made on it
 * instead. When the name changed, it throws RenamedMeanwhile, for the
 * dialog to state; any other refusal, an Aborted after the last try too,
 * stands as the API gave it.
 */
export async function applyDisplayName(t: Transport, opened: Project, displayName: string): Promise<void> {
  const c = createClient(ProjectService, t);
  const name = opened.metadata?.name ?? "";
  const was = opened.spec?.displayName ?? "";
  let cur = opened;
  for (let i = 0; ; i++) {
    // Without a version Apply is create-or-update, which would write over whatever is there.
    if (!cur.metadata?.resourceVersion) throw new Error(`${name} carries no resource version to apply at.`);
    const obj = clone(ProjectSchema, cur);
    if (obj.spec) obj.spec.displayName = displayName;
    try {
      await c.applyProject({ project: obj });
      return;
    } catch (err) {
      if (!isStale(err) || i + 1 >= tries) throw err;
      const fresh = (await c.getProject({ name })).project;
      if (!fresh) throw err;
      if ((fresh.spec?.displayName ?? "") !== was) throw new RenamedMeanwhile(name, err);
      cur = fresh;
    }
  }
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

/** The project as `hangar apply -f` takes it, with the display name the dialog holds. */
export function displayNameYaml(p: Project, displayName: string): string {
  const json = toJson(ProjectSchema, p) as Json;
  const spec = { ...((json.spec ?? {}) as Json) };
  if (displayName) spec.displayName = displayName;
  else delete spec.displayName;
  return toYaml({ apiVersion: "tenancy.hangarlab.cloud/v1alpha1", kind: "Project", metadata: { name: p.metadata?.name ?? "" }, spec });
}

/** The command that deletes the project. */
export const deleteProjectCommand = (name: string) => `hangar delete project ${name}`;
