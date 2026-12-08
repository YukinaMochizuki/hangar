// @vitest-environment jsdom

// The platform's IPv4 pools pages against an in-memory API: the list, a
// pool's page with whose each range is, what the company network needs and
// its delete, and the form that makes or edits a pool, each gated at the
// platform on network.ipv4pools.*.

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Ipv4PoolAnnounce, type IPv4Pool } from "@hangar/api/hangar/network/v1alpha1/ipv4_pool_pb";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { EditIPv4Pool, IPv4PoolDetail, IPv4PoolList, NewIPv4Pool } from "@/pages/ipv4-pools";
import { polyfillDialog, withApi } from "@/test/harness";
import { poolApi, pools, type PoolOverrides } from "@/test/ipv4-pools-api";

const navigate = vi.fn();
vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => navigate,
  Link: (await import("@/test/fake-link")).FakeLink,
}));

beforeAll(polyfillDialog);
beforeEach(() => navigate.mockReset());
afterEach(cleanup);

const platform = { kind: "project" as const, name: "" };

function show(page: React.ReactNode, o: PoolOverrides = {}) {
  const api = poolApi(o);
  render(<>{page}</>, { wrapper: withApi(api, platform) });
  return api;
}

const applied = (api: ReturnType<typeof poolApi>) =>
  api.requests.filter((r) => r.method === "ApplyIPv4Pool").map((r) => r.request as { ipv4Pool: IPv4Pool; createOnly: boolean });

describe("IPv4PoolList", () => {
  const row = (name: string) => screen.getAllByRole("row").find((tr) => tr.querySelector("td")?.textContent?.includes(name)) as HTMLElement;

  it("lists each pool with its ranges, how it is reached, its nodes, tenants and addresses, each opening its page", async () => {
    show(<IPv4PoolList />);
    await waitFor(() => expect(row("Taipei office")).toBeTruthy());
    const corp = within(row("Taipei office"));
    expect(row("Taipei office").querySelector("a")?.getAttribute("href")).toBe("/platform/ipv4-pools/corp-tw");
    expect(corp.getByText("198.51.100.0/24")).toBeTruthy();
    expect(corp.getByText("Static route")).toBeTruthy();
    expect(corp.getByText("node-1")).toBeTruthy();
    expect(corp.getByText("2 tenants")).toBeTruthy();
    expect(corp.getByText("38%")).toBeTruthy();
    expect(corp.getByText("160 free")).toBeTruthy();
    const lab = within(row("Lab LAN"));
    expect(lab.getByText("Proxy ARP")).toBeTruthy();
    expect(lab.getByText("All nodes")).toBeTruthy();
    expect(lab.getByText("Platform administrators only")).toBeTruthy();
    expect(lab.getByText("64 free")).toBeTruthy();
    expect(screen.getAllByText("New IPv4 pool").length).toBeGreaterThan(0);
  });

  it("says there is no pool, and that every network is then private", async () => {
    show(<IPv4PoolList />, { listIPv4Pools: () => ({ items: [] }) });
    expect(await screen.findByText("No IPv4 pools")).toBeTruthy();
    expect(screen.getByText(/every network is private \(NAT\)/)).toBeTruthy();
  });

  it("states the refusal without network.ipv4pools.list, and asks for no pool", async () => {
    const api = show(<IPv4PoolList />, { perms: ["compute.nodes.list"] });
    expect(await screen.findByText("This account's roles do not include reading the platform's IPv4 pools.")).toBeTruthy();
    expect(api.calls).not.toContain("ListIPv4Pools");
  });

  it("offers New IPv4 pool only with network.ipv4pools.apply", async () => {
    show(<IPv4PoolList />, { perms: ["network.ipv4pools.list"] });
    await waitFor(() => expect(row("Taipei office")).toBeTruthy());
    expect(screen.queryByText("New IPv4 pool")).toBeNull();
  });
});

describe("IPv4PoolDetail", () => {
  it("shows whose each allocated range is, the machines on it, and the free blocks left", async () => {
    show(<IPv4PoolDetail name="corp-tw" />);
    await waitFor(() => expect(screen.getByText("office")).toBeTruthy());
    const office = screen.getByText("office").closest("tr") as HTMLElement;
    expect(office.textContent).toContain("198.51.100.0/26");
    expect(office.textContent).toContain("acme / acme-web");
    expect(office.querySelector("a")?.getAttribute("href")).toBe("/projects/acme-web/networks/office");
    // web and api are on office; api's second interface is on default.
    await waitFor(() => expect(office.querySelectorAll("td")[3].textContent).toBe("2"));
    const runners = screen.getByText("runners").closest("tr") as HTMLElement;
    expect(runners.textContent).toContain("lab / lab-ci");
    expect(runners.querySelectorAll("td")[3].textContent).toBe("1");
    // A network drawn from another pool is not this pool's.
    expect(screen.queryByText("bench")).toBeNull();
    expect(screen.getByText("198.51.100.96/27")).toBeTruthy();
    expect(screen.getByText("198.51.100.128/25")).toBeTruthy();
    expect(screen.getByText("2 networks")).toBeTruthy();
  });

  it("states the static route the company router needs, to the node's uplink address", async () => {
    show(<IPv4PoolDetail name="corp-tw" />);
    const head = await screen.findByText("Next hop");
    const table = head.closest("table") as HTMLElement;
    await waitFor(() => expect(within(table).getByText("203.0.113.11")).toBeTruthy());
    expect(within(table).getByText("198.51.100.0/24")).toBeTruthy();
    expect(within(table).getByText("node-1")).toBeTruthy();
    // The node's shared IPv4, where its machines leave, is not where the route goes.
    expect(within(table).queryByText("192.0.2.250")).toBeNull();
  });

  it("says a static route's node has not reported its uplink address rather than guess one", async () => {
    const toNode3 = pools();
    toNode3[0].spec!.nodes = ["node-3"];
    show(<IPv4PoolDetail name="corp-tw" />, { listIPv4Pools: () => ({ items: toNode3 }) });
    const table = (await screen.findByText("Next hop")).closest("table") as HTMLElement;
    await waitFor(() => expect(within(table).getByText("uplink address not reported")).toBeTruthy());
    expect(within(table).getByText("node-3")).toBeTruthy();
  });

  it("states, for proxy ARP on every node, the range to keep out of DHCP and each node answering ARP", async () => {
    show(<IPv4PoolDetail name="lab-lan" />);
    expect(await screen.findByText("Outside DHCP")).toBeTruthy();
    await waitFor(() => expect(screen.getByText(/node-1/).textContent).toContain("203.0.113.11"));
    expect(screen.getByText(/node-3/).textContent).toContain("uplink address not reported");
    expect(screen.getByText("TCP 25 and 465 open")).toBeTruthy();
  });

  it("shows the pool's conditions and its manifest with the announce mode's full name", async () => {
    show(<IPv4PoolDetail name="corp-tw" />);
    expect(await screen.findByText("Conditions")).toBeTruthy();
    fireEvent.click(screen.getByText("YAML"));
    expect(screen.getByText(/announce: IPV4_POOL_ANNOUNCE_STATIC_ROUTE/)).toBeTruthy();
  });

  it("keeps Delete off while a network uses the pool, saying how many", async () => {
    const api = show(<IPv4PoolDetail name="corp-tw" />);
    fireEvent.click(await screen.findByRole("button", { name: /Delete/ }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText("2 networks use this pool.")).toBeTruthy();
    fireEvent.change(within(dialog).getByLabelText("Name, to confirm"), { target: { value: "corp-tw" } });
    expect((within(dialog).getByRole("button", { name: /^Delete$/ }) as HTMLButtonElement).disabled).toBe(true);
    expect(api.calls).not.toContain("DeleteIPv4Pool");
  });

  it("deletes a pool no network uses once its name is typed, and goes to the list", async () => {
    const api = show(<IPv4PoolDetail name="lab-lan" />);
    fireEvent.click(await screen.findByRole("button", { name: /Delete/ }));
    const dialog = screen.getByRole("dialog");
    fireEvent.change(within(dialog).getByLabelText("Name, to confirm"), { target: { value: "lab-lan" } });
    fireEvent.click(within(dialog).getByRole("button", { name: /^Delete$/ }));
    await waitFor(() => expect(navigate).toHaveBeenCalledWith({ to: "/platform/ipv4-pools" }));
    expect(api.requests.find((r) => r.method === "DeleteIPv4Pool")?.request).toMatchObject({ name: "lab-lan" });
  });

  it("shows Edit only with .apply and Delete only with .delete", async () => {
    show(<IPv4PoolDetail name="corp-tw" />, { perms: ["network.ipv4pools.list", "network.ipv4pools.delete"] });
    expect(await screen.findByRole("button", { name: /Delete/ })).toBeTruthy();
    expect(screen.queryByText("Edit")).toBeNull();
    cleanup();
    show(<IPv4PoolDetail name="corp-tw" />, { perms: ["network.ipv4pools.list", "network.ipv4pools.apply"] });
    expect(await screen.findByText("Edit")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Delete/ })).toBeNull();
  });

  it("says when there is no such pool", async () => {
    show(<IPv4PoolDetail name="gone" />);
    expect(await screen.findByText("No such IPv4 pool")).toBeTruthy();
  });
});

describe("NewIPv4Pool", () => {
  it("creates the pool with one create-only apply of what the form holds, and opens its page", async () => {
    const api = show(<NewIPv4Pool />);
    fireEvent.change(await screen.findByLabelText("Range 1"), { target: { value: "203.0.113.0/26" } });
    expect(screen.getByText("64 addresses")).toBeTruthy();
    await screen.findByRole("radio", { name: "node-2" });
    expect(screen.getByText(/A static route goes to exactly one node\./)).toBeTruthy();
    fireEvent.click(screen.getByRole("radio", { name: "node-2" }));
    fireEvent.change(screen.getByLabelText("Add a tenant"), { target: { value: "studio" } });
    fireEvent.click(screen.getByRole("checkbox", { name: /Allow outbound mail/ }));
    fireEvent.change(screen.getByLabelText("Display name"), { target: { value: "Edge" } });
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "edge" } });
    expect(screen.getByText(/announce: IPV4_POOL_ANNOUNCE_STATIC_ROUTE/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Create IPv4 pool" }));
    await waitFor(() => expect(navigate).toHaveBeenCalledWith({ to: "/platform/ipv4-pools/$pool", params: { pool: "edge" }, replace: false }));
    const [req] = applied(api);
    expect(req.createOnly).toBe(true);
    expect(req.ipv4Pool.metadata?.name).toBe("edge");
    expect(req.ipv4Pool.spec).toMatchObject({
      displayName: "Edge",
      cidrs: ["203.0.113.0/26"],
      announce: Ipv4PoolAnnounce.STATIC_ROUTE,
      nodes: ["node-2"],
      tenants: ["studio"],
      allowMail: true,
    });
  });

  it("takes several nodes, or none for every node, with proxy ARP", async () => {
    const api = show(<NewIPv4Pool />);
    fireEvent.change(await screen.findByLabelText("Range 1"), { target: { value: "203.0.113.0/26" } });
    fireEvent.click(screen.getByRole("radio", { name: "Proxy ARP" }));
    fireEvent.click(await screen.findByRole("checkbox", { name: "node-1" }));
    fireEvent.click(screen.getByRole("checkbox", { name: "node-3" }));
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "lan" } });
    fireEvent.click(screen.getByRole("button", { name: "Create IPv4 pool" }));
    await waitFor(() => expect(applied(api)).toHaveLength(1));
    expect(applied(api)[0].ipv4Pool.spec).toMatchObject({ announce: Ipv4PoolAnnounce.PROXY_ARP, nodes: ["node-1", "node-3"] });
  });

  it("refuses a name a pool holds before sending anything", async () => {
    const api = show(<NewIPv4Pool />);
    fireEvent.change(await screen.findByLabelText("Range 1"), { target: { value: "203.0.113.0/26" } });
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "corp-tw" } });
    expect(await screen.findByText(/An IPv4 pool named corp-tw exists\./)).toBeTruthy();
    expect((screen.getByRole("button", { name: "Create IPv4 pool" }) as HTMLButtonElement).disabled).toBe(true);
    expect(api.calls).not.toContain("ApplyIPv4Pool");
  });

  it("states the refusal without network.ipv4pools.apply", async () => {
    show(<NewIPv4Pool />, { perms: ["network.ipv4pools.list"] });
    expect(await screen.findByText("This account's roles do not include creating IPv4 pools.")).toBeTruthy();
    expect(screen.queryByLabelText("Range 1")).toBeNull();
  });
});

describe("EditIPv4Pool", () => {
  it("applies the change at the resource version the form opened on, keeping its name and what was not changed", async () => {
    const api = show(<EditIPv4Pool name="corp-tw" />);
    const display = (await screen.findByLabelText("Display name")) as HTMLInputElement;
    expect(display.value).toBe("Taipei office");
    expect((screen.getByLabelText("Name") as HTMLInputElement).disabled).toBe(true);
    fireEvent.change(display, { target: { value: "Taipei HQ" } });
    fireEvent.click(screen.getByRole("button", { name: "Apply changes" }));
    await waitFor(() => expect(applied(api)).toHaveLength(1));
    const [req] = applied(api);
    expect(req.createOnly).toBe(false);
    expect(req.ipv4Pool.metadata?.resourceVersion).toBe(5n);
    expect(req.ipv4Pool.spec).toMatchObject({ displayName: "Taipei HQ", cidrs: ["198.51.100.0/24"], nodes: ["node-1"], tenants: ["acme", "lab"] });
    await waitFor(() => expect(navigate).toHaveBeenCalledWith({ to: "/platform/ipv4-pools/$pool", params: { pool: "corp-tw" }, replace: true }));
  });

  it("refuses a range change that would leave a routed network outside the pool", async () => {
    const api = show(<EditIPv4Pool name="corp-tw" />);
    fireEvent.change(await screen.findByLabelText("Range 1"), { target: { value: "198.51.100.128/25" } });
    expect(screen.getByText(/198\.51\.100\.0\/26, 198\.51\.100\.64\/27 are routed networks' ranges, which would be outside the pool\./)).toBeTruthy();
    expect((screen.getByRole("button", { name: "Apply changes" }) as HTMLButtonElement).disabled).toBe(true);
    expect(api.calls).not.toContain("ApplyIPv4Pool");
  });

  it("says the pool changed after the page opened, writes nothing over it, and starts again from it on Reload", async () => {
    const newer = pools();
    newer[0].metadata!.resourceVersion = 9n;
    newer[0].spec!.displayName = "Taipei (moved)";
    const api = show(<EditIPv4Pool name="corp-tw" />, { server: newer });
    fireEvent.change(await screen.findByLabelText("Display name"), { target: { value: "Taipei HQ" } });
    fireEvent.click(screen.getByRole("button", { name: "Apply changes" }));
    expect(await screen.findByText("The pool changed after this page opened.")).toBeTruthy();
    expect(api.server[0].spec?.displayName).toBe("Taipei (moved)");
    fireEvent.click(screen.getByRole("button", { name: "Reload" }));
    await waitFor(() => expect((screen.getByLabelText("Display name") as HTMLInputElement).value).toBe("Taipei (moved)"));
    expect(screen.queryByText("The pool changed after this page opened.")).toBeNull();
  });
});
