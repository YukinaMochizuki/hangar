// A project's usage as the API answers it, for the tests of the pages that
// draw it: containers and VMs that use the same all hour.

import { create, type DescMessage, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromMs } from "@bufbuild/protobuf/wkt";
import { ProjectUsageResponseSchema, type ProjectMachinePointSchema, type ProjectUsagePointSchema } from "@hangar/api/hangar/tenancy/v1alpha1/project_capability_pb";

const GiB = 2 ** 30;

/** A message's fields, to spread, without the messages made already that MessageInitShape takes too. */
type Fields<D extends DescMessage> = Exclude<MessageInitShape<D>, { $typeName: string }>;

/** A minute in the tests' time; answers' minutes are counted from it. */
export const minute = (n: number) => timestampFromMs(Date.UTC(2026, 11, 26, 10, n));

/** A machine's sample: half its two vCPUs, 1 GiB. */
export const machinePoint = (n: number, over: Fields<typeof ProjectMachinePointSchema> = {}): Fields<typeof ProjectMachinePointSchema> => ({
  time: minute(n),
  cpu: 0.5,
  memoryBytes: BigInt(GiB),
  disk: { readBytes: 1024, writeBytes: 2048 },
  network: { receiveBytes: 3072, transmitBytes: 4096 },
  ...over,
});

/** A project's totals: one container of two vCPUs and 4 GiB, by default. */
export const totals = (n: number, over: Fields<typeof ProjectUsagePointSchema> = {}): Fields<typeof ProjectUsagePointSchema> => ({
  time: minute(n),
  machines: 1,
  cpus: { value: 1 },
  vcpus: { value: 2 },
  guestUsedMemory: { value: GiB },
  guestUsedMemoryLimit: { value: 4 * GiB },
  hostHeldMemory: { value: 0 },
  hostHeldMemoryLimit: { value: 0 },
  diskReadBytes: { value: 1024 },
  diskWriteBytes: { value: 2048 },
  networkReceiveBytes: { value: 3072 },
  networkTransmitBytes: { value: 4096 },
  filesystemUsed: { value: 2 * GiB },
  filesystemSize: { value: 10 * GiB },
  storageUsed: { value: 0 },
  storageSize: { value: 0 },
  cpuPressure: { value: 0.02 },
  memoryPressure: { value: 0 },
  ioPressure: { value: 0.3 },
  ...over,
});

/** The container the totals count, with its hour in the minutes named and its sample now. */
export const container = (name: string, minutes: number[], now: number, over: Fields<typeof ProjectMachinePointSchema> = {}) => ({
  kind: "Container",
  name,
  vcpus: 2,
  memoryLimitBytes: BigInt(4 * GiB),
  points: minutes.map((n) => machinePoint(n)),
  latest: machinePoint(now, { pressure: { cpu: 0.02, memory: 0, io: 0.3 }, disks: [{ disk: "", usedBytes: BigInt(2 * GiB), sizeBytes: BigInt(10 * GiB) }], ...over }),
});

/** An answer with those minutes and a sample a minute after the last. */
export const answer = (minutes: number[], over: Fields<typeof ProjectUsageResponseSchema> = {}) => {
  const now = Math.max(0, ...minutes) + 1;
  return create(ProjectUsageResponseSchema, { points: minutes.map((n) => totals(n)), latest: totals(now), machines: [container("api", minutes, now)], ...over });
};
