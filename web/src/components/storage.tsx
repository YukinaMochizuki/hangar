// Pieces the Disks and Images pages share: their states, a disk as YAML,
// and the disk dialogs (grow, edit growth, delete), each the API's own call with
// its error shown where it was asked for.

import { clone, create, toJson, type JsonValue } from "@bufbuild/protobuf";
import { VirtualMachineSchema, type VirtualMachine } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { DiskAttachmentRole, DiskGrowSchema, DiskPhase, DiskSchema, type Disk } from "@hangar/api/hangar/storage/v1alpha1/disk_pb";
import type { Image } from "@hangar/api/hangar/storage/v1alpha1/image_pb";
import { HardDrive, TrendingUp } from "lucide-react";
import { useState } from "react";
import { ConfirmDeleteDialog } from "@/components/delete-dialog";
import { DiskGrowFields, diskGrowOf, diskGrowSpec, type DiskGrow } from "@/components/disk-grow";
import { Dialog } from "@/components/dialog";
import { FormEquivalent, FormField, Input } from "@/components/form";
import { CustomImageLink, ImageLink, MachineLink } from "@/components/links";
import { Notice } from "@/components/notice";
import { Button, StateText, type Tone } from "@/components/ui";
import { errorMessage } from "@/lib/api";
import { toYaml } from "@/lib/manifest";
import { labelledYaml } from "@/lib/object-kinds";
import { formatNumber, quantityGiB, wholeGiB } from "@/lib/quantity";
import {
  diskCustomImage,
  diskFault,
  diskImage,
  growFloorGiB,
  imageFloorGiB,
  type ImageState,
  madeAs,
  rootDiskOwner,
  sameGrow,
  usedAs,
  useDeleteDisk,
  useGrowDisk,
  useMachineOwners,
  useSetDiskGrow,
  useSizedBy,
} from "@/lib/storage";

const diskPhases: Record<number, { label: string; tone: Tone; pulse?: boolean }> = {
  [DiskPhase.PENDING]: { label: "Pending", tone: "pending", pulse: true },
  [DiskPhase.AVAILABLE]: { label: "Available", tone: "off" },
  [DiskPhase.IN_USE]: { label: "In use", tone: "ok" },
};

/** diskPhaseLabel names a disk's phase, or Deleting. */
export function diskPhaseLabel(d: Disk): string {
  if (d.metadata?.deleteTime) return "Deleting";
  return diskPhases[d.status?.phase ?? 0]?.label ?? "Unknown";
}

/** DiskState shows a disk's phase, and the reason of its Ready condition when False. */
export function DiskState({ d, reason = true }: { d: Disk; reason?: boolean }) {
  const fault = diskFault(d);
  const p = fault ? { tone: "fail" as Tone } : (diskPhases[d.status?.phase ?? 0] ?? { tone: "off" as Tone });
  return <StateText tone={p.tone} pulse={"pulse" in p && p.pulse} label={diskPhaseLabel(d)} reason={reason && fault?.reason} fault />;
}

/** ImageStateCell shows an image's state, and the reason when it is at fault. */
export function ImageStateCell({ s }: { s: ImageState }) {
  return <StateText tone={s.tone} label={s.label} reason={s.reason} fault />;
}

const roleWords = { boot: "Boot disk", data: "Data disk", volume: "Volume" } as const;

/** usedAsText is UsedAs as plain text, for a line too narrow for its link, such as a phone's list row. */
export function usedAsText(d: Disk): string | undefined {
  const u = usedAs(d);
  return u && `${roleWords[u.role]} of ${u.name}`;
}

/**
 * UsedAs says what a disk is used as now, from its status.attachment: a VM's
 * boot or data disk, or a container's volume and where it is mounted, linked
 * to the Container's or VM's page.
 */
export function UsedAs({ d }: { d: Disk }) {
  const u = usedAs(d);
  if (!u) return <span className="text-subtle">Not attached</span>;
  return (
    <span>
      {roleWords[u.role]}
      {u.role === "volume" && u.path && (
        <>
          {" "}
          at <span className="font-mono text-[12.5px]">{u.path}</span>
        </>
      )}{" "}
      of{" "}
      <MachineLink kind={u.kind} name={u.name} />
      {(u.role !== "volume" ? u.device : u.readOnly) && (
        <span className="text-[11.5px] text-subtle"> · {u.role !== "volume" ? u.device : "read-only"}</span>
      )}
    </span>
  );
}

/** MadeAs says what a disk was made as, from the label the New disk page writes; the user's own, it restricts nothing. */
export function MadeAs({ d }: { d: Disk }) {
  const m = madeAs(d);
  return m ? <>{m === "boot" ? "Boot disk" : "Data disk"}</> : <span className="text-subtle">Not recorded</span>;
}

// The name a disk's machine goes by: its Container's or VM's, else its own.
function useMachineName(project: string, machine: string): string {
  return useMachineOwners(project)(machine)?.name ?? machine;
}

/** DiskSource is a disk's source: blank, or a copy of an image (the platform's or a custom one), linked. */
export function DiskSource({ d, link = true }: { d: Disk; link?: boolean }) {
  const img = diskImage(d);
  const custom = diskCustomImage(d);
  if (custom) {
    return (
      <span>
        <span className="text-muted">Custom image </span>
        {link ? (
          <CustomImageLink name={custom} />
        ) : (
          <span className="font-mono">{custom}</span>
        )}
      </span>
    );
  }
  if (!img) return <span className="text-muted">Blank</span>;
  return (
    <span>
      <span className="text-muted">Image </span>
      {link ? (
        <ImageLink name={img} />
      ) : (
        <span className="font-mono">{img}</span>
      )}
    </span>
  );
}

/** diskYaml is a disk as `hangar apply -f` takes it. */
export function diskYaml(d: Disk): string {
  const json = toJson(DiskSchema, d) as { [k: string]: JsonValue };
  const meta = (json.metadata ?? {}) as { [k: string]: JsonValue };
  const metadata: { [k: string]: JsonValue } = { name: meta.name ?? "" };
  const labels = Object.entries((meta.labels ?? {}) as { [k: string]: JsonValue }).filter(([k]) => !/\.hangarlab\.cloud\//.test(k));
  if (labels.length) metadata.labels = Object.fromEntries(labels);
  // A blank disk's empty source is left out, as a person writes it.
  const spec = Object.fromEntries(
    Object.entries((json.spec ?? {}) as { [k: string]: JsonValue }).filter(([, v]) => !(v && typeof v === "object" && Object.keys(v).length === 0)),
  );
  return toYaml({ apiVersion: "storage.hangarlab.cloud/v1alpha1", kind: "Disk", metadata, spec });
}

/**
 * growFacts says what growing a disk does: a container's volume grows while
 * the container runs (docs/decisions/disk-autogrow.md); any other machine the
 * disk is attached to restarts.
 */
export function growFacts(machine: string | undefined, volume: boolean): string | undefined {
  if (!machine) return undefined;
  return volume ? `It grows while ${machine} runs; nothing restarts.` : `Growing it restarts ${machine}.`;
}

/** sizeFacts states a disk's spec.size and what its node holds. */
export function sizeFacts(d: Disk): string {
  const spec = quantityGiB(d.spec?.size);
  const held = quantityGiB(d.status?.size);
  if (!Number.isFinite(held)) return `It is not placed yet; spec.size is ${formatNumber(spec)} GiB.`;
  if (held !== spec) return `spec.size is ${formatNumber(spec)} GiB; its node holds ${formatNumber(held)} GiB.`;
  return `Its node holds ${formatNumber(held)} GiB.`;
}

/** rootSizeYaml is VM vm as `hangar apply -f` takes it, its root disk asked at sizeGi. */
function rootSizeYaml(vm: VirtualMachine, sizeGi: number): string {
  const o = clone(VirtualMachineSchema, vm);
  if (o.spec?.rootDisk?.source?.case === "fromImage") o.spec.rootDisk.source.value.size = `${sizeGi}Gi`;
  return labelledYaml("vm", o);
}

/**
 * GrowDiskDialog sets a disk's size: larger to grow it, or back down to what
 * its node holds to withdraw a growth not yet granted. A VM's own root disk
 * is sized through the VM, which the API holds the disk to. Applied at the
 * version read; a stale read applies nothing (lib/storage.ts).
 */
export function GrowDiskDialog({ d, image, open, onClose }: { d: Disk; image?: Image; open: boolean; onClose: () => void }) {
  const name = d.metadata?.name ?? "";
  const project = d.metadata?.project ?? "";
  const spec = quantityGiB(d.spec?.size);
  const held = quantityGiB(d.status?.size);
  const floor = growFloorGiB(d, image);
  const [size, setSize] = useState(spec * 2);
  const sizedBy = useSizedBy(project)(d);
  const vm = sizedBy?.metadata?.name;
  const grow = useGrowDisk(project, name, vm);
  const machine = useMachineName(project, d.status?.machine ?? "");
  const imageFloor = diskImage(d) ? imageFloorGiB(image) : 1;
  // A disk that grows by itself grows by hand no further than its grow.max.
  const growMax = d.spec?.grow ? quantityGiB(d.spec.grow.max) : NaN;
  const problem = !Number.isInteger(size)
    ? "The size is not a whole number of GiB."
    : size > growMax
      ? `${name} grows by itself up to ${formatNumber(growMax)} GiB; raise that with Edit growth to go past it.`
      : size === spec
      ? `${name} is already set to ${formatNumber(spec)} GiB.`
      : size >= floor
        ? undefined
        : Number.isFinite(held) && held >= imageFloor
          ? `Its node holds ${formatNumber(held)} GiB; a disk never shrinks below that.`
          : imageFloor > 1
            ? `${diskImage(d)} needs ${imageFloor} GiB; ${size} GiB is less.`
            : "The size is below 1 GiB.";
  const close = () => {
    grow.reset();
    onClose();
  };
  return (
    <Dialog open={open} onClose={close} title={`Grow disk ${name}`}>
      {vm && (
        <p className="mb-1">
          Its size is set by virtual machine <MachineLink kind="VirtualMachine" name={vm} />: this changes the VM's
          spec.root_disk.from_image.size, and the disk follows.
        </p>
      )}
      {d.status?.machine && <p className="mb-1">{growFacts(machine, d.status.attachment?.as === DiskAttachmentRole.VOLUME)}</p>}
      <p>{sizeFacts(d)}</p>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (!problem) grow.mutate({ sizeGi: size, shownGi: spec }, { onSuccess: close });
        }}
      >
        <div className="mt-4 text-foreground">
          <FormField label="Size, GiB" hint={`At least ${floor} GiB.`}>
            <Input type="number" min={floor} value={size} onChange={(e) => setSize(Number(e.target.value))} className="w-32" />
          </FormField>
        </div>
        <FormEquivalent yaml={sizedBy ? rootSizeYaml(sizedBy, size) : diskYaml({ ...d, spec: { ...d.spec!, size: `${size}Gi` } })} />
        {problem && <Notice tone="warning" title={problem} className="mt-3" />}
        {grow.error && (
          <Notice tone="error" title="Changing the size failed" className="mt-3">
            {errorMessage(grow.error)}
          </Notice>
        )}
        <div className="mt-5 flex justify-end gap-2">
          <Button type="button" onClick={close}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" disabled={!!problem || grow.isPending}>
            <HardDrive /> {grow.isPending ? "Applying…" : size > spec ? `Grow to ${formatNumber(size)} GiB` : `Set to ${formatNumber(size)} GiB`}
          </Button>
        </div>
      </form>
    </Dialog>
  );
}

/**
 * growthFacts says whether a disk grows by itself where it is attached now:
 * only while a running container mounts it read-write
 * (docs/decisions/disk-autogrow.md).
 */
export function growthFacts(d: Disk): string {
  const u = usedAs(d);
  if (!u) return "It is attached to nothing; it grows by itself only while a running container mounts it read-write.";
  if (u.kind !== "Container") return `It is attached to VM ${u.name}; it grows by itself only while a running container mounts it read-write.`;
  if (u.readOnly) return `${u.name} mounts it read-only; it grows by itself only while a running container mounts it read-write.`;
  return `It grows while ${u.name} runs; nothing restarts.`;
}

/**
 * EditDiskGrowthDialog sets, changes or turns off a disk's spec.grow, with
 * the fields the New disk page has. The max is held to the size the disk
 * has, which the API holds it to as well. Applied at the version read; a
 * growth changed since the dialog opened applies nothing (lib/storage.ts).
 */
export function EditDiskGrowthDialog({ d, open, onClose }: { d: Disk; open: boolean; onClose: () => void }) {
  const name = d.metadata?.name ?? "";
  const project = d.metadata?.project ?? "";
  const shown = d.spec?.grow;
  const held = quantityGiB(d.status?.size);
  // The smallest max the API takes: spec.size, and what the node holds.
  const diskGi = Math.ceil(Math.max(quantityGiB(d.spec?.size), Number.isFinite(held) ? held : 0));
  const [g, setG] = useState<DiskGrow>(() => diskGrowOf(shown, wholeGiB));
  const set = useSetDiskGrow(project, name);
  const { spec, problems } = diskGrowSpec(g, diskGi);
  const unchanged = sameGrow(spec, shown);
  const keeps = Number.isFinite(held) ? held : quantityGiB(d.spec?.size);
  const close = () => {
    set.reset();
    onClose();
  };
  return (
    <Dialog open={open} onClose={close} title={`Edit growth of disk ${name}`}>
      <p className="mb-1">{growthFacts(d)}</p>
      <p>{sizeFacts(d)}</p>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (problems.length === 0 && !unchanged) set.mutate({ grow: spec, shown }, { onSuccess: close });
        }}
      >
        <div className="mt-3 text-foreground">
          <DiskGrowFields
            value={g}
            onChange={setG}
            diskGi={diskGi}
            apiPath="spec.grow"
            indent={false}
            note="Grows while a running container mounts it as a volume, no restart."
          />
        </div>
        {shown && !g.on && (
          <p className="mt-3">Turned off, it stays at the {formatNumber(keeps)} GiB it has; a disk never shrinks.</p>
        )}
        <FormEquivalent yaml={diskYaml({ ...d, spec: { ...d.spec!, grow: spec && create(DiskGrowSchema, spec) } })} />
        {set.error && (
          <Notice tone="error" title="Changing the growth failed" className="mt-3">
            {errorMessage(set.error)}
          </Notice>
        )}
        <div className="mt-5 flex justify-end gap-2">
          <Button type="button" onClick={close}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" disabled={problems.length > 0 || unchanged || set.isPending}>
            <TrendingUp /> {set.isPending ? "Applying…" : shown && !g.on ? "Turn off growth" : "Save growth"}
          </Button>
        </div>
      </form>
    </Dialog>
  );
}

/**
 * diskDeleteFacts says what deleting a disk takes with it, and what the API
 * refuses: deleting a disk a live machine has. A disk whose machine is
 * being deleted goes once that machine is gone.
 */
export function diskDeleteFacts(d: Disk, machine: { name: string; deleting: boolean } | undefined): string {
  const name = d.metadata?.name ?? "";
  if (machine && !machine.deleting) return `${name} is attached to ${machine.name}, which is not being deleted.`;
  const owner = rootDiskOwner(d);
  const root = owner ? ` It is the root disk made for ${owner}.` : "";
  if (machine) return `Its data is deleted with it, once ${machine.name}, which is being deleted, is gone.${root}`;
  if (owner) return `Its data is deleted with it.${root}`;
  return "Its data is deleted with it.";
}

/** DeleteDiskDialog asks for the name typed to confirm, then sends DeleteDisk and shows its error. */
export function DeleteDiskDialog({ d, open, onClose, after }: { d: Disk; open: boolean; onClose: () => void; after?: () => void }) {
  const name = d.metadata?.name ?? "";
  const project = d.metadata?.project ?? "";
  const del = useDeleteDisk(project, name);
  const owner = useMachineOwners(project)(d.status?.machine ?? "");
  const machine = d.status?.machine ? { name: owner?.name ?? d.status.machine, deleting: owner?.deleting ?? false } : undefined;
  return (
    <ConfirmDeleteDialog
      open={open}
      onClose={onClose}
      title={`Delete disk ${name}`}
      name={name}
      consequence={diskDeleteFacts(d, machine)}
      cli={`hangar delete disk ${name} -p ${project}`}
      del={del}
      after={after}
    />
  );
}
