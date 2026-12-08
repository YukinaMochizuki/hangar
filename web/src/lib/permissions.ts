// What the caller may do at a scope, from AccountService.TestPermissions
// (docs/decisions/tenancy-and-iam.md). The console asks it only to decide
// which controls to show: the API still decides every call, and a control
// shown to someone it then refuses shows the refusal, as any error.

import { useQuery, useTransport, createQueryOptions } from "@connectrpc/connect-query";
import { skipToken, useQueries } from "@tanstack/react-query";
import { AccountService } from "@hangar/api/hangar/iam/v1alpha1/account_pb";
import { create } from "@bufbuild/protobuf";
import { EmptySchema } from "@bufbuild/protobuf/wkt";
import { BindingScopeSchema } from "@hangar/api/hangar/iam/v1alpha1/role_binding_pb";
import { toBindingScope, type Scope } from "@/lib/members";
import { monitoringPermission } from "@/lib/monitoring";

/**
 * Which of the permissions the caller holds at the scope, asked in one call.
 * Until the answer has come, or when it failed, nothing is held: a control
 * appears once it is known to work. `known` says whether the answer came, so
 * a page states a refusal only when there was one. `settled` says the answer
 * came or failed.
 */
export function useCan(scope: Scope | undefined, permissions: string[]) {
  const q = useQuery(
    AccountService.method.testPermissions,
    scope?.name ? { scope: toBindingScope(scope), permissions } : skipToken,
    { staleTime: 30_000, retry: false },
  );
  const held = new Set(q.data?.permissions ?? []);
  return { can: (p: string) => held.has(p), known: q.isSuccess, settled: q.isSuccess || q.isError, error: q.error };
}

/** What creating a container or a virtual machine needs at the project. */
export const machinePerms = { container: "compute.containers.apply", vm: "compute.virtualmachines.apply" } as const;

/** Which kinds of machine the caller may create in the project; neither while the answer is unknown or failed. */
export function useMayCreateMachines(project: string): { container: boolean; vm: boolean } {
  const { can } = useCan({ level: "project", name: project }, [machinePerms.container, machinePerms.vm]);
  return { container: can(machinePerms.container), vm: can(machinePerms.vm) };
}

/**
 * Whether the caller may change a machine of the kind in the project (edit
 * and resize), which is the kind's apply permission; `refused` only once the
 * answer came without it.
 */
export function useMayApplyMachine(project: string, kind: "Container" | "VirtualMachine") {
  const perm = kind === "Container" ? machinePerms.container : machinePerms.vm;
  const q = useCan({ level: "project", name: project }, [machinePerms.container, machinePerms.vm]);
  return { may: q.can(perm), refused: q.known && !q.can(perm) };
}

/** What capturing a VM's root disk as a custom image needs at the project. */
export const capturePerm = "storage.customimages.apply";

/** What deleting a container or a virtual machine needs at the project. */
export const machineDeletePerms = { container: "compute.containers.delete", vm: "compute.virtualmachines.delete" } as const;

/**
 * What a machine list's and page's controls need at the project, asked as
 * one question for both kinds: each kind's apply (new, edit, resize, start,
 * stop, labels) and its delete.
 */
export function useMachineCan(project: string) {
  return useCan({ level: "project", name: project }, [
    machinePerms.container,
    machinePerms.vm,
    machineDeletePerms.container,
    machineDeletePerms.vm,
    capturePerm,
  ]);
}

/** The key a machine kind's permissions go by in machinePerms and machineDeletePerms. */
export const machinePermKey = (kind: "Container" | "VirtualMachine") => (kind === "Container" ? "container" : "vm");

const platformScope = create(BindingScopeSchema, { target: { case: "platform", value: create(EmptySchema) } });

/**
 * Whether the caller may read the platform's monitoring
 * (`platform.monitoring.read`, which platform.root and platform.sponsor hold), asked of
 * TestPermissions at the platform and held, as useCan holds a permission,
 * only once the answer came and named it.
 */
export function useMayReadMonitoring() {
  const q = useQuery(AccountService.method.testPermissions, { scope: platformScope, permissions: [monitoringPermission] }, { staleTime: 30_000, retry: false });
  return { may: q.data?.permissions.includes(monitoringPermission) ?? false, known: q.isSuccess, settled: q.isSuccess || q.isError, error: q.error };
}

/**
 * Which of the permissions the caller holds at the platform, as useCan
 * answers for a scope; nothing is asked while not enabled.
 */
export function usePlatformCan(permissions: string[], enabled = true) {
  const q = useQuery(AccountService.method.testPermissions, enabled ? { scope: platformScope, permissions } : skipToken, { staleTime: 30_000, retry: false });
  const held = new Set(q.data?.permissions ?? []);
  return { can: (p: string) => held.has(p), known: q.isSuccess, settled: q.isSuccess || q.isError, error: q.error };
}

/**
 * Of the tenants named, those where the caller holds the permission, asked
 * once per tenant. `known` is true only once every answer came, and `error`
 * is the first that failed, so a page states a refusal only when there was one.
 */
export function useTenantsWhere(tenants: string[], permission: string) {
  const transport = useTransport();
  const answers = useQueries({
    queries: tenants.map((t) => ({
      ...createQueryOptions(AccountService.method.testPermissions, { scope: toBindingScope({ level: "tenant", name: t }), permissions: [permission] }, { transport }),
      staleTime: 30_000,
      retry: false,
    })),
  });
  return {
    tenants: tenants.filter((_, i) => answers[i]?.data?.permissions.includes(permission)),
    known: answers.every((a) => a.isSuccess),
    error: answers.find((a) => a.isError)?.error ?? null,
  };
}
