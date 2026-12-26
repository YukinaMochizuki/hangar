// @vitest-environment jsdom

import { clone, create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { ContainerRunState, ContainerService } from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import { MachineService } from "@hangar/api/hangar/compute/v1alpha1/machine_pb";
import { VirtualMachineService } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { AccountService } from "@hangar/api/hangar/iam/v1alpha1/account_pb";
import { EndpointServiceService } from "@hangar/api/hangar/network/v1alpha1/endpoint_service_pb";
import { DiskService } from "@hangar/api/hangar/storage/v1alpha1/disk_pb";
import { LimitsSchema } from "@hangar/api/hangar/tenancy/v1alpha1/plan_pb";
import { ProjectSchema, ProjectService, type ApplyProjectRequest, type DeleteProjectRequest, type Project } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { HeadActions, ObjectRowMenu } from "@/components/object-actions";
import { holdingsText, useProjectActions, useProjectCan } from "@/components/project-actions";
import { fakeApi, never, polyfillDialog, withApi, type Api } from "@/test/harness";

const navigate = vi.fn();
vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => navigate,
}));

beforeAll(polyfillDialog);
beforeEach(() => navigate.mockReset());
afterEach(cleanup);

const opened = create(ProjectSchema, {
  metadata: { name: "web", resourceVersion: 7n },
  spec: { tenant: "acme", displayName: "Web", limits: { cpu: "2" } },
});

type Setup = {
  /** The permissions the caller holds at the project. */
  held?: string[];
  /** What each ApplyProject answers, in turn; the last stays. */
  applies?: (ConnectError | "ok")[];
  /** What GetProject reads after a refused apply. */
  fresh?: Project;
  /** How ListMachines answers: an error, or never. */
  machines?: ConnectError | "never";
};

const both = ["tenancy.projects.apply", "tenancy.projects.delete"];

function api(s: Setup): Api {
  let n = 0;
  return fakeApi((r) => {
    r.service(AccountService, {
      testPermissions: async (req) => ({ permissions: req.permissions.filter((p) => (s.held ?? both).includes(p)) }),
    });
    r.service(ProjectService, {
      getProject: async () => ({ project: s.fresh ?? opened }),
      applyProject: async (req) => {
        const a = (s.applies ?? ["ok"])[Math.min(n++, (s.applies ?? ["ok"]).length - 1)];
        if (a !== "ok") throw a;
        return { project: req.project, created: false };
      },
      deleteProject: async () => ({}),
    });
    // Two containers asked to run, one of them stopped; one disk; one endpoint service. The other lists are not served, as for a kind the caller may not read.
    r.service(ContainerService, {
      listContainers: async () => ({
        items: [
          { metadata: { name: "api", project: "web" }, spec: { image: "nginx" } },
          { metadata: { name: "old", project: "web" }, spec: { image: "nginx", runState: ContainerRunState.STOPPED } },
        ],
      }),
    });
    r.service(VirtualMachineService, { listVirtualMachines: async () => ({ items: [] }) });
    r.service(MachineService, {
      listMachines: async () => {
        if (s.machines === "never") return never();
        if (s.machines) throw s.machines;
        return { items: [] };
      },
    });
    r.service(DiskService, { listDisks: async () => ({ items: [{ metadata: { name: "data", project: "web" } }] }) });
    r.service(EndpointServiceService, { listEndpointServices: async () => ({ items: [{ metadata: { name: "db", project: "web" } }] }) });
  });
}

/** A project's head, as its Overview draws it. */
function Head({ p }: { p: Project }) {
  const set = useProjectActions(p, useProjectCan(p.metadata?.name).can);
  return (
    <div>
      <HeadActions set={set} />
      {set.dialogs}
    </div>
  );
}

/** A project's row menu, as its tenant's Overview draws it. */
function Row({ p }: { p: Project }) {
  const set = useProjectActions(p, useProjectCan(p.metadata?.name).can);
  return <ObjectRowMenu name={p.metadata?.name ?? ""} set={set} />;
}

function show(s: Setup = {}, p: Project = opened) {
  const a = api(s);
  render(<Head p={p} />, { wrapper: withApi(a, "web") });
  return a;
}

async function choose(action: string) {
  fireEvent.click(await screen.findByRole("button", { name: "More actions" }));
  fireEvent.click(await screen.findByRole("menuitem", { name: action }));
}

const stale = () => new ConnectError("Project web is at resource version 8, not 7", Code.Aborted);
const applied = (a: Api) => a.requests.filter((c) => c.method === "ApplyProject").map((c) => (c.request as ApplyProjectRequest).project!);
const field = () => screen.getByLabelText("Display name") as HTMLInputElement;
const renameButton = () => within(screen.getByRole("dialog")).getByRole("button", { name: "Rename" }) as HTMLButtonElement;

function readAt(version: bigint, edit: (p: Project) => void): Project {
  const p = clone(ProjectSchema, opened);
  p.metadata!.resourceVersion = version;
  edit(p);
  return p;
}

describe("a project's actions", () => {
  it("are asked of the project, and drawn only where held", async () => {
    const a = show({ held: [] });
    await waitFor(() => expect(a.calls).toContain("TestPermissions"));
    const req = a.requests.find((c) => c.method === "TestPermissions")!.request as { scope: { target: { case: string; value: string } } };
    expect(req.scope.target).toMatchObject({ case: "project", value: "web" });
    expect(screen.queryByRole("button", { name: "More actions" })).toBeNull();
    cleanup();
    show({ held: ["tenancy.projects.apply"] });
    fireEvent.click(await screen.findByRole("button", { name: "More actions" }));
    expect(screen.getByRole("menuitem", { name: "Rename" })).toBeTruthy();
    expect(screen.queryByRole("menuitem", { name: "Delete" })).toBeNull();
  });

  it("in a row, say a project being deleted offers nothing", async () => {
    const deleting = readAt(9n, (p) => (p.metadata!.deleteTime = timestampFromDate(new Date())));
    render(<Row p={deleting} />, { wrapper: withApi(api({}), "web") });
    fireEvent.click(await screen.findByRole("button", { name: "Actions for web" }));
    expect(screen.getByText("Being deleted: nothing to change.")).toBeTruthy();
    expect(screen.queryByRole("menuitem")).toBeNull();
  });
});

describe("Rename", () => {
  it("applies the project as it opened, with its display name alone changed, at its resource version", async () => {
    const a = show();
    await choose("Rename");
    expect(screen.getByText("No change")).toBeTruthy();
    expect(renameButton().disabled).toBe(true);
    fireEvent.change(field(), { target: { value: "  Storefront  " } });
    expect(screen.getByText("Web → Storefront")).toBeTruthy();
    expect(screen.getByText(/displayName: Storefront/)).toBeTruthy();
    fireEvent.click(renameButton());
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const [p] = applied(a);
    expect(p.metadata?.resourceVersion).toBe(7n);
    expect(p.spec?.displayName).toBe("Storefront");
    // Its limits go back as they were, which a project's owner may send.
    expect(p.spec?.limits).toEqual(opened.spec?.limits);
  });

  it("makes the change again on the project read anew when only its status or limits moved", async () => {
    const moved = readAt(8n, (p) => (p.spec!.limits = create(LimitsSchema, { cpu: "4" })));
    const a = show({ applies: [stale(), "ok"], fresh: moved });
    await choose("Rename");
    fireEvent.change(field(), { target: { value: "Storefront" } });
    fireEvent.click(renameButton());
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const [first, second] = applied(a);
    expect(first.metadata?.resourceVersion).toBe(7n);
    expect(second.metadata?.resourceVersion).toBe(8n);
    expect(second.spec?.limits?.cpu).toBe("4");
    expect(second.spec?.displayName).toBe("Storefront");
  });

  it("says when someone renamed it meanwhile, and starts again from that name on Reload", async () => {
    const renamed = readAt(8n, (p) => (p.spec!.displayName = "Shop"));
    const a = show({ applies: [stale(), "ok"], fresh: renamed });
    await choose("Rename");
    fireEvent.change(field(), { target: { value: "Storefront" } });
    fireEvent.click(renameButton());
    expect(await screen.findByText("web was renamed since this dialog opened.")).toBeTruthy();
    expect(applied(a)).toHaveLength(1);
    fireEvent.click(screen.getByRole("button", { name: "Reload" }));
    await waitFor(() => expect(field().value).toBe("Shop"));
    expect(screen.queryByText(/renamed since/)).toBeNull();
  });

  it("shows the API's refusal, and claims no rename, when the version keeps moving past its last try", async () => {
    const a = show({ applies: [stale()] });
    await choose("Rename");
    fireEvent.change(field(), { target: { value: "Storefront" } });
    fireEvent.click(renameButton());
    expect(await screen.findByText("Renaming failed")).toBeTruthy();
    expect(applied(a)).toHaveLength(5);
    expect(screen.queryByText(/renamed since/)).toBeNull();
  });
});

describe("Usage sampling", () => {
  const admin = [...both, "tenancy.tenants.apply"];
  const applyButton = () => within(screen.getByRole("dialog")).getByRole("button", { name: "Apply" }) as HTMLButtonElement;
  const pick = (name: RegExp) => fireEvent.click(screen.getByRole("radio", { name }));

  it("is offered only to whoever may apply the project and holds the tenants' apply at the platform", async () => {
    const offered = async (at: { project: string[]; platform: string[] }) => {
      const a = fakeApi((r) =>
        r.service(AccountService, {
          testPermissions: async (req) => ({ permissions: req.permissions.filter((p) => (req.scope?.target.case === "platform" ? at.platform : at.project).includes(p)) }),
        }),
      );
      render(<Head p={opened} />, { wrapper: withApi(a, "web") });
      await waitFor(() => expect(a.calls.filter((c) => c === "TestPermissions")).toHaveLength(2));
      fireEvent.click(await screen.findByRole("button", { name: "More actions" }));
      const items = screen.getAllByRole("menuitem").map((m) => m.textContent?.trim());
      cleanup();
      return items.includes("Usage sampling…");
    };
    expect(await offered({ project: admin, platform: [] })).toBe(false);
    expect(await offered({ project: ["tenancy.projects.delete"], platform: admin })).toBe(false);
    expect(await offered({ project: both, platform: admin })).toBe(true);
  });

  it("opens on what is set, and applies the project with its sampling alone changed", async () => {
    const a = show({ held: admin });
    await choose("Usage sampling…");
    expect(screen.getByRole("radio", { name: /Every 10 s/ }).getAttribute("aria-checked")).toBe("true");
    expect(applyButton().disabled).toBe(true);
    pick(/Every 2 s/);
    expect(screen.getByText(/fastUsageSampling: true/)).toBeTruthy();
    fireEvent.click(applyButton());
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const [p] = applied(a);
    expect(p.metadata?.resourceVersion).toBe(7n);
    expect(p.spec).toEqual({ ...opened.spec, fastUsageSampling: true });
  });

  it("turns it off by saying so, since an apply that leaves it out keeps it", async () => {
    const a = api({ held: admin });
    render(<Head p={readAt(7n, (p) => (p.spec!.fastUsageSampling = true))} />, { wrapper: withApi(a, "web") });
    await choose("Usage sampling…");
    pick(/Every 10 s/);
    fireEvent.click(applyButton());
    await waitFor(() => expect(applied(a)[0]?.spec?.fastUsageSampling).toBe(false));
  });

  it("says when someone changed it meanwhile, and starts again from that on Reload", async () => {
    const a = show({ held: admin, applies: [stale(), "ok"], fresh: readAt(8n, (p) => (p.spec!.fastUsageSampling = true)) });
    await choose("Usage sampling…");
    pick(/Every 2 s/);
    fireEvent.click(applyButton());
    expect(await screen.findByText("The usage sampling of web changed since this dialog opened.")).toBeTruthy();
    expect(applied(a)).toHaveLength(1);
    fireEvent.click(screen.getByRole("button", { name: "Reload" }));
    await waitFor(() => expect(screen.queryByText(/changed since/)).toBeNull());
    expect(screen.getByRole("radio", { name: /Every 2 s/ }).getAttribute("aria-checked")).toBe("true");
    expect(applyButton().disabled).toBe(true);
  });
});

describe("Delete", () => {
  it("says what goes with it and what it stops, waits for the ID, deletes, and goes to the tenant", async () => {
    const a = show();
    await choose("Delete");
    const dialog = screen.getByRole("dialog");
    await within(dialog).findByText(/2 containers, 1 disk, 1 endpoint service, anything else in it and every role held in it\./);
    expect(within(dialog).getByText(/can never be used again/)).toBeTruthy();
    expect(await within(dialog).findByText("1 machine is running or starting, and will be stopped.")).toBeTruthy();
    expect(within(dialog).getByText("hangar delete project web")).toBeTruthy();
    const del = within(dialog).getByRole("button", { name: "Delete" }) as HTMLButtonElement;
    fireEvent.change(within(dialog).getByLabelText("Name, to confirm"), { target: { value: "Web" } });
    expect(del.disabled).toBe(true);
    fireEvent.change(within(dialog).getByLabelText("Name, to confirm"), { target: { value: "web" } });
    expect(del.disabled).toBe(false);
    fireEvent.click(del);
    await waitFor(() => expect(navigate).toHaveBeenCalledWith({ to: "/tenants/$tenant", params: { tenant: "acme" } }));
    expect((a.requests.find((c) => c.method === "DeleteProject")!.request as DeleteProjectRequest).name).toBe("web");
  });

  it("holds the delete back while its machines are read, and says when they could not be", async () => {
    show({ machines: "never" });
    await choose("Delete");
    const dialog = screen.getByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name, to confirm"), { target: { value: "web" } });
    expect(within(dialog).getByText("Reading which of its machines are running…")).toBeTruthy();
    expect((within(dialog).getByRole("button", { name: "Delete" }) as HTMLButtonElement).disabled).toBe(true);
    cleanup();
    show({ machines: new ConnectError("down", Code.Unavailable) });
    await choose("Delete");
    expect(await screen.findByText("Which of its machines are running could not be read: any that are, are stopped.")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Name, to confirm"), { target: { value: "web" } });
    expect((within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("asks nothing of what the project holds until it opens", async () => {
    const a = show();
    await screen.findByRole("button", { name: "More actions" });
    expect(a.calls).not.toContain("ListContainers");
    expect(a.calls).not.toContain("ListDisks");
  });
});

describe("holdingsText", () => {
  it("names the kinds held, then anything uncounted, then the roles", () => {
    const all = { Containers: 0, "Virtual machines": 0, Disks: 0, "File shares": 0, Networks: 0, "Security groups": 0, Addresses: 0, "Public endpoints": 0, "Port forwards": 0, Secrets: 0, "Service tokens": 0, "Custom images": 0, "Endpoint services": 0 };
    expect(holdingsText(all)).toBe("every role held in it");
    expect(holdingsText({ ...all, Disks: 1 })).toBe("1 disk and every role held in it");
    expect(holdingsText({ ...all, Containers: 2, Secrets: 1, Addresses: 3 })).toBe("2 containers, 3 addresses, 1 secret and every role held in it");
    expect(holdingsText({ ...all, Secrets: undefined })).toBe("anything in it and every role held in it");
  });
});
