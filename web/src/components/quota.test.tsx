// @vitest-environment jsdom

// A project's quota tiles: what is left beside each limit, and the part of
// the limit the tenant's other projects hold hatched on its bar.

import { create } from "@bufbuild/protobuf";
import { LimitsSchema, UsageSchema } from "@hangar/api/hangar/tenancy/v1alpha1/plan_pb";
import { cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { computeTiles, leftOf, QuotaTiles } from "@/components/quota";

afterEach(cleanup);

// A new project of a tenant whose plan is 10 machines, 12 vCPU, 48 GiB and
// 400 GiB, the other projects holding 4, 7, 10 GiB and 160 GiB of it.
const plan = create(LimitsSchema, { machines: 10, cpu: "12", memory: "48Gi", disk: "400Gi" });
const none = create(UsageSchema, {});
const left = create(LimitsSchema, { machines: 6, cpu: "5", memory: "38Gi", disk: "240Gi" });

describe("a project's quota tiles", () => {
  it("say what is left and how much of the limit the tenant's other projects hold", () => {
    const [machines, , memory] = computeTiles(plan, none, left);
    expect(memory).toMatchObject({ used: 0, limit: 48, left: 38 });
    expect(leftOf(memory)).toMatchObject({ taken: 10, notes: ["38 GiB left · shared", "38 left", ""] });
    expect(leftOf(memory)!.title).toBe("This project may add 38 GiB more of its 48 GiB: its tenant's other projects use part of the plan they share with it.");
    expect(leftOf(machines)).toMatchObject({ taken: 4, notes: ["6 left · shared", "6 left", ""] });
  });

  it("hatch nothing where the project's own limit is all that holds it", () => {
    const own = create(LimitsSchema, { memory: "16Gi" });
    const [, , memory] = computeTiles(own, create(UsageSchema, { memory: "4Gi" }), create(LimitsSchema, { memory: "12Gi" }));
    expect(leftOf(memory)).toEqual({ taken: 0, notes: ["12 GiB left", "12 left", ""], title: "This project may add 12 GiB more." });
  });

  it("hatch what the tenant's other projects keep from a project's own limit, and say nothing untrue of it", () => {
    // Own 16 GiB, 4 used; the plan's 48 GiB leaves 4, the other projects holding 40.
    const [, , memory] = computeTiles(create(LimitsSchema, { memory: "16Gi" }), create(UsageSchema, { memory: "4Gi" }), create(LimitsSchema, { memory: "4Gi" }));
    const l = leftOf(memory)!;
    expect(l.taken).toBe(8);
    expect(l.notes[0]).toBe("4 GiB left · shared");
    expect(l.title).toBe("This project may add 4 GiB more of its 16 GiB: its tenant's other projects use part of the plan they share with it.");
  });

  it("draw a pool's memory as reserved and what it may grow to, unhatched, with what the project may still reserve under it and in its title", () => {
    const tiles = computeTiles(plan, none, left);
    render(<QuotaTiles tiles={tiles} loading={false} pool={{ planGi: 48, reservedGi: 10, ceilingGi: 20, capGi: 96 }} cpuPool={{ planCPU: 12, vcpus: 7, capCPU: 24 }} />);
    const memory = screen.getByTitle(/^Your running machines have 10 GiB/);
    expect(memory.getAttribute("title")).toBe("Your running machines have 10 GiB of your plan's 48 GiB reserved, and can use up to 20 GiB together. This project may reserve 38 GiB more.");
    // The wide line, and the narrow one with its note under the bar.
    expect(memory.textContent).toContain("10reserved·20up to/ 48 GiB");
    expect(memory.textContent).toContain("Memory reserved");
    for (const n of within(memory).getAllByText("up to 20 · 38 left")) expect(n.className).toContain("text-muted");
    expect(parseFloat(within(memory).getByTestId("memory-up-to").style.width)).toBeCloseTo((10 / 48) * 100, 1);
    // The vCPU tile says how many vCPUs the project may add, beside the number and under the bar.
    expect(screen.getAllByText("can add 5")).toHaveLength(2);
    // Machines and disk are plain tiles: two hatches, none on the pool tiles.
    expect(screen.getAllByTestId("meter-taken")).toHaveLength(2);
    cleanup();
    // Past the plan, what they may grow to fills the bar; the vCPU tile keeps the pool's own note.
    render(<QuotaTiles tiles={tiles} loading={false} pool={{ planGi: 48, reservedGi: 10, ceilingGi: 51, capGi: 96 }} cpuPool={{ planCPU: 12, vcpus: 7, capCPU: 24, slowedPercent: 12 }} />);
    expect(document.body.textContent).toContain("51up to");
    expect(parseFloat(screen.getByTestId("memory-up-to").style.width)).toBeCloseTo((38 / 48) * 100, 1);
    // Slowed within the plan, it still says what may be added, after the slowed share.
    expect(screen.getAllByText("slowed 12% · can add 5")).toHaveLength(2);
    cleanup();
    render(<QuotaTiles tiles={computeTiles(plan, none, create(LimitsSchema, { memory: "0" }))} loading={false} pool={{ planGi: 48, reservedGi: 48, ceilingGi: 48, capGi: 96 }} />);
    for (const n of screen.getAllByText("up to 48 · 0 left")) expect(n.className).toContain("text-fail");
    // All of the plan reserved: the reserved part is the whole bar, red.
    expect(screen.queryByTestId("memory-up-to")).toBeNull();
  });

  it("keep saying what a pooled project may add once its vCPUs pass the plan's CPUs", () => {
    // Plan 12 CPUs at 200%: 14 asked to run, 10 more may be added.
    const tiles = computeTiles(plan, none, create(LimitsSchema, { machines: 6, cpu: "10", memory: "38Gi", disk: "240Gi" }));
    render(<QuotaTiles tiles={tiles} loading={false} cpuPool={{ planCPU: 12, vcpus: 14, capCPU: 24 }} />);
    const cpu = screen.getByTitle(/^Your machines share the 12 CPUs/);
    expect(cpu.getAttribute("title")).toBe("Your machines share the 12 CPUs of your plan. This project may add 10 vCPUs more.");
    expect(within(cpu).getAllByText("2 over plan · can add 10")).toHaveLength(2);
    expect(cpu.textContent).not.toContain("%");
    for (const n of within(cpu).getAllByText("2 over plan · can add 10")) expect(n.className).toContain("text-pending");
    cleanup();
    // Slowed too: both, and the title keeps what may be added after why it ran slower.
    render(<QuotaTiles tiles={tiles} loading={false} cpuPool={{ planCPU: 12, vcpus: 14, capCPU: 24, slowedPercent: 12 }} />);
    const slowed = screen.getByTitle(/^Your machines used all 12 CPUs/);
    expect(slowed.getAttribute("title")).toBe("Your machines used all 12 CPUs of your plan for 12% of the last hour, so they ran slower. This project may add 10 vCPUs more.");
    expect(within(slowed).getAllByText("2 over plan · slowed 12% · can add 10")).toHaveLength(2);
    cleanup();
    // At the cap: nothing more may be added, in red.
    render(<QuotaTiles tiles={computeTiles(plan, none, create(LimitsSchema, { cpu: "0" }))} loading={false} cpuPool={{ planCPU: 12, vcpus: 24, capCPU: 24 }} />);
    expect(screen.getByTitle(/^Your machines share/).getAttribute("title")).toBe("Your machines share the 12 CPUs of your plan. This project may add 0 vCPUs more.");
    for (const n of screen.getAllByText("12 over plan · can add 0")) expect(n.className).toContain("text-fail");
  });

  it("say nothing of what is left without status.available, as a tenant's Overview has none", () => {
    for (const t of computeTiles(plan, none)) expect(leftOf(t)).toBeUndefined();
    render(<QuotaTiles tiles={computeTiles(plan, none)} loading={false} />);
    expect(document.body.textContent).not.toContain("left");
    expect(screen.queryByTestId("meter-taken")).toBeNull();
  });

  it("draw the note and the hatched part, which turns the bar amber with little left and red with none", () => {
    render(<QuotaTiles tiles={computeTiles(plan, none, left)} loading={false} />);
    expect(document.body.textContent).toContain("38 GiB left · shared");
    const taken = screen.getAllByTestId("meter-taken");
    expect(taken).toHaveLength(4);
    // Memory: 10 of 48 GiB.
    expect(parseFloat(taken[2].style.width)).toBeCloseTo((10 / 48) * 100, 1);
    cleanup();
    const full = create(LimitsSchema, { machines: 1, cpu: "0", memory: "38Gi", disk: "240Gi" });
    render(<QuotaTiles tiles={computeTiles(plan, none, full)} loading={false} />);
    const bars = [...document.querySelectorAll("[data-testid=meter-taken]")].map((t) => t.previousElementSibling!.className);
    expect(bars[0]).toContain("bg-pending");
    expect(bars[1]).toContain("bg-fail");
    // Beside the number and, on a narrow screen, under the bar.
    const notes = screen.getAllByText("0 left · shared");
    expect(notes).toHaveLength(2);
    for (const n of notes) expect(n.className).toContain("text-fail");
  });
});
