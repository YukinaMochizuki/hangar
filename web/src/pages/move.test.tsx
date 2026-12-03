// @vitest-environment jsdom

// The Move to project page against an in-memory API: project web of tenant
// acme, with the stopped VM db (disk data, share files), the running VM
// build and the stopped container api, and projects prod and staging. The
// preview is MoveService.Move with validate_only, the move the same call
// naming its digest.

import type { MessageInitShape } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { ContainerRunState, ContainerService } from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import { MachinePhase, MachineService } from "@hangar/api/hangar/compute/v1alpha1/machine_pb";
import { VirtualMachineRunState, VirtualMachineService } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { AddressService } from "@hangar/api/hangar/network/v1alpha1/address_pb";
import { NetworkService } from "@hangar/api/hangar/network/v1alpha1/network_pb";
import { PortForwardService } from "@hangar/api/hangar/network/v1alpha1/port_forward_pb";
import { PublicEndpointService } from "@hangar/api/hangar/network/v1alpha1/public_endpoint_pb";
import { SecurityGroupService } from "@hangar/api/hangar/network/v1alpha1/security_group_pb";
import { DiskService } from "@hangar/api/hangar/storage/v1alpha1/disk_pb";
import { FileShareService } from "@hangar/api/hangar/storage/v1alpha1/file_share_pb";
import { MoveChangeType, MoveResponseSchema, MoveService, type MoveRequest } from "@hangar/api/hangar/tenancy/v1alpha1/move_pb";
import { ProjectService } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { TenantService } from "@hangar/api/hangar/tenancy/v1alpha1/tenant_pb";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { parseMoveName } from "@/lib/move";
import { MovePage } from "@/pages/move";
import { deferred, fakeApi, withApi } from "@/test/harness";

vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => vi.fn(),
  Link: (await import("@/test/fake-link")).FakeLink,
}));

beforeAll(() => {
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {} })) as unknown as typeof window.matchMedia;
});
afterEach(cleanup);

type Answer = MessageInitShape<typeof MoveResponseSchema>;
const obj = (kind: string, name: string) => ({ kind, name });

/** The preview of moving db and data: db's changes, its endpoint's URL to act on, and data. */
const dbPreview = (to = "prod", digest = "d1"): Answer => ({
  objects: [obj("VirtualMachine", "db"), obj("Disk", "data")],
  preview: digest,
  changes: [
    { object: obj("VirtualMachine", "db"), what: "project", oldValue: "web", newValue: to, type: MoveChangeType.MOVES_WITH },
    {
      object: obj("VirtualMachine", "db"),
      what: "DNS name",
      oldValue: "db.web.hangar.internal",
      newValue: `db.${to}.hangar.internal`,
      note: "Other machines reach it by its new name; the old one stops resolving.",
      type: MoveChangeType.CHANGED,
    },
    { object: obj("VirtualMachine", "db"), what: "IPv4 address of eth0", oldValue: "10.0.0.3/24", newValue: "10.0.0.3/24", note: "The same address.", type: MoveChangeType.KEPT },
    { object: obj("Machine", "vm-db"), what: "project", oldValue: "web", newValue: to, note: "The machine it runs as.", type: MoveChangeType.MOVES_WITH, owner: obj("VirtualMachine", "db") },
    { object: obj("PublicEndpoint", "db-web"), what: "project", oldValue: "web", newValue: to, type: MoveChangeType.MOVES_WITH, owner: obj("VirtualMachine", "db") },
    {
      object: obj("PublicEndpoint", "db-web"),
      what: "URL",
      oldValue: "https://db-web-web.hangarlab.dev",
      newValue: `https://db-web-${to}.hangarlab.dev`,
      note: "The old URL stops working for good.",
      type: MoveChangeType.CHANGED,
      owner: obj("VirtualMachine", "db"),
      actionRequired: true,
    },
    { object: obj("Disk", "data"), what: "project", oldValue: "web", newValue: to, note: "Nothing is copied.", type: MoveChangeType.MOVES_WITH },
  ],
});

/**
 * The API; move answers each Move call (the preview's and the move's),
 * every call recorded in api.requests.
 */
function moveApi(move: (req: MoveRequest) => Answer | Promise<Answer> = () => dbPreview()) {
  const meta = (name: string, project = "web") => ({ name, project, uid: `uid-${name}` });
  return fakeApi((r) => {
    r.service(ProjectService, {
      listProjects: async () => ({
        items: ["web", "prod", "staging"].map((name) => ({ metadata: { name }, spec: { tenant: "acme", displayName: name[0].toUpperCase() + name.slice(1) } })),
      }),
    });
    r.service(TenantService, { listTenants: async () => ({ items: [{ metadata: { name: "acme" }, spec: { displayName: "Acme" } }] }) });
    r.service(VirtualMachineService, {
      listVirtualMachines: async () => ({
        items: [
          { metadata: meta("db"), spec: { runState: VirtualMachineRunState.STOPPED, disks: [{ disk: "data" }], fileShares: [{ name: "files" }] } },
          { metadata: meta("build"), spec: { runState: VirtualMachineRunState.RUNNING } },
        ],
      }),
    });
    r.service(ContainerService, {
      listContainers: async () => ({ items: [{ metadata: meta("api"), spec: { image: "ghcr.io/acme/api:1.4", runState: ContainerRunState.STOPPED } }] }),
    });
    r.service(MachineService, {
      listMachines: async () => ({
        items: [
          { metadata: { ...meta("vm-db"), ownerReferences: [{ kind: "VirtualMachine", name: "db", controller: true }] }, status: { phase: MachinePhase.STOPPED } },
          { metadata: { ...meta("vm-build"), ownerReferences: [{ kind: "VirtualMachine", name: "build", controller: true }] }, status: { phase: MachinePhase.RUNNING } },
          { metadata: { ...meta("ct-api"), ownerReferences: [{ kind: "Container", name: "api", controller: true }] }, status: { phase: MachinePhase.STOPPED } },
        ],
      }),
    });
    r.service(DiskService, { listDisks: async () => ({ items: [{ metadata: meta("data"), spec: { size: "20Gi" } }] }) });
    r.service(FileShareService, { listFileShares: async () => ({ items: [{ metadata: meta("files"), spec: { size: "50Gi" } }] }) });
    r.service(AddressService, { listAddresses: async () => ({ items: [{ metadata: meta("db-ip"), spec: { target: { object: { case: "virtualMachine", value: "db" } } } }] }) });
    r.service(PublicEndpointService, { listPublicEndpoints: async () => ({ items: [] }) });
    r.service(PortForwardService, { listPortForwards: async () => ({ items: [] }) });
    r.service(NetworkService, {
      listNetworks: async (req) => ({
        items: [
          { metadata: { name: "default", project: req.project }, spec: { ipv4Cidr: "10.0.0.0/24" } },
          ...(req.project === "prod" ? [{ metadata: { name: "back", project: "prod" }, spec: { ipv4Cidr: "10.1.0.0/24" } }] : []),
        ],
      }),
    });
    r.service(SecurityGroupService, {
      listSecurityGroups: async (req) => ({ items: req.project === "prod" ? [{ metadata: { name: "db", project: "prod" }, spec: { network: "back" } }] : [] }),
    });
    r.service(MoveService, { move: async (req) => move(req) });
  });
}

type Api = ReturnType<typeof moveApi>;
const moves = (api: Api) => api.requests.filter((c) => c.method === "Move").map((c) => c.request as MoveRequest);
const previews = (api: Api) => moves(api).filter((m) => m.validateOnly);
const moved = (api: Api) => moves(api).filter((m) => !m.validateOnly);

/** The page, entered with the objects named picked, as the address names them ("virtualmachine/db"), on the target named. */
function show(api: Api, picked: string[] = [], initialTo?: string) {
  render(<MovePage project="web" picked={picked.flatMap((p) => parseMoveName(p) ?? [])} initialTo={initialTo} />, { wrapper: withApi(api, "web") });
}

/** Ticks the row of the object named, once the lists have loaded. */
async function pick(label: string) {
  fireEvent.click(await screen.findByRole("checkbox", { name: label }));
}

const moveButton = () => screen.getByRole("button", { name: /^Move( \d+ objects?)?( to \w+)?$/ }) as HTMLButtonElement;

describe("Move to project", () => {
  it("previews what is picked, with the target, the dependents and where an interface and a share's network land", async () => {
    const api = moveApi();
    show(api);
    fireEvent.click(await screen.findByRole("radio", { name: "prod" }));
    await pick("virtual machine db");
    await pick("disk data");
    await pick("file share files");
    fireEvent.click(screen.getByRole("checkbox", { name: /Move what points at them with them/ }));
    fireEvent.change(await screen.findByRole("combobox", { name: "Network for db eth0" }), { target: { value: "back" } });
    fireEvent.click(within(screen.getByRole("group", { name: "Security groups for db eth0" })).getByRole("checkbox", { name: "db" }));
    fireEvent.change(screen.getByRole("combobox", { name: "Network for files network default" }), { target: { value: "back" } });
    await waitFor(() => expect(previews(api).at(-1)?.fileShareNetworks.length).toBe(1));
    const req = previews(api).at(-1)!;
    expect(req).toMatchObject({ sourceProject: "web", targetProject: "prod", validateOnly: true, recreateDependents: true, preview: "" });
    expect(req.objects.map((o) => `${o.kind}/${o.name}`)).toEqual(["VirtualMachine/db", "Disk/data", "FileShare/files"]);
    expect(req.interfaces.map((i) => ({ m: i.machine?.name, i: i.interface, n: i.network, g: i.securityGroups }))).toEqual([{ m: "db", i: "eth0", n: "back", g: ["default", "db"] }]);
    expect(req.fileShareNetworks.map((s) => `${s.fileShare}:${s.network}=${s.targetNetwork}`)).toEqual(["files:default=back"]);
    // The same, as the CLI takes it.
    expect(screen.getByText(/hangar move /).textContent).toBe(
      "$ hangar move vm/db dk/data fs/files --to prod -p web --interface vm/db:eth0=back:default,db --share-network files:default=back --recreate-dependents",
    );
  });

  it("asks only once the selection rests, and shows the answer to the latest", async () => {
    const api = moveApi((req) => dbPreview(req.targetProject));
    show(api, ["virtualmachine/db", "disk/data"]);
    fireEvent.click(await screen.findByRole("radio", { name: "staging" }));
    fireEvent.click(screen.getByRole("radio", { name: "prod" }));
    expect(await screen.findByText("db.prod.hangar.internal")).toBeTruthy();
    expect(previews(api).map((r) => r.targetProject)).toEqual(["prod"]);
  });

  it("opens with the object it was entered from picked, and a running machine named not picked, saying why", async () => {
    const api = moveApi();
    show(api, ["virtualmachine/db", "virtualmachine/build"], "prod");
    await waitFor(() => expect(previews(api).length).toBe(1));
    expect(previews(api)[0].objects.map((o) => o.name)).toEqual(["db"]);
    expect((screen.getByRole("checkbox", { name: "virtual machine db" }) as HTMLInputElement).checked).toBe(true);
    const build = screen.getByRole("checkbox", { name: "virtual machine build" }) as HTMLInputElement;
    expect(build.checked || !build.disabled).toBe(false);
    // The reason is the checkbox's description, for whoever cannot see the row.
    expect(document.getElementById(build.getAttribute("aria-describedby") ?? "")?.textContent).toBe("Running; a machine moves only once stopped.");
  });

  it("states what is refused and moves nothing", async () => {
    const api = moveApi(() => ({ refusals: ["disk data is used by virtual machine db, which is not in the move: name it too"] }));
    show(api, ["disk/data"], "prod");
    expect(await screen.findByText(/Disk data is used by virtual machine db/)).toBeTruthy();
    expect(moveButton().disabled).toBe(true);
    // Sent anyway, as Enter in a field would: still nothing, given the time a call takes to arrive.
    fireEvent.submit(moveButton().closest("form")!);
    await new Promise((r) => setTimeout(r, 100));
    expect(moved(api)).toEqual([]);
  });

  it("folds each note but what the user must act on, which is whole, in place and in You must", async () => {
    const api = moveApi();
    show(api, ["virtualmachine/db", "disk/data"], "prod");
    await screen.findByText("db.prod.hangar.internal");
    expect(screen.queryByText(/Other machines reach it by its new name/)).toBeNull();
    expect(screen.getAllByText("The old URL stops working for good.")).toHaveLength(2);
    const must = screen.getAllByText("You must").find((e) => e.closest("[role=status]"))!.closest("[role=status]") as HTMLElement;
    expect(within(must).getByText("db-web")).toBeTruthy();
    const toggles = screen.getAllByRole("button", { name: "Note" });
    expect(toggles[0].getAttribute("aria-expanded")).toBe("false");
    // It controls the note only while the note is there.
    expect(toggles[0].hasAttribute("aria-controls")).toBe(false);
    fireEvent.click(toggles[0]);
    expect(screen.getByText(/Other machines reach it by its new name/)).toBeTruthy();
    expect(document.getElementById(toggles[0].getAttribute("aria-controls") ?? "")?.textContent).toMatch(/Other machines reach it/);
  });

  it("moves what the preview said, naming its digest, then shows what moved and what the user must do", async () => {
    let answer = dbPreview();
    const api = moveApi(() => answer);
    show(api, ["virtualmachine/db", "disk/data"], "prod");
    await screen.findByText("db.prod.hangar.internal");
    await waitFor(() => expect(moveButton().disabled).toBe(false));
    answer = dbPreview("prod", "");
    fireEvent.click(moveButton());
    expect(await screen.findByRole("heading", { name: "Moved to prod" })).toBeTruthy();
    expect(moved(api)).toHaveLength(1);
    expect(moved(api)[0]).toMatchObject({ preview: "d1", targetProject: "prod" });
    expect(screen.getByText("You must")).toBeTruthy();
    expect(screen.getByRole("link", { name: "db" }).getAttribute("href")).toBe("/projects/prod/vms/db");
    expect(screen.getByRole("link", { name: "data" }).getAttribute("href")).toBe("/projects/prod/disks/data");
  });

  it("says nothing moved when something changed since the preview, and previews again", async () => {
    const api = moveApi((req) => {
      if (!req.validateOnly) throw new ConnectError("nothing moved: something the move reads changed since its preview", Code.Aborted);
      return dbPreview("prod", `d${previews(api).length}`);
    });
    show(api, ["virtualmachine/db", "disk/data"], "prod");
    await screen.findByText("db.prod.hangar.internal");
    await waitFor(() => expect(moveButton().disabled).toBe(false));
    fireEvent.click(moveButton());
    expect(await screen.findByText("Nothing moved: something changed since the preview")).toBeTruthy();
    await waitFor(() => expect(previews(api).length).toBe(2));
    expect(screen.queryByRole("heading", { name: "Moved to prod" })).toBeNull();
    expect(moved(api)).toHaveLength(1);
    // The next move names the new preview.
    await waitFor(() => expect(moveButton().disabled).toBe(false));
    fireEvent.click(moveButton());
    await waitFor(() => expect(moved(api)).toHaveLength(2));
    expect(moved(api)[1].preview).toBe("d2");
  });

  it("shows the API's refusal of the preview, such as a missing permission", async () => {
    const api = moveApi(() => {
      throw new ConnectError("the caller may not delete disks in project web", Code.PermissionDenied);
    });
    show(api, ["disk/data"], "prod");
    expect(await screen.findByText("The preview failed")).toBeTruthy();
    expect(screen.getByText(/may not delete disks in project web/)).toBeTruthy();
    expect(moveButton().disabled).toBe(true);
  });

  it("keeps every control off while the move is in flight, and shows what it moved", async () => {
    const done = deferred<Answer>();
    const api = moveApi((req) => (req.validateOnly ? dbPreview() : done.promise));
    show(api, ["virtualmachine/db", "disk/data"], "prod");
    await screen.findByText("db.prod.hangar.internal");
    await waitFor(() => expect(moveButton().disabled).toBe(false));
    fireEvent.click(moveButton());
    await waitFor(() => expect(moved(api)).toHaveLength(1));
    const api_ = screen.getByRole("checkbox", { name: "container api" }) as HTMLInputElement;
    // Off as the browser has them, by the fieldset round them.
    expect(api_.matches(":disabled")).toBe(true);
    expect(screen.getByRole("checkbox", { name: /Move what points at them with them/ }).matches(":disabled")).toBe(true);
    expect(screen.getByRole("radio", { name: "staging" }).matches(":disabled")).toBe(true);
    expect(screen.getByRole("combobox", { name: "Network for db eth0" }).matches(":disabled")).toBe(true);
    // jsdom lets a click through a disabled fieldset, as a browser does not: it stands for a change made
    // anyway, which must not drop the move's answer.
    fireEvent.click(api_);
    done.resolve(dbPreview("prod", ""));
    expect(await screen.findByRole("heading", { name: "Moved to prod" })).toBeTruthy();
    expect(screen.getAllByText("You must").length).toBeGreaterThan(0);
    expect(screen.getAllByText("The old URL stops working for good.").length).toBeGreaterThan(0);
  });

  it("keeps Move off until the preview answers the choices as they are, then names the new preview", async () => {
    const answers: ReturnType<typeof deferred<Answer>>[] = [];
    const api = moveApi((req) => {
      if (!req.validateOnly) return dbPreview("prod", "");
      const d = deferred<Answer>();
      answers.push(d);
      return d.promise;
    });
    show(api, ["virtualmachine/db", "disk/data"], "prod");
    await waitFor(() => expect(answers).toHaveLength(1));
    answers[0].resolve(dbPreview("prod", "d1"));
    await waitFor(() => expect(moveButton().disabled).toBe(false));
    // A new pick: off while it rests,
    fireEvent.click(screen.getByRole("checkbox", { name: "file share files" }));
    expect(moveButton().disabled).toBe(true);
    fireEvent.submit(moveButton().closest("form")!);
    // while its preview is asked, the last answer faded,
    await waitFor(() => expect(answers).toHaveLength(2));
    expect(moveButton().disabled).toBe(true);
    expect(screen.getByText("db.prod.hangar.internal").closest("[aria-busy=true]")).not.toBeNull();
    fireEvent.submit(moveButton().closest("form")!);
    await new Promise((r) => setTimeout(r, 100));
    expect(moved(api)).toEqual([]);
    // and on once it answers, the move naming the new preview.
    answers[1].resolve(dbPreview("prod", "d2"));
    await waitFor(() => expect(moveButton().disabled).toBe(false));
    fireEvent.click(moveButton());
    await waitFor(() => expect(moved(api)).toHaveLength(1));
    expect(moved(api)[0].preview).toBe("d2");
    expect(moved(api)[0].objects.map((o) => o.name)).toEqual(["db", "data", "files"]);
  });

  it("asks the source's lists again once moved", async () => {
    const api = moveApi();
    show(api, ["virtualmachine/db", "disk/data"], "prod");
    await screen.findByText("db.prod.hangar.internal");
    await waitFor(() => expect(moveButton().disabled).toBe(false));
    const listed = (m: string) => api.calls.filter((c) => c === m).length;
    const before = { disks: listed("ListDisks"), vms: listed("ListVirtualMachines"), shares: listed("ListFileShares") };
    fireEvent.click(moveButton());
    await screen.findByRole("heading", { name: "Moved to prod" });
    await waitFor(() => {
      expect(listed("ListDisks")).toBeGreaterThan(before.disks);
      expect(listed("ListVirtualMachines")).toBeGreaterThan(before.vms);
      expect(listed("ListFileShares")).toBeGreaterThan(before.shares);
    });
  });

  it("links in the result only what is in the target, and counts only what moved with them", async () => {
    const answer: Answer = {
      preview: "d1",
      changes: [
        { object: obj("Container", "api"), what: "project", oldValue: "web", newValue: "prod", type: MoveChangeType.MOVES_WITH },
        { object: obj("Secret", "regcred"), what: "secret regcred", type: MoveChangeType.MISSING, owner: obj("Container", "api"), note: "Neither has it." },
      ],
    };
    const api = moveApi(() => answer);
    show(api, ["container/api"], "prod");
    await screen.findByText("is missing in both projects");
    await waitFor(() => expect(moveButton().disabled).toBe(false));
    fireEvent.click(moveButton());
    await screen.findByRole("heading", { name: "Moved to prod" });
    expect(screen.getByRole("link", { name: "api" }).getAttribute("href")).toBe("/projects/prod/containers/api");
    expect(screen.queryByRole("link", { name: "regcred" })).toBeNull();
    expect(screen.getByText("regcred")).toBeTruthy();
    expect(screen.getByText(/moved from project/).textContent).toBe("1 object moved from project web.");
  });

  it("keeps an interface in a security group: the last one ticked cannot be taken off", async () => {
    const api = moveApi();
    show(api, ["virtualmachine/db"], "prod");
    const groups = await screen.findByRole("group", { name: "Security groups for db eth0" });
    const def = within(groups).getByRole("checkbox", { name: "default" });
    fireEvent.click(def);
    expect(def.getAttribute("aria-checked")).toBe("true");
    await waitFor(() => expect(previews(api).length).toBeGreaterThan(0));
    await new Promise((r) => setTimeout(r, 400));
    expect(previews(api).at(-1)!.interfaces).toEqual([]);
    expect(screen.getByText(/hangar move /).textContent).not.toMatch(/--interface/);
  });
});

