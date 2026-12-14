// One disk: what it holds, how large it is, where it lives and which machine
// has it.

import { useNavigate } from "@tanstack/react-router";
import type { Disk } from "@hangar/api/hangar/storage/v1alpha1/disk_pb";
import { useDiskActions, useDiskCan } from "@/components/disk-actions";
import { MachineLink } from "@/components/links";
import { PageBanner } from "@/components/notice";
import { HeadActions, type ActionSet, type Can, type ObjectAction } from "@/components/object-actions";
import { DetailHead, DetailSkeleton } from "@/components/page";
import { Topbar, useProjectName } from "@/components/shell";
import { EmptyState, ErrorNotice } from "@/components/states";
import { DiskSource, DiskState, diskYaml, MadeAs, UsedAs } from "@/components/storage";
import { ConditionsCard, EquivalentCard, LabelsField } from "@/components/object";
import { Button, Card, CardHeader, Field } from "@/components/ui";
import { date } from "@/lib/machines";
import { diskFault, gib, growthBlocked, growthOf, rootDiskOwner, usedAs, useDisks, useSizedBy } from "@/lib/storage";
import { DiskSize } from "@/pages/disk-list";

function Header({ d, set }: { d: Disk; set: ActionSet }) {
  return (
    <>
      <DetailHead
        name={d.metadata?.name ?? ""}
        kind="Disk"
        facts={
          <>
            <span>
              <DiskState d={d} reason={false} />
            </span>
            <span className="tabular">{gib(d.status?.size || d.spec?.size)}</span>
            {usedAs(d) && (
              <span>
                <UsedAs d={d} />
              </span>
            )}
          </>
        }
        actions={<HeadActions set={set} />}
      />
      {set.dialogs}
    </>
  );
}

/** How the disk grows by itself, or Off, with Edit growth beside it where the caller may change it. */
function GrowthField({ d, edit }: { d: Disk; edit?: ObjectAction }) {
  const growth = growthOf(d);
  const Icon = edit?.icon;
  return (
    <Field label="Growth">
      <span className="flex items-start justify-between gap-3">
        {growth ? <span className="tabular">{growth}</span> : <span className="text-subtle">Off</span>}
        {edit && Icon && (
          <Button size="sm" variant="ghost" onClick={edit.onSelect} className="-my-1 shrink-0">
            <Icon /> {edit.label}
          </Button>
        )}
      </span>
    </Field>
  );
}

function Summary({ d, set }: { d: Disk; set: ActionSet & { editGrowth?: ObjectAction } }) {
  const owner = rootDiskOwner(d);
  const sizedBy = useSizedBy(d.metadata?.project ?? "")(d)?.metadata?.name;
  return (
    <Card>
      <CardHeader title="Summary" />
      <dl className="divide-y px-4">
        <Field label="Source">
          <DiskSource d={d} />
        </Field>
        <Field label="Size">
          <DiskSize d={d} />
        </Field>
        {sizedBy && (
          <Field label="Size set by">
            <span>
              <MachineLink kind="VirtualMachine" name={sizedBy} />
              <span className="text-muted">, which sets its size</span>
            </span>
          </Field>
        )}
        {/* A VM's own root disk never grows by itself: no Off to say of it. */}
        {(growthOf(d) || !sizedBy) && <GrowthField d={d} edit={set.editGrowth} />}
        <Field label="Used as">
          <UsedAs d={d} />
        </Field>
        <Field label="Made as">
          <MadeAs d={d} />
        </Field>
        {owner && (
          <Field label="Made for">
            <span>
              <MachineLink kind="VirtualMachine" name={owner} />
              <span className="text-muted">, root disk; deleted with it</span>
            </span>
          </Field>
        )}
        <Field label="Node" mono>
          {d.status?.node || <span className="font-sans text-subtle">Not placed yet</span>}
        </Field>
        <LabelsField labels={d.metadata?.labels ?? {}} onEdit={set.editLabels?.onSelect} />
        <Field label="Created">{date(d.metadata?.createTime)?.toISOString().replace("T", " ").slice(0, 16)} UTC</Field>
        <Field label="UID" mono>
          <span className="text-muted">{d.metadata?.uid}</span>
        </Field>
      </dl>
    </Card>
  );
}

/** DiskDetail is one disk's page, with Grow and Delete. */
export function DiskDetail({ name }: { name: string }) {
  const project = useProjectName();
  const { items, loading, error, refetch } = useDisks(project);
  // Asked with the list, so the page's controls come with it, and once.
  const { can } = useDiskCan(project);
  const d = items.find((x) => x.metadata?.name === name);
  const crumbs = ["Disks", name];
  if (loading) {
    return (
      <>
        <Topbar crumbs={crumbs} />
        <DetailSkeleton />
      </>
    );
  }
  if (error) {
    return (
      <>
        <Topbar crumbs={crumbs} />
        <div className="px-4 py-6 md:px-8">
          <Card>
            <ErrorNotice error={error} title="The disk did not load" onRetry={refetch} />
          </Card>
        </div>
      </>
    );
  }
  if (!d) {
    return (
      <>
        <Topbar crumbs={crumbs} />
        <EmptyState title="No such disk">
          This project has no disk named <span className="font-mono">{name}</span>.
        </EmptyState>
      </>
    );
  }
  return <Loaded d={d} crumbs={crumbs} can={can} />;
}

/** The page of a disk that has loaded, its actions made once for its head and its labels. */
function Loaded({ d, crumbs, can }: { d: Disk; crumbs: string[]; can: Can }) {
  const navigate = useNavigate();
  const name = d.metadata?.name ?? "";
  const project = d.metadata?.project ?? "";
  const set = useDiskActions(d, can, () => void navigate({ to: "/projects/$project/disks", params: { project } }));
  const fault = diskFault(d);
  const blocked = growthBlocked(d);
  const cli = [`hangar get disk ${name} -p ${project}`, `hangar apply -f disk.yaml -p ${project}`, `hangar delete disk ${name} -p ${project}`];
  return (
    <>
      <Topbar crumbs={crumbs} />
      {d.metadata?.deleteTime && (
        <PageBanner tone="warning" title={`${name} is being deleted`} />
      )}
      {blocked && (
        <PageBanner tone="error" title={`${name} is not growing: ${blocked.reason}`}>
          {blocked.message}
        </PageBanner>
      )}
      {fault && (
        <PageBanner tone="error" title={`${name} is not ready: ${fault.reason}`}>
          {fault.message}
        </PageBanner>
      )}
      <Header d={d} set={set} />
      <div className="grid grid-cols-1 gap-5 px-4 py-6 md:px-8 xl:grid-cols-[minmax(0,1fr)_380px]">
        <div className="min-w-0 space-y-5">
          <Summary d={d} set={set} />
          <ConditionsCard conditions={d.status?.conditions ?? []} />
        </div>
        <div className="space-y-5">
          <EquivalentCard cli={cli} yaml={diskYaml(d)} />
        </div>
      </div>
    </>
  );
}
