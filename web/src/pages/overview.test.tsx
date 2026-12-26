// @vitest-environment jsdom

// The project Overview's head: Edit limits and New machine, then a "..."
// holding Rename and Delete, each asked of the project; and its row of what
// the project uses now, which leads to the Usage page.

import { Code, ConnectError } from "@connectrpc/connect";
import { AccountService } from "@hangar/api/hangar/iam/v1alpha1/account_pb";
import { ProjectService } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { Overview } from "@/pages/overview";
import { fakeApi, never, polyfillDialog, withApi } from "@/test/harness";
import { paletteApi, type PaletteFake } from "@/test/palette-api";
import { answer, totals } from "@/test/project-usage";

vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => vi.fn(),
  Link: (await import("@/test/fake-link")).FakeLink,
}));

beforeAll(() => {
  polyfillDialog();
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {} })) as unknown as typeof window.matchMedia;
});
afterEach(cleanup);

/** The project web, whose caller holds `held` at the project; every other list fails, as the head needs none. */
function show(held: string[]) {
  const a = fakeApi((r) => {
    r.service(ProjectService, {
      getProject: async () => ({ project: { metadata: { name: "web", resourceVersion: 3n }, spec: { tenant: "acme", displayName: "Web" } } }),
    });
    r.service(AccountService, {
      testPermissions: async (req) => ({ permissions: req.scope?.target.case === "project" && req.scope.target.value === "web" ? req.permissions.filter((p) => held.includes(p)) : [] }),
    });
  });
  render(<Overview />, { wrapper: withApi(a, "web") });
  return a;
}

describe("Overview's head", () => {
  it("holds Move to project, Rename and Delete in its \"...\", asked of the project it shows, and opens their dialogs", async () => {
    show(["tenancy.projects.apply", "tenancy.projects.delete"]);
    fireEvent.click(await screen.findByRole("button", { name: "More actions" }));
    expect(screen.getAllByRole("menuitem").map((m) => m.textContent?.trim())).toEqual(["Move to project…", "Rename", "Delete"]);
    fireEvent.click(screen.getByRole("menuitem", { name: "Rename" }));
    expect(await screen.findByLabelText("Display name")).toBeTruthy();
  });

  it("has no \"...\" for whoever may do neither", async () => {
    const a = show([]);
    await screen.findByRole("heading", { name: "Web" });
    await waitFor(() => expect(a.calls).toContain("TestPermissions"));
    expect(screen.queryByRole("button", { name: "More actions" })).toBeNull();
  });
});

describe("Overview's usage row", () => {
  const row = () => screen.getByRole("link", { name: /In use now/ });
  const show = async (projectUsage: PaletteFake["projectUsage"]) => {
    cleanup();
    render(<Overview />, { wrapper: withApi(paletteApi({ projectUsage })) });
    await screen.findByRole("link", { name: /In use now/ });
  };

  it("shows what the project uses now, and leads to its Usage page", async () => {
    await show(() => answer([0, 1]));
    await waitFor(() => expect(row().textContent).toContain("1 / 2 vCPU"));
    expect(row().textContent).toContain("Read1 KiB/s");
    expect(row().getAttribute("href")).toBe("/projects/demo/usage");
  });

  it("says what its figures leave out", async () => {
    await show(() => answer([0], { nodesUnread: 1, latest: totals(1, { cpus: { value: 1, machinesMissing: 5 } }) }));
    await waitFor(() => expect(row().textContent).toContain("Leaves out 5 machines"));
    expect(row().textContent).toContain("1 host could not be read");
  });

  it("keeps its place while it loads and when it failed, and says when nothing runs", async () => {
    await show(() => never());
    expect(row().textContent).not.toContain("vCPU");
    await show(() => {
      throw new ConnectError("down", Code.Unavailable);
    });
    await waitFor(() => expect(row().textContent).toContain("Usage did not load."));
    const idle = { machines: 0, guestUsedMemoryLimit: { value: 0 } };
    await show(() => answer([0], { points: [totals(0, idle)], latest: totals(1, idle), machines: [] }));
    await waitFor(() => expect(row().textContent).toContain("No machine is running."));
  });

  it("is not there for someone who may read no machine", async () => {
    render(<Overview />, {
      wrapper: withApi(
        paletteApi({
          projectUsage: () => {
            throw new ConnectError("no", Code.PermissionDenied);
          },
        }),
      ),
    });
    await waitFor(() => expect(screen.queryByText("In use now")).toBeNull());
  });
});
