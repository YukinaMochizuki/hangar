// @vitest-environment jsdom

// The project Overview's head: Edit limits and New machine, then a "..."
// holding Rename and Delete, each asked of the project.

import { AccountService } from "@hangar/api/hangar/iam/v1alpha1/account_pb";
import { ProjectService } from "@hangar/api/hangar/tenancy/v1alpha1/project_pb";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { Overview } from "@/pages/overview";
import { fakeApi, polyfillDialog, withApi } from "@/test/harness";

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
