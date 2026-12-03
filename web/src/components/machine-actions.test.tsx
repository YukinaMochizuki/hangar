// @vitest-environment jsdom

// A machine's Move to project: offered while it runs, opening the page with
// it named, where its row says why it cannot be picked; off only while it is
// being deleted.

import { create } from "@bufbuild/protobuf";
import { MachinePhase } from "@hangar/api/hangar/compute/v1alpha1/machine_pb";
import { VirtualMachineRunState, VirtualMachineSchema } from "@hangar/api/hangar/compute/v1alpha1/virtual_machine_pb";
import { cleanup, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { useMachineActions } from "@/components/machine-actions";
import { vmView } from "@/lib/machines";
import { fakeApi, withApi } from "@/test/harness";

vi.mock("@tanstack/react-router", async (orig) => ({ ...(await orig<typeof import("@tanstack/react-router")>()), useNavigate: () => vi.fn() }));
afterEach(cleanup);

const vm = (running: boolean, deleting = false) =>
  vmView(
    create(VirtualMachineSchema, {
      metadata: { name: "build", project: "web", deleteTime: deleting ? { seconds: 1n } : undefined },
      spec: { runState: running ? VirtualMachineRunState.RUNNING : VirtualMachineRunState.STOPPED },
    }),
    { metadata: { name: "vm-build" }, status: { phase: running ? MachinePhase.RUNNING : MachinePhase.STOPPED } } as never,
  );

const moveAction = (running: boolean, deleting = false) =>
  renderHook(() => useMachineActions(vm(running, deleting), () => true), { wrapper: withApi(fakeApi(() => {}), "web") }).result.current.actions.find(
    (a) => a.label === "Move to project…",
  );

describe("a machine's Move to project", () => {
  it("is offered while the machine runs, opening the page with it named", () => {
    const a = moveAction(true);
    expect(a?.disabled).toBe(false);
    expect(a?.link).toEqual({ to: "/projects/$project/move", params: { project: "web" }, search: { objects: "virtualmachine/build" } });
  });

  it("is off while the machine is being deleted", () => {
    expect(moveAction(false, true)?.disabled).toBe(true);
  });
});
