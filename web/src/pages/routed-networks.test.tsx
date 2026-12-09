// @vitest-environment jsdom

// Routed networks on a project's pages (docs/decisions/routed-networks.md):
// New network offers the company network only while the caller reads a
// pool, and suggests the pool's first free block; a routed network is
// marked "Routed · <pool>" and says how it is reached; an edit sends its
// routing back as read; and a machine's interface on one carries the
// company network's tag.

import { create } from "@bufbuild/protobuf";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { IPv4PoolSchema } from "@hangar/api/hangar/network/v1alpha1/ipv4_pool_pb";
import { NetworkRouting, NetworkSchema, type ApplyNetworkRequest, type Network } from "@hangar/api/hangar/network/v1alpha1/network_pb";
import type { ReactNode } from "react";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { CreateNetwork } from "@/pages/create-network";
import { MachineDetail } from "@/pages/machine-detail";
import { NetworkDetail, NetworkList } from "@/pages/networks";
import { polyfillDialog, withApi } from "@/test/harness";
import { networkApi, networks, type Overrides } from "@/test/network-api";
import { lists, paletteApi } from "@/test/palette-api";

const navigate = vi.fn();
vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => navigate,
  Link: (await import("@/test/fake-link")).FakeLink,
}));

beforeAll(() => {
  polyfillDialog();
  window.matchMedia ??= ((q: string) => ({ matches: false, media: q, addEventListener() {}, removeEventListener() {} })) as unknown as typeof window.matchMedia;
});
beforeEach(() => navigate.mockReset());
afterEach(cleanup);

/**
 * A pool as a project's member reads it: of its tenants, those they are in
 * (acme by default, the demo project's); one /26 held.
 */
const pool = (name = "corp-tw", tenants = ["acme"]) =>
  create(IPv4PoolSchema, {
    metadata: { name },
    spec: { displayName: "Taipei office", cidrs: ["198.51.100.0/24"], tenants },
    status: { allocated: ["198.51.100.0/26"] },
  });

/** The demo project in tenant acme, its caller a member who may not write pools. */
const member: Overrides = {
  listProjects: () => ({ items: [{ metadata: { name: "demo" }, spec: { tenant: "acme" } }] }),
  permissions: (req) => ({ permissions: req.permissions.filter((p) => p !== "network.ipv4pools.apply") }),
};

const corp = (): Network =>
  create(NetworkSchema, {
    metadata: { name: "corp", project: "demo", uid: "n-3", resourceVersion: 9n, labels: { team: "a" } },
    spec: { ipv4Cidr: "198.51.100.0/26", routing: NetworkRouting.ROUTED, ipv4Pool: "corp-tw" },
  });

function show(page: ReactNode, o: Overrides = {}) {
  const api = networkApi(o);
  render(<>{page}</>, { wrapper: withApi(api) });
  return api;
}

const withPool: Overrides = { ...member, listIPv4Pools: () => ({ items: [pool()] }) };
const withCorp: Overrides = { ...withPool, listNetworks: () => ({ items: [...networks(), corp()] }), server: { networks: [...networks(), corp()] } };

const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const applies = (api: ReturnType<typeof networkApi>) => api.requests.filter((r) => r.method === "ApplyNetwork").map((r) => r.request as ApplyNetworkRequest);

describe("New network", () => {
  it("offers no addressing choice while the caller reads no pool, and makes a private network", async () => {
    const api = show(<CreateNetwork />);
    await screen.findByLabelText("Network name");
    await waitFor(() => expect(api.calls).toContain("ListIPv4Pools"));
    expect(screen.queryByRole("radiogroup", { name: "Addressing" })).toBeNull();
    expect(screen.getByText(/Private \(RFC 1918\)/)).toBeTruthy();
  });

  it("offers only the pools whose tenants include the project's", async () => {
    const api = show(<CreateNetwork />, { ...member, listIPv4Pools: () => ({ items: [pool("lab-lan", ["lab"]), pool()] }) });
    fireEvent.click(await screen.findByRole("radio", { name: "Company network (routed)" }));
    const options = within(screen.getByLabelText("Pool")).getAllByRole("option");
    expect(options.map((o) => o.textContent)).toEqual(["Taipei office (corp-tw) · 192 free"]);
    cleanup();
    expect(api.calls).toContain("ListProjects");
    const other = show(<CreateNetwork />, { ...member, listIPv4Pools: () => ({ items: [pool("lab-lan", ["lab"])] }) });
    await screen.findByLabelText("Network name");
    await waitFor(() => expect(other.calls).toEqual(expect.arrayContaining(["ListIPv4Pools", "ListProjects", "TestPermissions"])));
    expect(screen.queryByRole("radiogroup", { name: "Addressing" })).toBeNull();
  });

  it("offers every pool to whoever may write pools, whatever its tenants", async () => {
    show(<CreateNetwork />, { listIPv4Pools: () => ({ items: [pool("lab-lan", ["lab"])] }) });
    fireEvent.click(await screen.findByRole("radio", { name: "Company network (routed)" }));
    expect(within(screen.getByLabelText("Pool")).getByRole("option", { name: /lab-lan/ })).toBeTruthy();
  });

  it("offers the company network while a pool is readable, Private (NAT) chosen first", async () => {
    show(<CreateNetwork />, withPool);
    const group = await screen.findByRole("radiogroup", { name: "Addressing" });
    expect(within(group).getByRole("radio", { name: "Private (NAT)" }).getAttribute("aria-checked")).toBe("true");
    expect((screen.getByLabelText("IPv4 range") as HTMLInputElement).value).toBe("10.1.0.0/24");
  });

  it("suggests the pool's first free block of the size chosen, and creates the routed network with one create-only apply", async () => {
    const api = show(<CreateNetwork />, withPool);
    fireEvent.click(await screen.findByRole("radio", { name: "Company network (routed)" }));
    expect((screen.getByLabelText("IPv4 range") as HTMLInputElement).value).toBe("198.51.100.64/26");
    expect(screen.getByRole("option", { name: /Taipei office \(corp-tw\) · 192 free/ })).toBeTruthy();
    type("Size", "28");
    expect((screen.getByLabelText("IPv4 range") as HTMLInputElement).value).toBe("198.51.100.64/28");
    expect(screen.getByText(/The company network reaches these machines only where a security group lets it in/)).toBeTruthy();
    expect(screen.getByText(/routing: NETWORK_ROUTING_ROUTED/)).toBeTruthy();
    expect(screen.getByText(/ipv4Pool: corp-tw/)).toBeTruthy();
    await waitFor(() => expect(screen.queryByText(/still loading/)).toBeNull());
    type("Network name", "office");
    fireEvent.click(screen.getByRole("button", { name: "Create network" }));
    await waitFor(() => expect(applies(api)).toHaveLength(1));
    const [req] = applies(api);
    expect(req.createOnly).toBe(true);
    expect(req.network?.spec).toMatchObject({ ipv4Cidr: "198.51.100.64/28", routing: NetworkRouting.ROUTED, ipv4Pool: "corp-tw" });
  });

  it("sends nothing for a range outside the pool or on a routed network's", async () => {
    const api = show(<CreateNetwork />, withPool);
    fireEvent.click(await screen.findByRole("radio", { name: "Company network (routed)" }));
    type("Network name", "office");
    type("IPv4 range", "203.0.113.0/26");
    expect(await screen.findByText(/203\.0\.113\.0\/26 is not inside the pool\./)).toBeTruthy();
    type("IPv4 range", "198.51.100.32/27");
    expect(screen.getByText(/198\.51\.100\.32\/27 overlaps a routed network's range\./)).toBeTruthy();
    expect((screen.getByRole("button", { name: "Create network" }) as HTMLButtonElement).disabled).toBe(true);
    expect(api.calls).not.toContain("ApplyNetwork");
  });
});

describe("a routed network", () => {
  it("is marked Routed · <pool> in the list, and a NAT network is not", async () => {
    show(<NetworkList />, withCorp);
    await screen.findAllByText("corp");
    expect(screen.getByText("IPv4 networks, private or on the company network")).toBeTruthy();
    const marks = screen.getAllByText((_, el) => el?.textContent === "Routed · corp-tw" && el.tagName === "SPAN" && el.className.includes("border"));
    // One in the phone's list, one in the table: corp's alone.
    expect(marks).toHaveLength(2);
    const row = screen.getAllByRole("row").find((tr) => tr.textContent?.startsWith("sandbox")) as HTMLElement;
    expect(row.textContent).not.toContain("Routed");
  });

  it("says on its page that it is on the company network, through its pool", async () => {
    show(<NetworkDetail name="corp" />, withCorp);
    expect(await screen.findByText("Addressing")).toBeTruthy();
    await waitFor(() => expect(screen.getByText(/Reachable from the company network, through Taipei office\./)).toBeTruthy());
    fireEvent.click(screen.getByText("YAML"));
    expect(screen.getByText(/routing: NETWORK_ROUTING_ROUTED/)).toBeTruthy();
  });

  it("sends its routing and pool back as read when its labels are edited", async () => {
    const api = show(<NetworkDetail name="corp" />, withCorp);
    fireEvent.click(await screen.findByRole("button", { name: /Edit labels/ }));
    fireEvent.click(screen.getByRole("button", { name: "Remove team" }));
    fireEvent.click(screen.getByRole("button", { name: /Apply labels/ }));
    await waitFor(() => expect(applies(api)).toHaveLength(1));
    expect(applies(api)[0].network?.spec).toMatchObject({ routing: NetworkRouting.ROUTED, ipv4Pool: "corp-tw", ipv4Cidr: "198.51.100.0/26" });
  });

  it("tags a machine's IPv4 on it as the company network's, and none on a NAT network", async () => {
    const api = paletteApi({
      listNetworks: () => ({ items: [{ metadata: { name: "corp", project: "demo" }, spec: { ipv4Cidr: "198.51.100.0/26", routing: NetworkRouting.ROUTED, ipv4Pool: "corp-tw" } }] }) as never,
      listMachines: () => ({
        items: lists.listMachines().items.map((m) =>
          m.metadata.name === "vm-postgres"
            ? {
                ...m,
                spec: {
                  interfaces: [
                    { name: "eth0", network: "corp", ipv4: "198.51.100.2/26", securityGroups: ["default"] },
                    { name: "eth1", network: "default", ipv4: "10.0.0.5/24", securityGroups: ["default"] },
                  ],
                },
              }
            : m,
        ),
      }),
    });
    render(<MachineDetail kind="VirtualMachine" name="postgres" />, { wrapper: withApi(api) });
    await screen.findByRole("heading", { level: 1, name: "postgres" });
    const cell = (ip: string) => screen.getAllByText(ip).map((el) => el.closest("td")).find(Boolean) as HTMLElement;
    await waitFor(() => expect(within(cell("198.51.100.2")).getByText("company network")).toBeTruthy());
    expect(within(cell("10.0.0.5")).queryByText("company network")).toBeNull();
  });
});
