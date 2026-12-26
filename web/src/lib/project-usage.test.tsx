// @vitest-environment jsdom

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ProjectCapabilityService,
  ProjectUsageResponseSchema,
  WatchProjectUsageResponseSchema,
  type ProjectUsageRequest,
  type ProjectUsageResponse,
  type WatchProjectUsageResponse,
} from "@hangar/api/hangar/tenancy/v1alpha1/project_capability_pb";
import { act, cleanup, renderHook } from "@testing-library/react";
import { StrictMode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cpusText, follow, gib, joined, percent, rate, rateMax, toProjectUsage, usageAskMs, useProjectUsage, watchAgainMs, watchSilentMs, type Held } from "@/lib/project-usage";
import { fakeApi, withApi } from "@/test/harness";
import { answer, container, machinePoint, minute, totals } from "@/test/project-usage";

const GiB = 2 ** 30;
const minutesOf = (r: ProjectUsageResponse) => r.points.map((p) => new Date(Number(p.time!.seconds) * 1000).getUTCMinutes());
const view = (r: ProjectUsageResponse) => toProjectUsage({ usage: r, intervalSeconds: 10 });

describe("toProjectUsage", () => {
  it("keeps what nothing says unset, and leaves it out of the line", () => {
    const u = view(answer([0, 1], { points: [totals(0), totals(1, { cpus: { machinesMissing: 1 } })], latest: totals(2, { cpus: { machinesMissing: 2 } }) }));
    expect(u.cpu.now).toBeUndefined();
    expect(u.cpu.missing).toBe(2);
    expect(u.cpu.points.map((p) => p.value)).toEqual([1]);
    expect(cpusText(u.cpu.now)).toBe("–");
  });

  it("keeps zero as a value", () => {
    const u = view(answer([0], { latest: totals(1, { cpus: { value: 0 } }) }));
    expect(u.cpu.now).toBe(0);
    expect(cpusText(u.cpu.now)).toBe("0");
  });

  it("names a kind of memory and of disk space only when the project has it", () => {
    const one = view(answer([0]));
    expect(one.guestMemory).toMatchObject({ now: GiB, of: 4 * GiB });
    expect(one.hostMemory).toBeUndefined();
    expect(one.filesystem).toEqual({ used: 2 * GiB, size: 10 * GiB });
    expect(one.storage).toBeUndefined();
    const both = view(answer([0], { latest: totals(1, { hostHeldMemory: { value: 6 * GiB }, hostHeldMemoryLimit: { value: 8 * GiB }, storageUsed: { value: GiB }, storageSize: { value: 5 * GiB } }) }));
    expect(both.guestMemory?.now).toBe(GiB);
    expect(both.hostMemory).toMatchObject({ now: 6 * GiB, of: 8 * GiB });
    expect(both.storage).toEqual({ used: GiB, size: 5 * GiB });
  });

  it("does not count a VM as left out of the pressure, and a VM has none", () => {
    const u = view(
      answer([0], {
        latest: totals(1, { ioPressure: { value: 0.3, machinesMissing: 1 } }),
        machines: [container("api", [0], 1), { kind: "VirtualMachine", name: "db", vcpus: 4, memoryLimitBytes: BigInt(8 * GiB), latest: machinePoint(1) }],
      }),
    );
    expect(u.pressure?.io).toMatchObject({ now: 0.3 });
    expect(u.pressure?.io.missing).toBeUndefined();
    expect(u.pressureMissing).toBe(0);
    expect(u.machines[1].pressure).toBeUndefined();
    expect(view(answer([0], { machines: [container("api", [0], 1, { pressure: undefined })] })).pressureMissing).toBe(1);
  });

  it("gives a machine's CPU in CPUs, and counts the unnamed machines as running", () => {
    const u = view(answer([0], { other: totals(1, { machines: 3, cpus: { value: 0.4 }, vcpus: { value: 3 } }) }));
    expect(u.machines[0].cpu).toMatchObject({ now: 1, of: 2 });
    expect(u.other).toMatchObject({ count: 3, cpu: { now: 0.4, of: 3 } });
    expect(u.running).toBe(4);
  });

  it("is idle only when nothing ran all hour and every node was read", () => {
    const none = { machines: 0, guestUsedMemoryLimit: { value: 0 } };
    const quiet = { points: [totals(0, none)], latest: totals(1, none), machines: [] };
    expect(view(answer([0], quiet)).idle).toBe(true);
    expect(view(answer([0], { ...quiet, nodesUnread: 1 })).idle).toBe(false);
    expect(view(answer([0], { ...quiet, points: [totals(0)] })).idle).toBe(false);
  });
});

describe("joined", () => {
  it("adds the minutes since to the hour, and to each machine still running", () => {
    const r = joined(answer([0, 1]), answer([2]));
    expect(minutesOf(r)).toEqual([0, 1, 2]);
    expect(r.machines[0].points).toHaveLength(3);
    const gone = joined(answer([0, 1]), answer([2], { machines: [container("web", [2], 3)] }));
    expect(gone.machines.map((m) => [m.name, m.points.length])).toEqual([["web", 1]]);
  });

  it("drops what a machine used before it stopped or was another size", () => {
    const have = answer([0, 1, 2]);
    const next = (minutes: number[], now: number, over = {}) => joined(have, answer(minutes, { machines: [{ ...container("api", minutes, now), ...over }] })).machines[0].points.length;
    expect(next([3], 4)).toBe(4);
    expect(next([], 4)).toBe(3);
    expect(next([8, 9], 10)).toBe(2);
    expect(next([], 9)).toBe(0);
    expect(next([3], 4, { vcpus: 8 })).toBe(1);
    expect(next([3], 4, { memoryLimitBytes: 1n })).toBe(1);
  });

  it("takes a machine's minutes as a whole answer has them, and keeps them while its node says nothing", () => {
    const have = answer([0, 1, 2]);
    expect(joined(have, answer([0, 1, 2], { machines: [container("api", [2], 3)] }), true).machines[0].points).toHaveLength(1);
    expect(joined(have, answer([0, 1, 2], { machines: [{ ...container("api", [], 3), latest: undefined }] }), true).machines[0].points).toHaveLength(3);
  });

  it("keeps an hour", () => {
    const hour = Array.from({ length: 60 }, (_, i) => i);
    const r = joined(answer(hour), answer([60, 61]));
    expect(r.points).toHaveLength(60);
    expect(r.points[0].time).toEqual(minute(2));
    expect(r.machines[0].points).toHaveLength(60);
  });

  it("takes a minute from the answer that leaves out fewer nodes", () => {
    const have = answer([], { points: [totals(0, { cpus: { value: 5 } }), totals(1, { cpus: { value: 1, nodesMissing: 1 } })] });
    const again = answer([], { points: [totals(0, { cpus: { value: 2, nodesMissing: 1 } }), totals(1, { cpus: { value: 6 } })] });
    expect(joined(have, again).points.map((p) => p.cpus?.value)).toEqual([5, 6]);
  });
});

describe("follow", () => {
  const held = (r: ProjectUsageResponse, without: number): Held => ({ usage: r, without, intervalSeconds: 10 });

  it("asks for the whole hour again once a node is read again", async () => {
    const ask = vi.fn(async () => answer([0, 1, 2]));
    const have = held(answer([0, 1], { nodesUnread: 1 }), 1);
    const same = await follow(() => have, answer([2], { nodesUnread: 1 }), false, 10, ask);
    expect(ask).not.toHaveBeenCalled();
    expect(same.without).toBe(1);
    const back = await follow(() => have, answer([2]), false, 10, ask);
    expect(ask).toHaveBeenCalledTimes(1);
    expect(back.without).toBe(0);
  });

  it("asks at the next answer too when that ask failed", async () => {
    const have = held(answer([0]), 1);
    const r = await follow(() => have, answer([1]), false, 10, async () => Promise.reject(new Error("down")));
    expect(r.without).toBe(1);
    expect(minutesOf(r.usage)).toEqual([0, 1]);
  });

  it("joins what is held when the hour comes, not what was before it", async () => {
    let have = held(answer([0]), 1);
    const r = await follow(() => have, answer([1]), false, 10, async () => {
      have = held(answer([0, 1, 2]), 0);
      return answer([0, 1]);
    });
    expect(minutesOf(r.usage)).toEqual([0, 1, 2]);
  });
});

/** A stream the test feeds: each opened gets its own. */
type Stream = { send: (m: WatchProjectUsageResponse) => void; end: (err?: Error) => void; closed: boolean };

/** As the console sets it, so an answer is new for 2 s. */
const staleTime = 2000;

function api(asked: (r: ProjectUsageRequest) => ProjectUsageResponse = () => answer([0, 1])) {
  const streams: Stream[] = [];
  const a = fakeApi((r) =>
    r.service(ProjectCapabilityService, {
      projectUsage: async (req) => asked(req),
      watchProjectUsage: async function* (_, ctx) {
        const queue: (WatchProjectUsageResponse | Error | null)[] = [];
        let wake = () => {};
        const put = (m: WatchProjectUsageResponse | Error | null) => {
          queue.push(m);
          wake();
        };
        const s: Stream = { send: put, end: (err) => put(err ?? null), closed: false };
        streams.push(s);
        ctx.signal.addEventListener("abort", () => {
          s.closed = true;
          put(null);
        });
        for (;;) {
          while (queue.length === 0) await new Promise<void>((done) => (wake = done));
          const m = queue.shift()!;
          if (m === null) return;
          if (m instanceof Error) throw m;
          yield m;
        }
      },
    }),
  );
  a.client.setDefaultOptions({ queries: { retry: false, staleTime } });
  return { ...a, streams, asks: () => a.requests.filter((r) => r.method === "ProjectUsage").map((r) => r.request as ProjectUsageRequest) };
}

const message = (r: ProjectUsageResponse, seconds = 2n) => create(WatchProjectUsageResponseSchema, { usage: r, interval: { seconds } });

let visibility: DocumentVisibilityState = "visible";
const show = (v: DocumentVisibilityState) =>
  act(async () => {
    visibility = v;
    document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
    await vi.advanceTimersByTimeAsync(5);
  });
const pass = (time: number) => act(async () => void (await vi.advanceTimersByTimeAsync(time)));

describe("useProjectUsage", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    visibility = "visible";
    vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  const run = (a: ReturnType<typeof api>, opts?: { project?: string; ask?: boolean; watch?: boolean }) =>
    renderHook(({ project = "demo", ...p }: NonNullable<typeof opts>) => useProjectUsage(project, p), { wrapper: withApi(a), initialProps: opts ?? {} });

  it("asks for the hour, then every 10 s for what is newer", async () => {
    const a = api((r) => (r.since ? answer([2]) : answer([0, 1])));
    const { result } = run(a);
    expect(result.current.loading).toBe(true);
    await pass(5);
    expect(result.current.data?.cpu.points).toHaveLength(2);
    await pass(usageAskMs);
    expect(a.asks().map((r) => r.since)).toEqual([undefined, minute(1)]);
    expect(result.current.data?.cpu.points).toHaveLength(3);
    expect(a.streams).toHaveLength(0);
  });

  it("asks nothing when told not to", async () => {
    const a = api();
    const { result } = run(a, { ask: false, watch: true });
    await pass(usageAskMs * 2);
    expect(a.calls).toEqual([]);
    expect(result.current.loading).toBe(false);
  });

  it("does not ask while the tab is hidden, and does at once when it is shown", async () => {
    const a = api();
    run(a);
    await pass(5);
    await show("hidden");
    await pass(usageAskMs * 5);
    expect(a.asks()).toHaveLength(1);
    await show("visible");
    expect(a.asks()).toHaveLength(2);
  });

  it("hides the last answer when an ask fails, and has the hour still when the next does not", async () => {
    let fail = false;
    const a = api((r) => {
      if (fail) throw new ConnectError("down", Code.Unavailable);
      return r.since ? answer([2]) : answer([0, 1]);
    });
    const { result } = run(a);
    await pass(5);
    fail = true;
    await pass(usageAskMs);
    expect(result.current.data).toBeUndefined();
    expect(result.current.error).toBeTruthy();
    fail = false;
    await pass(usageAskMs);
    expect(result.current.data?.cpu.points).toHaveLength(3);
  });

  it("watches a project sampled fast instead of asking once the watch answers, with the interval each message says", async () => {
    const a = api();
    const { result } = run(a, { watch: true });
    await pass(5);
    expect(a.streams).toHaveLength(1);
    a.streams[0].send(message(answer([0, 1])));
    await pass(5);
    a.streams[0].send(message(answer([2])));
    await pass(5);
    expect(result.current.data).toMatchObject({ intervalSeconds: 2 });
    expect(result.current.data?.cpu.points).toHaveLength(3);
    a.streams[0].send(message(answer([]), 10n));
    await pass(5);
    expect(result.current.data?.intervalSeconds).toBe(10);
    const before = a.asks().length;
    await pass(usageAskMs * 2);
    expect(a.asks()).toHaveLength(before);
  });

  it("closes the watch with the tab hidden and with the page left, and opens it again when shown", async () => {
    const a = api();
    const { unmount } = run(a, { watch: true });
    await pass(5);
    await show("hidden");
    expect(a.streams[0].closed).toBe(true);
    await pass(watchAgainMs * 2);
    expect(a.streams).toHaveLength(1);
    await show("visible");
    expect(a.streams).toHaveLength(2);
    unmount();
    await pass(5);
    expect(a.streams[1].closed).toBe(true);
    const before = a.asks().length;
    await pass(usageAskMs * 2);
    expect(a.asks()).toHaveLength(before);
  });

  it("asks at once when the project is no longer sampled fast, and closes the watch", async () => {
    const a = api();
    const { result, rerender } = run(a, { watch: true });
    await pass(5);
    a.streams[0].send(message(answer([0, 1])));
    await pass(5);
    expect(result.current.data?.intervalSeconds).toBe(2);
    const before = a.asks().length;
    rerender({ watch: false });
    await pass(10);
    expect(a.streams[0].closed).toBe(true);
    expect(a.asks()).toHaveLength(before + 1);
    expect(result.current.data?.intervalSeconds).toBe(10);
  });

  it("closes one project's watch and opens the next's", async () => {
    const a = api();
    const { result, rerender } = run(a, { watch: true });
    await pass(5);
    a.streams[0].send(message(answer([0, 1, 2])));
    await pass(5);
    rerender({ project: "other", watch: true });
    await pass(10);
    expect(a.streams.map((s) => s.closed)).toEqual([true, false]);
    expect(result.current.data?.cpu.points).toHaveLength(2);
  });

  it("holds one watch under StrictMode", async () => {
    const a = api();
    const Api = withApi(a);
    renderHook(() => useProjectUsage("demo", { watch: true }), {
      wrapper: ({ children }) => (
        <StrictMode>
          <Api>{children}</Api>
        </StrictMode>
      ),
    });
    await pass(5);
    expect(a.streams.filter((s) => !s.closed)).toHaveLength(1);
  });

  it("goes on asking while a watch opens and says nothing", async () => {
    const a = api();
    const { result } = run(a, { watch: true });
    await pass(10);
    expect(result.current.data).toBeDefined();
    await pass(watchSilentMs + watchAgainMs * 2);
    expect(a.streams.length).toBeGreaterThan(1);
    expect(a.asks().length).toBeGreaterThanOrEqual(9);
  });

  it("asks every 10 s once a watch fails, and tries the watch again", async () => {
    const a = api();
    const { result } = run(a, { watch: true });
    await pass(5);
    a.streams[0].send(message(answer([0, 1])));
    await pass(5);
    const before = a.asks().length;
    a.streams[0].end(new ConnectError("too many calls", Code.ResourceExhausted));
    await pass(5);
    await pass(5);
    expect(a.asks()).toHaveLength(before + 1);
    expect(result.current.data?.intervalSeconds).toBe(10);
    await pass(usageAskMs);
    expect(a.asks()).toHaveLength(before + 2);
    await pass(watchAgainMs);
    expect(a.streams).toHaveLength(2);
  });

  it("lets go of a watch that falls silent", async () => {
    const a = api();
    run(a, { watch: true });
    await pass(5);
    a.streams[0].send(message(answer([0])));
    await pass(watchSilentMs - 10);
    expect(a.streams[0].closed).toBe(false);
    await pass(10);
    expect(a.streams[0].closed).toBe(true);
    expect(a.asks().length).toBeGreaterThan(0);
  });
});

describe("the figures", () => {
  it("reads as the unit that fits", () => {
    expect([undefined, 0, 340, 12_288, 4.2 * 2 ** 20, 3 * GiB].map(rate)).toEqual(["–", "0", "340 B/s", "12 KiB/s", "4.2 MiB/s", "3 GiB/s"]);
    expect([undefined, 0.34, 0.007, 0].map(percent)).toEqual(["–", "34%", "0.7%", "0%"]);
    expect([1.5 * GiB, 40 * 2 ** 20, 2 ** 20, 0].map(gib)).toEqual(["1.5", "0.04", "<0.01", "0"]);
    expect([0.004, 0.0001, 0.05].map(cpusText)).toEqual(["<0.01", "<0.01", "0.05"]);
    expect(percent(0.0001)).toBe("<0.1%");
  });

  it("puts a round top over every value", () => {
    expect(rateMax([])).toBe(2 * 1024);
    expect(rateMax([97 * 2 ** 20])).toBe(200 * 2 ** 20);
    for (const v of [900 * 2 ** 20, 5 * GiB, 700 * GiB]) expect(rateMax([v])).toBeGreaterThan(v);
  });
});

it("reads an answer with nothing in it", () => {
  const u = view(create(ProjectUsageResponseSchema, { nodesUnread: 2 }));
  expect(u).toMatchObject({ idle: false, nodesUnread: 2, machines: [] });
  expect(u.running).toBeUndefined();
  expect(u.cpu).toEqual({ points: [] });
});
