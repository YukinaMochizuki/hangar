import { create } from "@bufbuild/protobuf";
import { MoveChangeType, MoveInterfaceSchema, MoveObjectSchema, MoveRequestSchema, MoveResponseSchema } from "@hangar/api/hangar/tenancy/v1alpha1/move_pb";
import { ProjectSchema } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { describe, expect, it } from "vitest";
import { changeValue, groupChanges, interfacesOf, moveCommand, movedCount, moveName, moveTargets, mustDo, parseMoveName, secretWords } from "@/lib/move";

const obj = (kind: string, name: string) => create(MoveObjectSchema, { kind, name });
const change = (kind: string, name: string, type: MoveChangeType, what: string, oldValue = "", newValue = "", owner?: [string, string], actionRequired = false) => ({
  object: obj(kind, name),
  type,
  what,
  oldValue,
  newValue,
  owner: owner && obj(...owner),
  actionRequired,
});

/** container api moving to prod, as the CLI's test previews it. */
const api = create(MoveResponseSchema, {
  changes: [
    change("Container", "api", MoveChangeType.MOVES_WITH, "project", "web", "prod"),
    change("Container", "api", MoveChangeType.CHANGED, "DNS name", "api.web.hangar.internal", "api.prod.hangar.internal"),
    change("Container", "api", MoveChangeType.KEPT, "IPv4 address of eth0", "10.0.0.2/24", "10.0.0.2/24"),
    change("Machine", "ct-api", MoveChangeType.MOVES_WITH, "project", "web", "prod", ["Container", "api"]),
    change("PublicEndpoint", "api-http", MoveChangeType.MOVES_WITH, "project", "web", "prod", ["Container", "api"]),
    change("PublicEndpoint", "api-http", MoveChangeType.CHANGED, "URL", "https://api-http-web.hangarlab.dev", "https://api-http-prod.hangarlab.dev", ["Container", "api"], true),
    change("Secret", "regcred", MoveChangeType.COPIED, "secret regcred", "", "", ["Container", "api"]),
    change("Disk", "data", MoveChangeType.MOVES_WITH, "project", "web", "prod"),
  ],
});

describe("move", () => {
  it("groups each named object's changes in the answer's order, with what it owns under it", () => {
    const groups = groupChanges(api.changes);
    expect(groups.map((g) => moveName(g.object))).toEqual(["container/api", "disk/data"]);
    expect(groups[0].changes.map((c) => c.what)).toEqual(["DNS name", "IPv4 address of eth0"]);
    expect(groups[0].owned.map((g) => moveName(g.object))).toEqual(["machine/ct-api", "publicendpoint/api-http", "secret/regcred"]);
    expect(groups[0].owned[1].changes.map((c) => c.what)).toEqual(["URL"]);
  });

  it("says what a change does as the CLI does", () => {
    const [own] = groupChanges(api.changes);
    expect(changeValue(own.changes[1])).toEqual({ value: "10.0.0.2/24", kept: true });
    expect(changeValue(own.changes[0])).toEqual({ old: "api.web.hangar.internal", value: "api.prod.hangar.internal" });
    expect(secretWords(MoveChangeType.COPIED, "prod")).toBe("is copied to project prod");
    expect(secretWords(MoveChangeType.REUSED, "prod")).toBe("is not copied: project prod has one");
    expect(secretWords(MoveChangeType.MISSING, "prod")).toBe("is missing in both projects");
  });

  it("lists what the user must do, and counts what moves", () => {
    expect(mustDo(api.changes).map((c) => `${moveName(c.object)} ${c.what}`)).toEqual(["publicendpoint/api-http URL"]);
    expect(movedCount(api.changes)).toEqual({ named: 2, with: 2 });
  });

  it("writes the hangar move command as the CLI takes it", () => {
    const req = create(MoveRequestSchema, {
      sourceProject: "web",
      targetProject: "prod",
      recreateDependents: true,
      objects: [obj("VirtualMachine", "db"), obj("Container", "api"), obj("FileShare", "files")],
      interfaces: [create(MoveInterfaceSchema, { machine: obj("VirtualMachine", "db"), interface: "eth0", network: "back", securityGroups: ["default", "db"] })],
      fileShareNetworks: [{ fileShare: "files", network: "default", targetNetwork: "back" }],
    });
    expect(moveCommand(req)).toBe(
      "hangar move vm/db ct/api fs/files --to prod -p web --interface vm/db:eth0=back:default,db --share-network files:default=back --recreate-dependents",
    );
  });

  it("names a machine's interfaces as its Machine does", () => {
    expect(interfacesOf([])).toEqual([{ name: "eth0", network: "default", securityGroups: ["default"] }]);
    expect(interfacesOf([{ network: "back", securityGroups: [], aliases: [] }, { network: "default", securityGroups: ["web"], aliases: [] }] as never)).toEqual([
      { name: "eth0", network: "back", securityGroups: ["default"] },
      { name: "eth1", network: "default", securityGroups: ["web"] },
    ]);
  });

  it("offers the tenant's other projects, none being deleted", () => {
    const p = (name: string, tenant: string, deleting = false) =>
      create(ProjectSchema, { metadata: { name, deleteTime: deleting ? { seconds: 1n } : undefined }, spec: { tenant, displayName: name.toUpperCase() } });
    expect(moveTargets([p("web", "acme"), p("prod", "acme"), p("old", "acme", true), p("shop", "other")], "web")).toEqual([{ name: "prod", displayName: "PROD" }]);
    expect(moveTargets([p("prod", "acme")], "web")).toEqual([]);
  });

  it("reads an object from the page's address", () => {
    expect(parseMoveName("virtualmachine/db")).toEqual({ kind: "VirtualMachine", name: "db" });
    expect(parseMoveName("fs/files")).toEqual({ kind: "FileShare", name: "files" });
    expect(parseMoveName("network/default")).toBeUndefined();
    expect(parseMoveName("disk/a/b")).toBeUndefined();
  });
});
