// Host PCI devices, such as a graphics card, given whole to one VM
// (docs/decisions/pci-passthrough.md): what a node offers, on its page, and
// the cards a platform administrator picks a VM's from.

import { Cpu, Lock } from "lucide-react";
import { useId } from "react";
import { Choice } from "@/components/form-page";
import { Notice } from "@/components/notice";
import { Badge, Card, CardHeader, Field, StateText } from "@/components/ui";
import { deviceKey, deviceTitle, hasGPU, maxDevices, useOfferedDevices, type DeviceRef, type OfferedDevice } from "@/lib/pci-devices";

/** Who has a device, as the lists show it: the VM, and its project. */
function Holder({ d }: { d: OfferedDevice }) {
  if (!d.holder) return null;
  return (
    <>
      <span className="font-mono">{d.holder.name}</span> in <span className="font-mono">{d.holder.project}</span>
    </>
  );
}

function DeviceState({ d }: { d: OfferedDevice }) {
  if (!d.usable) return <StateText tone="fail" label="Not usable" className="flex" />;
  if (d.holder) return <StateText tone="off" label="In use" className="flex" />;
  // Which VM has it, if any, is not known to everyone who reads a node.
  return <StateText tone="ok" label={d.holder === null ? "Available" : "Usable"} className="flex" />;
}

/** The devices a node offers, each with what it is, whether a VM can have it, and the VM that does. */
export function NodeDevicesCard({ devices }: { devices: OfferedDevice[] }) {
  if (devices.length === 0) return null;
  return (
    <Card>
      <CardHeader title="PCI devices" />
      <ul className="divide-y">
        {devices.map((d) => {
          const t = deviceTitle(d.model);
          return (
            <li key={d.name} className="px-4 py-3 text-[13px]">
              <div className="flex items-start justify-between gap-3">
                <div className="min-w-0">
                  <div className="font-medium">{t.name}</div>
                  {t.chip && <div className="text-[12px] text-muted">{t.chip}</div>}
                </div>
                <span className="shrink-0">
                  <DeviceState d={d} />
                </span>
              </div>
              <div className="mt-1.5 flex flex-wrap gap-x-2 font-mono text-[11.5px] text-subtle">
                <span className="text-muted">{d.name}</span>
                {d.addresses.map((a) => (
                  <span key={a}>{a}</span>
                ))}
              </div>
              {d.holder && (
                <div className="mt-1.5 text-[12px] text-muted">
                  Given to <Holder d={d} />
                </div>
              )}
              {!d.usable && <div className="mt-1.5 break-words text-[12px] text-fail">{d.message}</div>}
            </li>
          );
        })}
      </ul>
    </Card>
  );
}

/**
 * The cards a VM's devices are picked from, any number of one node. One
 * another VM has, or that cannot be used, says so and cannot be picked; one
 * of another node than those picked, or than the VM runs on, cannot either.
 * One the VM has can be taken off it, whatever it says.
 */
export function DevicePicker({
  offered,
  value,
  onChange,
  node,
  vm,
}: {
  offered: OfferedDevice[];
  value: DeviceRef[];
  onChange: (v: DeviceRef[]) => void;
  /** The node the VM runs on already, which it never leaves. */
  node?: string;
  /** The VM edited, which has its own devices. */
  vm?: { project: string; name: string };
}) {
  const id = useId();
  const at = node || value[0]?.node;
  const gone = value.filter((v) => !offered.some((d) => deviceKey(d) === deviceKey(v)));
  const cards: OfferedDevice[] = [
    ...offered.map((d) => (d.holder && d.holder.project === vm?.project && d.holder.name === vm.name ? { ...d, holder: null } : d)),
    ...gone.map((v) => ({ ...v, model: v.name, addresses: [], usable: false, message: "its node no longer offers it" })),
  ];
  const on = (d: DeviceRef) => value.some((v) => deviceKey(v) === deviceKey(d));
  return (
    <div className="max-w-2xl">
      <div role="group" aria-label="PCI devices" className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        {cards.map((d) => {
          const picked = on(d);
          const t = deviceTitle(d.model);
          const elsewhere = !!at && d.node !== at;
          const why = d.holder ? (
            <>
              In use by <Holder d={d} />
            </>
          ) : !d.usable ? (
            <span className="text-fail">Not usable: {d.message}</span>
          ) : elsewhere ? (
            <>
              Not on <span className="font-mono">{at}</span>
            </>
          ) : undefined;
          return (
            <Choice
              key={deviceKey(d)}
              role="checkbox"
              label={`${t.name}, ${d.name} of ${d.node}`}
              describedBy={why ? `${id}-${deviceKey(d)}` : undefined}
              selected={picked}
              disabled={!picked && (!!why || value.length >= maxDevices)}
              onClick={() => onChange(picked ? value.filter((v) => deviceKey(v) !== deviceKey(d)) : [...value, { node: d.node, name: d.name }])}
              className="p-3.5"
            >
              <Cpu className="size-4 text-muted" strokeWidth={1.75} />
              <div className="mt-2 pr-5 text-[13.5px] font-medium">{t.name}</div>
              {t.chip && <div className="text-[12px] text-muted">{t.chip}</div>}
              <div className="mt-2 font-mono text-[11.5px] text-muted">
                {d.name} <span className="text-subtle">· {d.node}</span>
              </div>
              {why && (
                <div id={`${id}-${deviceKey(d)}`} className="mt-1.5 break-words text-[11.5px] text-muted">
                  {why}
                </div>
              )}
            </Choice>
          );
        })}
      </div>
      {value.length > 0 && (
        <Notice tone="info" title={<>This VM runs on <span className="font-mono">{value[0]!.node}</span> and keeps the device while it is stopped.</>} className="mt-3">
          No other VM can have it until it is taken off this one.
        </Notice>
      )}
    </div>
  );
}

/** A VM's devices where the person may not change them, or while that is being asked: what it has, and why. */
export function DevicesLocked({ devices, loading }: { devices: DeviceRef[]; loading?: boolean }) {
  return (
    <div className="flex max-w-xl items-start gap-3 rounded-lg border border-dashed bg-surface px-4 py-3">
      <Lock className="mt-0.5 size-3.5 shrink-0 text-subtle" />
      <div className="min-w-0">
        <div className="font-mono text-[12.5px]">{devices.map((d) => d.name).join(", ")}</div>
        <div className="mt-0.5 text-[12px] text-muted">{loading ? "Loading…" : "Only a platform administrator changes it."}</div>
      </div>
    </div>
  );
}

/** "GPU" beside a VM's size when it has a graphics card. */
export function GPUBadge({ devices }: { devices: DeviceRef[] }) {
  return hasGPU(devices) ? <Badge>GPU</Badge> : null;
}

/** A VM's devices in its Summary: each one's model where the caller may read its node, and its name. */
export function DevicesField({ devices }: { devices: DeviceRef[] }) {
  const offered = useOfferedDevices(devices.length > 0);
  if (devices.length === 0) return null;
  return (
    <Field label="PCI devices">
      {devices.map((d) => {
        const o = offered.items.find((x) => deviceKey(x) === deviceKey(d));
        return (
          <div key={deviceKey(d)}>
            {o && <>{deviceTitle(o.model).name} </>}
            <span className={o ? "font-mono text-[12px] text-subtle" : "font-mono text-[12.5px]"}>{d.name}</span>
          </div>
        );
      })}
    </Field>
  );
}
