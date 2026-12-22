import { create } from "@bufbuild/protobuf";
import { ContainerRunState, ContainerSchema, Protocol, RestartPolicy, type Container } from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import { NetworkInterfaceSchema } from "@hangar/api/hangar/compute/v1alpha1/interface_pb";
import { VirtualMachineRunState, VirtualMachineSchema, VirtualMachineTPMSchema, type VirtualMachine } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { describe, expect, it } from "vitest";
import {
  advancedOf,
  changesOf,
  editedObject,
  interfacesOf,
  networkFieldsOf,
  quotaDelta,
  volumeRowsOf,
  type Change,
} from "@/lib/machine-edit";
import { splitWords } from "@/lib/shell-words";
import { advancedSpec } from "@/components/container-advanced";

const web = () =>
  create(ContainerSchema, {
    metadata: { name: "web", project: "demo", resourceVersion: 21n, labels: { team: "a" } },
    spec: {
      image: "nginx:1",
      command: ["/bin/sh", "-c"],
      args: ["echo 'hi there' && sleep infinity"],
      env: [{ name: "MODE", value: "prod" }],
      ports: [{ name: "http", port: 80, protocol: Protocol.TCP }],
      restartPolicy: RestartPolicy.ON_FAILURE,
      resources: { cpu: "1", memory: "512Mi" },
      runState: ContainerRunState.STOPPED,
      interfaces: [{ network: "default", securityGroups: [] }, { network: "data", securityGroups: ["db"] }],
      imagePullSecrets: ["ghcr"],
      volumes: [{ source: "cache", target: "/cache", readOnly: false, volume: { nocopy: true, subpath: "a" } }],
    },
  });

const db = () =>
  create(VirtualMachineSchema, {
    metadata: { name: "db", project: "demo", resourceVersion: 42n },
    spec: {
      resources: { cpu: "3", memory: "6Gi" },
      rootDisk: { source: { case: "fromImage", value: { image: { name: "ubuntu-24.04" }, size: "30Gi" } } },
      runState: VirtualMachineRunState.STOPPED,
      userData: "#cloud-config\n",
      fileShares: [{ name: "media", readOnly: true }],
      disks: [{ disk: "db-data" }],
      sshAuthorizedKeys: ["ssh-ed25519 AAAA me"],
      interfaces: [{ network: "default" }, { network: "data", securityGroups: ["db"] }],
    },
  });

const effects = (cs: Change[]) => Object.fromEntries(cs.map((c) => [c.field, c.effect]));

describe("prefilling the form from an object", () => {
  it("reads the interfaces, empty groups being the network's default", () => {
    expect(networkFieldsOf(web().spec!.interfaces)).toEqual({ network: "default", groups: ["default"], extra: [{ network: "data", groups: ["db"] }] });
    expect(networkFieldsOf([])).toEqual({ network: "default", groups: ["default"], extra: [] });
  });

  it("reads the process as lines that split back into the spec's words", () => {
    const a = advancedOf(web());
    expect(splitWords(a.entrypoint).words).toEqual(["/bin/sh", "-c"]);
    expect(splitWords(a.command).words).toEqual(["echo 'hi there' && sleep infinity"]);
    expect(a.restart).toBe("on-failure");
    expect(a.env.map((e) => [e.name, e.value])).toEqual([["MODE", "prod"]]);
  });

  it("reads the volumes", () => {
    expect(volumeRowsOf(web())).toEqual([{ source: "cache", kind: "Disk", target: "/cache", readOnly: false }]);
  });
});

describe("editedObject", () => {
  it("keeps a burstable machine's baseline through a resize, which rewrites its resources", () => {
    const burstable = (o: Container | VirtualMachine) => {
      o.spec!.resources!.cpuBaseline = 20;
      return o;
    };
    expect((editedObject(burstable(web()), { cpu: "2" }) as Container).spec?.resources?.cpuBaseline).toBe(20);
    expect((editedObject(burstable(db()), { cpu: "4", memory: "8Gi" }) as VirtualMachine).spec?.resources?.cpuBaseline).toBe(20);
    expect((editedObject(burstable(web()), { cpuBaseline: 0 }) as Container).spec?.resources?.cpuBaseline).toBe(0);
  });

  it("keeps what the form does not show: labels, version, run state, ports, pull secrets, volume options", () => {
    const o = editedObject(web(), { image: "nginx:2", volumes: [{ source: "cache", kind: "Disk", target: "/data", readOnly: true }] }) as Container;
    expect(o.metadata?.resourceVersion).toBe(21n);
    expect(o.metadata?.labels).toEqual({ team: "a" });
    expect(o.spec?.runState).toBe(ContainerRunState.STOPPED);
    expect(o.spec?.ports.map((p) => p.name)).toEqual(["http"]);
    expect(o.spec?.imagePullSecrets).toEqual(["ghcr"]);
    expect(o.spec?.volumes[0]).toMatchObject({ source: "cache", target: "/data", readOnly: true, volume: { nocopy: true, subpath: "a" } });
    expect(o.spec?.image).toBe("nginx:2");
  });

  it("changes nothing it is not asked to, and leaves its base as it was", () => {
    const base = web();
    expect(changesOf(base, editedObject(base, {}))).toEqual([]);
    editedObject(base, { image: "nginx:2" });
    expect(base.spec?.image).toBe("nginx:1");
  });

  it("keeps a VM's root disk, keys, user data and file shares when its size changes", () => {
    const o = editedObject(db(), { cpu: "4", memory: "8Gi" }) as VirtualMachine;
    expect(o.spec?.resources).toMatchObject({ cpu: "4", memory: "8Gi" });
    expect(o.spec?.rootDisk?.source).toEqual(db().spec?.rootDisk?.source);
    expect(o.spec?.userData).toBe("#cloud-config\n");
    expect(o.spec?.runState).toBe(VirtualMachineRunState.STOPPED);
    expect(o.spec?.sshAuthorizedKeys).toEqual(["ssh-ed25519 AAAA me"]);
    expect(o.spec?.fileShares.map((f) => [f.name, f.readOnly])).toEqual([["media", true]]);
    expect(o.spec?.disks.map((d) => d.disk)).toEqual(["db-data"]);
    expect(o.spec?.interfaces).toEqual(db().spec?.interfaces);
    expect({ ...o.spec, resources: undefined }).toEqual({ ...db().spec, resources: undefined });
  });

  it("keeps the interfaces' aliases, which the form does not show, through the form's fields", () => {
    const nics = [create(NetworkInterfaceSchema, { network: "data", aliases: ["db"] }), create(NetworkInterfaceSchema, { network: "default", aliases: ["pg", "sql"] })];
    const f = networkFieldsOf(nics);
    expect(f).toEqual({ network: "data", groups: ["default"], aliases: ["db"], extra: [{ network: "default", groups: ["default"], aliases: ["pg", "sql"] }] });
    expect(interfacesOf(f).map((n) => n.aliases)).toEqual([["db"], ["pg", "sql"]]);
    expect(interfacesOf(networkFieldsOf([create(NetworkInterfaceSchema, { network: "default", aliases: ["db"] })]))).toHaveLength(1);
  });

  it("writes one interface on default in its default group as no interfaces", () => {
    expect(interfacesOf({ network: "default", groups: ["default"], extra: [] })).toEqual([]);
    expect(interfacesOf({ network: "default", groups: ["default", "web"], extra: [] })).toEqual([create(NetworkInterfaceSchema, { network: "default", securityGroups: ["default", "web"] })]);
  });
});

describe("changesOf: what applying does, per field", () => {
  it("a container's image rebuilds the root disk", () => {
    expect(effects(changesOf(web(), editedObject(web(), { image: "nginx:2" })))).toEqual({ image: "rebuild" });
    expect(changesOf(web(), editedObject(web(), { image: "nginx:2" }))[0]!.detail).toBe("nginx:1 → nginx:2");
  });

  it("a container's interfaces, volumes, process and size restart it; its disk grows in place", () => {
    const next = editedObject(web(), {
      interfaces: [],
      volumes: [],
      command: [],
      args: ["serve"],
      env: [{ name: "MODE", value: "dev" }, { name: "DEBUG", value: "1" }],
      restartPolicy: RestartPolicy.NEVER,
      cpu: "2",
      memory: "4Gi",
      disk: "20Gi",
    });
    const cs = changesOf(web(), next);
    expect(effects(cs)).toEqual({
      interfaces: "restart",
      volumes: "restart",
      command: "restart",
      args: "restart",
      env: "restart",
      restartPolicy: "restart",
      size: "restart",
      disk: "nothing",
    });
    expect(cs.find((c) => c.field === "env")!.detail).toBe("MODE changed, DEBUG added");
    expect(cs.find((c) => c.field === "disk")!.detail).toBe("10 → 20 GiB");
    expect(cs.find((c) => c.field === "restartPolicy")!.detail).toBe("on-failure → no");
  });

  it("interfaces whose aliases alone changed restart nothing", () => {
    for (const base of [web(), db()]) {
      const nics = base.spec!.interfaces.map((n) => create(NetworkInterfaceSchema, { network: n.network, securityGroups: n.securityGroups, aliases: ["cache"] }));
      expect(effects(changesOf(base, editedObject(base, { interfaces: nics })))).toEqual({ interfaces: "nothing" });
      nics[0]!.network = "other";
      expect(effects(changesOf(base, editedObject(base, { interfaces: nics })))).toEqual({ interfaces: "restart" });
    }
  });

  it("a container's image pull secrets restart nothing", () => {
    const next = web();
    next.spec!.imagePullSecrets = ["ghcr", "quay"];
    expect(effects(changesOf(web(), next))).toEqual({ imagePullSecrets: "nothing" });
  });

  it("a VM's resources and interfaces restart it; its file shares and user data restart nothing", () => {
    const next = editedObject(db(), { cpu: "4", interfaces: [create(NetworkInterfaceSchema, { network: "data" })] }) as VirtualMachine;
    next.spec!.fileShares = [];
    next.spec!.userData = "";
    expect(effects(changesOf(db(), next))).toEqual({ size: "restart", interfaces: "restart", fileShares: "nothing", userData: "nothing" });
  });

  it("a VM's serial number restarts it, set and cleared alike, and keeps its TPM", () => {
    const tpm = db();
    tpm.spec!.tpm = create(VirtualMachineTPMSchema, { enabled: true });
    const set = editedObject(tpm, { serialNumber: "ARX-0042" }) as VirtualMachine;
    expect(set.spec?.platform?.serialNumber).toBe("ARX-0042");
    expect(set.spec?.tpm?.enabled).toBe(true);
    const cs = changesOf(tpm, set);
    expect(effects(cs)).toEqual({ platform: "restart" });
    expect(cs[0]!.detail).toBe("the platform's → ARX-0042");
    const cleared = editedObject(set, { serialNumber: "" }) as VirtualMachine;
    expect(cleared.spec?.platform).toBeUndefined();
    expect(changesOf(set, cleared)[0]!.detail).toBe("ARX-0042 → the platform's");
  });

  it("a VM's secrets restart nothing, said by name, and are written only when asked", () => {
    const base = db();
    base.spec!.secrets = ["db-creds", "api-token"];
    const next = editedObject(base, { vmSecrets: ["api-token", "tls"] }) as VirtualMachine;
    expect(next.spec?.secrets).toEqual(["api-token", "tls"]);
    expect(changesOf(base, next)).toEqual([{ field: "secrets", label: "Secrets", effect: "nothing", detail: "tls added, db-creds removed" }]);
    // Another change keeps them as they were.
    expect((editedObject(base, { cpu: "4" }) as VirtualMachine).spec?.secrets).toEqual(["db-creds", "api-token"]);
    expect(changesOf(base, editedObject(base, { vmSecrets: ["api-token", "db-creds"] }))[0]!.detail).toBe("reordered");
  });
});

describe("quotaDelta", () => {
  it("is what the change adds, never the machine's whole size", () => {
    expect(quotaDelta(web(), editedObject(web(), { cpu: "2", memory: "2Gi", disk: "15Gi" }))).toEqual({ cpu: 1, memoryGi: 1.5, diskGi: 5 });
    expect(quotaDelta(db(), editedObject(db(), { cpu: "2", memory: "4Gi" }))).toEqual({ cpu: -1, memoryGi: -2, diskGi: 0 });
  });

  it("counts a container's unset resources as the defaults it runs with", () => {
    const bare = create(ContainerSchema, { metadata: { name: "x", resourceVersion: 1n }, spec: { image: "a" } });
    expect(quotaDelta(bare, editedObject(bare, { cpu: "1", memory: "512Mi", disk: "10Gi" }))).toEqual({ cpu: 0, memoryGi: 0, diskGi: 0 });
  });
});

describe("a reservation in a pool", () => {
  const shared = (reserved: string) =>
    create(ContainerSchema, { metadata: { name: "web", resourceVersion: 1n }, spec: { image: "a", resources: { cpu: "2", memory: "4Gi", memoryReserved: reserved, disk: "10Gi" } } });

  it("is kept by a change of anything else in resources, and replaced when written", () => {
    const grown = editedObject(shared("2Gi"), { disk: "20Gi" }) as Container;
    expect(grown.spec?.resources).toMatchObject({ memory: "4Gi", memoryReserved: "2Gi", disk: "20Gi" });
    const dedicated = editedObject(shared("2Gi"), { memoryReserved: "" }) as Container;
    expect(dedicated.spec?.resources?.memoryReserved).toBe("");
    const vm = editedObject(db(), { memoryReserved: "3Gi" }) as VirtualMachine;
    expect(vm.spec?.resources).toMatchObject({ cpu: "3", memory: "6Gi", memoryReserved: "3Gi" });
  });

  it("restarts nothing, and waits for the next start of a running machine not in its pool", () => {
    const to = (r: string) => editedObject(shared("2Gi"), { memoryReserved: r });
    expect(changesOf(shared("2Gi"), to(""))).toEqual([{ field: "memoryReserved", label: "Memory", effect: "nothing", detail: "Shared, 2 GiB reserved → Dedicated" }]);
    expect(changesOf(shared("2Gi"), to("1536Mi"), { outsidePool: true })).toEqual([
      { field: "memoryReserved", label: "Memory", effect: "next-restart", detail: "Shared, 2 GiB reserved → Shared, 1.5 GiB reserved" },
    ]);
    // All of memory reserved is Dedicated, written or not.
    expect(changesOf(shared(""), to("4Gi"))).toEqual([]);
    // A VM's reservation is no size change.
    expect(changesOf(db(), editedObject(db(), { memoryReserved: "3Gi" })).map((c) => c.field)).toEqual(["memoryReserved"]);
  });

  it("counts what is reserved against the memory limit in a pool, and the memory without one", () => {
    const next = editedObject(shared("2Gi"), { memory: "8Gi", memoryReserved: "3Gi" });
    expect(quotaDelta(shared("2Gi"), next, { pooled: true }).memoryGi).toBe(1);
    expect(quotaDelta(shared("2Gi"), next).memoryGi).toBe(4);
  });
});

describe("a container's secrets", () => {
  // DATABASE_URL takes a Secret's key; db-creds is a directory, the token a file owned by 1000:2000.
  const api = () =>
    create(ContainerSchema, {
      metadata: { name: "api", project: "demo", resourceVersion: 7n },
      spec: {
        image: "nginx:1",
        env: [
          { name: "PORT", value: "8080" },
          { name: "DATABASE_URL", valueFrom: { secretKeyRef: { name: "db-creds", key: "url" } } },
        ],
        secrets: [
          { source: "db-creds", target: "db" },
          { source: "cf-tunnel", target: "tunnel-token", key: "token", uid: 1000, gid: 2000, mode: 0o440 },
        ],
      },
    });

  it("reads an env var's Secret key, and each secret with its mode in octal and its owner", () => {
    const a = advancedOf(api());
    expect(a.env.map(({ name, value, from }) => ({ name, value, from }))).toEqual([
      { name: "PORT", value: "8080", from: undefined },
      { name: "DATABASE_URL", value: "", from: { secret: "db-creds", key: "url" } },
    ]);
    expect(a.secrets.map(({ id: _, ...s }) => s)).toEqual([
      { source: "db-creds", key: "", target: "db", mode: "", uid: 0, gid: 0 },
      { source: "cf-tunnel", key: "token", target: "tunnel-token", mode: "0440", uid: 1000, gid: 2000 },
    ]);
  });

  it("writes back what the form reads unchanged: the round trip changes nothing", () => {
    const a = advancedOf(api());
    const p = advancedSpec(a);
    expect(p.problems).toEqual([]);
    const o = editedObject(api(), { env: p.env, secrets: p.secrets }) as Container;
    expect(changesOf(api(), o)).toEqual([]);
    expect(o.spec?.secrets[1]).toMatchObject({ uid: 1000, gid: 2000, mode: 0o440 });
    expect(o.spec?.env[1]?.valueFrom?.secretKeyRef).toMatchObject({ name: "db-creds", key: "url" });
    expect(o.spec?.env[1]?.value).toBe("");
  });

  it("changing which Secrets it reads, as files or env, restarts it, and says so by place and name, never by value", () => {
    const a = advancedOf(api());
    a.env[1]!.from = { secret: "db-creds", key: "password" };
    a.secrets[1]!.mode = "0400";
    a.secrets.push({ id: 99, source: "s3-backup", key: "", target: "", mode: "", uid: 0, gid: 0 });
    const p = advancedSpec(a);
    const cs = changesOf(api(), editedObject(api(), { env: p.env, secrets: p.secrets }));
    expect(effects(cs)).toEqual({ env: "restart", secrets: "restart" });
    expect(cs.find((c) => c.field === "env")!.detail).toBe("DATABASE_URL changed");
    expect(cs.find((c) => c.field === "secrets")!.detail).toBe("/run/secrets/tunnel-token changed, /run/secrets/s3-backup added");
    // The owner the form does not show is kept through a change of mode.
    expect(p.secrets[1]).toMatchObject({ uid: 1000, gid: 2000, mode: 0o400 });
  });

  it("a value becoming a Secret's key is a change of that variable", () => {
    const a = advancedOf(api());
    a.env[0] = { ...a.env[0]!, from: { secret: "cfg", key: "port" } };
    const p = advancedSpec(a);
    expect(p.env[0]?.value).toBe("");
    expect(changesOf(api(), editedObject(api(), { env: p.env })).find((c) => c.field === "env")!.detail).toBe("PORT changed");
  });

  it("refuses a variable with no Secret or key chosen, a target that is not a file name, two at one place and a mode past 0777", () => {
    const a = advancedOf(api());
    a.env[1]!.from = { secret: "db-creds", key: "" };
    a.secrets.push({ id: 98, source: "db", key: "", target: "", mode: "", uid: 0, gid: 0 });
    a.secrets.push({ id: 97, source: "x", key: "", target: "../etc", mode: "0800", uid: 0, gid: 0 });
    expect(advancedSpec(a).problems).toEqual([
      "The variable DATABASE_URL has no secret and key chosen.",
      "Two secrets are at /run/secrets/db.",
      "Secret 4's target is not a file name: letters, digits, - . and _, not starting with ..",
      "Secret 4's mode is not an octal mode up to 0777.",
    ]);
  });
});
