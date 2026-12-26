// A project's Usage: how busy the whole project is now and over the last
// hour, then which machine is using it.

import { useQuery } from "@connectrpc/connect-query";
import { ProjectService } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { PageBanner } from "@/components/notice";
import { PageHead } from "@/components/page";
import { UsageCharts, UsageMachines, UsageSpaceAndWaiting, unreadText } from "@/components/project-usage";
import { Topbar, useProjectName } from "@/components/shell";
import { ErrorNotice, Skeleton, SkeletonRows } from "@/components/states";
import { Card, CardEmpty } from "@/components/ui";
import { useProjectUsage, type ProjectUsage } from "@/lib/project-usage";

function Content({ u, project }: { u: ProjectUsage; project: string }) {
  return (
    <div className="space-y-5 px-4 pb-10 md:px-8">
      {u.idle ? (
        <Card>
          <CardEmpty>No machine is running.</CardEmpty>
        </Card>
      ) : (
        <>
          <UsageCharts u={u} />
          <UsageMachines u={u} project={project} />
        </>
      )}
      <UsageSpaceAndWaiting u={u} />
    </div>
  );
}

function Loading() {
  return (
    <div className="space-y-5 px-4 pb-10 md:px-8">
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        {["CPU", "Memory", "Disk", "Network"].map((title) => (
          <Card key={title} className="px-4 pb-3 pt-3">
            <h3 className="text-[13px] font-medium">{title}</h3>
            <div className="mt-6 flex h-[116px] items-center justify-center">
              <Skeleton className="h-3 w-40" />
            </div>
          </Card>
        ))}
      </div>
      <Card>
        <SkeletonRows rows={4} />
      </Card>
    </div>
  );
}

export function ProjectUsagePage() {
  const project = useProjectName();
  const p = useQuery(ProjectService.method.getProject, { name: project }, { refetchInterval: 10_000 }).data?.project;
  const { data: u, error, refetch } = useProjectUsage(project, { watch: p?.spec?.fastUsageSampling ?? false });
  return (
    <>
      <Topbar crumbs={["Usage"]} />
      {u && u.nodesUnread > 0 && (
        <PageBanner tone="warning" title={unreadText(u.nodesUnread)}>
          What this project uses there is left out of these figures.
        </PageBanner>
      )}
      <PageHead title="Usage" description={u ? `${u.running === undefined ? "" : `${u.running} running · `}last hour · every ${u.intervalSeconds} s` : "last hour"} />
      {u ? <Content u={u} project={project} /> : error ? <ErrorNotice error={error} title="Usage did not load" onRetry={refetch} className="px-4 pb-0 md:px-8" /> : <Loading />}
    </>
  );
}
