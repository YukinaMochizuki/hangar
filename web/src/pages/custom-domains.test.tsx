// @vitest-environment jsdom

// The custom domain pages (docs/decisions/custom-domains.md): the tenant's
// list and a domain's page loading, failed, empty and full; which controls
// TestPermissions at the tenant allows; and every change as the RPC it
// sends: create-only for New, Edit projects and Edit proxy at the version
// the dialog opened on, and Delete, held back while endpoints serve under
// the domain.

import { Code } from "@connectrpc/connect";
import type { ApplyCustomDomainRequest, DeleteCustomDomainRequest } from "@hangar/api/hangar/network/v1alpha1/custom_domain_pb";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { CreateCustomDomain } from "@/pages/create-custom-domain";
import { domainListKey } from "@/lib/custom-domains";
import { CustomDomainDetail, CustomDomainList } from "@/pages/custom-domains";
import { domains, domainsApi, refuse, type DomainOverrides, type DomainsApi } from "@/test/domains-api";
import { deferred, never, polyfillDialog, withApi } from "@/test/harness";
import { create } from "@bufbuild/protobuf";
import { ConditionSchema, ConditionStatus } from "@hangar/api/hangar/meta/v1/meta_pb";
import type { CustomDomain } from "@hangar/api/hangar/network/v1alpha1/custom_domain_pb";
import type { CheckCustomDomainRequest } from "@hangar/api/hangar/network/v1alpha1/custom_domain_check_pb";

const navigate = vi.fn();
vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => navigate,
  Link: ({ children, className }: { children: ReactNode; className?: string }) => <a className={className}>{children}</a>,
}));

beforeAll(polyfillDialog);
beforeEach(() => navigate.mockReset());
afterEach(cleanup);

function show(page: ReactNode, o: DomainOverrides = {}): DomainsApi {
  const api = domainsApi(o);
  render(page, { wrapper: withApi(api, { kind: "tenant", name: "acme" }) });
  return api;
}

const type = (label: string | RegExp, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const click = (name: string | RegExp) => fireEvent.click(screen.getAllByRole("button", { name }).at(-1)!);
const button = (name: string | RegExp) => screen.getAllByRole("button", { name }).at(-1) as HTMLButtonElement;
const writes = (api: DomainsApi) => api.requests.filter((r) => !r.method.startsWith("List") && !r.method.startsWith("Get") && r.method !== "TestPermissions");
const unavailable = refuse(Code.Unavailable, "connection refused");
const none = () => ({ permissions: [] });

describe("the custom domains list", () => {
  it("shows skeletons while it loads", async () => {
    show(<CustomDomainList />, { listCustomDomains: () => never() });
    expect(await screen.findByLabelText("Loading")).toBeTruthy();
  });

  it("shows the API's error in place, and asks again on Retry", async () => {
    const api = show(<CustomDomainList />, { listCustomDomains: unavailable });
    expect(await screen.findByText("The custom domains did not load")).toBeTruthy();
    const before = api.calls.filter((m) => m === "ListCustomDomains").length;
    click("Retry");
    await vi.waitFor(() => expect(api.calls.filter((m) => m === "ListCustomDomains").length).toBeGreaterThan(before));
  });

  it("says when the tenant has none", async () => {
    show(<CustomDomainList />, { listCustomDomains: () => ({ items: [] }) });
    expect(await screen.findByText("No custom domains")).toBeTruthy();
  });

  it("lists the tenant's domains with their state, projects and endpoints, and no other tenant's", async () => {
    show(<CustomDomainList />);
    const table = within(await screen.findByRole("table"));
    for (const t of ["example.com", "example.org", "shop.example.net", "Verified", "Waiting for DNS", "Held by another tenant", "All projects", "Shop", "Demo"]) {
      expect(table.getByText(t)).toBeTruthy();
    }
    expect(table.queryByText("zeta.example")).toBeNull();
    // web has two hostnames under example.com, shop one under example.org.
    await waitFor(() => expect(table.getAllByText("1")).toHaveLength(2));
    expect(table.getByText("0")).toBeTruthy();
  });

  it("reads every page of the list, as the API may hand back a short page with more after it", async () => {
    const all = domains();
    show(<CustomDomainList />, {
      listCustomDomains: (req) => (req.pageToken ? { items: all.slice(1) } : { items: all.slice(0, 1), nextPageToken: "more" }),
    });
    const table = within(await screen.findByRole("table"));
    expect(await table.findByText("shop.example.net")).toBeTruthy();
    expect(table.getByText("example.com")).toBeTruthy();
  });

  it("offers New custom domain and row menus only where the tenant's answer holds their permissions", async () => {
    show(<CustomDomainList />);
    expect((await screen.findAllByText(/New custom domain/)).length).toBeGreaterThan(0);
    expect(screen.getAllByRole("button", { name: "Actions for example.com" }).length).toBeGreaterThan(0);
  });

  it("offers neither to someone whose roles do not hold them, such as a project's viewer", async () => {
    const api = show(<CustomDomainList />, { permissions: none });
    await screen.findByRole("table");
    await waitFor(() => expect(api.calls).toContain("TestPermissions"));
    expect(screen.queryByText(/New custom domain/)).toBeNull();
    expect(screen.queryByRole("button", { name: /^Actions for/ })).toBeNull();
    const asked = api.requests.find((r) => r.method === "TestPermissions")!.request as { scope: { target: { case: string; value: string } } };
    expect(asked.scope.target).toMatchObject({ case: "tenant", value: "acme" });
  });
});

describe("a custom domain's page", () => {
  it("shows skeletons while the list loads, and the error when it failed", async () => {
    show(<CustomDomainDetail name="example-org" />, { listCustomDomains: () => never() });
    expect((await screen.findAllByLabelText("Loading")).length).toBeGreaterThan(0);
    cleanup();
    show(<CustomDomainDetail name="example-org" />, { listCustomDomains: unavailable });
    expect(await screen.findByText("The custom domain did not load")).toBeTruthy();
  });

  it("says when the tenant has no such domain", async () => {
    show(<CustomDomainDetail name="nope" />);
    expect(await screen.findByText("No such custom domain")).toBeTruthy();
    expect(screen.getByText(/This tenant has no custom domain named/)).toBeTruthy();
  });

  it("states why a domain waits, its records with every name and value copyable, and the endpoints under it", async () => {
    show(<CustomDomainDetail name="example-org" />);
    expect((await screen.findAllByText("Waiting for DNS")).length).toBeGreaterThan(0);
    expect(screen.getByText("_acme-challenge.example.org must be a CNAME of t-example-org.acme.example.net.")).toBeTruthy();
    // Two records, each its name and value, in the phone list and the table.
    expect(screen.getAllByRole("button", { name: "Copy" }).length).toBeGreaterThanOrEqual(8);
    expect(await screen.findByText("shop.example.org")).toBeTruthy();
  });

  it("says the records are DNS only or proxied with Behind Cloudflare on, the challenge record always DNS only", async () => {
    show(<CustomDomainDetail name="example-org" />);
    expect(await screen.findByText(/DNS only \(in Cloudflare, the grey cloud\), or proxied with Behind Cloudflare on\. The _acme-challenge record stays DNS only/)).toBeTruthy();
  });

  it("shows the proxy as a value, DNS only by default and Behind Cloudflare once set, naming both and how to switch", async () => {
    show(<CustomDomainDetail name="example-org" />);
    await screen.findAllByText("Waiting for DNS");
    expect(screen.getByText("Proxy").nextElementSibling?.textContent).toBe("DNS only");
    expect(screen.getByText("Origin pull").nextElementSibling?.textContent).toBe("Not used with DNS only");
    expect(screen.getByText(/Two settings: DNS only, .* or Behind Cloudflare, .* Edit proxy switches between them/)).toBeTruthy();
    cleanup();
    const all = domains();
    all[1].spec!.behindCloudflare = true;
    show(<CustomDomainDetail name="example-org" />, { listCustomDomains: () => ({ items: all }) });
    expect(await screen.findByText("Behind Cloudflare")).toBeTruthy();
    expect(screen.getByText("Origin pull").nextElementSibling?.textContent).toMatch(/^None/);
    // The YAML a person would apply carries it.
    fireEvent.click(screen.getByRole("tab", { name: "YAML" }));
    expect(document.body.textContent).toContain("behindCloudflare: true");
  });

  it("shows each origin pull certificate the status reads, and how to check the zone presents it", async () => {
    const all = domains();
    all[1].spec!.behindCloudflare = true;
    all[1].spec!.originPullCa = "-----BEGIN CERTIFICATE-----\n";
    all[1].status!.originPullRoots = [
      { $typeName: "hangar.network.v1alpha1.CustomDomainOriginPullRoot", subject: "CN=example.org origin pull", sha256Fingerprint: "AA:BB", notAfter: { $typeName: "google.protobuf.Timestamp", seconds: 4102444800n, nanos: 0 } },
    ];
    show(<CustomDomainDetail name="example-org" />, { listCustomDomains: () => ({ items: all }) });
    expect(await screen.findByText("CN=example.org origin pull")).toBeTruthy();
    expect(screen.getByText("Expires 2100-01-01")).toBeTruthy();
    expect(screen.getByText("SHA-256 AA:BB")).toBeTruthy();
    // example.org is not verified, so nothing under it serves yet: the domain itself.
    expect(screen.getByText("curl -sI https://example.org | grep -i hangar-origin-pull")).toBeTruthy();
  });

  it("sets the origin pull certificate in Edit proxy, and holds back a private key", async () => {
    const api = show(<CustomDomainDetail name="example-org" />);
    await screen.findAllByText("Waiting for DNS");
    click("Edit proxy");
    expect(screen.queryByLabelText("Origin pull certificate")).toBeNull();
    fireEvent.click(screen.getByRole("radio", { name: "Behind Cloudflare" }));
    type("Origin pull certificate", "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----");
    expect(screen.getByText(/It holds a private key/)).toBeTruthy();
    expect(button("Apply").disabled).toBe(true);
    const pem = "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----";
    type("Origin pull certificate", pem + "\n\n");
    expect(screen.getByText("Turns Behind Cloudflare on · Sets the origin pull certificate")).toBeTruthy();
    click("Apply");
    await waitFor(() => expect(writes(api).map((w) => w.method)).toEqual(["ApplyCustomDomain"]));
    const sent = (writes(api)[0].request as ApplyCustomDomainRequest).customDomain!;
    expect(sent.spec).toMatchObject({ behindCloudflare: true, originPullCa: pem + "\n", projects: ["shop"] });
  });

  it("offers no change to someone whose roles hold no write at the tenant", async () => {
    const api = show(<CustomDomainDetail name="example-com" />, { permissions: none });
    await screen.findAllByText("Verified");
    await waitFor(() => expect(api.calls).toContain("TestPermissions"));
    for (const name of [/Edit projects/, /Edit proxy/, /Delete/, /Edit labels/]) expect(screen.queryByRole("button", { name })).toBeNull();
    expect(screen.getByText("DNS only")).toBeTruthy();
    // Its CLI lists only what the caller may run.
    expect(screen.getByText("hangar get cdom example-com")).toBeTruthy();
    expect(screen.queryByText(/hangar (apply|delete)/)).toBeNull();
  });

  it("holds Delete back, saying which endpoints serve under the domain", async () => {
    const api = show(<CustomDomainDetail name="example-com" />);
    await screen.findAllByText("Verified");
    click("Delete");
    type("Name, to confirm", "example-com");
    expect(await screen.findByText("1 endpoint has hostnames under this domain: web.")).toBeTruthy();
    expect(button("Delete").disabled).toBe(true);
    expect(writes(api)).toHaveLength(0);
  });

  it("deletes a domain no endpoint uses with the API's Delete, then goes to the list", async () => {
    const api = show(<CustomDomainDetail name="shop-example-net" />);
    await screen.findAllByText("Held by another tenant");
    click("Delete");
    type("Name, to confirm", "shop-example-net");
    await waitFor(() => expect(button("Delete").disabled).toBe(false));
    click("Delete");
    await waitFor(() => expect(writes(api).map((w) => w.method)).toEqual(["DeleteCustomDomain"]));
    expect((writes(api)[0].request as DeleteCustomDomainRequest).name).toBe("shop-example-net");
    await waitFor(() => expect(navigate).toHaveBeenCalledWith({ to: "/tenants/$tenant/domains", params: { tenant: "acme" } }));
  });

  it("applies Edit projects over the domain as read, its projects alone changed, at the version read", async () => {
    const api = show(<CustomDomainDetail name="example-org" />);
    await screen.findAllByText("Waiting for DNS");
    click("Edit projects");
    fireEvent.click(screen.getByRole("checkbox", { name: /^Demo/ }));
    expect(screen.getByText("Lets Demo")).toBeTruthy();
    click("Apply");
    await waitFor(() => expect(writes(api).map((w) => w.method)).toEqual(["ApplyCustomDomain"]));
    const sent = (writes(api)[0].request as ApplyCustomDomainRequest).customDomain!;
    expect(sent.spec).toMatchObject({ tenant: "acme", domain: "example.org", projects: ["demo", "shop"] });
    expect(sent.metadata?.resourceVersion).toBe(10n);
    expect(sent.status?.challengeTarget).toBe("t-example-org.acme.example.net");
  });

  it("applies Edit proxy over the domain as read, behindCloudflare alone changed, at the version read", async () => {
    const api = show(<CustomDomainDetail name="example-org" />);
    await screen.findAllByText("Waiting for DNS");
    click("Edit proxy");
    expect(screen.getByText("No change")).toBeTruthy();
    expect(button("Apply").disabled).toBe(true);
    fireEvent.click(screen.getByRole("radio", { name: "Behind Cloudflare" }));
    expect(screen.getByText("Turns Behind Cloudflare on")).toBeTruthy();
    click("Apply");
    await waitFor(() => expect(writes(api).map((w) => w.method)).toEqual(["ApplyCustomDomain"]));
    const sent = (writes(api)[0].request as ApplyCustomDomainRequest).customDomain!;
    expect(sent.spec).toMatchObject({ tenant: "acme", domain: "example.org", projects: ["shop"], behindCloudflare: true });
    expect(sent.metadata?.resourceVersion).toBe(10n);
    expect(sent.status?.challengeTarget).toBe("t-example-org.acme.example.net");
  });

  it("says the domain changed after Edit proxy opened, writes nothing over it, and starts again from it on Reload", async () => {
    const newer = domains();
    newer[1].metadata!.resourceVersion = 11n;
    newer[1].spec!.behindCloudflare = true;
    const api = show(<CustomDomainDetail name="example-org" />, { server: { domains: newer } });
    await screen.findAllByText("Waiting for DNS");
    click("Edit proxy");
    fireEvent.click(screen.getByRole("radio", { name: "Behind Cloudflare" }));
    click("Apply");
    expect(await screen.findByText("example-org changed since this dialog opened.")).toBeTruthy();
    expect(api.server.domains[1].metadata?.resourceVersion).toBe(11n);
    click("Reload");
    await waitFor(() => expect(screen.getByText("No change")).toBeTruthy());
    expect(screen.getByRole("radio", { name: "Behind Cloudflare" }).getAttribute("aria-checked")).toBe("true");
    expect(screen.queryByText(/changed since this dialog opened/)).toBeNull();
  });

  it("will not leave out a project whose endpoint serves under the domain", async () => {
    const api = show(<CustomDomainDetail name="example-com" />);
    await screen.findAllByText("Verified");
    click("Edit projects");
    fireEvent.click(screen.getByRole("radio", { name: "Chosen projects" }));
    fireEvent.click(screen.getByRole("checkbox", { name: /^Shop/ }));
    expect(await screen.findByText("web of Demo serves at example.com; web of Demo serves at www.example.com, under this domain.")).toBeTruthy();
    expect(button("Apply").disabled).toBe(true);
    expect(writes(api)).toHaveLength(0);
  });

  it("says the domain changed after the dialog opened, writes nothing over it, and starts again from it on Reload", async () => {
    const newer = domains();
    newer[1].metadata!.resourceVersion = 11n;
    newer[1].spec!.projects = ["shop", "demo"];
    const api = show(<CustomDomainDetail name="example-org" />, { server: { domains: newer } });
    await screen.findAllByText("Waiting for DNS");
    click("Edit projects");
    fireEvent.click(screen.getByRole("radio", { name: "All projects" }));
    click("Apply");
    expect(await screen.findByText("example-org changed since this dialog opened.")).toBeTruthy();
    expect(api.server.domains[1].spec?.projects).toEqual(["shop", "demo"]);
    click("Reload");
    await waitFor(() => expect((screen.getByRole("checkbox", { name: /^Demo/ }) as HTMLInputElement).checked).toBe(true));
    expect(screen.queryByText(/changed since this dialog opened/)).toBeNull();
  });
});

describe("Check now", () => {
  /** The domains, example.org's Verified condition replaced. */
  const withOrg = (status: ConditionStatus, reason: string, message: string) => {
    const all = domains();
    all[1].status!.conditions = [create(ConditionSchema, { type: "Verified", status, reason, message })];
    return all;
  };
  const checks = (api: DomainsApi) => api.requests.filter((r) => r.method === "CheckCustomDomain").map((r) => r.request as CheckCustomDomainRequest);

  it("is drawn on a domain waiting for DNS, with its command, for whoever may apply it at the tenant", async () => {
    show(<CustomDomainDetail name="example-org" />);
    expect(await screen.findByRole("button", { name: /Check now/ })).toBeTruthy();
    expect(screen.getByText("hangar check customdomain example-org")).toBeTruthy();
  });

  it("is drawn when the last lookup failed", async () => {
    const all = withOrg(ConditionStatus.FALSE, "LookupFailed", "looking up _acme-challenge.example.org failed: i/o timeout");
    show(<CustomDomainDetail name="example-org" />, { listCustomDomains: () => ({ items: all }) });
    expect((await screen.findAllByText("Lookup failed")).length).toBeGreaterThan(0);
    expect(await screen.findByRole("button", { name: /Check now/ })).toBeTruthy();
  });

  it("is not drawn on a domain another tenant holds, which checking cannot change", async () => {
    const api = show(<CustomDomainDetail name="shop-example-net" />);
    await screen.findAllByText("Held by another tenant");
    await waitFor(() => expect(api.calls).toContain("TestPermissions"));
    // Edit projects comes with the same answer, so the answer is in.
    await screen.findAllByRole("button", { name: /Edit projects/ });
    expect(screen.queryByRole("button", { name: /Check now/ })).toBeNull();
    expect(screen.queryByText(/hangar check/)).toBeNull();
  });

  it("is not drawn on a verified domain", async () => {
    show(<CustomDomainDetail name="example-com" />);
    await screen.findAllByRole("button", { name: /Edit projects/ });
    expect(screen.queryByRole("button", { name: /Check now/ })).toBeNull();
    expect(screen.queryByText(/hangar check/)).toBeNull();
  });

  it("is not drawn for someone whose roles hold no apply at the tenant", async () => {
    show(<CustomDomainDetail name="example-org" />, { permissions: () => ({ permissions: ["network.customdomains.delete"] }) });
    // Delete comes with the same answer, so the answer is in.
    await screen.findAllByRole("button", { name: /Delete/ });
    expect(screen.queryByRole("button", { name: /Check now/ })).toBeNull();
    expect(screen.queryByText(/hangar check/)).toBeNull();
  });

  it("asks the API to check the domain by name, and is off while the call runs", async () => {
    const answer = deferred<unknown>();
    const api = show(<CustomDomainDetail name="example-org" />, { checkCustomDomain: () => answer.promise });
    await screen.findByRole("button", { name: /Check now/ });
    click(/Check now/);
    await waitFor(() => expect(button(/Checking/).disabled).toBe(true));
    expect(checks(api)).toEqual([expect.objectContaining({ name: "example-org" })]);
    answer.resolve({ customDomain: domains()[1] });
    await waitFor(() => expect(button(/Check now/).disabled).toBe(false));
  });

  it("shows the domain verified once the API answers that it is", async () => {
    const verified = withOrg(ConditionStatus.TRUE, "Verified", "the challenge CNAME is in place")[1];
    show(<CustomDomainDetail name="example-org" />, { checkCustomDomain: () => ({ customDomain: verified }) });
    await screen.findByRole("button", { name: /Check now/ });
    click(/Check now/);
    await waitFor(() => expect(screen.queryByText("Waiting for DNS")).toBeNull());
    expect(screen.getAllByText("Verified").length).toBeGreaterThan(0);
    expect(screen.queryByRole("button", { name: /Check now/ })).toBeNull();
  });

  it("keeps what the check answered over a poll of the list sent before it", async () => {
    const verified = withOrg(ConditionStatus.TRUE, "Verified", "the challenge CNAME is in place, as ns1.example.org answers")[1];
    const poll = deferred<unknown>();
    let lists = 0;
    const api = show(<CustomDomainDetail name="example-org" />, {
      listCustomDomains: () => (++lists === 1 ? { items: domains() } : poll.promise),
      checkCustomDomain: () => ({ customDomain: verified }),
    });
    await screen.findByRole("button", { name: /Check now/ });
    const polled = api.client.refetchQueries({ queryKey: domainListKey });
    await waitFor(() => expect(lists).toBe(2));
    click(/Check now/);
    await waitFor(() => expect(screen.queryByText("Waiting for DNS")).toBeNull());
    // The poll's answer, the domain as it was, drawn if it is taken.
    await act(async () => {
      poll.resolve({ items: domains() });
      await polled;
    });
    // What the next drawing of the page reads.
    const cached = api.client.getQueryData<CustomDomain[]>(domainListKey)?.find((d) => d.metadata?.name === "example-org");
    expect(cached?.status?.conditions[0]?.reason).toBe("Verified");
    expect(screen.queryByText("Waiting for DNS")).toBeNull();
    expect(screen.getAllByText("Verified").length).toBeGreaterThan(0);
  });

  it("shows what the lookup found when the domain still waits", async () => {
    const still = withOrg(ConditionStatus.FALSE, "ChallengeRecordMissing", "_acme-challenge.example.org must be a CNAME of t-example-org.acme.example.net; ns1.example.org answers it is one of old.example.net")[1];
    show(<CustomDomainDetail name="example-org" />, { checkCustomDomain: () => ({ customDomain: still }) });
    await screen.findByRole("button", { name: /Check now/ });
    click(/Check now/);
    expect(await screen.findByText("_acme-challenge.example.org must be a CNAME of t-example-org.acme.example.net; ns1.example.org answers it is one of old.example.net.")).toBeTruthy();
    expect(screen.queryByText("_acme-challenge.example.org must be a CNAME of t-example-org.acme.example.net.")).toBeNull();
  });

  it("shows the API's error on the card", async () => {
    show(<CustomDomainDetail name="example-org" />, { checkCustomDomain: refuse(Code.Unavailable, "the domain's nameservers did not answer") });
    await screen.findByRole("button", { name: /Check now/ });
    click(/Check now/);
    expect(await screen.findByText("Checking the domain failed")).toBeTruthy();
    expect(screen.getByText("the domain's nameservers did not answer")).toBeTruthy();
    expect(button(/Check now/).disabled).toBe(false);
  });
});

describe("New custom domain", () => {
  it("suggests the name from the domain and sends one create-only Apply, then opens the domain in the page's place", async () => {
    const api = show(<CreateCustomDomain />);
    await screen.findByLabelText("Domain");
    type("Domain", "Shop.Example.dev");
    expect((screen.getByLabelText("Custom domain name") as HTMLInputElement).value).toBe("shop-example-dev");
    fireEvent.click(screen.getByRole("radio", { name: "Chosen projects" }));
    fireEvent.click(screen.getByRole("checkbox", { name: /^Shop/ }));
    await waitFor(() => expect(button("Create custom domain").disabled).toBe(false));
    click("Create custom domain");
    await waitFor(() => expect(writes(api).map((w) => w.method)).toEqual(["ApplyCustomDomain"]));
    const req = writes(api)[0].request as ApplyCustomDomainRequest;
    expect(req.createOnly).toBe(true);
    expect(req.customDomain?.metadata?.name).toBe("shop-example-dev");
    expect(req.customDomain?.spec).toMatchObject({ tenant: "acme", domain: "shop.example.dev", projects: ["shop"] });
    await waitFor(() =>
      expect(navigate).toHaveBeenCalledWith({ to: "/tenants/$tenant/domains/$name", params: { tenant: "acme", name: "shop-example-dev" }, replace: true }),
    );
  });

  it("says the API's refusal of a name another tenant holds, which no list here shows", async () => {
    show(<CreateCustomDomain />, { applyCustomDomain: refuse(Code.AlreadyExists, "shop-example-dev already exists") });
    await screen.findByLabelText("Domain");
    type("Domain", "shop.example.dev");
    await waitFor(() => expect(button("Create custom domain").disabled).toBe(false));
    click("Create custom domain");
    expect(await screen.findByText("A custom domain named shop-example-dev exists. Names are unique on the platform.")).toBeTruthy();
    expect(navigate).not.toHaveBeenCalled();
  });

  it("refuses a domain the tenant has already", async () => {
    show(<CreateCustomDomain />);
    await screen.findByLabelText("Domain");
    type("Domain", "example.com");
    expect(await screen.findByText(/The tenant has example.com already\./)).toBeTruthy();
    expect(button("Create custom domain").disabled).toBe(true);
  });

  it("states the refusal once the tenant's answer lacks the permission", async () => {
    show(<CreateCustomDomain />, { permissions: none });
    expect(await screen.findByText("This account's roles do not include creating custom domains in this tenant.")).toBeTruthy();
    expect(screen.queryByLabelText("Domain")).toBeNull();
  });
});
