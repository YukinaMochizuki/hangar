// @vitest-environment jsdom

// The Usage page: the project's figures, what they leave out, its machines in
// the order chosen, a chart's values under the pointer, and when a watch is
// held.

import { Code, ConnectError } from "@connectrpc/connect";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ProjectUsagePage } from "@/pages/project-usage";
import { never, withApi } from "@/test/harness";
import { lists, paletteApi, type PaletteFake } from "@/test/palette-api";
import { answer, container, machinePoint, totals } from "@/test/project-usage";

vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  Link: (await import("@/test/fake-link")).FakeLink,
}));

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const GiB = 2 ** 30;

function show(projectUsage: PaletteFake["projectUsage"], f: PaletteFake = {}) {
  const a = paletteApi({ ...f, projectUsage });
  render(<ProjectUsagePage />, { wrapper: withApi(a) });
  return a;
}

/** The names in the table's rows, in order. */
const order = () => within(screen.getByRole("table")).getAllByRole("link").map((l) => l.getAttribute("href")!.split("/").at(-1));

describe("the Usage page", () => {
  it("says how many run and how often it is sampled, with the figures of now", async () => {
    show(() => answer([0, 1]));
    expect(await screen.findByText("1 running · last hour · every 10 s")).toBeTruthy();
    expect(screen.getByRole("img", { name: "CPU, last hour" })).toBeTruthy();
    expect(screen.queryByText(/could not be read/)).toBeNull();
    expect(screen.queryByText(/Leaves out/)).toBeNull();
  });

  it("says what its figures leave out, and names no machine the caller may not read", async () => {
    show(() =>
      answer([0], {
        nodesUnread: 1,
        latest: totals(1, { cpus: { value: 1, machinesMissing: 2 } }),
        other: totals(1, { machines: 1 }),
      }),
    );
    expect(await screen.findByText("1 host could not be read")).toBeTruthy();
    expect(screen.getByText("Leaves out 2 machines")).toBeTruthy();
    expect(screen.getAllByText("1 more machine your role does not show").length).toBeGreaterThan(0);
  });

  it("claims nothing is absent while the only host is not read", async () => {
    show(() => ({ nodesUnread: 1 }));
    expect(await screen.findByText("1 host could not be read")).toBeTruthy();
    expect(screen.getByText("last hour · every 10 s")).toBeTruthy();
    expect(screen.getByText("Which machines are running is not known.")).toBeTruthy();
    expect(screen.getByText("Disk space is not known.")).toBeTruthy();
    expect(document.body.textContent).toMatch(/Memory\s*–\s*\/\s*– GiB/);
    expect(document.body.textContent).not.toMatch(/Infinity|No disks|No machine/);
  });

  it("says what each kind of disk space leaves out", async () => {
    show(() => answer([0], { latest: totals(1, { filesystemUsed: { value: GiB, machinesMissing: 2 }, storageUsed: { machinesMissing: 1 }, storageSize: {} }) }));
    expect(await screen.findByText("Leaves out 2 machines")).toBeTruthy();
    expect(screen.getByText("Leaves out 1 machine")).toBeTruthy();
  });

  it("draws a value with no neighbour as a dot", async () => {
    show(() => answer([0, 1, 2], { points: [totals(0, { cpus: { value: 1 } })], latest: totals(9) }));
    const paths = [...(await screen.findByRole("img", { name: "CPU, last hour" })).querySelectorAll("path")].map((p) => p.getAttribute("d"));
    expect(paths.at(-1)).toMatch(/^M[\d.,]+L[\d.,]+M/);
  });

  it("says why when the caller may read no machine", async () => {
    show(() => {
      throw new ConnectError("no containers.get", Code.PermissionDenied);
    });
    expect(await screen.findByText("no containers.get")).toBeTruthy();
  });

  it("shows what a machine does not say as unknown, not as zero", async () => {
    show(() => answer([0], { machines: [{ kind: "VirtualMachine", name: "db", vcpus: 2, memoryLimitBytes: BigInt(4 * GiB) }] }));
    const row = (await screen.findByRole("table")).querySelector("tbody tr")!;
    expect(row.textContent).toContain("– / 2 vCPU");
    expect(row.textContent).toContain("Read–Write–");
  });

  it("puts the busiest first by the column chosen, one with no value last", async () => {
    const machines = [
      container("idle", [0], 1, { cpu: 0.1, memoryBytes: BigInt(3 * GiB) }),
      container("busy", [0], 1, { cpu: 0.9, memoryBytes: BigInt(GiB) }),
      { kind: "VirtualMachine", name: "silent", vcpus: 8, memoryLimitBytes: BigInt(GiB) },
      { kind: "VirtualMachine", name: "still", vcpus: 1, memoryLimitBytes: BigInt(GiB), latest: machinePoint(1, { cpu: 0, memoryBytes: 1n }) },
    ];
    show(() => answer([0], { machines }));
    await screen.findByRole("table");
    expect(order()).toEqual(["busy", "idle", "still", "silent"]);
    expect(screen.getByRole("columnheader", { name: "CPU" }).getAttribute("aria-sort")).toBe("descending");
    fireEvent.click(screen.getByRole("button", { name: "Memory" }));
    expect(order()).toEqual(["idle", "busy", "still", "silent"]);
    expect(screen.getByRole("columnheader", { name: "CPU" }).getAttribute("aria-sort")).toBeNull();
    // The phone's list has the same order, by its own control.
    fireEvent.change(screen.getByLabelText("Sort by"), { target: { value: "cpu" } });
    expect(within(screen.getByRole("list")).getAllByRole("link").map((l) => l.getAttribute("href")!.split("/").at(-1))).toEqual(["busy", "idle", "still", "silent"]);
  });

  it("reads the minute under the pointer", async () => {
    show(() => answer([0, 1, 2], { points: [totals(0), totals(1, { cpus: { value: 0.5 } }), totals(2)] }));
    const cpu = (await screen.findAllByTestId("plot-hover"))[0];
    // The sample now is at 10:03, so 10:01 lies 58 of the hour's 60 minutes in.
    vi.spyOn(cpu, "getBoundingClientRect").mockReturnValue({ left: 0, width: 600 } as DOMRect);
    fireEvent.pointerMove(cpu, { clientX: 580 });
    expect(screen.getByRole("tooltip").textContent).toBe("10:010.5 vCPU");
    fireEvent.pointerMove(cpu, { clientX: 600 });
    expect(screen.getByRole("tooltip").textContent).toBe("now1 vCPU");
    fireEvent.pointerLeave(cpu);
    expect(screen.queryByRole("tooltip")).toBeNull();
  });

  it("says when nothing runs, when it did not load, and holds its place while it loads", async () => {
    const idle = { machines: 0, guestUsedMemoryLimit: { value: 0 } };
    show(() => answer([0], { points: [totals(0, idle)], latest: totals(1, idle), machines: [] }));
    expect(await screen.findByText("No machine is running.")).toBeTruthy();
    expect(screen.queryByRole("img", { name: "CPU, last hour" })).toBeNull();
    cleanup();
    show(() => {
      throw new ConnectError("the nodes are away", Code.Unavailable);
    });
    expect(await screen.findByText("Usage did not load")).toBeTruthy();
    expect(screen.getByText("the nodes are away")).toBeTruthy();
    cleanup();
    show(() => never());
    expect(await screen.findByLabelText("Loading")).toBeTruthy();
  });

  it("holds a watch only for a project sampled fast", async () => {
    const project = (fastUsageSampling: boolean) => () => ({ items: [{ ...lists.listProjects().items[0], spec: { tenant: "acme", displayName: "Demo", fastUsageSampling } }] });
    const slow = show(() => answer([0]), { listProjects: project(false) });
    await screen.findByRole("table");
    await waitFor(() => expect(slow.calls).toContain("GetProject"));
    await waitFor(() => expect(slow.client.isFetching()).toBe(0));
    expect(slow.calls).not.toContain("WatchProjectUsage");
    cleanup();
    const fast = show(() => answer([0]), { listProjects: project(true) });
    await waitFor(() => expect(fast.calls).toContain("WatchProjectUsage"));
  });
});
