// @vitest-environment jsdom

import { Code, ConnectError } from "@connectrpc/connect";
import { ConditionStatus } from "@hangar/api/hangar/meta/v1/meta_pb";
import { clone, equals } from "@bufbuild/protobuf";
import type { ApplyVirtualMachineRequest } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { DiskAttachmentRole, DiskPhase, DiskSchema, type ApplyDiskRequest, type DeleteDiskRequest, type Disk } from "@hangar/api/hangar/storage/v1alpha1/disk_pb";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { DiskDetail } from "@/pages/disk-detail";
import { never, polyfillDialog, withApi } from "@/test/harness";
import { disk, image, storageApi, type Fake } from "@/test/storage";

const navigate = vi.fn();
vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => navigate,
  Link: (await import("@/test/fake-link")).FakeLink,
}));

beforeAll(polyfillDialog);
beforeEach(() => navigate.mockReset());
afterEach(cleanup);

const attached = disk("pg-data", { size: "20Gi", phase: DiskPhase.IN_USE, machine: "vm-postgres", version: 7n });
const free = disk("scratch", { size: "10Gi" });

/** An API whose list and Get hold the disks given. */
function api(disks: Disk[], f: Fake = {}) {
  return storageApi({ disks: async () => ({ items: disks }), get: (n) => disks.find((d) => d.metadata?.name === n), ...f });
}

describe("DiskDetail", () => {
  it("shows skeletons while the disks load", async () => {
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(storageApi({ disks: never })) });
    expect((await screen.findAllByLabelText("Loading")).length).toBeGreaterThan(0);
  });

  it("says the disk did not load, with the API's error", async () => {
    const a = storageApi({ disks: () => Promise.reject(new ConnectError("the apiserver is unavailable", Code.Unavailable)) });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    await screen.findByText("The disk did not load");
    expect(screen.getByText("the apiserver is unavailable")).toBeTruthy();
  });

  it("says the project has no disk of the name", async () => {
    render(<DiskDetail name="gone" />, { wrapper: withApi(api([free])) });
    await screen.findByText("No such disk");
  });

  it("shows the disk's source, its size, node and the VM it is attached to", async () => {
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([attached])) });
    await screen.findByRole("heading", { name: "pg-data" });
    await waitFor(() => expect(screen.getAllByRole("link", { name: "postgres" }).length).toBeGreaterThan(0));
    for (const l of screen.getAllByRole("link", { name: "postgres" })) expect(l.getAttribute("href")).toBe("/projects/demo/vms/postgres");
    expect(screen.getByText("Source")).toBeTruthy();
    expect(screen.getByText("Blank")).toBeTruthy();
    expect(screen.getByText("node-a")).toBeTruthy();
    expect(screen.getAllByText(/hangar get disk pg-data -p demo/).length).toBeGreaterThan(0);
  });

  it("says what the disk is used as and what it was made as", async () => {
    const d = disk("pg-data", { phase: DiskPhase.IN_USE, machine: "vm-postgres", labels: { "hangar/intended-use": "data" } });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([d])) });
    await screen.findByRole("heading", { name: "pg-data" });
    expect(screen.getByText("Used as")).toBeTruthy();
    expect(screen.getAllByText((_, el) => el?.textContent === "Data disk of postgres · vdb").length).toBeGreaterThan(0);
    // "Data disk" alone is the Made as field; the Used as line holds more.
    expect(screen.getByText("Data disk")).toBeTruthy();
  });

  it("says it was not recorded what a disk made outside the console was made as", async () => {
    render(<DiskDetail name="scratch" />, { wrapper: withApi(api([free])) });
    await screen.findByRole("heading", { name: "scratch" });
    expect(screen.getByText("Not recorded")).toBeTruthy();
    expect(screen.getByText("Not attached")).toBeTruthy();
  });

  it("names the VM a root disk was made for, and links its image", async () => {
    const root = disk("postgres-root", { phase: DiskPhase.IN_USE, machine: "vm-postgres", rootOf: "postgres", image: "debian-13" });
    render(<DiskDetail name="postgres-root" />, { wrapper: withApi(api([root])) });
    await screen.findByText(", root disk; deleted with it");
    expect(screen.getByRole("link", { name: "debian-13" }).getAttribute("href")).toBe("/projects/demo/images/debian-13");
  });

  it("says why its node has not made the disk", async () => {
    const d = disk("build-root", { phase: DiskPhase.PENDING, ready: [ConditionStatus.FALSE, "ImagePullFailed", "fetching the image: 404 Not Found"] });
    render(<DiskDetail name="build-root" />, { wrapper: withApi(api([d])) });
    await screen.findByText("build-root is not ready: ImagePullFailed");
    expect(within(screen.getByRole("alert")).getByText("fetching the image: 404 Not Found")).toBeTruthy();
  });

  it("says why a growth is not granted, next to the size it is growing to", async () => {
    const message = "node node-a has 5Gi of disk free, and growing the disk to 200Gi takes 100Gi more; it keeps 100Gi";
    const d = disk("pg-data", { size: "200Gi", have: "100Gi", phase: DiskPhase.IN_USE, allocated: [ConditionStatus.FALSE, "ResizeDoesNotFit", message] });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([d])) });
    await screen.findByText("pg-data is not growing: ResizeDoesNotFit");
    expect(within(screen.getByRole("alert")).getByText(message)).toBeTruthy();
    expect(screen.getByText("· ResizeDoesNotFit")).toBeTruthy();
  });

  it("says a disk not placed yet is not placed, and no growth is blocked", async () => {
    const d = disk("models", {
      phase: DiskPhase.PENDING,
      allocated: [ConditionStatus.FALSE, "WaitingForFirstMachine", "the disk is made on the node of the first machine it is attached to"],
    });
    render(<DiskDetail name="models" />, { wrapper: withApi(api([d])) });
    await screen.findByText("Not placed yet");
    expect(screen.queryByRole("alert")).toBeNull();
  });
});

describe("A VM's own root disk", () => {
  const root = disk("postgres-root", { size: "20Gi", phase: DiskPhase.IN_USE, machine: "vm-postgres", rootOf: "postgres", image: "debian-13" });

  it("says the VM sets its size, and grows it through the VM", async () => {
    const vms: ApplyVirtualMachineRequest[] = [];
    const disks: ApplyDiskRequest[] = [];
    const a = api([root], { postgresFromImage: true, applyVM: (req) => vms.push(req), apply: (req) => (disks.push(req), { disk: req.disk, created: false }) });
    render(<DiskDetail name="postgres-root" />, { wrapper: withApi(a) });
    await screen.findByText(", which sets its size");
    expect(screen.getByText("Size set by")).toBeTruthy();
    fireEvent.click(await screen.findByRole("button", { name: "Grow" }));
    const dialog = screen.getByRole("dialog", { name: /Grow disk/ });
    await within(dialog).findByText(/this changes the VM's spec.root_disk.from_image.size/);
    expect(within(dialog).getByText(/kind: VirtualMachine/)).toBeTruthy();
    fireEvent.change(within(dialog).getByRole("spinbutton"), { target: { value: "30" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Grow to 30 GiB" }));
    await waitFor(() => expect(vms).toHaveLength(1));
    const fi = vms[0]!.virtualMachine?.spec?.rootDisk?.source;
    expect(fi?.case === "fromImage" && fi.value.size).toBe("30Gi");
    expect(disks).toHaveLength(0);
  });

  it("grows the disk itself once no VM making it from an image sets its size", async () => {
    render(<DiskDetail name="postgres-root" />, { wrapper: withApi(api([root])) });
    await screen.findByRole("button", { name: "Grow" });
    expect(screen.queryByText("Size set by")).toBeNull();
  });
});

describe("Grow and Delete, by permission", () => {
  const heading = () => screen.findByRole("heading", { name: "pg-data" });
  const shown = (name: string) => screen.queryByRole("button", { name }) !== null;

  it("shows Grow for storage.disks.apply and Delete for storage.disks.delete, each on its own", async () => {
    const a = api([attached], { perms: async () => ["storage.disks.apply"] });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    await screen.findByRole("button", { name: "Grow" });
    await waitFor(() => expect(a.calls.filter((c) => c === "TestPermissions")).toHaveLength(1));
    expect(shown("Delete")).toBe(false);
    cleanup();
    const b = api([attached], { perms: async () => ["storage.disks.delete"] });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(b) });
    await screen.findByRole("button", { name: "Delete" });
    await waitFor(() => expect(b.calls.filter((c) => c === "TestPermissions")).toHaveLength(1));
    expect(shown("Grow")).toBe(false);
  });

  it("hides both and says nothing while the answer is unknown", async () => {
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([attached], { perms: never })) });
    await heading();
    expect(shown("Grow")).toBe(false);
    expect(shown("Delete")).toBe(false);
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("hides both and says nothing when TestPermissions fails", async () => {
    const a = api([attached], { perms: () => Promise.reject(new ConnectError("the apiserver is unavailable", Code.Unavailable)) });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    await heading();
    await waitFor(() => expect(a.calls.filter((c) => c === "TestPermissions")).toHaveLength(1));
    expect(shown("Grow")).toBe(false);
    expect(shown("Delete")).toBe(false);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByText(/unavailable/)).toBeNull();
  });
});

describe("Grow", () => {
  const open = async () => {
    fireEvent.click(await screen.findByRole("button", { name: "Grow" }));
    return screen.getByRole("dialog", { name: /Grow disk/ });
  };
  const size = (d: HTMLElement, v: string) => fireEvent.change(within(d).getByLabelText("Size, GiB"), { target: { value: v } });

  it("says growing restarts the VM the disk is attached to", async () => {
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([attached])) });
    await waitFor(() => expect(screen.getAllByRole("link", { name: "postgres" }).length).toBeGreaterThan(0));
    const d = await open();
    expect(within(d).getByText("Growing it restarts postgres.")).toBeTruthy();
    expect(within(d).getByText("Its node holds 20 GiB.")).toBeTruthy();
  });

  it("says nothing of restarts for a disk attached to no machine", async () => {
    render(<DiskDetail name="scratch" />, { wrapper: withApi(api([free])) });
    const d = await open();
    expect(within(d).queryByText(/restart/)).toBeNull();
  });

  it("applies the disk Get returned, newer than the list, with only spec.size changed", async () => {
    const fields = { size: "20Gi", image: "debian-13", labels: { app: "postgres" }, rootOf: "postgres", phase: DiskPhase.IN_USE, machine: "vm-postgres" };
    const listed = disk("postgres-root", { ...fields, version: 7n });
    const got = disk("postgres-root", { ...fields, version: 9n, labels: { app: "postgres", tier: "db" } });
    const applied: ApplyDiskRequest[] = [];
    const a = storageApi({
      disks: async () => ({ items: [listed] }),
      get: () => clone(DiskSchema, got),
      apply: (req) => (applied.push(req), { disk: req.disk, created: false }),
    });
    render(<DiskDetail name="postgres-root" />, { wrapper: withApi(a) });
    const d = await open();
    size(d, "50");
    fireEvent.click(within(d).getByRole("button", { name: "Grow to 50 GiB" }));
    await waitFor(() => expect(applied).toHaveLength(1));
    expect(a.calls.filter((c) => c === "GetDisk" || c === "ApplyDisk")).toEqual(["GetDisk", "ApplyDisk"]);
    const want = clone(DiskSchema, got);
    want.spec!.size = "50Gi";
    expect(equals(DiskSchema, applied[0].disk!, want)).toBe(true);
  });

  it("withdraws a growth not granted, down to what the node holds", async () => {
    const growing = disk("pg-data", { size: "200Gi", have: "100Gi", phase: DiskPhase.IN_USE, allocated: [ConditionStatus.FALSE, "ResizeDoesNotFit", "no room"] });
    const applied: ApplyDiskRequest[] = [];
    const a = api([growing], { apply: (req) => (applied.push(req), { disk: req.disk, created: false }) });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    expect(within(d).getByText("spec.size is 200 GiB; its node holds 100 GiB.")).toBeTruthy();
    expect(within(d).getByText("At least 100 GiB.")).toBeTruthy();
    size(d, "99");
    await within(d).findByText("Its node holds 100 GiB; a disk never shrinks below that.");
    expect((within(d).getByRole("button", { name: "Set to 99 GiB" }) as HTMLButtonElement).disabled).toBe(true);
    size(d, "100");
    fireEvent.click(within(d).getByRole("button", { name: "Set to 100 GiB" }));
    await waitFor(() => expect(applied).toHaveLength(1));
    expect(applied[0].disk?.spec?.size).toBe("100Gi");
  });

  it("holds a disk of an image to the image's smallest disk", async () => {
    const d0 = disk("debian-test", { size: "20Gi", phase: DiskPhase.PENDING, image: "debian-13" });
    const a = storageApi({ disks: async () => ({ items: [d0] }), images: async () => ({ items: [image("debian-13", { size: "3Gi", min: "10Gi" })] }) });
    render(<DiskDetail name="debian-test" />, { wrapper: withApi(a) });
    // The image's floor is known once the images have loaded.
    await waitFor(() => expect(a.calls).toContain("ListImages"));
    const d = await open();
    expect(within(d).getByText("It is not placed yet; spec.size is 20 GiB.")).toBeTruthy();
    size(d, "8");
    await within(d).findByText("debian-13 needs 10 GiB; 8 GiB is less.");
    expect(a.calls).not.toContain("ApplyDisk");
  });

  it("refuses the size the disk already has, and sends nothing", async () => {
    const a = api([attached]);
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    size(d, "20");
    await within(d).findByText("pg-data is already set to 20 GiB.");
    expect(a.calls).not.toContain("ApplyDisk");
  });

  it("applies nothing when the disk read already asks for the size, and says so", async () => {
    // The list shows 20Gi; someone has grown it to 60Gi since.
    const a = api([attached], { get: () => disk("pg-data", { size: "60Gi", phase: DiskPhase.IN_USE, machine: "vm-postgres", version: 8n }) });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    size(d, "50");
    fireEvent.click(within(d).getByRole("button", { name: "Grow to 50 GiB" }));
    await within(d).findByText("pg-data is now set to 60 GiB, not 20 GiB as shown; nothing is applied.");
    expect(a.calls).toContain("GetDisk");
    expect(a.calls).not.toContain("ApplyDisk");
  });

  it("shows the API's refusal in the dialog", async () => {
    const a = api([attached], {
      apply: () => {
        throw new ConnectError("quota exceeded: the disk limit is 100Gi", Code.ResourceExhausted);
      },
    });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    fireEvent.click(within(d).getByRole("button", { name: /Grow to/ }));
    await within(d).findByText("Changing the size failed");
    expect(within(d).getByText("quota exceeded: the disk limit is 100Gi")).toBeTruthy();
  });
});

describe("Edit growth", () => {
  const grow = { max: "40Gi", threshold: "90%", step: "2x" };
  const growing = disk("pg-data", { size: "10Gi", grow, version: 7n });
  const open = async () => {
    fireEvent.click((await screen.findAllByRole("button", { name: "Edit growth" }))[0]);
    return screen.getByRole("dialog", { name: /Edit growth of disk/ });
  };
  const save = (d: HTMLElement) => within(d).getByRole("button", { name: /Save growth|Turn off growth/ }) as HTMLButtonElement;
  const max = (d: HTMLElement, v: string) => fireEvent.change(within(d).getByLabelText("Grow up to, GiB"), { target: { value: v } });

  it("says how the disk grows, or Off, beside Edit growth", async () => {
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([growing])) });
    await screen.findByText("up to 40 GiB, at 90% full, by 2x");
    cleanup();
    render(<DiskDetail name="scratch" />, { wrapper: withApi(api([free])) });
    await screen.findByText("Off");
    expect(await screen.findAllByRole("button", { name: "Edit growth" })).toHaveLength(2);
  });

  it("opens with the disk's growth, and sends nothing until it changes", async () => {
    const a = api([growing]);
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    expect((within(d).getByLabelText("Grow up to, GiB") as HTMLInputElement).value).toBe("40");
    expect((within(d).getByLabelText("Grow when full, percent") as HTMLInputElement).value).toBe("90");
    expect(save(d).disabled).toBe(true);
    expect(a.calls).not.toContain("ApplyDisk");
  });

  it("applies the disk Get returned with only spec.grow changed", async () => {
    const got = disk("pg-data", { size: "10Gi", grow, version: 9n, labels: { tier: "db" } });
    const applied: ApplyDiskRequest[] = [];
    const a = api([growing], { get: () => clone(DiskSchema, got), apply: (req) => (applied.push(req), { disk: req.disk, created: false }) });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    max(d, "80");
    fireEvent.click(save(d));
    await waitFor(() => expect(applied).toHaveLength(1));
    const want = clone(DiskSchema, got);
    want.spec!.grow!.max = "80Gi";
    expect(equals(DiskSchema, applied[0].disk!, want)).toBe(true);
  });

  it("turns growth on for a disk without it", async () => {
    const applied: ApplyDiskRequest[] = [];
    render(<DiskDetail name="scratch" />, { wrapper: withApi(api([free], { apply: (req) => (applied.push(req), { disk: req.disk, created: false }) })) });
    const d = await open();
    fireEvent.click(within(d).getByRole("checkbox"));
    fireEvent.click(save(d));
    await waitFor(() => expect(applied).toHaveLength(1));
    // The max starts at twice the 10 GiB disk, and 20 GiB at the least.
    expect(applied[0].disk?.spec?.grow).toMatchObject({ max: "20Gi", threshold: "", step: "" });
  });

  it("turns growth off, saying the disk keeps the size it has", async () => {
    const grown = disk("pg-data", { size: "10Gi", have: "20Gi", grow, phase: DiskPhase.IN_USE, machine: "vm-api" });
    const applied: ApplyDiskRequest[] = [];
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([grown], { apply: (req) => (applied.push(req), { disk: req.disk, created: false }) })) });
    const d = await open();
    fireEvent.click(within(d).getByRole("checkbox"));
    expect(within(d).getByText("Turned off, it stays at the 20 GiB it has; a disk never shrinks.")).toBeTruthy();
    fireEvent.click(within(d).getByRole("button", { name: "Turn off growth" }));
    await waitFor(() => expect(applied).toHaveLength(1));
    expect(applied[0].disk?.spec?.grow).toBeUndefined();
    expect(applied[0].disk?.spec?.size).toBe("10Gi");
  });

  it("holds the max to the size the disk has on its node, above its spec.size", async () => {
    const grown = disk("pg-data", { size: "10Gi", have: "20Gi", grow, phase: DiskPhase.IN_USE });
    const a = api([grown]);
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    max(d, "15");
    await within(d).findByText("Grow up to: 15 GiB is less than the disk's 20 GiB.");
    expect(save(d).disabled).toBe(true);
    expect(a.calls).not.toContain("ApplyDisk");
  });

  it("says where it is attached keeps it from growing", async () => {
    const ro = disk("pg-data", { grow, phase: DiskPhase.IN_USE, machine: "m-api", attachment: { kind: "Container", name: "api", as: DiskAttachmentRole.VOLUME, path: "/data", readOnly: true } });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([ro])) });
    let d = await open();
    expect(within(d).getByText(/^api mounts it read-only; it grows by itself only while/)).toBeTruthy();
    cleanup();
    const rw = disk("pg-data", { grow, phase: DiskPhase.IN_USE, machine: "m-api", attachment: { kind: "Container", name: "api", as: DiskAttachmentRole.VOLUME, path: "/data" } });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(api([rw])) });
    d = await open();
    expect(within(d).getByText("It grows while api runs; nothing restarts.")).toBeTruthy();
  });

  it("applies nothing when the growth changed since it was shown, and says so", async () => {
    const a = api([growing], { get: () => disk("pg-data", { size: "10Gi", grow: { ...grow, max: "60Gi" }, version: 8n }) });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    max(d, "80");
    fireEvent.click(save(d));
    await within(d).findByText("pg-data's growth changed since it was shown; nothing is applied.");
    expect(a.calls).not.toContain("ApplyDisk");
  });

  it("shows the API's refusal in the dialog", async () => {
    const a = api([growing], {
      apply: () => {
        throw new ConnectError("spec.grow.max 30Gi is less than the 32Gi the disk has", Code.InvalidArgument);
      },
    });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    const d = await open();
    max(d, "30");
    fireEvent.click(save(d));
    await within(d).findByText("Changing the growth failed");
    expect(within(d).getByText("spec.grow.max 30Gi is less than the 32Gi the disk has")).toBeTruthy();
  });

  it("is not offered on a VM's own root disk, which never grows by itself", async () => {
    const root = disk("postgres-root", { size: "20Gi", phase: DiskPhase.IN_USE, machine: "vm-postgres", rootOf: "postgres", image: "debian-13" });
    render(<DiskDetail name="postgres-root" />, { wrapper: withApi(api([root], { postgresFromImage: true })) });
    await screen.findByText(", which sets its size");
    expect(screen.queryByRole("button", { name: "Edit growth" })).toBeNull();
    expect(screen.queryByText("Growth")).toBeNull();
  });

  it("is offered on a VM's own root disk given a growth, to turn it off", async () => {
    const root = disk("postgres-root", { size: "20Gi", grow, phase: DiskPhase.IN_USE, machine: "vm-postgres", rootOf: "postgres", image: "debian-13" });
    render(<DiskDetail name="postgres-root" />, { wrapper: withApi(api([root], { postgresFromImage: true })) });
    await screen.findByText(", which sets its size");
    expect((await screen.findAllByRole("button", { name: "Edit growth" })).length).toBeGreaterThan(0);
  });

  it("is not offered without storage.disks.apply", async () => {
    const a = api([growing], { perms: async () => ["storage.disks.delete"] });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    await screen.findByRole("button", { name: "Delete" });
    expect(screen.queryByRole("button", { name: "Edit growth" })).toBeNull();
    expect(screen.getByText("up to 40 GiB, at 90% full, by 2x")).toBeTruthy();
  });
});

describe("Delete", () => {
  const open = async () => {
    fireEvent.click(await screen.findByRole("button", { name: "Delete" }));
    return screen.getByRole("dialog", { name: /Delete disk/ });
  };

  it("asks for the name, sends DeleteDisk, then opens the list", async () => {
    const deleted: DeleteDiskRequest[] = [];
    const a = api([free], { del: (req) => void deleted.push(req) });
    render(<DiskDetail name="scratch" />, { wrapper: withApi(a) });
    const d = await open();
    expect(within(d).getByText("Its data is deleted with it.")).toBeTruthy();
    const button = within(d).getByRole("button", { name: "Delete" }) as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    fireEvent.change(within(d).getByRole("textbox"), { target: { value: "scratch" } });
    fireEvent.click(button);
    await waitFor(() => expect(navigate).toHaveBeenCalledWith({ to: "/projects/$project/disks", params: { project: "demo" } }));
    expect(deleted.map((r) => [r.project, r.name])).toEqual([["demo", "scratch"]]);
  });

  it("opens the list even when the page finds the disk gone before every query is asked again", async () => {
    // The disk is gone as soon as it is deleted, and another of the page's
    // queries is slow to answer again: the page says "No such disk" first,
    // which takes away the dialog that deleted it.
    let disks = [free];
    let deleted = false;
    const a = storageApi({
      disks: async () => ({ items: disks }),
      get: (n) => disks.find((d) => d.metadata?.name === n),
      images: () => (deleted ? never() : Promise.resolve({ items: [] })),
      del: () => {
        disks = [];
        deleted = true;
      },
    });
    render(<DiskDetail name="scratch" />, { wrapper: withApi(a) });
    const d = await open();
    fireEvent.change(within(d).getByRole("textbox"), { target: { value: "scratch" } });
    fireEvent.click(within(d).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(navigate).toHaveBeenCalledWith({ to: "/projects/$project/disks", params: { project: "demo" } }));
  });

  it("says an attached disk is refused, and shows the API's refusal in the dialog", async () => {
    const a = api([attached], {
      del: () => {
        throw new ConnectError('disk "pg-data" is attached to machine vm-postgres; detach it first', Code.FailedPrecondition);
      },
    });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    await waitFor(() => expect(screen.getAllByRole("link", { name: "postgres" }).length).toBeGreaterThan(0));
    const d = await open();
    expect(within(d).getByText("pg-data is attached to postgres, which is not being deleted.")).toBeTruthy();
    fireEvent.change(within(d).getByRole("textbox"), { target: { value: "pg-data" } });
    fireEvent.click(within(d).getByRole("button", { name: "Delete" }));
    await within(d).findByText("Deleting failed");
    expect(within(d).getByText('disk "pg-data" is attached to machine vm-postgres; detach it first')).toBeTruthy();
    expect(navigate).not.toHaveBeenCalled();
  });

  it("states no refusal when the attached machine is being deleted, and deletes", async () => {
    const deleted: DeleteDiskRequest[] = [];
    const a = api([attached], { machineDeleting: true, del: (req) => void deleted.push(req) });
    render(<DiskDetail name="pg-data" />, { wrapper: withApi(a) });
    await waitFor(() => expect(screen.getAllByRole("link", { name: "postgres" }).length).toBeGreaterThan(0));
    const d = await open();
    expect(within(d).getByText("Its data is deleted with it, once postgres, which is being deleted, is gone.")).toBeTruthy();
    expect(within(d).queryByText(/refuses/)).toBeNull();
    fireEvent.change(within(d).getByRole("textbox"), { target: { value: "pg-data" } });
    fireEvent.click(within(d).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(deleted).toHaveLength(1));
  });
});
