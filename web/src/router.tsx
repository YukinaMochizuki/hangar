// The console's pages. Every page is behind the gate (pages/gate.tsx); the
// project is in the path, so a link to a page names its project.

import { createRootRoute, createRoute, createRouter, Navigate, Outlet, redirect, useNavigate, useSearch } from "@tanstack/react-router";
import type { ComponentType, ReactNode } from "react";
import { Shell } from "@/components/shell";
import { ErrorNotice, StandalonePage } from "@/components/states";
import { newSearch, type NewProps } from "@/lib/new-param";
import { pickProject, useProjects } from "@/lib/projects";
import { CreateAddress } from "@/pages/create-address";
import { CreateCustomDomain } from "@/pages/create-custom-domain";
import { CustomDomainDetail, CustomDomainList } from "@/pages/custom-domains";
import { CreateDisk } from "@/pages/create-disk";
import { CreateMachine, type CreateKind } from "@/pages/create-machine";
import { CreateNetwork } from "@/pages/create-network";
import { CreatePortForward } from "@/pages/create-port-forward";
import { CreatePublicEndpoint } from "@/pages/create-public-endpoint";
import { CreateSecret } from "@/pages/create-secret";
import { CreateServiceToken } from "@/pages/create-service-token";
import { DiskDetail } from "@/pages/disk-detail";
import { DiskList } from "@/pages/disk-list";
import { EditMachine } from "@/pages/edit-machine";
import { CreateFileShare } from "@/pages/create-file-share";
import { FileShareDetail } from "@/pages/file-share-detail";
import { FileShareList } from "@/pages/file-share-list";
import { FileShareFiles } from "@/pages/file-share-files";
import { Gate } from "@/pages/gate";
import { CreateCustomImage } from "@/pages/create-custom-image";
import { CustomImageDetail } from "@/pages/custom-image-detail";
import { ImageDetail } from "@/pages/image-detail";
import { ImageList } from "@/pages/image-list";
import { MachineDetail } from "@/pages/machine-detail";
import { MachineList } from "@/pages/machine-list";
import { MovePage } from "@/pages/move";
import { parseMoveName } from "@/lib/move";
import { PlatformOverview } from "@/pages/monitoring";
import { NodeDetail, NodeList } from "@/pages/nodes";
import { EditIPv4Pool, IPv4PoolDetail, IPv4PoolList, NewIPv4Pool } from "@/pages/ipv4-pools";
import { PlatformBilling, StatementPage, TenantBilling } from "@/pages/billing";
import { TerminalPage } from "@/pages/machine-terminal";
import { ConsolePage } from "@/pages/machine-console";
import { ProjectMembers, TenantMembers } from "@/pages/members";
import { Overview } from "@/pages/overview";
import { ProjectUsagePage } from "@/pages/project-usage";
import { TenantOverview } from "@/pages/tenant-overview";
import { AddressDetail, AddressList } from "@/pages/addresses";
import { NetworkDetail, NetworkList } from "@/pages/networks";
import { PortForwardDetail, PortForwardList } from "@/pages/port-forwards";
import { PublicEndpointDetail, PublicEndpointList } from "@/pages/public-endpoints";
import { SecretDetail, SecretList } from "@/pages/secrets";
import { EditSecurityGroup, NewSecurityGroup, SecurityGroupDetail, SecurityGroupList } from "@/pages/security-groups";
import { ServiceTokenDetail, ServiceTokenList } from "@/pages/service-tokens";

const rootRoute = createRootRoute({
  component: () => (
    <Gate>
      <Outlet />
    </Gate>
  ),
  notFoundComponent: () => (
    <StandalonePage title="No such page">
      <p>Nothing in the console is at this address.</p>
    </StandalonePage>
  ),
});

/** "/" opens the last project used, or the first one. */
function Home() {
  const { projects, loading, error, refetch } = useProjects();
  if (loading) return null;
  if (error) {
    return (
      <StandalonePage title="The projects did not load">
        <ErrorNotice error={error} title="ListProjects failed" onRetry={() => void refetch()} className="p-0" />
      </StandalonePage>
    );
  }
  const p = pickProject(projects);
  if (!p?.metadata?.name) {
    return (
      <StandalonePage title="No projects">
        <p>This account can see no project yet.</p>
      </StandalonePage>
    );
  }
  return <Navigate to="/projects/$project" params={{ project: p.metadata.name }} replace />;
}

const homeRoute = createRoute({ getParentRoute: () => rootRoute, path: "/", component: Home });

const projectRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/projects/$project",
  component: function Project() {
    const { project } = projectRoute.useParams();
    return (
      <Shell key={project} place={{ kind: "project", name: project }}>
        <Outlet />
      </Shell>
    );
  },
});

const overviewRoute = createRoute({ getParentRoute: () => projectRoute, path: "/", component: Overview });

const usageRoute = createRoute({ getParentRoute: () => projectRoute, path: "/usage", component: ProjectUsagePage });

const containersRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/containers",
  component: () => <MachineList key="Container" kind="Container" />,
});
const containerRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/containers/$name",
  component: function ContainerPage() {
    const { name } = containerRoute.useParams();
    return <MachineDetail key={name} kind="Container" name={name} />;
  },
});
const containerEditRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/containers/$name/edit",
  component: function ContainerEdit() {
    const { name } = containerEditRoute.useParams();
    return <EditMachine key={name} kind="Container" name={name} />;
  },
});
const vmEditRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/vms/$name/edit",
  component: function VMEdit() {
    const { name } = vmEditRoute.useParams();
    return <EditMachine key={name} kind="VirtualMachine" name={name} />;
  },
});
const containerTerminalRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/containers/$name/terminal",
  component: function ContainerTerminal() {
    const { name } = containerTerminalRoute.useParams();
    return <TerminalPage key={name} kind="Container" name={name} />;
  },
});
const vmTerminalRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/vms/$name/terminal",
  component: function VMTerminal() {
    const { name } = vmTerminalRoute.useParams();
    return <TerminalPage key={name} kind="VirtualMachine" name={name} />;
  },
});
const vmConsoleRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/vms/$name/console",
  component: function VMConsole() {
    const { name } = vmConsoleRoute.useParams();
    return <ConsolePage key={name} name={name} />;
  },
});
const vmsRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/vms",
  component: () => <MachineList key="VirtualMachine" kind="VirtualMachine" />,
});
const vmRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/vms/$name",
  component: function VMPage() {
    const { name } = vmRoute.useParams();
    return <MachineDetail key={name} kind="VirtualMachine" name={name} />;
  },
});
export const newRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/new",
  // size names a MachineSize; the form chooses the first size when it names
  // none the platform lists.
  validateSearch: (s: Record<string, unknown>): { kind?: CreateKind; size?: string } => ({
    ...(s.kind === "vm" || s.kind === "container" ? { kind: s.kind } : {}),
    ...(typeof s.size === "string" && s.size !== "" ? { size: s.size } : {}),
  }),
  component: function New() {
    const { kind, size } = newRoute.useSearch();
    return <CreateMachine key={kind} kind={kind ?? "container"} size={size} />;
  },
});

/**
 * A list page whose create dialog ?new=1 opens. Closing it replaces the
 * address with one without the parameter, so neither reloading nor going
 * back opens it again.
 */
function ListPage({ page: Page }: { page: ComponentType<NewProps> }) {
  const search: { new?: 1 } = useSearch({ strict: false });
  const navigate = useNavigate();
  return <Page startNew={search.new === 1} onNewClosed={() => navigate({ to: ".", search: (s: { new?: 1 }) => ({ ...s, new: undefined }), replace: true })} />;
}

/**
 * A list's ?new=1 opens its create page in place of the list's entry, so
 * going back does not return to it.
 */
function toCreatePage(kind: string) {
  return ({ search, params }: { search: { new?: 1 }; params: { project: string } }) => {
    if (search.new === 1) throw redirect({ href: `/projects/${params.project}/new/${kind}`, replace: true });
  };
}

// Each kind's create page is at /new/<kind>, not /<plural>/new, where an
// object named "new" has its own page.
const newDiskRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/new/disk",
  // image opens it on a boot disk of a platform image, customImage of one of the project's own.
  validateSearch: (s: Record<string, unknown>): { image?: string; customImage?: string } => ({
    ...(typeof s.image === "string" && s.image !== "" && { image: s.image }),
    ...(typeof s.customImage === "string" && s.customImage !== "" && { customImage: s.customImage }),
  }),
  component: function NewDisk() {
    const { image, customImage } = newDiskRoute.useSearch();
    const initial = customImage ? { name: customImage, custom: true } : image ? { name: image, custom: false } : undefined;
    return <CreateDisk key={`${image}/${customImage}`} image={initial} />;
  },
});
const newCustomImageRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/new/custom-image",
  // disk opens it on that source disk, such as from a disk's page; upload on a file to upload.
  validateSearch: (s: Record<string, unknown>): { disk?: string; upload?: 1 } => ({
    ...(typeof s.disk === "string" && s.disk !== "" && { disk: s.disk }),
    ...((s.upload === 1 || s.upload === "1") && { upload: 1 as const }),
  }),
  component: function NewCustomImage() {
    const { disk, upload } = newCustomImageRoute.useSearch();
    return <CreateCustomImage key={`${disk}/${upload}`} disk={disk} mode={upload ? "upload" : undefined} />;
  },
});

// Move to project, from an object's "..." (objects names it, as
// virtualmachine/db, several separated by commas) or the project's.
const moveRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/move",
  validateSearch: (s: Record<string, unknown>): { objects?: string; to?: string; dependents?: 1 } => ({
    ...(typeof s.objects === "string" && s.objects !== "" && { objects: s.objects }),
    ...(typeof s.to === "string" && s.to !== "" && { to: s.to }),
    ...((s.dependents === 1 || s.dependents === "1") && { dependents: 1 as const }),
  }),
  component: function Move() {
    const { project } = moveRoute.useParams();
    const { objects = "", to, dependents } = moveRoute.useSearch();
    const picked = objects.split(",").flatMap((s) => parseMoveName(s) ?? []);
    return <MovePage key={`${objects}/${to}/${dependents}`} project={project} picked={picked} initialTo={to} dependents={!!dependents} />;
  },
});

const newNetworkRoute = createRoute({ getParentRoute: () => projectRoute, path: "/new/network", component: CreateNetwork });
const newAddressRoute = createRoute({ getParentRoute: () => projectRoute, path: "/new/address", component: CreateAddress });
const newEndpointRoute = createRoute({ getParentRoute: () => projectRoute, path: "/new/public-endpoint", component: CreatePublicEndpoint });
// ?type=opaque opens it on an opaque secret, as a container form's empty secret list links to it.
const newSecretRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/new/secret",
  validateSearch: (s: Record<string, unknown>): { type?: "opaque" } => (s.type === "opaque" ? { type: "opaque" } : {}),
  component: function NewSecret() {
    const { type } = newSecretRoute.useSearch();
    return <CreateSecret key={type} type={type} />;
  },
});
const newTokenRoute = createRoute({ getParentRoute: () => projectRoute, path: "/new/service-token", component: CreateServiceToken });

const disksRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/disks",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("disk"),
  component: DiskList,
});
const diskRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/disks/$name",
  component: function DiskPage() {
    const { name } = diskRoute.useParams();
    return <DiskDetail key={name} name={name} />;
  },
});
const fileSharesRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/file-shares",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("file-share"),
  component: FileShareList,
});
const fileShareRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/file-shares/$name",
  component: function FileSharePage() {
    const { name } = fileShareRoute.useParams();
    return <FileShareDetail key={name} name={name} />;
  },
});
const fileShareFilesRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/file-shares/$name/files",
  // path is the directory's names, each percent-encoded, as encodePath
  // writes them; the router reads a path such as "2026" as a number.
  validateSearch: (s: Record<string, unknown>): { path?: string } =>
    (typeof s.path === "string" || typeof s.path === "number") && String(s.path) ? { path: String(s.path) } : {},
  component: function FileSharePageFiles() {
    const { project, name } = fileShareFilesRoute.useParams();
    const { path } = fileShareFilesRoute.useSearch();
    return <FileShareFiles key={name} project={project} name={name} path={path} />;
  },
});
const newFileShareRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/new/file-share",
  // network names the networks it opens on, comma-separated, such as from a network's page.
  validateSearch: (s: Record<string, unknown>): { network?: string } => (typeof s.network === "string" && s.network !== "" ? { network: s.network } : {}),
  component: function NewFileShare() {
    const { network } = newFileShareRoute.useSearch();
    return <CreateFileShare key={network} networks={network?.split(",").filter(Boolean)} />;
  },
});
const imagesRoute = createRoute({ getParentRoute: () => projectRoute, path: "/images", component: ImageList });
const imageRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/images/$name",
  component: function ImagePage() {
    const { name } = imageRoute.useParams();
    return <ImageDetail key={name} name={name} />;
  },
});
const customImageRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/custom-images/$name",
  component: function CustomImagePage() {
    const { name } = customImageRoute.useParams();
    return <CustomImageDetail key={name} name={name} />;
  },
});

// The network group: a list and an object's page for each kind.
const networksRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/networks",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("network"),
  component: NetworkList,
});
const networkRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/networks/$name",
  component: function NetworkPage() {
    const { name } = networkRoute.useParams();
    return <NetworkDetail key={name} name={name} />;
  },
});
const securityGroupsRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/security-groups",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("security-group"),
  component: SecurityGroupList,
});
const securityGroupRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/security-groups/$name",
  component: function SecurityGroupPage() {
    const { name } = securityGroupRoute.useParams();
    return <SecurityGroupDetail key={name} name={name} />;
  },
});
const securityGroupEditRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/security-groups/$name/edit",
  component: function SecurityGroupEditPage() {
    const { name } = securityGroupEditRoute.useParams();
    return <EditSecurityGroup key={name} name={name} />;
  },
});
const newSecurityGroupRoute = createRoute({ getParentRoute: () => projectRoute, path: "/new/security-group", component: NewSecurityGroup });
const addressesRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/addresses",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("address"),
  component: AddressList,
});
const addressRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/addresses/$name",
  component: function AddressPage() {
    const { name } = addressRoute.useParams();
    return <AddressDetail key={name} name={name} />;
  },
});
const endpointsRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/public-endpoints",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("public-endpoint"),
  component: PublicEndpointList,
});
const endpointRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/public-endpoints/$name",
  component: function PublicEndpointPage() {
    const { name } = endpointRoute.useParams();
    return <PublicEndpointDetail key={name} name={name} />;
  },
});
const portForwardsRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/port-forwards",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("port-forward"),
  component: PortForwardList,
});
const portForwardRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/port-forwards/$name",
  component: function PortForwardPage() {
    const { name } = portForwardRoute.useParams();
    return <PortForwardDetail key={name} name={name} />;
  },
});
export const newPortForwardRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/new/port-forward",
  // target is the interface it opens on, as Kind/machine/interface, such as from a machine's page.
  validateSearch: (s: Record<string, unknown>): { target?: string } =>
    typeof s.target === "string" && /^(Container|VirtualMachine)\/[^/]+\/[^/]+$/.test(s.target) ? { target: s.target } : {},
  component: function NewPortForward() {
    const { target } = newPortForwardRoute.useSearch();
    return <CreatePortForward key={target} target={target} />;
  },
});
const networkRoutes = [
  networksRoute,
  networkRoute,
  securityGroupsRoute,
  securityGroupRoute,
  securityGroupEditRoute,
  newSecurityGroupRoute,
  addressesRoute,
  addressRoute,
  endpointsRoute,
  endpointRoute,
  portForwardsRoute,
  portForwardRoute,
  newPortForwardRoute,
];

const membersRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/members",
  validateSearch: newSearch,
  component: () => <ListPage page={ProjectMembers} />,
});

// Credentials, in the Access group: secrets and service tokens.
const secretsRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/secrets",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("secret"),
  component: SecretList,
});
const secretRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/secrets/$name",
  component: function SecretPage() {
    const { name } = secretRoute.useParams();
    return <SecretDetail key={name} name={name} />;
  },
});
const tokensRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/service-tokens",
  validateSearch: newSearch,
  beforeLoad: toCreatePage("service-token"),
  component: ServiceTokenList,
});
const tokenRoute = createRoute({
  getParentRoute: () => projectRoute,
  path: "/service-tokens/$name",
  component: function ServiceTokenPage() {
    const { name } = tokenRoute.useParams();
    return <ServiceTokenDetail key={name} name={name} />;
  },
});

// A tenant's own pages, apart from any project's.
const tenantRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/tenants/$tenant",
  component: function Tenant() {
    const { tenant } = tenantRoute.useParams();
    return (
      <Shell key={tenant} place={{ kind: "tenant", name: tenant }}>
        <Outlet />
      </Shell>
    );
  },
});
const tenantOverviewRoute = createRoute({ getParentRoute: () => tenantRoute, path: "/", component: TenantOverview });

// The platform's pages belong to no project. They keep the project used last
// as the palette's place, so the palette still finds what it holds.
function PlatformShell({ children }: { children: ReactNode }) {
  const { projects, loading } = useProjects();
  if (loading) return null;
  const project = pickProject(projects)?.metadata?.name ?? "";
  return (
    <Shell key={project} place={{ kind: "project", name: project }} platform>
      {children}
    </Shell>
  );
}

type RangeSearch = { range?: "1h" | "24h" | "7d" };
// range opens the charts on one of their ranges; any other value is the default.
const rangeSearch = (s: Record<string, unknown>): RangeSearch => (s.range === "1h" || s.range === "24h" || s.range === "7d" ? { range: s.range } : {});

const platformRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform",
  validateSearch: rangeSearch,
  component: function PlatformOverviewPage() {
    const { range } = platformRoute.useSearch();
    return (
      <PlatformShell>
        <PlatformOverview range={range} />
      </PlatformShell>
    );
  },
});
// The Overview was Monitoring before the platform had pages of its own; old links still open it.
const monitoringRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform/monitoring",
  validateSearch: rangeSearch,
  beforeLoad: ({ search }) => {
    throw redirect({ to: "/platform", search, replace: true });
  },
});
const nodesRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform/nodes",
  component: () => (
    <PlatformShell>
      <NodeList />
    </PlatformShell>
  ),
});
const nodeRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform/nodes/$node",
  validateSearch: rangeSearch,
  component: function NodePage() {
    const { node } = nodeRoute.useParams();
    const { range } = nodeRoute.useSearch();
    return (
      <PlatformShell>
        <NodeDetail key={node} name={node} range={range} />
      </PlatformShell>
    );
  },
});
const poolsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform/ipv4-pools",
  component: () => (
    <PlatformShell>
      <IPv4PoolList />
    </PlatformShell>
  ),
});
const poolRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform/ipv4-pools/$pool",
  component: function PoolPage() {
    const { pool } = poolRoute.useParams();
    return (
      <PlatformShell>
        <IPv4PoolDetail key={pool} name={pool} />
      </PlatformShell>
    );
  },
});
const poolEditRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform/ipv4-pools/$pool/edit",
  component: function PoolEditPage() {
    const { pool } = poolEditRoute.useParams();
    return (
      <PlatformShell>
        <EditIPv4Pool key={pool} name={pool} />
      </PlatformShell>
    );
  },
});
const newPoolRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform/new/ipv4-pool",
  component: () => (
    <PlatformShell>
      <NewIPv4Pool />
    </PlatformShell>
  ),
});
const tenantMembersRoute = createRoute({ getParentRoute: () => tenantRoute, path: "/members", component: TenantMembers });
const domainsRoute = createRoute({
  getParentRoute: () => tenantRoute,
  path: "/domains",
  validateSearch: newSearch,
  beforeLoad: ({ search, params }) => {
    if (search.new === 1) throw redirect({ href: `/tenants/${params.tenant}/new/custom-domain`, replace: true });
  },
  component: CustomDomainList,
});
const domainRoute = createRoute({
  getParentRoute: () => tenantRoute,
  path: "/domains/$name",
  component: function DomainPage() {
    const { name } = domainRoute.useParams();
    return <CustomDomainDetail key={name} name={name} />;
  },
});
const newDomainRoute = createRoute({ getParentRoute: () => tenantRoute, path: "/new/custom-domain", component: CreateCustomDomain });
const tenantBillingRoute = createRoute({ getParentRoute: () => tenantRoute, path: "/billing", component: TenantBilling });
const statementRoute = createRoute({
  getParentRoute: () => tenantRoute,
  path: "/billing/$statement",
  component: function StatementRoutePage() {
    const { statement } = statementRoute.useParams();
    return <StatementPage key={statement} statement={statement} />;
  },
});
const platformBillingRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/platform/billing",
  component: () => (
    <PlatformShell>
      <PlatformBilling />
    </PlatformShell>
  ),
});

/** Every page, for the router and for tests that route over memory history. */
export const routeTree = rootRoute.addChildren([
  homeRoute,
  projectRoute.addChildren([
    overviewRoute,
    usageRoute,
    containersRoute,
    containerRoute,
    containerTerminalRoute,
    containerEditRoute,
    vmTerminalRoute,
    vmConsoleRoute,
    vmEditRoute,
    vmsRoute,
    vmRoute,
    newRoute,
    newDiskRoute,
    moveRoute,
    newNetworkRoute,
    newAddressRoute,
    newEndpointRoute,
    newSecretRoute,
    newTokenRoute,
    disksRoute,
    diskRoute,
    fileSharesRoute,
    fileShareRoute,
    newFileShareRoute,
    fileShareFilesRoute,
    imagesRoute,
    imageRoute,
    customImageRoute,
    newCustomImageRoute,
    membersRoute,
    secretsRoute,
    secretRoute,
    tokensRoute,
    tokenRoute,
    ...networkRoutes,
  ]),
  tenantRoute.addChildren([tenantOverviewRoute, tenantMembersRoute, domainsRoute, domainRoute, newDomainRoute, tenantBillingRoute, statementRoute]),
  platformRoute,
  monitoringRoute,
  nodesRoute,
  nodeRoute,
  poolsRoute,
  poolRoute,
  poolEditRoute,
  newPoolRoute,
  platformBillingRoute,
]);

export const router = createRouter({ routeTree });

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
