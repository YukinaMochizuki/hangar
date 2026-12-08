// A pool's ranges as numbers: what is free of them, the first free block of
// a size, and whether a range lies inside or across others.

import { create } from "@bufbuild/protobuf";
import { IPv4PoolSchema } from "@hangar/api/hangar/network/v1alpha1/ipv4_pool_pb";
import { describe, expect, it } from "vitest";
import { platformPages } from "@/components/pages-nav";
import { firstFree, freeBlocks, insideAny, overlapsAny, parseCidr, sizeOf, usageOf } from "@/lib/ipv4-pools";

describe("pool ranges", () => {
  it("reads a range, its base its first address, and refuses what is not one", () => {
    expect(parseCidr("10.20.1.7/22")).toEqual({ base: (10 << 24) + (20 << 16) + (0 << 8), bits: 22 });
    for (const bad of ["10.20.0.0", "10.20.0.256/24", "10.20.0.0/33", "fd00::/8", ""]) expect(parseCidr(bad)).toBeUndefined();
    expect(sizeOf("10.20.0.0/22")).toBe(1024);
  });

  it("lists the free blocks around the held ones, each as large as it aligns, in address order", () => {
    expect(freeBlocks(["10.20.0.0/22"], ["10.20.0.0/26", "10.20.1.0/26", "10.20.2.0/27"])).toEqual([
      "10.20.0.64/26",
      "10.20.0.128/25",
      "10.20.1.64/26",
      "10.20.1.128/25",
      "10.20.2.32/27",
      "10.20.2.64/26",
      "10.20.2.128/25",
      "10.20.3.0/24",
    ]);
    expect(freeBlocks(["192.0.2.0/28", "198.51.100.0/29"], [])).toEqual(["192.0.2.0/28", "198.51.100.0/29"]);
    expect(freeBlocks(["192.0.2.0/28"], ["192.0.2.0/24"])).toEqual([]);
  });

  it("suggests the first free block of a size, and none when no block that large is free", () => {
    expect(firstFree(["10.20.0.0/22"], ["10.20.0.0/26"], 26)).toBe("10.20.0.64/26");
    expect(firstFree(["10.20.0.0/22"], ["10.20.0.0/26"], 24)).toBe("10.20.1.0/24");
    expect(firstFree(["192.0.2.64/26"], ["192.0.2.64/27", "192.0.2.96/28"], 27)).toBeUndefined();
    expect(firstFree(["192.0.2.64/26"], ["192.0.2.64/27", "192.0.2.96/28"], 28)).toBe("192.0.2.112/28");
  });

  it("says whether a range is inside a pool's ranges and whether it overlaps a held one", () => {
    expect(insideAny("10.20.3.0/24", ["10.20.0.0/22"])).toBe(true);
    expect(insideAny("10.20.0.0/21", ["10.20.0.0/22"])).toBe(false);
    expect(overlapsAny("10.20.0.32/27", ["10.20.0.0/26"])).toBe(true);
    expect(overlapsAny("10.20.0.64/26", ["10.20.0.0/26"])).toBe(false);
  });

  it("counts a pool's addresses from its ranges and what its status says routed networks hold", () => {
    const p = create(IPv4PoolSchema, { spec: { cidrs: ["10.20.0.0/22"] }, status: { allocated: ["10.20.0.0/26", "10.20.2.0/27"] } });
    expect(usageOf(p)).toEqual({ total: 1024, used: 96, free: 928 });
  });
});

describe("the platform's pages", () => {
  it("list IPv4 pools only to whoever may list them, after Nodes", () => {
    const labels = (pools: boolean) => platformPages(true, pools).flatMap((s) => s.items.map((i) => i.label));
    expect(labels(true)).toEqual(["Overview", "Nodes", "IPv4 pools", "Billing"]);
    expect(labels(false)).toEqual(["Overview", "Nodes", "Billing"]);
  });
});
