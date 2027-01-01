// Host PCI devices, such as a graphics card, as the console shows them
// (docs/decisions/pci-passthrough.md): what the nodes offer, and the VM that
// has each.

import { useQuery } from "@connectrpc/connect-query";
import { skipToken } from "@tanstack/react-query";
import { VirtualMachineService, type VirtualMachine } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { refetchInterval } from "@/lib/machines";
import { nodePerms, useNodes, type NodeView } from "@/lib/nodes";
import { usePlatformCan } from "@/lib/permissions";

/** The most a VM has, as the API takes them. */
export const maxDevices = 4;

/**
 * What giving a VM a device needs at the platform, and what reading every
 * project's VMs, to say which has one, does.
 */
export const devicePerms = { give: "platform.devices.give", holders: "compute.virtualmachines.list" } as const;

/** Names a device, as a VM's spec does. */
export type DeviceRef = { node: string; name: string };

/** A device a node offers. */
export type OfferedDevice = DeviceRef & {
  model: string;
  addresses: string[];
  usable: boolean;
  /** Why it is not usable. */
  message: string;
  /** The VM that has it; null for none, and undefined when the caller may not know. */
  holder?: { project: string; name: string } | null;
};

export const deviceKey = (d: DeviceRef) => `${d.node}/${d.name}`;

/**
 * A model as people know it, and its chip: pci.ids names a graphics card
 * "NVIDIA Corporation GB206 [GeForce RTX 5060 Ti]", the product in brackets.
 */
export function deviceTitle(model: string): { name: string; chip: string } {
  const m = model.match(/^(.*?)\s*\[([^\]]+)\]\s*$/);
  return m ? { name: m[2]!, chip: m[1]!.replace(/ Corporation\b/, "") } : { name: model || "Unknown device", chip: "" };
}

/** Whether a VM has a graphics card, by the name its host's administrator gave the device, such as gpu0: a VM's readers may not read its node. */
export const hasGPU = (devices: DeviceRef[]) => devices.some((d) => /^gpu/.test(d.name));

/** What the nodes offer, each with the VM of vms that has it; unless vms are all there are, which VM has the rest is not known. */
export function offeredDevices(nodes: NodeView[], vms: VirtualMachine[], all: boolean): OfferedDevice[] {
  const holders = new Map<string, { project: string; name: string }>();
  for (const v of vms) {
    for (const d of v.spec?.devices ?? []) holders.set(deviceKey(d), { project: v.metadata?.project ?? "", name: v.metadata?.name ?? "" });
  }
  return nodes.flatMap((n) =>
    n.devices.map((d) => {
      const ref = { node: n.name, name: d.name };
      return { ...ref, model: d.model, addresses: [...d.addresses], usable: d.usable, message: d.message, holder: holders.get(deviceKey(ref)) ?? (all ? null : undefined) };
    }),
  );
}

/**
 * Every device the nodes offer, asked for only where enabled and the caller
 * may read the nodes, and the VM that has each where it may read every
 * project's. `mayGive` says whether it may give one to a VM.
 */
export function useOfferedDevices(enabled = true) {
  const p = usePlatformCan([nodePerms.list, devicePerms.give, devicePerms.holders], enabled);
  const nodes = useNodes(enabled && p.can(nodePerms.list));
  const mayHolders = enabled && p.can(nodePerms.list) && p.can(devicePerms.holders);
  // An empty project lists every project's.
  const vms = useQuery(VirtualMachineService.method.listVirtualMachines, mayHolders ? { project: "", pageSize: 1000 } : skipToken, { refetchInterval });
  return {
    items: offeredDevices(nodes.items, vms.data?.items ?? [], !!vms.data && !vms.data.nextPageToken),
    /** Whether what it may do, or what the nodes offer, is still being asked. */
    loading: enabled && (!p.settled || nodes.loading),
    mayGive: p.can(devicePerms.give),
    error: nodes.error,
    refetch: nodes.refetch,
  };
}
