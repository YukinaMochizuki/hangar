// @vitest-environment jsdom

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError, type ConnectRouter } from "@connectrpc/connect";
import { ContainerSchema, ContainerService, RestartPolicy, type Container } from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import { MachineService } from "@hangar/api/hangar/compute/v1alpha1/machine_pb";
import { MachineSizeSchema, MachineSizeService, type MachineSize } from "@hangar/api/hangar/compute/v1alpha1/machine_size_pb";
import {
  VirtualMachineSchema,
  VirtualMachineService,
  type VirtualMachine,
} from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { NetworkService } from "@hangar/api/hangar/network/v1alpha1/network_pb";
import { PortForwardService, Protocol, type ApplyPortForwardRequest, type PortForward } from "@hangar/api/hangar/network/v1alpha1/port_forward_pb";
import { SecurityGroupService } from "@hangar/api/hangar/network/v1alpha1/security_group_pb";
import { DiskSchema, DiskService, type Disk } from "@hangar/api/hangar/storage/v1alpha1/disk_pb";
import { FileShareSchema, FileShareService, type FileShare } from "@hangar/api/hangar/storage/v1alpha1/file_share_pb";
import { ImageSchema, ImageService, type Image } from "@hangar/api/hangar/storage/v1alpha1/image_pb";
import { ProjectService } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { BillingAccountService, BillingType } from "@hangar/api/hangar/billing/v1alpha1/billing_account_pb";
import { PriceListService } from "@hangar/api/hangar/billing/v1alpha1/price_list_pb";
import { TenantService } from "@hangar/api/hangar/tenancy/v1alpha1/tenant_pb";
import { AccountService } from "@hangar/api/hangar/iam/v1alpha1/account_pb";
import { SecretSchema, SecretService, SecretType, type Secret } from "@hangar/api/hangar/secrets/v1alpha1/secret_pb";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createdKey, isJustCreated } from "@/lib/just-created";
import { CreateMachine } from "@/pages/create-machine";
import { deferred, fakeApi, never, withApi } from "@/test/harness";

const navigate = vi.fn();
vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => navigate,
  // The top bar's crumbs are links; the page is rendered without a router.
  Link: ({ children, className }: { children: ReactNode; className?: string }) => <a className={className}>{children}</a>,
}));

const container = (name: string) => create(ContainerSchema, { metadata: { name, project: "demo" }, spec: { image: "nginx:1" } });
const vm = (name: string) => create(VirtualMachineSchema, { metadata: { name, project: "demo" }, spec: {} });

/** A made-up size; a platform's real sizes are its administrator's. */
const size = (name: string, displayName: string, cpu: string, memory: string, disk: string, order: number, cpuBaseline = 0) =>
  create(MachineSizeSchema, { metadata: { name }, spec: { displayName, cpu, memory, disk, order, cpuBaseline } });

/** Listed out of order, as the API lists them by name. */
const madeUpSizes = [
  size("l", "L", "4", "8Gi", "40Gi", 30),
  size("s", "S", "1", "2Gi", "10Gi", 10),
  size("m", "M", "2", "4Gi", "20Gi", 20),
  size("xs", "XS", "1", "512Mi", "5Gi", 0),
];

type Fake = {
  /** Answers ListContainers; the test may change it between calls. */
  containers: () => Promise<{ items: Container[] }>;
  vms?: () => Promise<{ items: VirtualMachine[] }>;
  /** Names that exist although the list lacked them, made in between. */
  existing?: string[];
  /** What every apply fails with, when set. */
  fail?: ConnectError;
  /** The platform's sizes; four made-up ones unless set. The test may change it between calls. */
  sizes?: MachineSize[];
  /** Makes ListMachineSizes fail; the test may clear it between calls. */
  sizesFail?: boolean;
  /** Answers ListMachineSizes instead, when set. */
  sizesAnswer?: () => Promise<{ items: MachineSize[] }>;
  /** The project's limits and usage; none unless set. */
  quota?: {
    limits: { cpu?: string; memory?: string; disk?: string; memoryLimitPercent?: number; cpuLimitPercent?: number };
    usage: { cpu?: string; memory?: string; disk?: string; memoryCeiling?: string };
  };
  /** The tenant's billing account's type; it has none unless set. */
  billing?: BillingType;
  /** The prices of the account's price list, in TWD, in effect since 2026-01-01; none unless set. */
  prices?: { cpu?: string; cpuBurstable20?: string; cpuBurstable40?: string; memory?: string };
  /** The percent of its memory a burstable machine is reserved, as WhoAmI says it; 0, no host memory pool, unless set. */
  hostPool?: number;
  /** The platform's images; debian-13, of no stated smallest disk, unless set. */
  images?: Image[];
  /** The project's disks, file shares and port forwards; none unless set. */
  disks?: Disk[];
  shares?: FileShare[];
  forwards?: PortForward[];
  /** What a port forward's apply fails with, when set. */
  forwardFail?: ConnectError;
  /** What TestPermissions answers held; unset, it is not served, so nothing is held. */
  perms?: string[];
  /** Answers ListSecrets; none unless set. */
  secrets?: () => Promise<{ items: Secret[] }>;
};

const catalogImage = (name: string, os: string, minDiskSize = "") => create(ImageSchema, { metadata: { name }, spec: { os, version: "13", minDiskSize } });

/** Applies as the API does: create-only refuses an existing name. */
function apply<T extends Container | VirtualMachine>(f: Fake, kind: string, obj: T | undefined, createOnly: boolean): { obj?: T; created: boolean } {
  const name = obj?.metadata?.name ?? "";
  if (f.fail) throw f.fail;
  const exists = f.existing?.includes(name) ?? false;
  if (exists && createOnly) throw new ConnectError(`${kind} ${name} already exists`, Code.AlreadyExists);
  return { obj, created: !exists };
}

/** An API with a project, a network, an image and what f says. */
function api(f: Fake) {
  return fakeApi((r: ConnectRouter) => {
    r.service(ContainerService, {
      listContainers: () => f.containers(),
      applyContainer: (req) => {
        const res = apply(f, "Container", req.container, req.createOnly);
        return { container: res.obj, created: res.created };
      },
    });
    r.service(VirtualMachineService, {
      listVirtualMachines: () => (f.vms ? f.vms() : { items: [] }),
      applyVirtualMachine: (req) => {
        const res = apply(f, "VirtualMachine", req.virtualMachine, req.createOnly);
        return { virtualMachine: res.obj, created: res.created };
      },
    });
    r.service(MachineService, { listMachines: () => ({ items: [] }) });
    r.service(MachineSizeService, {
      listMachineSizes: () => {
        if (f.sizesAnswer) return f.sizesAnswer();
        if (f.sizesFail) throw new ConnectError("the apiserver is unavailable", Code.Unavailable);
        return { items: f.sizes ?? madeUpSizes };
      },
    });
    r.service(ProjectService, {
      getProject: () => ({ project: { metadata: { name: "demo" }, spec: { tenant: "acme" }, status: f.quota ?? { limits: {}, usage: {} } } }),
      listProjects: () => ({ items: [] }),
    });
    r.service(TenantService, { listTenants: () => ({ items: [{ metadata: { name: "acme" }, spec: { displayName: "Acme" } }] }) });
    r.service(AccountService, {
      whoAmI: () => ({ type: "user", member: true, burstableMemoryReservedPercent: f.hostPool ?? 0 }),
      testPermissions: (req) => {
        if (!f.perms) throw new ConnectError("not served", Code.Unimplemented);
        return { permissions: req.permissions.filter((p) => f.perms!.includes(p)) };
      },
    });
    r.service(SecretService, { listSecrets: () => (f.secrets ? f.secrets() : { items: [] }) });
    r.service(BillingAccountService, {
      getBillingAccount: () => {
        if (f.billing === undefined) throw new ConnectError("no billing account", Code.NotFound);
        return { billingAccount: { metadata: { name: "acme" }, spec: { type: f.billing, currency: "TWD", priceList: f.prices ? "standard" : "" } } };
      },
    });
    r.service(PriceListService, {
      getPriceList: () => ({
        priceList: { metadata: { name: "standard" }, spec: { currency: "TWD", entries: [{ effectiveTime: { seconds: 1767225600n }, prices: f.prices ?? {} }] } },
      }),
    });
    r.service(NetworkService, { listNetworks: () => ({ items: [{ metadata: { name: "default" }, spec: { ipv4Cidr: "10.0.0.0/24" } }] }) });
    r.service(SecurityGroupService, { listSecurityGroups: () => ({ items: [] }) });
    r.service(ImageService, { listImages: () => ({ items: f.images ?? [catalogImage("debian-13", "debian")] }) });
    r.service(DiskService, { listDisks: () => ({ items: f.disks ?? [] }) });
    r.service(FileShareService, { listFileShares: () => ({ items: f.shares ?? [] }) });
    r.service(PortForwardService, {
      listPortForwards: () => ({ items: f.forwards ?? [] }),
      applyPortForward: (req) => {
        if (f.forwardFail) throw f.forwardFail;
        return { portForward: req.portForward, created: true };
      },
      deletePortForward: () => ({}),
    });
  });
}

function fill(name: string, image = true) {
  if (image) fireEvent.change(screen.getByLabelText("Image"), { target: { value: "nginx:1" } });
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: name } });
}

const submitButton = () =>
  screen.getByRole("button", { name: /Create container|Create virtual machine|Loading names/ }) as HTMLButtonElement;

/** Submits the form as Enter would, whatever the button's state. */
const submit = () => fireEvent.submit(submitButton().closest("form")!);

const writeMethods = ["GetContainer", "ApplyContainer", "GetVirtualMachine", "ApplyVirtualMachine"];

/** The create's calls, with what they asked for. */
function writes(a: ReturnType<typeof api>) {
  return a.requests
    .filter((c) => writeMethods.includes(c.method))
    .map((c) => {
      const r = c.request as {
        project?: string;
        name?: string;
        container?: Container;
        virtualMachine?: VirtualMachine;
        createOnly?: boolean;
      };
      const meta = r.container?.metadata ?? r.virtualMachine?.metadata;
      return { method: c.method, project: r.project ?? meta?.project, name: r.name ?? meta?.name, createOnly: r.createOnly };
    });
}

/** The resources the create's Apply sent. */
function sentResources(a: ReturnType<typeof api>) {
  const apply = a.requests.find((c) => c.method === "ApplyContainer" || c.method === "ApplyVirtualMachine");
  const r = apply?.request as { container?: Container; virtualMachine?: VirtualMachine } | undefined;
  if (r?.container) return { ...r.container.spec?.resources };
  const root = r?.virtualMachine?.spec?.rootDisk?.source;
  return { ...r?.virtualMachine?.spec?.resources, disk: root?.case === "fromImage" ? root.value.size : undefined };
}

/**
 * Sends an allowed create of name and waits until it is done: the control
 * that a blocked submit before it sent nothing. Calls are recorded in the
 * order they are sent, and a blocked submit came first, so had it sent
 * anything, it would stand before this create's Apply.
 */
async function createAllowed(a: ReturnType<typeof api>, name: string) {
  fill(name);
  await waitFor(() => expect(submitButton().disabled).toBe(false));
  submit();
  await waitFor(() => expect(navigate).toHaveBeenCalled());
  expect(writes(a)).toEqual([{ method: "ApplyContainer", project: "demo", name, createOnly: true }]);
}

beforeEach(() => navigate.mockReset());
afterEach(cleanup);

describe("CreateMachine", () => {
  it("sends nothing while the project's containers load", async () => {
    const list = deferred<{ items: Container[] }>();
    const a = api({ containers: () => list.promise });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fill("web");
    await screen.findByText("Loading names…");
    expect(submitButton().disabled).toBe(true);
    submit();
    list.resolve({ items: [] });
    await createAllowed(a, "web");
  });

  it("says the list failed, and sends nothing", async () => {
    let containers = () => Promise.reject<{ items: Container[] }>(new ConnectError("the apiserver is unavailable", Code.Unavailable));
    const a = api({ containers: () => containers() });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fill("web");
    await screen.findByText("The list of the project's containers did not load");
    expect(screen.getByText("the apiserver is unavailable")).toBeTruthy();
    expect(submitButton().disabled).toBe(true);
    submit();
    // The list loads when asked again.
    containers = async () => ({ items: [] });
    await a.client.refetchQueries();
    await createAllowed(a, "web");
  });

  it("refuses a name the list holds", async () => {
    const a = api({ containers: async () => ({ items: [container("web")] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fill("web");
    // Under the name, and again by the button.
    await screen.findAllByText("A container named web exists in this project.");
    expect(submitButton().disabled).toBe(true);
    submit();
    await createAllowed(a, "api");
  });

  it("creates a name the list lacks with one create-only Apply, then shows the machine's page", async () => {
    const a = api({ containers: async () => ({ items: [container("web")] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    await createAllowed(a, "api");
    expect(navigate).toHaveBeenCalledWith({ to: "/projects/$project/containers/$name", params: { project: "demo", name: "api" } });
    // The page it opens plays the machine's arrival once.
    expect(isJustCreated(createdKey("demo", "Container", "api"))).toBe(true);
  });

  it("creates a VM with one create-only Apply", async () => {
    const a = api({ containers: async () => ({ items: [] }), vms: async () => ({ items: [vm("web")] }) });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    await screen.findByText("debian");
    fill("box", false);
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    expect(writes(a)).toEqual([{ method: "ApplyVirtualMachine", project: "demo", name: "box", createOnly: true }]);
    expect(navigate).toHaveBeenCalledWith({ to: "/projects/$project/vms/$name", params: { project: "demo", name: "box" } });
    expect(isJustCreated(createdKey("demo", "VirtualMachine", "box"))).toBe(true);
  });

  it("says a container made since the list loaded holds the name, when the API refuses it", async () => {
    const a = api({ containers: async () => ({ items: [] }), existing: ["api"] });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fill("api");
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await screen.findByText("Creating the container failed");
    expect(screen.getByText("A container named api exists in this project.")).toBeTruthy();
    expect(screen.queryByText("Container api already exists")).toBeNull();
    expect(writes(a)).toEqual([{ method: "ApplyContainer", project: "demo", name: "api", createOnly: true }]);
    expect(navigate).not.toHaveBeenCalled();
  });

  it("shows any other refusal as the API gave it", async () => {
    const a = api({ containers: async () => ({ items: [] }), fail: new ConnectError("quota exceeded for cpu", Code.ResourceExhausted) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fill("api");
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await screen.findByText("Creating the container failed");
    expect(screen.getByText("quota exceeded for cpu")).toBeTruthy();
    expect(navigate).not.toHaveBeenCalled();
  });

  it("offers the command that does what the form does", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fill("api");
    const lines = () => Array.from(document.querySelectorAll("pre > div"), (e) => e.textContent);
    await waitFor(() => expect(lines()).toContain("$ hangar apply --create-only -p demo -f api.yaml"));
  });

  it("says a VM made since the list loaded holds the name, when the API refuses it", async () => {
    const a = api({ containers: async () => ({ items: [] }), existing: ["box"] });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    await screen.findByText("debian");
    fill("box", false);
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await screen.findByText("Creating the virtual machine failed");
    expect(screen.getByText("A virtual machine named box exists in this project.")).toBeTruthy();
    expect(navigate).not.toHaveBeenCalled();
  });

  it("offers the platform's sizes, by their order, and sends the one chosen", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" />, { wrapper: withApi(a) });
    const cards = await screen.findAllByRole("radio", { name: /^Size / });
    expect(cards.map((c) => c.getAttribute("aria-label"))).toEqual(["Size XS", "Size S", "Size M", "Size L", "Size Custom"]);
    // None asked for: the first is chosen.
    expect(cards[0].getAttribute("aria-checked")).toBe("true");
    fireEvent.click(screen.getByRole("radio", { name: "Size M" }));
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "2", memory: "4Gi", disk: "20Gi" });
  });

  it("takes the size ?size= names, as a VM's resources and root disk", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="vm" size="l" />, { wrapper: withApi(a) });
    await screen.findByText("debian");
    await waitFor(() => expect(screen.getByRole("radio", { name: "Size L" }).getAttribute("aria-checked")).toBe("true"));
    fill("box", false);
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    expect(sentResources(a)).toMatchObject({ cpu: "4", memory: "8Gi", disk: "40Gi" });
  });

  it("chooses the first size when ?size= names one the platform does not list", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="xl" />, { wrapper: withApi(a) });
    await waitFor(() => expect(screen.getByRole("radio", { name: "Size XS" }).getAttribute("aria-checked")).toBe("true"));
  });

  it("with no size defined, offers a shape of one's own, and sends it", async () => {
    const f: Fake = { containers: async () => ({ items: [] }), sizes: [] };
    const a = api(f);
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    const cards = await screen.findAllByRole("radio", { name: /^Size / });
    expect(cards.map((c) => c.getAttribute("aria-label"))).toEqual(["Size Custom"]);
    expect(cards[0].getAttribute("aria-checked")).toBe("true");
    expect(memoryField().value).toBe("1");
    expect(cpuField().value).toBe("1");
    typeMemory("0.5");
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "1", memory: "512Mi", disk: "10Gi" });
  });

  it("says the sizes did not load, and sends nothing", async () => {
    const f: Fake = { containers: async () => ({ items: [] }), sizesFail: true };
    const a = api(f);
    render(<CreateMachine kind="container" />, { wrapper: withApi(a) });
    await screen.findByText("The machine sizes did not load");
    expect(screen.getByText("the apiserver is unavailable")).toBeTruthy();
    fill("api");
    expect(submitButton().disabled).toBe(true);
    submit();
    // The sizes load when asked again.
    f.sizesFail = false;
    await a.client.refetchQueries();
    await createAllowed(a, "api");
  });

  it("says the sizes are loading, and sends nothing until they are", async () => {
    const sizes = deferred<{ items: MachineSize[] }>();
    const a = api({ containers: async () => ({ items: [] }), sizesAnswer: () => sizes.promise });
    render(<CreateMachine kind="container" />, { wrapper: withApi(a) });
    fill("api");
    await screen.findByText(/The machine sizes are loading\./);
    expect(screen.queryAllByRole("radio", { name: /^Size / })).toEqual([]);
    expect(submitButton().disabled).toBe(true);
    submit();
    sizes.resolve({ items: madeUpSizes });
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "1", memory: "512Mi", disk: "5Gi" });
  });

  it("marks a size past the project's limits, and creates nothing of it", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: { cpu: "2" }, usage: { cpu: "0" } } });
    render(<CreateMachine kind="container" size="l" />, { wrapper: withApi(a) });
    const large = await screen.findByRole("radio", { name: "Size L" });
    await waitFor(() => expect(large.textContent).toContain("Over quota"));
    expect(screen.getByRole("radio", { name: "Size M" }).textContent).not.toContain("Over quota");
    expect(large.getAttribute("aria-checked")).toBe("true");
    fill("api");
    await screen.findByText("Over the project's vCPU limit");
    expect(screen.getAllByText((_, el) => el?.textContent === "L needs 4 vCPU; 2 vCPU of 2 vCPU is left.").length).toBeGreaterThan(0);
    expect(submitButton().disabled).toBe(true);
    submit();
    // A size within the limits creates, and nothing went before it.
    fireEvent.click(screen.getByRole("radio", { name: "Size M" }));
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "2", memory: "4Gi", disk: "20Gi" });
  });

  it("lets a CPU pool's vCPUs go past the cpu limit to its plan's percent of it", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: { cpu: "2", cpuLimitPercent: 200 }, usage: { cpu: "0" } } });
    render(<CreateMachine kind="container" size="l" />, { wrapper: withApi(a) });
    // 4 vCPUs of a limit of 2 at 200%: within it.
    const large = await screen.findByRole("radio", { name: "Size L" });
    fill("api");
    await createAllowed(a, "api");
    expect(large.textContent).not.toContain("Over quota");
    expect(sentResources(a)).toMatchObject({ cpu: "4" });
  });
});

const diskField = () => screen.getByLabelText("Disk, GiB") as HTMLInputElement;
const memoryField = () => screen.getByLabelText("Memory, GiB") as HTMLInputElement;
const cpuField = () => screen.getByLabelText("vCPUs, number") as HTMLInputElement;
/** The rulers, which a person drags. */
const memoryRuler = () => screen.getByRole("slider", { name: "Memory" }) as HTMLInputElement;
const cpuRuler = () => screen.getByRole("slider", { name: "vCPUs" }) as HTMLInputElement;
const typeMemory = (v: string) => fireEvent.change(memoryField(), { target: { value: v } });
const typeCPU = (v: string) => fireEvent.change(cpuField(), { target: { value: v } });

describe("CreateMachine's custom size", () => {
  it("starts from the size chosen before it, and sends the shape typed", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(screen.getByRole("radio", { name: "Size M" }).getAttribute("aria-checked")).toBe("true"));
    expect(screen.queryByLabelText("Memory, GiB")).toBeNull();
    fireEvent.click(screen.getByRole("radio", { name: "Size Custom" }));
    expect(screen.getByRole("radio", { name: "Size Custom" }).getAttribute("aria-checked")).toBe("true");
    expect(screen.getByRole("radio", { name: "Size M" }).getAttribute("aria-checked")).toBe("false");
    expect(memoryField().value).toBe("4");
    expect(cpuField().value).toBe("2");
    typeMemory("1.5");
    typeCPU("3");
    // 1.5 GiB allows 1 to 3 vCPUs: the ruler says the rest need more memory.
    expect(screen.getByText(/^4\+ need more memory$/)).toBeTruthy();
    expect(within(screen.getByRole("radio", { name: "Size Custom" })).getByText("3 vCPU · 1.5 GiB")).toBeTruthy();
    expect(manifest()).toContain("memory: 1536Mi");
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "3", memory: "1536Mi", disk: "20Gi" });
  });

  it("takes only a shape inside the rules: a value typed outside them is marked and not taken", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("radio", { name: "Size Custom" }));
    fill("api");
    // 2 GiB allows 1 to 4 vCPUs.
    typeCPU("8");
    expect(cpuField().getAttribute("aria-invalid")).toBe("true");
    expect(manifest()).toContain('cpu: "1"');
    typeMemory("0.3");
    expect(memoryField().getAttribute("aria-invalid")).toBe("true");
    expect(manifest()).toContain("memory: 2Gi");
    // Leaving a field shows the shape's value again.
    fireEvent.blur(memoryField());
    expect(memoryField().value).toBe("2");
    expect(memoryField().getAttribute("aria-invalid")).toBe("false");
    // The ruler cannot reach what the memory does not allow, and less memory takes the vCPUs down with it.
    typeCPU("4");
    fireEvent.change(cpuRuler(), { target: { value: "9" } });
    expect(cpuRuler().value).toBe("4");
    fireEvent.change(memoryRuler(), { target: { value: "2" } });
    expect(memoryField().value).toBe("1");
    expect(cpuField().value).toBe("2");
    // A memory off the stops is typed, and becomes a stop of its own.
    typeMemory("1.25");
    expect(memoryRuler().value).toBe("3");
    typeMemory("0.25");
    typeCPU("1");
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "1", memory: "256Mi" });
  });

  it("does not offer a size stored before the rules that breaks them", async () => {
    const a = api({ containers: async () => ({ items: [] }), sizes: [size("nano", "Nano", "1", "128Mi", "1Gi", 0), size("wide", "Wide", "8", "1Gi", "10Gi", 5), ...madeUpSizes] });
    render(<CreateMachine kind="container" size="nano" />, { wrapper: withApi(a) });
    const cards = await screen.findAllByRole("radio", { name: /^Size / });
    expect(cards.map((c) => c.getAttribute("aria-label"))).toEqual(["Size XS", "Size S", "Size M", "Size L", "Size Custom"]);
    // Asked for by name, it is not chosen: the first offered is.
    expect(cards[0].getAttribute("aria-checked")).toBe("true");
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "1", memory: "512Mi" });
  });

  it("goes back to a size when one is chosen", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("radio", { name: "Size Custom" }));
    typeCPU("9");
    fireEvent.click(screen.getByRole("radio", { name: "Size S" }));
    expect(screen.queryByLabelText("Memory, GiB")).toBeNull();
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "1", memory: "2Gi", disk: "10Gi" });
  });
});
/** The project's machines of the kind have loaded, so the button speaks for the form. */
const existingLoaded = () => screen.queryByText("Loading names…") === null;
const typeDisk = (v: string) => fireEvent.change(diskField(), { target: { value: v } });
/** The equivalent manifest, as the page shows it. */
const manifest = () => screen.getByText(/^apiVersion:/).textContent ?? "";
/** The VM's image, chosen in the form as a person does. */
const chooseImage = async (os: string) => fireEvent.click(await screen.findByRole("radio", { name: new RegExp(os) }));

describe("CreateMachine's disk", () => {
  it("defaults to the chosen size's disk and follows the size until it is edited", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(diskField().value).toBe("20"));
    // A size's disk is where the field starts; the least is the rules'.
    expect(screen.getByText("≥ 2 GiB")).toBeTruthy();
    fireEvent.click(screen.getByRole("radio", { name: "Size L" }));
    expect(diskField().value).toBe("40");
    typeDisk("50");
    fireEvent.click(screen.getByRole("radio", { name: "Size S" }));
    expect(diskField().value).toBe("50");
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "1", memory: "2Gi", disk: "50Gi" });
  });

  it("sends a raised disk as the container's resources.disk, and the manifest and summary show it", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(diskField().value).toBe("20"));
    typeDisk("25");
    expect(manifest()).toContain("disk: 25Gi");
    expect(screen.getByText(/25 GiB disk/)).toBeTruthy();
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "2", memory: "4Gi", disk: "25Gi" });
  });

  it("refuses a disk below 2 GiB in place, shows it as typed, and sends nothing; one below the size's is sent", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(diskField().value).toBe("20"));
    typeDisk("1");
    fill("api");
    await screen.findAllByText("A disk is at least 2 GiB; 1 GiB is less.");
    expect(manifest()).toContain("disk: 1Gi");
    expect(screen.getByText(/1 GiB disk/)).toBeTruthy();
    expect(diskField().getAttribute("aria-invalid")).toBe("true");
    await waitFor(() => expect(existingLoaded()).toBe(true));
    expect(submitButton().disabled).toBe(true);
    submit();
    typeDisk("15");
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ cpu: "2", memory: "4Gi", disk: "15Gi" });
  });

  it("refuses a disk that is not a whole number of GiB, and sends nothing", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(diskField().value).toBe("20"));
    for (const v of ["20.5", ""]) {
      typeDisk(v);
      fill("api");
      await screen.findAllByText("The disk is not a whole number of GiB.");
      expect(submitButton().disabled).toBe(true);
      submit();
    }
    typeDisk("21");
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ disk: "21Gi" });
  });

  it("sends a raised disk as the VM's rootDisk.fromImage.size, and the manifest shows it", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="vm" size="m" />, { wrapper: withApi(a) });
    await screen.findByText("debian");
    await waitFor(() => expect(diskField().value).toBe("20"));
    typeDisk("30");
    expect(manifest()).toContain("size: 30Gi");
    fill("box", false);
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    expect(sentResources(a)).toMatchObject({ cpu: "2", memory: "4Gi", disk: "30Gi" });
  });

  it("holds a VM's disk to its image's floor where it is above the size's, and says so", async () => {
    const a = api({
      containers: async () => ({ items: [] }),
      images: [catalogImage("debian-13", "debian"), catalogImage("ubuntu-24", "ubuntu", "30Gi")],
    });
    render(<CreateMachine kind="vm" size="m" />, { wrapper: withApi(a) });
    await chooseImage("ubuntu");
    await waitFor(() => expect(diskField().value).toBe("30"));
    expect(screen.getByText("≥ 30 GiB for ubuntu-24")).toBeTruthy();
    typeDisk("25");
    fill("box", false);
    await screen.findAllByText("The image ubuntu-24 needs a disk of at least 30 GiB; 25 GiB is less.");
    expect(manifest()).toContain("size: 25Gi");
    await waitFor(() => expect(existingLoaded()).toBe(true));
    expect(submitButton().disabled).toBe(true);
    submit();
    // Of an image with no floor above it, the rules' holds.
    await chooseImage("debian");
    expect(screen.getByText("≥ 2 GiB")).toBeTruthy();
    await chooseImage("ubuntu");
    typeDisk("30");
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    expect(writes(a)).toEqual([{ method: "ApplyVirtualMachine", project: "demo", name: "box", createOnly: true }]);
    expect(sentResources(a)).toMatchObject({ disk: "30Gi" });
  });

  it("states no disk on the size cards", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    const cards = await screen.findAllByRole("radio", { name: /^Size / });
    for (const c of cards) expect(c.textContent).not.toMatch(/disk/i);
  });

  it("warns of a disk past the project's limit by the field and the button, not on the size cards", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: { disk: "50Gi" }, usage: { disk: "10Gi" } } });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(diskField().value).toBe("20"));
    // A disk within the limit warns of nothing.
    typeDisk("40");
    fill("api");
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    expect(screen.queryByText(/Over/)).toBeNull();
    typeDisk("41");
    await screen.findByText("Over the project's disk limit");
    expect(screen.getAllByText((_, el) => el?.textContent === "The disk needs 41 GiB; 40 GiB of 50 GiB is left.").length).toBeGreaterThan(0);
    expect(screen.getByText("Over quota: 40 of 50 GiB left.")).toBeTruthy();
    for (const c of screen.getAllByRole("radio", { name: /^Size / })) expect(c.textContent).not.toContain("Over quota");
    expect(submitButton().disabled).toBe(true);
    submit();
    typeDisk("40");
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ disk: "40Gi" });
  });

  it("marks a size card by its own smallest disk, whatever disk is typed", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: { disk: "45Gi" }, usage: { disk: "10Gi" } } });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    const large = await screen.findByRole("radio", { name: "Size L" });
    await waitFor(() => expect(large.textContent).toContain("Over quota"));
    expect(screen.getByRole("radio", { name: "Size M" }).textContent).not.toContain("Over quota");
    typeDisk("30");
    expect(screen.getByRole("radio", { name: "Size M" }).textContent).not.toContain("Over quota");
    expect(large.textContent).toContain("Over quota");
  });

  it("marks a VM's size card by its image's floor where it is above the size's", async () => {
    const a = api({
      containers: async () => ({ items: [] }),
      images: [catalogImage("ubuntu-24", "ubuntu", "30Gi")],
      quota: { limits: { disk: "35Gi" }, usage: { disk: "10Gi" } },
    });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    const small = await screen.findByRole("radio", { name: "Size S" });
    await waitFor(() => expect(small.textContent).toContain("Over quota"));
  });
});

describe("CreateMachine's advanced section", () => {
  const sent = (a: ReturnType<typeof api>) =>
    (a.requests.find((c) => c.method === "ApplyContainer")?.request as { container?: Container } | undefined)?.container?.spec;

  it("is folded, and sends the image's own process unless it is opened and changed", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    const fold = screen.getByRole("button", { name: /Entrypoint, command, restart, environment/ });
    expect(fold.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByLabelText(/^Entrypoint/)).toBeNull();
    await createAllowed(a, "api");
    const spec = sent(a);
    expect(spec?.command).toEqual([]);
    expect(spec?.args).toEqual([]);
    expect(spec?.env).toEqual([]);
    expect(spec?.restartPolicy).toBe(RestartPolicy.UNSPECIFIED);
  });

  it("sends a command split as a shell splits it, the restart chosen and the environment", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(screen.getByRole("button", { name: /Entrypoint, command, restart, environment/ }));
    fireEvent.change(screen.getByLabelText(/^Command/), { target: { value: `sh -c 'echo hi && sleep infinity'` } });
    fireEvent.click(screen.getByRole("radio", { name: /^on-failure/ }));
    fireEvent.click(screen.getByRole("button", { name: "Add variable" }));
    fireEvent.change(screen.getByLabelText("Variable 1 name"), { target: { value: "TZ" } });
    fireEvent.change(screen.getByLabelText("Variable 1 value"), { target: { value: "Asia/Taipei" } });
    // The words it splits into are shown under the field.
    expect(screen.getByText("echo hi && sleep infinity")).toBeTruthy();
    await createAllowed(a, "api");
    const spec = sent(a);
    expect(spec?.command).toEqual([]);
    expect(spec?.args).toEqual(["sh", "-c", "echo hi && sleep infinity"]);
    expect(spec?.restartPolicy).toBe(RestartPolicy.ON_FAILURE);
    expect(spec?.env.map((e) => [e.name, e.value])).toEqual([["TZ", "Asia/Taipei"]]);
  });

  it("refuses an unclosed quote and a variable named twice, and sends nothing", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(screen.getByRole("button", { name: /Entrypoint, command, restart, environment/ }));
    fireEvent.change(screen.getByLabelText(/^Entrypoint/), { target: { value: `"/bin/sh` } });
    fill("api");
    await screen.findByText("A double quote is not closed.");
    expect(submitButton().disabled).toBe(true);
    fireEvent.change(screen.getByLabelText(/^Entrypoint/), { target: { value: "/bin/sh" } });
    fireEvent.click(screen.getByRole("button", { name: "Add variable" }));
    fireEvent.click(screen.getByRole("button", { name: "Add variable" }));
    fireEvent.change(screen.getByLabelText("Variable 1 name"), { target: { value: "A" } });
    fireEvent.change(screen.getByLabelText("Variable 2 name"), { target: { value: "A" } });
    await screen.findByText(/The variable A is set twice/);
    expect(submitButton().disabled).toBe(true);
    submit();
    expect(writes(a)).toEqual([]);
  });

  it("is not offered for a virtual machine", () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    expect(screen.queryByRole("button", { name: /Entrypoint, command, restart, environment/ })).toBeNull();
  });
});

describe("CreateMachine's VM fields and port forwards", () => {
  const pg = create(DiskSchema, { metadata: { name: "pg-data", project: "demo" }, spec: { size: "5Gi" } });
  const media = create(FileShareSchema, { metadata: { name: "media", project: "demo" }, spec: { size: "5Gi", networks: ["default"] } });
  /** The calls of the create that write, in order. */
  const sent = (a: ReturnType<typeof api>) => a.requests.filter((c) => /^(Apply|Delete)/.test(c.method)).map((c) => c.method);
  const lastVM = (a: ReturnType<typeof api>) => (a.requests.find((c) => c.method === "ApplyVirtualMachine")!.request as { virtualMachine: VirtualMachine }).virtualMachine;

  it("sends a VM's data disks, file shares, SSH keys and user data", async () => {
    const a = api({ containers: async () => ({ items: [] }), disks: [pg], shares: [media] });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /Attach disk/ }));
    await screen.findByRole("option", { name: /^pg-data/ });
    fireEvent.change(screen.getByRole("combobox", { name: "Data disk 1" }), { target: { value: "pg-data" } });
    fireEvent.click(screen.getByRole("button", { name: /Add file share/ }));
    fireEvent.click(screen.getByRole("button", { name: "File share 1" }));
    fireEvent.click(await screen.findByRole("option", { name: /^media/ }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Read-only" }));
    // Folded until opened.
    expect(screen.queryByLabelText("SSH keys")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /cloud-init, hardware/ }));
    fireEvent.change(screen.getByLabelText("SSH keys"), { target: { value: "ssh-ed25519 AAAA me\n\n  ssh-ed25519 BBBB you  " } });
    fireEvent.change(screen.getByLabelText("User data"), { target: { value: "#cloud-config\n" } });
    fill("db", false);
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    const spec = lastVM(a).spec!;
    expect(spec.disks.map((d) => d.disk)).toEqual(["pg-data"]);
    expect(spec.fileShares.map((x) => [x.name, x.readOnly])).toEqual([["media", true]]);
    expect(spec.sshAuthorizedKeys).toEqual(["ssh-ed25519 AAAA me", "ssh-ed25519 BBBB you"]);
    expect(spec.userData).toBe("#cloud-config\n");
  });

  it("sends a VM's serial number and TPM, and turns cloud-init's fields off while a serial number is set", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /cloud-init, hardware/ }));
    expect((screen.getByLabelText("SSH keys") as HTMLTextAreaElement).disabled).toBe(false);
    fireEvent.change(screen.getByLabelText("Serial number"), { target: { value: "ARX-0042" } });
    expect((screen.getByLabelText("SSH keys") as HTMLTextAreaElement).disabled).toBe(true);
    expect((screen.getByLabelText("User data") as HTMLTextAreaElement).disabled).toBe(true);
    fireEvent.click(screen.getByRole("checkbox", { name: /^TPM 2\.0/ }));
    fill("win", false);
    expect(manifest()).toContain("serialNumber: ARX-0042");
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    const spec = lastVM(a).spec!;
    expect(spec.platform?.serialNumber).toBe("ARX-0042");
    expect(spec.tpm?.enabled).toBe(true);
  });

  it("sends neither a platform nor a TPM when they are left alone", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    await screen.findByRole("button", { name: /cloud-init, hardware/ });
    fill("db", false);
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    const spec = lastVM(a).spec!;
    expect(spec.platform).toBeUndefined();
    expect(spec.tpm).toBeUndefined();
  });

  it("refuses a serial number the apiserver would", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /cloud-init, hardware/ }));
    fireEvent.change(screen.getByLabelText("Serial number"), { target: { value: "ARX-é" } });
    fill("db", false);
    expect((await screen.findAllByText(/The serial number is not printable ASCII\./)).length).toBeGreaterThan(0);
    expect(submitButton().disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Serial number"), { target: { value: "s".repeat(65) } });
    expect((await screen.findAllByText(/The serial number is 65 bytes, at most 64\./)).length).toBeGreaterThan(0);
    submit();
    expect(sent(a)).toEqual([]);
  });

  it("refuses user data over 16 KiB, and a data disk row with no disk", async () => {
    const a = api({ containers: async () => ({ items: [] }), disks: [pg] });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /Attach disk/ }));
    fireEvent.click(screen.getByRole("button", { name: /cloud-init, hardware/ }));
    fireEvent.change(screen.getByLabelText("User data"), { target: { value: "x".repeat(16 * 1024 + 1) } });
    fill("db", false);
    expect(await screen.findByText(/User data is 16385 bytes, at most 16384\./)).toBeTruthy();
    expect(screen.getByText(/Data disk 1 has no disk\./)).toBeTruthy();
    expect(submitButton().disabled).toBe(true);
    submit();
    expect(sent(a)).toEqual([]);
  });

  it("makes the port forwards first, each named from the machine and port, then the machine", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /Add port forward/ }));
    fireEvent.change(screen.getByLabelText("Port of port forward 1"), { target: { value: "22" } });
    fireEvent.click(screen.getByRole("button", { name: /Add port forward/ }));
    fireEvent.click(within(screen.getByRole("radiogroup", { name: "Protocol of port forward 2" })).getByRole("radio", { name: "UDP" }));
    fireEvent.change(screen.getByLabelText("Port of port forward 2"), { target: { value: "53" } });
    fill("web");
    expect(manifest()).toContain("name: web-53-udp");
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    expect(sent(a)).toEqual(["ApplyPortForward", "ApplyPortForward", "ApplyContainer"]);
    const forwards = a.requests.filter((c) => c.method === "ApplyPortForward").map((c) => (c.request as ApplyPortForwardRequest));
    expect(forwards.every((r) => r.createOnly)).toBe(true);
    expect(forwards.map((r) => [r.portForward!.metadata!.name, r.portForward!.spec!.protocol, r.portForward!.spec!.targetPort, r.portForward!.spec!.target!.object.value])).toEqual([
      ["web-22", Protocol.TCP, 22, "web"],
      ["web-53-udp", Protocol.UDP, 53, "web"],
    ]);
  });

  it("deletes the forwards it made when the machine is then refused", async () => {
    const a = api({ containers: async () => ({ items: [] }), fail: new ConnectError("quota exceeded", Code.ResourceExhausted) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /Add port forward/ }));
    fireEvent.change(screen.getByLabelText("Port of port forward 1"), { target: { value: "22" } });
    fill("web");
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await screen.findByText(/quota exceeded/);
    expect(sent(a)).toEqual(["ApplyPortForward", "ApplyContainer", "DeletePortForward"]);
    expect(navigate).not.toHaveBeenCalled();
  });

  it("makes no machine when a forward is refused, and leaves none of its forwards", async () => {
    const a = api({ containers: async () => ({ items: [] }), forwardFail: new ConnectError("plan allows 5 port forwards", Code.ResourceExhausted) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /Add port forward/ }));
    fireEvent.change(screen.getByLabelText("Port of port forward 1"), { target: { value: "22" } });
    fill("web");
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await screen.findByText(/Creating port forward web-22 failed: .*plan allows 5 port forwards/);
    expect(sent(a)).toEqual(["ApplyPortForward"]);
  });

  it("refuses a row whose port is not one", async () => {
    const a = api({ containers: async () => ({ items: [] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /Add port forward/ }));
    fireEvent.change(screen.getByLabelText("Port of port forward 1"), { target: { value: "70000" } });
    fill("web");
    expect(await screen.findByText(/Port forward 1: 70000 is not a port/)).toBeTruthy();
    expect(submitButton().disabled).toBe(true);
    void a;
  });
});

describe("CreateMachine's memory in a pool", () => {
  // Acme's plan: 8 GiB, its machines' memory together up to 200% of it.
  const pooled = (usage: { memory?: string; memoryCeiling?: string } = {}) => ({
    limits: { memory: "8Gi", memoryLimitPercent: 200 },
    usage: { memory: "0", memoryCeiling: "0", ...usage },
  });
  const memoryChoice = () => screen.queryByRole("radiogroup", { name: "Memory" });
  const choose = (label: "Dedicated" | "Shared") => fireEvent.click(within(memoryChoice()!).getByRole("radio", { name: label }));

  it("offers no choice to a tenant without a pool, and sends no reservation", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: { memory: "8Gi", memoryLimitPercent: 100 }, usage: {} } });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await screen.findByRole("radio", { name: "Size M" });
    await createAllowed(a, "api");
    expect(memoryChoice()).toBeNull();
    expect(sentResources(a).memoryReserved).toBe("");
    // The billing account is still asked, for whether the CPU baseline is
    // offered (docs/decisions/cpu-credits.md); a tenant with none gets no choice.
    expect(screen.queryByRole("radiogroup", { name: "CPU" })).toBeNull();
    expect(sentResources(a).cpuBaseline ?? 0).toBe(0);
  });

  it("offers no choice to a tenant paying as it goes, whatever its plan", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: pooled(), billing: BillingType.PAY_AS_YOU_GO });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(a.calls).toContain("GetBillingAccount"));
    await createAllowed(a, "api");
    expect(memoryChoice()).toBeNull();
  });

  it("starts Dedicated, all of the memory reserved, and sends no reservation", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: pooled(), billing: BillingType.FIXED });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(memoryChoice()).not.toBeNull());
    expect(within(memoryChoice()!).getByRole("radio", { name: "Dedicated" }).getAttribute("aria-checked")).toBe("true");
    expect(screen.getByText("All 4 GiB reserved.")).toBeTruthy();
    await createAllowed(a, "api");
    expect(sentResources(a).memoryReserved).toBe("");
  });

  it("reserves memory ÷ the plan's percent when Shared, and says so in the summary and the manifest", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: pooled() });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(memoryChoice()).not.toBeNull());
    choose("Shared");
    expect(screen.getByText("2 GiB reserved, up to 4 GiB while Acme's other machines leave memory free.")).toBeTruthy();
    expect(screen.getByText("Shared memory, 2 GiB reserved")).toBeTruthy();
    expect(manifest()).toContain("memoryReserved: 2Gi");
    // Another size follows: 8 GiB reserves 4.
    fireEvent.click(screen.getByRole("radio", { name: "Size L" }));
    expect(screen.getByText("Shared memory, 4 GiB reserved")).toBeTruthy();
    fireEvent.click(screen.getByRole("radio", { name: "Size M" }));
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ memory: "4Gi", memoryReserved: "2Gi" });
  });

  it("takes a reservation typed in 256 MiB steps up to the memory, and sends nothing else", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: pooled() });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(memoryChoice()).not.toBeNull());
    choose("Shared");
    fireEvent.click(screen.getByRole("button", { name: "Change reserved memory" }));
    const field = screen.getByLabelText("Reserved memory, GiB") as HTMLInputElement;
    expect(field.value).toBe("2");
    fireEvent.change(field, { target: { value: "4.5" } });
    expect(screen.getAllByText("Reserved memory is at most the machine's memory.").length).toBeGreaterThan(0);
    fill("api");
    await waitFor(() => expect(submitButton().disabled).toBe(true));
    submit();
    fireEvent.change(field, { target: { value: "1.5" } });
    expect(screen.getByText("1.5 GiB reserved, up to 4 GiB while Acme's other machines leave memory free.")).toBeTruthy();
    await createAllowed(a, "api");
    expect(sentResources(a)).toMatchObject({ memory: "4Gi", memoryReserved: "1536Mi" });
  });

  it("counts a Shared size's reservation against the memory limit, and says so of a Dedicated one past it", async () => {
    // 6 of 8 GiB reserved: M Dedicated needs 4, Shared 2.
    const a = api({ containers: async () => ({ items: [] }), quota: pooled({ memory: "6Gi", memoryCeiling: "10Gi" }) });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(memoryChoice()).not.toBeNull());
    fill("api");
    await screen.findByText("Over the project's memory limit");
    expect(screen.getByText("Shared counts only its reserved 2 GiB.")).toBeTruthy();
    expect(screen.getByRole("radio", { name: "Size M" }).textContent).toContain("Over quota");
    choose("Shared");
    await waitFor(() => expect(screen.queryByText("Over the project's memory limit")).toBeNull());
    expect(screen.getByRole("radio", { name: "Size M" }).textContent).not.toContain("Over quota");
    await createAllowed(a, "api2");
    expect(sentResources(a)).toMatchObject({ memoryReserved: "2Gi" });
  });

  it("holds the memory of running machines to the plan's percent of the limit", async () => {
    // 14 of the 16 GiB the plan's 200% allows: M Shared reserves 2, but its 4 GiB do not fit.
    const a = api({ containers: async () => ({ items: [] }), quota: pooled({ memory: "4Gi", memoryCeiling: "14Gi" }) });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(memoryChoice()).not.toBeNull());
    choose("Shared");
    fill("api");
    expect(await screen.findByText("Over the project's shared memory limit")).toBeTruthy();
    expect(submitButton().disabled).toBe(true);
  });
});

describe("CreateMachine's size panel in a pool", () => {
  // What a standard size is to the tenant follows its pools
  // (docs/decisions/cpu-pool.md, docs/decisions/memory-pool.md); in a memory
  // pool the Dedicated or Shared choice under it speaks of the memory.
  const allYours = "All of its CPU and memory is yours, all the time.";
  const cpuPooled = "Its CPU comes from your plan's CPU pool.";
  const cpuPool = { cpu: "12", cpuLimitPercent: 200 };
  const memoryPool = { memory: "48Gi", memoryLimitPercent: 200 };
  // The panel under the cards, whichever of its texts it holds.
  const panel = () => screen.getByText((text, el) => el?.tagName === "DIV" && /^(All of its|Its CPU)/.test(text));
  const memoryChoice = () => screen.queryByRole("radiogroup", { name: "Memory" });
  const choose = (label: "Dedicated" | "Shared") => fireEvent.click(within(memoryChoice()!).getByRole("radio", { name: label }));

  it("says all of it is the tenant's own without a pool", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: { cpu: "12", memory: "48Gi" }, usage: {} }, billing: BillingType.FIXED });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await screen.findByRole("radio", { name: "Size M" });
    expect(panel().textContent).toBe(allYours);
  });

  it("in a CPU pool alone, says all of its memory is its own and its CPU comes from the plan's pool", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: cpuPool, usage: {} }, billing: BillingType.FIXED });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(panel().textContent).toBe(`All of its memory is yours. ${cpuPooled}`));
  });

  it("in a memory pool alone, says all of its CPU is its own, Dedicated or Shared", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: memoryPool, usage: {} }, billing: BillingType.FIXED });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(memoryChoice()).not.toBeNull());
    expect(panel().textContent).toBe("All of its CPU is yours, all the time.");
    choose("Shared");
    expect(panel().textContent).toBe("All of its CPU is yours, all the time.");
  });

  it("in both pools, says only that its CPU comes from the plan's pool, Dedicated or Shared", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: { ...cpuPool, ...memoryPool }, usage: {} }, billing: BillingType.FIXED });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(memoryChoice()).not.toBeNull());
    await waitFor(() => expect(panel().textContent).toBe(cpuPooled));
    choose("Shared");
    expect(panel().textContent).toBe(cpuPooled);
    expect(screen.queryByText(/is yours/)).toBeNull();
  });

  it("says the same of a custom size", async () => {
    const a = api({ containers: async () => ({ items: [] }), quota: { limits: cpuPool, usage: {} }, billing: BillingType.FIXED });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(panel().textContent).toContain(cpuPooled));
    fireEvent.click(screen.getByRole("radio", { name: "Size Custom" }));
    expect(panel().textContent).toBe(`All of its memory is yours. ${cpuPooled}`);
  });
});

describe("CreateMachine's burstable sizes", () => {
  // Burstable sizes are a series of their own, offered to a PAY_AS_YOU_GO
  // tenant alone (docs/decisions/cpu-credits.md).
  const sizes = [...madeUpSizes, size("b1", "B1", "1", "1Gi", "10Gi", 40, 20), size("b2", "B2", "2", "4Gi", "20Gi", 41, 40)];
  // The two series are tabs, Burstable's carrying what it saves at most.
  const tab = (name: "Standard" | "Burstable") => screen.queryByRole("radio", { name: new RegExp(`^${name}`) });
  const card = (label: string) => screen.queryByRole("radio", { name: `Size ${label}` });
  const prices = { cpu: "0.6", cpuBurstable20: "0.15", memory: "0.2" };

  it("shows a PAYG tenant the standard sizes, a tab to the burstable ones, and sends a burstable size's baseline", async () => {
    const a = api({ containers: async () => ({ items: [] }), sizes, billing: BillingType.PAY_AS_YOU_GO });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(tab("Burstable")).not.toBeNull());
    expect(tab("Standard")!.getAttribute("aria-checked")).toBe("true");
    expect(tab("Burstable")!.getAttribute("aria-checked")).toBe("false");
    expect(card("M")).not.toBeNull();
    expect(card("Custom")).not.toBeNull();
    expect(card("B1")).toBeNull();
    expect(screen.getByText("All of its CPU and memory is yours, all the time.")).toBeTruthy();
    fireEvent.click(tab("Burstable")!);
    expect(tab("Burstable")!.getAttribute("aria-checked")).toBe("true");
    expect(card("M")).toBeNull();
    expect(card("Custom")).toBeNull();
    expect(card("B1")!.getAttribute("aria-checked")).toBe("true");
    expect(card("B2")).not.toBeNull();
    expect(screen.getByText("Burstable, 20% baseline")).toBeTruthy();
    // The panel under the cards says what the chosen size may drop to.
    expect(screen.getByText(/^For apps that are mostly idle and sometimes busy/)).toBeTruthy();
    expect(screen.getByText("20% baseline when its CPU credits run out")).toBeTruthy();
    expect(screen.getByText("It earns CPU credits while idle, so short bursts run at full speed.")).toBeTruthy();
    // No size reserves less than its memory yet, so there is no memory line.
    expect(screen.queryByText(/guaranteed; the rest can be taken back/)).toBeNull();
    fireEvent.click(card("B2")!);
    expect(screen.getByText("40% baseline when its CPU credits run out")).toBeTruthy();
    fireEvent.click(card("B1")!);
    await createAllowed(a, "batch");
    expect(sentResources(a)).toMatchObject({ cpu: "1", memory: "1Gi", cpuBaseline: 20 });
  });

  it("goes back to the standard sizes, which send no baseline", async () => {
    const a = api({ containers: async () => ({ items: [] }), sizes, billing: BillingType.PAY_AS_YOU_GO });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    await waitFor(() => expect(tab("Burstable")).not.toBeNull());
    fireEvent.click(tab("Burstable")!);
    fireEvent.click(tab("Standard")!);
    expect(card("B1")).toBeNull();
    fireEvent.click(card("M")!);
    await createAllowed(a, "api");
    expect(sentResources(a).cpuBaseline ?? 0).toBe(0);
  });

  it("offers a FIXED tenant no burstable size and no tabs", async () => {
    const a = api({ containers: async () => ({ items: [] }), sizes, billing: BillingType.FIXED, prices });
    render(<CreateMachine kind="container" size="b1" />, { wrapper: withApi(a) });
    await waitFor(() => expect(a.calls).toContain("GetBillingAccount"));
    await screen.findByRole("radio", { name: "Size M" });
    expect(tab("Burstable")).toBeNull();
    expect(tab("Standard")).toBeNull();
    expect(card("B1")).toBeNull();
    // Nor any price: a FIXED tenant pays its plan.
    expect(screen.queryByText(/^TWD /)).toBeNull();
    expect(screen.queryByText("Price")).toBeNull();
    await createAllowed(a, "api");
    expect(sentResources(a).cpuBaseline ?? 0).toBe(0);
  });

  it("prices every card for a PAYG tenant a month, a missing burstable price at cpu's times its baseline, struck through at standard prices", async () => {
    const a = api({ containers: async () => ({ items: [] }), sizes, billing: BillingType.PAY_AS_YOU_GO, prices });
    render(<CreateMachine kind="container" size="m" />, { wrapper: withApi(a) });
    // M: (2 × 0.6 + 4 × 0.2) × 730.
    await waitFor(() => expect(within(card("M")!).getByText("TWD 1,460")).toBeTruthy());
    // XS: (1 × 0.6 + 0.5 × 0.2) × 730; a standard size has nothing struck through.
    expect(within(card("XS")!).getByText("TWD 511")).toBeTruthy();
    expect(card("XS")!.querySelector("s")).toBeNull();
    // The Summary: M's price a month, and an hour under it.
    expect(screen.getByText("Price")).toBeTruthy();
    expect(screen.getByText("2.00 / hour while running")).toBeTruthy();
    // Custom, once its shape is set, from M's: 2 vCPUs, 4 GiB.
    expect(within(card("Custom")!).queryByText(/^TWD /)).toBeNull();
    fireEvent.click(card("Custom")!);
    expect(within(card("Custom")!).getByText("TWD 1,460")).toBeTruthy();
    // B1 saves 56%, B2 36%: up to 50%, rounded down to tens.
    expect(within(tab("Burstable")!).getByText("up to 50% less")).toBeTruthy();
    fireEvent.click(tab("Burstable")!);
    // B1, its own 20% price: (1 × 0.15 + 1 × 0.2) × 730 = 255.5; at standard prices (0.6 + 0.2) × 730.
    expect(within(card("B1")!).getByText("TWD 256")).toBeTruthy();
    expect(within(card("B1")!).getByText("584", { selector: "s" })).toBeTruthy();
    // B2, no 40% price, so 0.6 × 0.4 = 0.24 a vCPU: (2 × 0.24 + 4 × 0.2) × 730; standard (2 × 0.6 + 4 × 0.2) × 730.
    expect(within(card("B2")!).getByText("TWD 934")).toBeTruthy();
    expect(within(card("B2")!).getByText("1,460", { selector: "s" })).toBeTruthy();
    // The Summary strikes B1's standard price through too.
    expect(screen.getByText("0.35 / hour while running")).toBeTruthy();
    expect(screen.getAllByText("584", { selector: "s" })).toHaveLength(2);
  });

  it("with the host memory pool on, says what memory a burstable size keeps for certain, and prices it at that", async () => {
    const a = api({ containers: async () => ({ items: [] }), sizes, billing: BillingType.PAY_AS_YOU_GO, prices, hostPool: 50 });
    render(<CreateMachine kind="container" size="b1" />, { wrapper: withApi(a) });
    await waitFor(() => expect(card("B1")?.getAttribute("aria-checked")).toBe("true"));
    // B1, 1 GiB, keeps 0.5 of it.
    await waitFor(() => expect(screen.getByText("0.5 GiB guaranteed; the rest can be taken back when the server is busy")).toBeTruthy());
    expect(screen.getByText("0.5 GiB memory guaranteed")).toBeTruthy();
    // Billed its 0.5 GiB: (1 × 0.15 + 0.5 × 0.2) × 730 = 182.5; at standard prices all of it, (0.6 + 0.2) × 730.
    expect(within(card("B1")!).getByText("TWD 183")).toBeTruthy();
    expect(within(card("B1")!).getByText("584", { selector: "s" })).toBeTruthy();
    expect(screen.getByText("0.25 / hour while running")).toBeTruthy();
    // B2, 4 GiB, keeps 2: (2 × 0.24 + 2 × 0.2) × 730 = 642.4.
    expect(within(card("B2")!).getByText("TWD 642")).toBeTruthy();
    expect(within(card("B2")!).getByText("1,460", { selector: "s" })).toBeTruthy();
    // B1 saves 68.75%, B2 56%: up to 60%.
    expect(within(tab("Burstable")!).getByText("up to 60% less")).toBeTruthy();
    fireEvent.click(card("B2")!);
    expect(screen.getByText("2 GiB guaranteed; the rest can be taken back when the server is busy")).toBeTruthy();
    expect(screen.getByText("2 GiB memory guaranteed")).toBeTruthy();
    // A standard size keeps all its memory, and says so.
    fireEvent.click(tab("Standard")!);
    fireEvent.click(card("M")!);
    expect(screen.queryByText(/guaranteed/)).toBeNull();
    expect(within(card("M")!).getByText("TWD 1,460")).toBeTruthy();
  });

  it("with the host memory pool off, has no memory line, and prices a burstable size all its memory", async () => {
    const a = api({ containers: async () => ({ items: [] }), sizes, billing: BillingType.PAY_AS_YOU_GO, prices, hostPool: 0 });
    render(<CreateMachine kind="container" size="b1" />, { wrapper: withApi(a) });
    await waitFor(() => expect(within(card("B1")!).getByText("TWD 256")).toBeTruthy());
    await waitFor(() => expect(a.calls).toContain("WhoAmI"));
    expect(screen.getByText("20% baseline when its CPU credits run out")).toBeTruthy();
    expect(screen.queryByText(/guaranteed/)).toBeNull();
  });

  it("opens on the burstable sizes when ?size= names one", async () => {
    const a = api({ containers: async () => ({ items: [] }), sizes, billing: BillingType.PAY_AS_YOU_GO });
    render(<CreateMachine kind="container" size="b2" />, { wrapper: withApi(a) });
    await waitFor(() => expect(card("B2")?.getAttribute("aria-checked")).toBe("true"));
    expect(card("M")).toBeNull();
  });
});

describe("CreateMachine's secrets", () => {
  const use = "secrets.secrets.use";
  const opaque = (name: string, keys: string[]) =>
    create(SecretSchema, { metadata: { name, project: "demo" }, spec: { type: SecretType.OPAQUE }, status: { keys, contentHmac: `hmac-${name}` } });
  // A registry login, answered with a value as no API answers one: it must still never be shown.
  const login = () =>
    create(SecretSchema, {
      metadata: { name: "ghcr", project: "demo" },
      spec: { type: SecretType.REGISTRY_AUTH, data: { ".dockerconfigjson": new TextEncoder().encode("hunter2-login") } },
      status: { keys: [".dockerconfigjson"] },
    });
  const leaky = () => {
    const s = opaque("db-creds", ["password", "url"]);
    s.spec!.data = { url: new TextEncoder().encode("hunter2-url") };
    return s;
  };
  const all = async () => ({ items: [leaky(), opaque("cf-tunnel", ["token"]), login()] });
  const sent = (a: ReturnType<typeof api>) =>
    (a.requests.find((c) => c.method === "ApplyContainer")?.request as { container?: Container } | undefined)?.container?.spec;
  const openFold = () => fireEvent.click(screen.getByRole("button", { name: /Entrypoint, command, restart, environment/ }));
  /** Switches a variable to a Secret's key, once the permission's answer has drawn the switch. */
  const fromSecret = async (i: number) =>
    fireEvent.click(within(await screen.findByRole("radiogroup", { name: `Variable ${i} takes` })).getByRole("radio", { name: "secret" }));
  const options = (label: string) => [...(screen.getByLabelText(label) as HTMLSelectElement).options].map((o) => o.value);
  /** The calls to SecretService: listing alone, never one that could answer a value. */
  const secretCalls = (a: ReturnType<typeof api>) => a.requests.filter((c) => /Secret/.test(c.method)).map((c) => c.method);

  it("sends an env var from a Secret's key as valueFrom, and a secret as spec.secrets, showing names and keys alone", async () => {
    const a = api({ containers: async () => ({ items: [] }), perms: [use], secrets: all });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    openFold();
    fireEvent.click(screen.getByRole("button", { name: "Add variable" }));
    fireEvent.change(screen.getByLabelText("Variable 1 name"), { target: { value: "DATABASE_URL" } });
    await fromSecret(1);
    // Only opaque Secrets are offered.
    await waitFor(() => expect(options("Variable 1 secret")).toEqual(["", "cf-tunnel", "db-creds"]));
    fireEvent.change(screen.getByLabelText("Variable 1 secret"), { target: { value: "db-creds" } });
    expect(options("Variable 1 key")).toEqual(["", "password", "url"]);
    expect(screen.queryByText("New opaque secret")).toBeNull();
    fireEvent.change(screen.getByLabelText("Variable 1 key"), { target: { value: "url" } });

    fireEvent.click(screen.getByRole("button", { name: "Add secret" }));
    const list = screen.getByRole("listbox", { name: "Source" });
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["cf-tunneltoken", "db-credspassword, url"]);
    fireEvent.click(within(list).getByRole("option", { name: /cf-tunnel/ }));
    fireEvent.change(screen.getByLabelText("Key"), { target: { value: "token" } });
    fireEvent.change(screen.getByLabelText("Target"), { target: { value: "tunnel-token" } });
    fireEvent.change(screen.getByLabelText("Mode"), { target: { value: "0440" } });
    expect(screen.getByText("/run/secrets/tunnel-token")).toBeTruthy();

    await createAllowed(a, "api");
    const spec = sent(a);
    expect(spec?.env.map((e) => ({ name: e.name, value: e.value, ref: e.valueFrom?.secretKeyRef && { ...e.valueFrom.secretKeyRef } }))).toEqual([
      { name: "DATABASE_URL", value: "", ref: expect.objectContaining({ name: "db-creds", key: "url" }) },
    ]);
    expect(spec?.secrets.map((s) => ({ source: s.source, target: s.target, key: s.key, mode: s.mode, uid: s.uid, gid: s.gid }))).toEqual([
      { source: "cf-tunnel", target: "tunnel-token", key: "token", mode: 0o440, uid: 0, gid: 0 },
    ]);
    expect(secretCalls(a).every((m) => m === "ListSecrets")).toBe(true);
    expect(document.body.textContent).not.toMatch(/hunter2/);
  });

  it("without secrets.secrets.use offers no Secret, and asks for none", async () => {
    const a = api({ containers: async () => ({ items: [] }), perms: [], secrets: all });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    await waitFor(() => expect(a.calls).toContain("TestPermissions"));
    openFold();
    fireEvent.click(screen.getByRole("button", { name: "Add variable" }));
    expect(screen.getByLabelText("Variable 1 value")).toBeTruthy();
    expect(screen.queryByRole("radiogroup", { name: "Variable 1 takes" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add secret" })).toBeNull();
    expect(screen.queryByText("spec.secrets")).toBeNull();
    expect(screen.queryByRole("button", { name: /environment, secrets/ })).toBeNull();
    await createAllowed(a, "api");
    expect(secretCalls(a)).toEqual([]);
  });

  it("says the project has no opaque secret, and sends nothing that names none", async () => {
    const a = api({ containers: async () => ({ items: [] }), perms: [use, "secrets.secrets.apply"], secrets: async () => ({ items: [login()] }) });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    openFold();
    fireEvent.click(screen.getByRole("button", { name: "Add variable" }));
    fireEvent.change(screen.getByLabelText("Variable 1 name"), { target: { value: "TOKEN" } });
    await fromSecret(1);
    await screen.findByText("No opaque secret");
    expect(screen.getByText(/This project has no opaque secret\. Its registry logins and Tailscale keys are not read by containers\./)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Add secret" }));
    expect(within(screen.getByRole("listbox", { name: "Source" })).getByText(/This project has no opaque secret/)).toBeTruthy();
    // Whoever may create a secret is offered New secret on an opaque one, by each empty list.
    expect(screen.getAllByText("New opaque secret")).toHaveLength(2);
    fill("api");
    await screen.findByText(/The variable TOKEN has no secret and key chosen\./);
    expect(screen.getByText(/Secret 1 has no source\./)).toBeTruthy();
    expect(submitButton().disabled).toBe(true);
    submit();
    expect(writes(a)).toEqual([]);
    expect(document.body.textContent).not.toMatch(/hunter2/);
  });

  it("says the secrets are loading, then did not load, and lists them once asked again", async () => {
    let answer: () => Promise<{ items: Secret[] }> = () => never();
    const a = api({ containers: async () => ({ items: [] }), perms: [use], secrets: () => answer() });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(a) });
    openFold();
    fireEvent.click(screen.getByRole("button", { name: "Add variable" }));
    await fromSecret(1);
    await waitFor(() => expect(a.calls).toContain("ListSecrets"));
    expect(screen.getByRole("option", { name: "loading…" })).toBeTruthy();
    expect((screen.getByLabelText("Variable 1 secret") as HTMLSelectElement).disabled).toBe(true);
    cleanup();

    answer = async () => {
      throw new ConnectError("the apiserver is unavailable", Code.Unavailable);
    };
    const b = api({ containers: async () => ({ items: [] }), perms: [use], secrets: () => answer() });
    render(<CreateMachine kind="container" size="s" />, { wrapper: withApi(b) });
    openFold();
    fireEvent.click(screen.getByRole("button", { name: "Add variable" }));
    await fromSecret(1);
    await screen.findByText("The secrets did not load");
    answer = all;
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(options("Variable 1 secret")).toEqual(["", "cf-tunnel", "db-creds"]));
    expect(screen.queryByText("The secrets did not load")).toBeNull();
  });
});

describe("CreateMachine's VM secrets", () => {
  const use = "secrets.secrets.use";
  const opaque = (name: string, keys: string[]) =>
    create(SecretSchema, { metadata: { name, project: "demo" }, spec: { type: SecretType.OPAQUE }, status: { keys, contentHmac: `hmac-${name}` } });
  // Answered with values as no API answers one: they must still never be shown.
  const login = () =>
    create(SecretSchema, {
      metadata: { name: "ghcr", project: "demo" },
      spec: { type: SecretType.REGISTRY_AUTH, data: { ".dockerconfigjson": new TextEncoder().encode("hunter2-login") } },
      status: { keys: [".dockerconfigjson"] },
    });
  const leaky = () => {
    const s = opaque("db-creds", ["password", "username"]);
    s.spec!.data = { password: new TextEncoder().encode("hunter2-password") };
    return s;
  };
  const all = async () => ({ items: [leaky(), opaque("api-token", ["token"]), login()] });
  const lastVM = (a: ReturnType<typeof api>) =>
    (a.requests.find((c) => c.method === "ApplyVirtualMachine")?.request as { virtualMachine?: VirtualMachine } | undefined)?.virtualMachine;
  const secretCalls = (a: ReturnType<typeof api>) => a.requests.filter((c) => /Secret/.test(c.method)).map((c) => c.method);
  const pick = async (row: number, name: RegExp) => {
    fireEvent.click(await within(await screen.findByRole("listbox", { name: "Secret" })).findByRole("option", { name }));
    expect(screen.getByRole("button", { name: `Secret ${row}` }).textContent).toMatch(name);
  };

  it("sends the opaque Secrets picked as spec.secrets, by name, showing names, keys and where the guest reads them", async () => {
    const a = api({ containers: async () => ({ items: [] }), perms: [use], secrets: all });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /cloud-init, hardware, secrets/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Add secret" }));
    const list = await screen.findByRole("listbox", { name: "Secret" });
    // Only opaque Secrets are offered, with their keys.
    await waitFor(() => expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["api-tokentoken", "db-credspassword, username"]));
    await pick(1, /db-creds/);
    expect(screen.getByText("http://169.254.169.254/hangar/v1/secrets/db-creds/<key>")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Add secret" }));
    // A VM names each Secret once: the one named is not offered again.
    expect(within(screen.getByRole("listbox", { name: "Secret" })).getAllByRole("option").map((o) => o.textContent)).toEqual(["api-tokentoken"]);
    await pick(2, /api-token/);
    expect(screen.getByText("http://169.254.169.254/hangar/v1/secrets/api-token/token")).toBeTruthy();
    expect(screen.getByText("2 secrets")).toBeTruthy();
    fill("web", false);
    expect(manifest()).toMatch(/secrets:\n\s+- db-creds\n\s+- api-token/);
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    expect(lastVM(a)?.spec?.secrets).toEqual(["db-creds", "api-token"]);
    expect(secretCalls(a).every((m) => m === "ListSecrets")).toBe(true);
    expect(document.body.textContent).not.toMatch(/hunter2/);
  });

  it("without secrets.secrets.use offers no Secret, asks for none, and sends none", async () => {
    const a = api({ containers: async () => ({ items: [] }), perms: [], secrets: all });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    await waitFor(() => expect(a.calls).toContain("TestPermissions"));
    fireEvent.click(screen.getByRole("button", { name: /cloud-init, hardware/ }));
    expect(screen.queryByRole("button", { name: /secrets/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add secret" })).toBeNull();
    expect(screen.queryByText("spec.secrets")).toBeNull();
    fill("web", false);
    await waitFor(() => expect(submitButton().disabled).toBe(false));
    submit();
    await waitFor(() => expect(navigate).toHaveBeenCalled());
    expect(lastVM(a)?.spec?.secrets).toEqual([]);
    expect(secretCalls(a)).toEqual([]);
  });

  it("says the project has no opaque secret, links New opaque secret, and sends nothing with a row unchosen", async () => {
    const a = api({ containers: async () => ({ items: [] }), perms: [use, "secrets.secrets.apply"], secrets: async () => ({ items: [login()] }) });
    render(<CreateMachine kind="vm" size="s" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /cloud-init, hardware, secrets/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Add secret" }));
    const list = await screen.findByRole("listbox", { name: "Secret" });
    await within(list).findByText(/This project has no opaque secret\. Its registry logins and Tailscale keys are not read by VMs\./);
    expect(within(list).getByText("New opaque secret")).toBeTruthy();
    fill("web", false);
    await screen.findByText(/A secret row has no secret\./);
    expect(submitButton().disabled).toBe(true);
    submit();
    expect(writes(a)).toEqual([]);
    expect(document.body.textContent).not.toMatch(/hunter2/);
  });
});
