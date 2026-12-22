// @vitest-environment jsdom

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError, type ConnectRouter } from "@connectrpc/connect";
import { SecretSchema, SecretService, SecretType, type Secret } from "@hangar/api/hangar/secrets/v1alpha1/secret_pb";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { metadataSecretCurl, VmSecretsCard, vmSecretsProblems } from "@/components/vm-secrets";
import { fakeApi, withApi } from "@/test/harness";

vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  Link: (await import("@/test/fake-link")).FakeLink,
}));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const opaque = (name: string, keys: string[]) =>
  create(SecretSchema, { metadata: { name, project: "demo" }, spec: { type: SecretType.OPAQUE }, status: { keys, contentHmac: `hmac-${name}` } });

// Answered with a value as no API answers one: it must still never be shown.
const leaky = () => {
  const s = opaque("db-creds", ["password", "username"]);
  s.spec!.data = { password: new TextEncoder().encode("hunter2-password") };
  return s;
};

function api(list: () => Promise<{ items: Secret[] }> | { items: Secret[] }) {
  return fakeApi((r: ConnectRouter) => {
    r.service(SecretService, { listSecrets: () => list() });
  });
}

describe("a VM's secrets on its page", () => {
  it("lists each Secret by reference with its keys, and a copyable curl line per key; never a value", async () => {
    const a = api(() => ({ items: [leaky(), opaque("api-token", ["token"])] }));
    const writeText = vi.fn(async () => {});
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    render(<VmSecretsCard names={["db-creds", "api-token"]} project="demo" />, { wrapper: withApi(a) });
    await screen.findByText("password, username");
    expect(screen.getByText(/Each read asks the apiserver, so new values and a deleted Secret take effect at once\./)).toBeTruthy();
    expect(screen.getByRole("link", { name: "db-creds" }).getAttribute("href")).toBe("/projects/demo/secrets/db-creds");
    expect(screen.getByText("http://169.254.169.254/hangar/v1/secrets/db-creds/password")).toBeTruthy();
    expect(screen.getByText("http://169.254.169.254/hangar/v1/secrets/db-creds/username")).toBeTruthy();
    expect(screen.getByText("http://169.254.169.254/hangar/v1/secrets/api-token/token")).toBeTruthy();
    const copies = screen.getAllByRole("button", { name: "Copy" });
    expect(copies).toHaveLength(3);
    fireEvent.click(copies[1]!);
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("curl -H 'Metadata-Flavor: Hangar' http://169.254.169.254/hangar/v1/secrets/db-creds/username"));
    expect(document.body.textContent).not.toMatch(/hunter2/);
    // Listing alone: no call that could answer a value.
    expect(a.calls.filter((m) => /Secret/.test(m)).every((m) => m === "ListSecrets")).toBe(true);
  });

  it("says when the project has no opaque Secret of a name, with no curl line for it", async () => {
    render(<VmSecretsCard names={["db-creds", "gone"]} project="demo" />, { wrapper: withApi(api(() => ({ items: [opaque("db-creds", ["password"])] }))) });
    const row = (await screen.findByText(/No opaque secret of this name exists in the project/)).closest("li")!;
    expect(within(row).getByRole("link", { name: "gone" })).toBeTruthy();
    expect(within(row).queryByRole("button", { name: "Copy" })).toBeNull();
    expect(screen.getAllByRole("button", { name: "Copy" })).toHaveLength(1);
  });

  it("says the secrets did not load, still naming each", async () => {
    render(<VmSecretsCard names={["db-creds"]} project="demo" />, {
      wrapper: withApi(
        api(async () => {
          throw new ConnectError("the apiserver is unavailable", Code.Unavailable);
        }),
      ),
    });
    expect(await screen.findByText("The secrets did not load")).toBeTruthy();
    expect(screen.getByRole("link", { name: "db-creds" })).toBeTruthy();
  });

  it("says a VM that names no Secret has none, and asks for none", () => {
    const a = api(() => ({ items: [] }));
    render(<VmSecretsCard names={[]} project="demo" />, { wrapper: withApi(a) });
    expect(screen.getByText("No secrets.")).toBeTruthy();
    expect(a.calls).toEqual([]);
  });
});

describe("a VM's secrets in its form", () => {
  it("refuses a row with no Secret, a Secret named twice, and more than 16", () => {
    expect(vmSecretsProblems(["a", "b"])).toEqual([]);
    expect(vmSecretsProblems(["a", ""])).toEqual(["A secret row has no secret."]);
    expect(vmSecretsProblems(["a", "a"])).toEqual(["A secret is named twice."]);
    expect(vmSecretsProblems(Array.from({ length: 17 }, (_, i) => `s${i}`))).toEqual(["A VM names at most 16 secrets."]);
  });

  it("reads a key with the header the metadata service asks for", () => {
    expect(metadataSecretCurl("db-creds", "password")).toBe("curl -H 'Metadata-Flavor: Hangar' http://169.254.169.254/hangar/v1/secrets/db-creds/password");
  });
});
