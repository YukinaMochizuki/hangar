// @vitest-environment jsdom

import { create } from "@bufbuild/protobuf";
import { ContainerSchema } from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ContainerSecretsCard, staleEnvSecrets } from "@/components/container-secrets";

vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  Link: (await import("@/test/fake-link")).FakeLink,
}));

afterEach(cleanup);

// db-creds is a directory and DATABASE_URL's value; s3-backup is S3_KEY's alone.
const api = (held: { name: string; deliveredHmac: string; envHmac?: string }[] = []) =>
  create(ContainerSchema, {
    metadata: { name: "api", project: "demo" },
    spec: {
      image: "nginx:1",
      env: [
        { name: "PORT", value: "8080" },
        { name: "DATABASE_URL", valueFrom: { secretKeyRef: { name: "db-creds", key: "url" } } },
        { name: "S3_KEY", valueFrom: { secretKeyRef: { name: "s3-backup", key: "access-key-id" } } },
      ],
      secrets: [
        { source: "db-creds", target: "db" },
        { source: "cf-tunnel", target: "tunnel-token", key: "token", uid: 1000, gid: 0, mode: 0o440 },
      ],
    },
    status: { secrets: held },
  });

describe("a container's secrets on its page", () => {
  it("lists its files and the env vars a Secret sets, by reference, linking each Secret", () => {
    render(<ContainerSecretsCard c={api()} project="demo" />);
    expect(screen.getByText("/run/secrets/db/")).toBeTruthy();
    expect(screen.getByText("/run/secrets/tunnel-token")).toBeTruthy();
    expect(screen.getByText("0440 · 1000:0")).toBeTruthy();
    expect(screen.getByText("DATABASE_URL")).toBeTruthy();
    expect(screen.getByText("/access-key-id")).toBeTruthy();
    // A variable of a value is not a secret's, and its value is not shown.
    expect(screen.queryByText("PORT")).toBeNull();
    expect(document.body.textContent).not.toContain("8080");
    expect(screen.getAllByRole("link", { name: "db-creds" })[0]!.getAttribute("href")).toBe("/projects/demo/secrets/db-creds");
    expect(screen.queryByText(/Needs a restart/)).toBeNull();
  });

  it("says it needs a restart when an env var's Secret is older than the one its node last handed it, naming the variables", () => {
    const c = api([
      { name: "db-creds", deliveredHmac: "h2", envHmac: "h2" },
      { name: "cf-tunnel", deliveredHmac: "h9" },
      { name: "s3-backup", deliveredHmac: "h4", envHmac: "h3" },
    ]);
    expect(staleEnvSecrets(c)).toEqual(["s3-backup"]);
    render(<ContainerSecretsCard c={c} project="demo" />);
    expect(screen.getByRole("status").textContent).toBe("Needs a restart. s3-backup changed after api booted: S3_KEY holds its older value until it restarts.");
    expect(screen.getAllByText("older value until restart")).toHaveLength(1);
    // HMACs are the status's, never shown.
    expect(document.body.textContent).not.toMatch(/h[2-9]/);
  });

  it("says nothing of a restart while the node has handed nothing, as for a container not running", () => {
    expect(staleEnvSecrets(api([{ name: "s3-backup", deliveredHmac: "", envHmac: "h3" }]))).toEqual([]);
    expect(staleEnvSecrets(api())).toEqual([]);
  });

  it("says a container that reads no secret has none", () => {
    render(<ContainerSecretsCard c={create(ContainerSchema, { metadata: { name: "web" }, spec: { image: "nginx:1", env: [{ name: "A", value: "b" }] } })} project="demo" />);
    expect(screen.getByText("No secrets.")).toBeTruthy();
  });
});
