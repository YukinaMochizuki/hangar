// @vitest-environment jsdom

// Host PCI devices in the console: a node's page lists what it offers, a
// platform administrator gives a VM one on its form, anyone else sees what
// the VM has, and a VM waiting for its device says so.

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import type { ConnectRouter } from "@connectrpc/connect";
import { MachineSchema, MachineService } from "@hangar/api/hangar/compute/v1alpha1/machine_pb";
import { MachineSizeService } from "@hangar/api/hangar/compute/v1alpha1/machine_size_pb";
import { NodeSchema, NodeService, type NodeDeviceSchema } from "@hangar/api/hangar/compute/v1alpha1/node_pb";
import { VirtualMachineSchema, VirtualMachineService, type VirtualMachine } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { AccountService } from "@hangar/api/hangar/iam/v1alpha1/account_pb";
import { ConditionStatus } from "@hangar/api/hangar/meta/v1/meta_pb";
import { ImageService } from "@hangar/api/hangar/storage/v1alpha1/image_pb";
import { ProjectService } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { deviceTitle } from "@/lib/pci-devices";
import { CreateMachine } from "@/pages/create-machine";
import { EditMachine } from "@/pages/edit-machine";
import { MachineDetail } from "@/pages/machine-detail";
import { NodeDetail } from "@/pages/nodes";
import { fakeApi, withApi } from "@/test/harness";

vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => vi.fn(),
  Link: (await import("@/test/fake-link")).FakeLink,
}));

beforeAll(() => {
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {} })) as unknown as typeof window.matchMedia;
});
afterEach(cleanup);

type Ref = { node: string; name: string };

const gpu = (name: string, f: MessageInitShape<typeof NodeDeviceSchema> = {}) => ({
  name,
  model: "NVIDIA Corporation GB206 [GeForce RTX 5060 Ti]",
  addresses: ["0000:01:00.0", "0000:01:00.1"],
  usable: true,
  ...f,
});
const node = (name: string, devices: MessageInitShape<typeof NodeDeviceSchema>[]) =>
  create(NodeSchema, { metadata: { name }, status: { conditions: [{ type: "Ready", status: ConditionStatus.TRUE }], devices } });
const vm = (project: string, name: string, devices: Ref[], f: { cpuBaseline?: number } = {}) =>
  create(VirtualMachineSchema, {
    metadata: { name, project, uid: `u-${name}`, resourceVersion: 7n },
    spec: { resources: { cpu: "1", memory: "2Gi", cpuBaseline: f.cpuBaseline ?? 0 }, rootDisk: { source: { case: "disk", value: "system" } }, devices },
  });

const root = ["compute.nodes.list", "platform.devices.give", "compute.virtualmachines.list"];
const member = ["compute.virtualmachines.apply"];

/** An API with nodes a and b, the VMs of two projects, and what the caller holds at the platform. */
function api(f: { platform: string[]; nodes: ReturnType<typeof node>[]; vms?: VirtualMachine[]; placed?: string; unusable?: string; morePages?: boolean; nodesAfter?: Promise<void> }) {
  return fakeApi((r: ConnectRouter) => {
    r.service(AccountService, {
      whoAmI: () => ({ type: "user", member: true }),
      testPermissions: (req) => {
        const held = req.scope?.target.case === "platform" ? f.platform : member;
        return { permissions: req.permissions.filter((p) => held.includes(p)) };
      },
    });
    r.service(NodeService, {
      listNodes: async () => {
        await f.nodesAfter;
        return { items: f.nodes };
      },
    });
    r.service(VirtualMachineService, {
      listVirtualMachines: (req) => ({ items: (f.vms ?? []).filter((v) => !req.project || v.metadata?.project === req.project), nextPageToken: f.morePages ? "more" : "" }),
      applyVirtualMachine: (req) => ({ virtualMachine: req.virtualMachine, created: true }),
    });
    r.service(MachineService, {
      listMachines: () => ({
        items: f.placed
          ? [
              create(MachineSchema, {
                metadata: { name: "m-trainer", project: "demo", uid: "m", ownerReferences: [{ kind: "VirtualMachine", name: "trainer", controller: true }] },
                spec: { node: f.placed },
                status: f.unusable ? { conditions: [{ type: "Ready", status: ConditionStatus.FALSE, reason: "DeviceNotUsable", message: f.unusable }] } : undefined,
              }),
            ]
          : [],
      }),
    });
    r.service(MachineSizeService, {
      listMachineSizes: () => ({ items: [{ metadata: { name: "s" }, spec: { displayName: "S", cpu: "1", memory: "2Gi", disk: "10Gi" } }] }),
    });
    r.service(ImageService, { listImages: () => ({ items: [{ metadata: { name: "debian-13" }, spec: { os: "debian" } }] }) });
    r.service(ProjectService, {
      getProject: () => ({ project: { metadata: { name: "demo" }, spec: {}, status: { limits: {}, usage: {} } } }),
      listProjects: () => ({ items: [] }),
    });
  });
}

const row = (name: string) => screen.getByText(name).closest("li")!;
const card = (name: string, of: string) => screen.findByRole("checkbox", { name: new RegExp(`, ${name} of ${of}$`) }) as Promise<HTMLButtonElement>;
const button = (name: RegExp) => screen.getByRole("button", { name }) as HTMLButtonElement;

/** The devices of the VM the form sent. */
function sent(a: ReturnType<typeof api>): Ref[] | undefined {
  const c = a.requests.find((x) => x.method === "ApplyVirtualMachine");
  return (c?.request as { virtualMachine?: VirtualMachine } | undefined)?.virtualMachine?.spec?.devices.map((d) => ({ node: d.node, name: d.name }));
}

describe("deviceTitle", () => {
  it.each([
    ["NVIDIA Corporation GB206 [GeForce RTX 5060 Ti]", { name: "GeForce RTX 5060 Ti", chip: "NVIDIA GB206" }],
    ["10de:2d04", { name: "10de:2d04", chip: "" }],
    ["", { name: "Unknown device", chip: "" }],
  ])("reads %j", (model, want) => expect(deviceTitle(model)).toEqual(want));
});

describe("a node's page", () => {
  const at = { kind: "project" as const, name: "" };
  const nodes = [node("a", [gpu("gpu0"), gpu("gpu1"), gpu("gpu2", { usable: false, message: "it does not answer" })]), node("b", [gpu("gpu9")])];

  it("says of each device it offers whether a VM can have it, and which VM does", async () => {
    render(<NodeDetail name="a" />, { wrapper: withApi(api({ platform: root, nodes, vms: [vm("infra", "trainer", [{ node: "a", name: "gpu1" }, { node: "b", name: "gpu0" }])] }), at) });
    await waitFor(() => expect(within(row("gpu0")).getByText("Available")).toBeTruthy());
    expect(within(row("gpu1")).getByText("In use")).toBeTruthy();
    expect(row("gpu1").textContent).toContain("Given to trainer in infra");
    expect(within(row("gpu2")).getByText("Not usable")).toBeTruthy();
    expect(within(row("gpu2")).getByText("it does not answer")).toBeTruthy();
    expect(screen.queryByText("gpu9")).toBeNull();
  });

  it("does not call a device available to someone who cannot read who has it", async () => {
    const a = api({ platform: ["compute.nodes.list"], nodes, vms: [vm("infra", "trainer", [{ node: "a", name: "gpu0" }])] });
    render(<NodeDetail name="a" />, { wrapper: withApi(a, at) });
    await screen.findByText("gpu0");
    expect(within(row("gpu0")).getByText("Usable")).toBeTruthy();
    expect(screen.queryByText("Available")).toBeNull();
    expect(a.calls).not.toContain("ListVirtualMachines");
  });
});

describe("more VMs than one page", () => {
  it("does not call a device available when a VM past the page may have it", async () => {
    render(<NodeDetail name="a" />, { wrapper: withApi(api({ platform: root, nodes: [node("a", [gpu("gpu0")])], vms: [], morePages: true }), { kind: "project", name: "" }) });
    await screen.findByText("gpu0");
    await waitFor(() => expect(screen.getByText("Usable")).toBeTruthy());
    expect(screen.queryByText("Available")).toBeNull();
  });

  it("still says which VM of the page has a device", async () => {
    const a = api({ platform: root, nodes: [node("a", [gpu("gpu0"), gpu("gpu1")])], vms: [vm("infra", "trainer", [{ node: "a", name: "gpu0" }])], morePages: true });
    render(<NodeDetail name="a" />, { wrapper: withApi(a, { kind: "project", name: "" }) });
    await screen.findByText("gpu0");
    await waitFor(() => expect(within(row("gpu0")).getByText("In use")).toBeTruthy());
    expect(within(row("gpu1")).getByText("Usable")).toBeTruthy();
  });
});

describe("a new VM's form", () => {
  const nodes = [node("a", [gpu("gpu0"), gpu("gpu1"), gpu("gpu2", { usable: false, message: "it does not answer" })]), node("b", [gpu("gpu0")])];
  const held = [vm("infra", "other", [{ node: "a", name: "gpu1" }])];

  it("says why a card cannot be picked to someone who does not see it", async () => {
    render(<CreateMachine kind="vm" />, { wrapper: withApi(api({ platform: root, nodes, vms: held })) });
    await waitFor(async () => {
      const why = (await card("gpu1", "a")).getAttribute("aria-describedby");
      expect(document.getElementById(why!)?.textContent).toBe("In use by other in infra");
    });
    expect((await card("gpu0", "a")).hasAttribute("aria-describedby")).toBe(false);
  });

  it("gives a platform administrator's VM the device picked, and offers none it cannot have", async () => {
    const a = api({ platform: root, nodes, vms: held });
    render(<CreateMachine kind="vm" />, { wrapper: withApi(a) });
    await waitFor(async () => expect((await card("gpu1", "a")).textContent).toContain("In use by other in infra"));
    expect((await card("gpu1", "a")).disabled).toBe(true);
    expect((await card("gpu2", "a")).disabled).toBe(true);
    expect((await card("gpu2", "a")).textContent).toContain("Not usable: it does not answer");
    expect((await card("gpu0", "b")).disabled).toBe(false);

    fireEvent.click(await card("gpu0", "a"));
    expect((await card("gpu0", "a")).getAttribute("aria-checked")).toBe("true");
    // A VM runs on one node.
    expect((await card("gpu0", "b")).disabled).toBe(true);

    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "trainer" } });
    await waitFor(() => expect(button(/Create virtual machine/).disabled).toBe(false));
    fireEvent.click(button(/Create virtual machine/));
    await waitFor(() => expect(sent(a)).toEqual([{ node: "a", name: "gpu0" }]));
  });

  it("shows no devices to anyone else, and asks for no node", async () => {
    const a = api({ platform: [], nodes });
    render(<CreateMachine kind="vm" />, { wrapper: withApi(a) });
    await screen.findByRole("radio", { name: "Size S" });
    await waitFor(() => expect(a.requests.filter((r) => r.method === "TestPermissions").length).toBeGreaterThan(1));
    expect(screen.queryByText("PCI devices")).toBeNull();
    expect(a.calls).not.toContain("ListNodes");
  });

  it("shows none for a container", async () => {
    render(<CreateMachine kind="container" />, { wrapper: withApi(api({ platform: root, nodes })) });
    await screen.findByRole("radio", { name: "Size S" });
    expect(screen.queryByText("PCI devices")).toBeNull();
  });
});

describe("a VM's edit page", () => {
  const nodes = [node("a", [gpu("gpu0"), gpu("gpu1")]), node("b", [gpu("gpu0")])];

  it("changes the devices of the VM's own node alone, and says it restarts", async () => {
    const a = api({ platform: root, nodes, vms: [vm("demo", "trainer", [{ node: "a", name: "gpu0" }])], placed: "a" });
    render(<EditMachine kind="VirtualMachine" name="trainer" />, { wrapper: withApi(a) });
    // Its own device is not another VM's.
    await waitFor(async () => expect((await card("gpu0", "a")).getAttribute("aria-checked")).toBe("true"));
    expect((await card("gpu0", "a")).textContent).not.toContain("In use");

    fireEvent.click(await card("gpu0", "a"));
    expect((await card("gpu0", "b")).disabled).toBe(true);
    fireEvent.click(await card("gpu1", "a"));
    expect(screen.getByText("Restarts the VM")).toBeTruthy();
    expect(screen.getByText("gpu1 added, gpu0 removed")).toBeTruthy();
    fireEvent.click(button(/Apply changes/));
    await waitFor(() => expect(sent(a)).toEqual([{ node: "a", name: "gpu1" }]));
  });

  it("lets a device its node no longer offers be taken off", async () => {
    const a = api({ platform: root, nodes: [node("a", [])], vms: [vm("demo", "trainer", [{ node: "a", name: "gpu0" }])], placed: "a" });
    render(<EditMachine kind="VirtualMachine" name="trainer" />, { wrapper: withApi(a) });
    const c = await card("gpu0", "a");
    expect(c.textContent).toContain("its node no longer offers it");
    fireEvent.click(c);
    fireEvent.click(button(/Apply changes/));
    await waitFor(() => expect(sent(a)).toEqual([]));
  });

  it("calls no device gone before the nodes have said what they offer", async () => {
    let answer = () => {};
    const nodesAfter = new Promise<void>((r) => (answer = r));
    render(<EditMachine kind="VirtualMachine" name="trainer" />, { wrapper: withApi(api({ platform: root, nodes, nodesAfter, vms: [vm("demo", "trainer", [{ node: "a", name: "gpu0" }])], placed: "a" })) });
    const section = (await screen.findByText("PCI devices")).closest("section") as HTMLElement;
    await waitFor(() => expect(section.textContent).toContain("gpu0Loading…"));
    expect(screen.queryByRole("checkbox", { name: /gpu0/ })).toBeNull();
    answer();
    expect((await card("gpu0", "a")).getAttribute("aria-checked")).toBe("true");
    expect((await card("gpu0", "a")).textContent).not.toContain("Not usable");
  });

  it("shows anyone else what the VM has, and nothing to change", async () => {
    render(<EditMachine kind="VirtualMachine" name="trainer" />, { wrapper: withApi(api({ platform: [], nodes, vms: [vm("demo", "trainer", [{ node: "a", name: "gpu0" }])] })) });
    await screen.findByText("Only a platform administrator changes it.");
    expect(screen.queryByRole("checkbox", { name: /gpu0/ })).toBeNull();
  });

  it("refuses a device to a Burstable VM, saying why", async () => {
    const a = api({ platform: root, nodes, vms: [vm("demo", "trainer", [], { cpuBaseline: 20 })], placed: "a" });
    render(<EditMachine kind="VirtualMachine" name="trainer" />, { wrapper: withApi(a) });
    fireEvent.click(await card("gpu0", "a"));
    expect(screen.getByText("A VM with a PCI device keeps all of its memory, so its size is not Burstable.")).toBeTruthy();
    expect(button(/Apply changes/).disabled).toBe(true);
  });
});

describe("a VM's page", () => {
  const nodes = [node("a", [gpu("gpu0")])];
  const vms = [vm("demo", "trainer", [{ node: "a", name: "gpu0" }])];
  const show = async (f: Partial<Parameters<typeof api>[0]> = {}) => {
    const a = api({ platform: root, nodes, vms, placed: "a", ...f });
    render(<MachineDetail kind="VirtualMachine" name="trainer" />, { wrapper: withApi(a) });
    await screen.findByRole("heading", { level: 1, name: "trainer" });
    return a;
  };

  it("says what it has, and that it is a graphics card", async () => {
    await show();
    await screen.findByText(/GeForce RTX 5060 Ti/);
    expect(screen.getByText("GPU")).toBeTruthy();
    expect(screen.queryByText(/waiting for its PCI device/)).toBeNull();
  });

  it("names the device alone to someone who cannot read its node, and asks for no node", async () => {
    const a = await show({ platform: [] });
    expect(screen.getByText("gpu0")).toBeTruthy();
    expect(screen.queryByText(/GeForce/)).toBeNull();
    expect(a.calls).not.toContain("ListNodes");
  });

  it("marks no other device as a graphics card", async () => {
    await show({ vms: [vm("demo", "trainer", [{ node: "a", name: "nvme0" }])] });
    expect(screen.getByText("nvme0")).toBeTruthy();
    expect(screen.queryByText("GPU")).toBeNull();
  });

  it("says why it waits for its device", async () => {
    await show({ unusable: "device gpu0 does not answer" });
    const banner = screen.getByText("trainer is waiting for its PCI device").closest("[role=alert]") as HTMLElement;
    expect(within(banner).getByText("device gpu0 does not answer")).toBeTruthy();
  });
});
