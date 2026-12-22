// @vitest-environment jsdom

// An opaque secret in the console: New secret takes its keys, each typed or
// read from a file, and sends them in one create-only ApplySecret; Replace
// value starts from its keys, every value entered again; the list and page
// label it and count the containers and VMs reading it. No value is shown, kept
// by the query client, or put in a command line.

import { create } from "@bufbuild/protobuf";
import { ContainerSchema } from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import { SecretType, type ApplySecretRequest, type Secret } from "@hangar/api/hangar/secrets/v1alpha1/secret_pb";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { secretUse, vmSecretUse } from "@/lib/credentials";
import { CreateSecret } from "@/pages/create-secret";
import { SecretDetail, SecretList } from "@/pages/secrets";
import { cacheText, credentialsApi, secret, vm } from "@/test/credentials";
import { polyfillDialog, withApi } from "@/test/harness";

const navigate = vi.fn();
vi.mock("@tanstack/react-router", async (orig) => ({
  ...(await orig<typeof import("@tanstack/react-router")>()),
  useNavigate: () => navigate,
  Link: (await import("@/test/fake-link")).FakeLink,
}));

beforeAll(polyfillDialog);
beforeEach(() => navigate.mockReset());
afterEach(cleanup);

// Obviously fake values a test gives, which must never be found again.
const typed = "EXAMPLE-typed-3e8a";
const filed = "EXAMPLE-file-91bc";

const opaque = (name: string, keys: string[], version = 5n): Secret => {
  const s = secret(name, { version });
  s.spec!.type = SecretType.OPAQUE;
  s.status!.keys = keys;
  s.status!.registries = [];
  return s;
};
const reader = (name: string, file: string, envFrom?: string) =>
  create(ContainerSchema, {
    metadata: { name, project: "demo" },
    spec: {
      image: "nginx:1",
      secrets: [{ source: file }],
      env: envFrom ? [{ name: "X", valueFrom: { secretKeyRef: { name: envFrom, key: "k" } } }] : [],
    },
  });

const type = (label: string, value: string, within_: HTMLElement = document.body) =>
  fireEvent.change(within(within_).getByLabelText(label), { target: { value } });
const submit = () => screen.getByRole("button", { name: /Create secret|Loading names/ }) as HTMLButtonElement;
const cli = () => screen.getByText(/^hangar /).textContent;
const upload = (label: string, name: string, text: string, within_: HTMLElement = document.body) =>
  fireEvent.change(within(within_).getByLabelText(label), { target: { files: [new File([text], name)] } });
const decode = (b: Uint8Array | undefined) => new TextDecoder().decode(b);

describe("New secret, opaque", () => {
  async function open(o: { applySecret?: (r: ApplySecretRequest) => void; type?: "opaque" } = { type: "opaque" }) {
    const a = credentialsApi({ secrets: async () => ({ items: [secret("taken")] }), applySecret: o.applySecret });
    const view = render(<CreateSecret type={o.type} />, { wrapper: withApi(a) });
    await screen.findByLabelText("Secret name");
    return Object.assign(a, { unmount: view.unmount });
  }

  it("is chosen beside a registry login, and takes keys", async () => {
    await open({});
    expect(screen.getByRole("radio", { name: /Registry login/ }).getAttribute("aria-checked")).toBe("true");
    expect(screen.queryByLabelText("Key 1")).toBeNull();
    fireEvent.click(screen.getByRole("radio", { name: /Opaque/ }));
    expect(screen.getByLabelText("Key 1")).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Keys" })).toBeTruthy();
  });

  it("creates its keys, one typed and one from a file, with one create-only ApplySecret, and keeps no value", async () => {
    let sent: ApplySecretRequest | undefined;
    const a = await open({ type: "opaque", applySecret: (r) => (sent = r) });
    type("Key 1", "password");
    type("Value of key 1", typed);
    fireEvent.click(screen.getByRole("button", { name: "Add key" }));
    // A file's name is its key when none is typed.
    upload("File for key 2", "ca.pem", filed);
    await screen.findByText("ca.pem", { selector: "span" });
    type("Secret name", "db-tls");
    // The value field is masked, and the command names files, never a value.
    expect((screen.getByLabelText("Value of key 1") as HTMLInputElement).type).toBe("password");
    expect(cli()).toBe("$ hangar create secret opaque db-tls --create-only --from-file password=FILE --from-file ca.pem=FILE -p demo");
    await waitFor(() => expect(submit().disabled).toBe(false));
    fireEvent.click(submit());
    await waitFor(() =>
      expect(navigate).toHaveBeenCalledWith({ to: "/projects/$project/secrets/$name", params: { project: "demo", name: "db-tls" }, replace: true }),
    );
    expect(a.calls.filter((c) => c === "ApplySecret")).toHaveLength(1);
    expect(sent?.createOnly).toBe(true);
    expect(sent?.secret?.spec?.type).toBe(SecretType.OPAQUE);
    expect(Object.keys(sent?.secret?.spec?.data ?? {}).sort()).toEqual(["ca.pem", "password"]);
    expect(decode(sent?.secret?.spec?.data.password)).toBe(typed);
    expect(decode(sent?.secret?.spec?.data["ca.pem"])).toBe(filed);
    a.unmount();
    for (const v of [typed, filed]) {
      expect(document.body.innerHTML).not.toContain(v);
      expect(cacheText(a.client)).not.toContain(v);
    }
  });

  it("refuses a key that is not a file name, one given twice, and one with no value, and sends nothing", async () => {
    const a = await open();
    type("Secret name", "db");
    type("Key 1", "..x");
    type("Value of key 1", typed);
    expect(screen.getAllByText(/The key "\.\.x" is not a file name/).length).toBeGreaterThan(0);
    expect(screen.getByLabelText("Key 1").getAttribute("aria-invalid")).toBe("true");
    expect(submit().disabled).toBe(true);
    type("Key 1", "a");
    fireEvent.click(screen.getByRole("button", { name: "Add key" }));
    type("Key 2", "a");
    type("Value of key 2", typed);
    expect(screen.getByText(/The key a is given twice\./)).toBeTruthy();
    type("Key 2", "b");
    type("Value of key 2", "");
    expect(screen.getByText(/The key b has no value\./)).toBeTruthy();
    expect(submit().disabled).toBe(true);
    fireEvent.submit(submit().closest("form")!);
    expect(a.calls).not.toContain("ApplySecret");
  });

  it("refuses more than 64 KiB in all", async () => {
    await open();
    type("Secret name", "big");
    type("Key 1", "blob");
    upload("File for key 1", "blob.bin", "v".repeat(64 * 1024 + 1));
    await screen.findByText(/a secret holds at most 64 KiB/);
    expect(submit().disabled).toBe(true);
  });
});

describe("Replace value of an opaque secret", () => {
  async function open(applied: ApplySecretRequest[]) {
    const a = credentialsApi({
      secrets: async () => ({ items: [opaque("db", ["password", "url"], 9n)] }),
      containers: async () => ({ items: [reader("api", "db"), reader("worker", "other", "db")] }),
      applySecret: (r) => applied.push(r),
    });
    render(<SecretDetail name="db" />, { wrapper: withApi(a) });
    fireEvent.click(await screen.findByRole("button", { name: /Replace value/ }));
    return a;
  }

  it("starts from its keys with no value, says every value is entered again and what its readers get, and applies the keys left at its version", async () => {
    const applied: ApplySecretRequest[] = [];
    const a = await open(applied);
    const d = screen.getByRole("dialog");
    expect(within(d).getByText("Every value is entered again")).toBeTruthy();
    expect(await within(d).findByText("api and worker read it; its files take the new values at once, its env at its next restart.")).toBeTruthy();
    expect((within(d).getByLabelText("Key 1") as HTMLInputElement).value).toBe("password");
    expect((within(d).getByLabelText("Key 2") as HTMLInputElement).value).toBe("url");
    expect((within(d).getByLabelText("Value of key 1") as HTMLInputElement).value).toBe("");
    expect(within(d).getByText("hangar create secret opaque db --from-file password=FILE --from-file url=FILE -p demo")).toBeTruthy();
    const replace = within(d).getByRole("button", { name: /Replace value/ }) as HTMLButtonElement;
    expect(replace.disabled).toBe(true);
    type("Value of key 1", typed, d);
    // A key removed here is gone once applied.
    fireEvent.click(within(d).getByRole("button", { name: "Remove key url" }));
    expect(replace.disabled).toBe(false);
    fireEvent.click(replace);
    await waitFor(() => expect(applied).toHaveLength(1));
    expect(applied[0]!.createOnly).toBe(false);
    expect(applied[0]!.secret?.metadata?.resourceVersion).toBe(9n);
    expect(applied[0]!.secret?.spec?.type).toBe(SecretType.OPAQUE);
    expect(Object.keys(applied[0]!.secret?.spec?.data ?? {})).toEqual(["password"]);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(document.body.innerHTML).not.toContain(typed);
    expect(cacheText(a.client)).not.toContain(typed);
  });
});

describe("opaque secrets on the list and page", () => {
  it("are labelled Opaque, with no registries, and counted as used by the containers that read them", async () => {
    const a = credentialsApi({
      secrets: async () => ({ items: [opaque("db", ["password"])] }),
      containers: async () => ({ items: [reader("api", "db")] }),
    });
    render(<SecretList />, { wrapper: withApi(a) });
    const t = await screen.findByRole("table");
    expect(within(t).getByText("Opaque")).toBeTruthy();
    await waitFor(() => expect(within(t).getByRole("link", { name: "api" })).toBeTruthy());
    cleanup();
    render(<SecretDetail name="db" />, { wrapper: withApi(a) });
    await screen.findAllByText("Opaque");
    expect(screen.queryByText("Registries")).toBeNull();
    expect(screen.getByText(/hangar create secret opaque db --from-file password=FILE -p demo/)).toBeTruthy();
  });

  it("secretUse counts a container once, by its pull secrets, files and env", () => {
    const c = reader("api", "db", "db");
    c.spec!.imagePullSecrets = ["ghcr"];
    expect(secretUse([c, reader("worker", "cfg", "db")])).toEqual({ ghcr: ["api"], db: ["api", "worker"], cfg: ["worker"] });
  });

  it("vmSecretUse counts a VM once by its spec.secrets, its names sorted", () => {
    expect(vmSecretUse([vm("web", ["db", "db", "tls"]), vm("cron", ["db"]), vm("idle", [])])).toEqual({ db: ["cron", "web"], tls: ["web"] });
  });
});

describe("a secret VMs read", () => {
  const api = () =>
    credentialsApi({
      secrets: async () => ({ items: [opaque("db", ["password"], 9n), opaque("tls", ["cert.pem"])] }),
      containers: async () => ({ items: [reader("api", "db")] }),
      vms: async () => ({ items: [vm("web", ["db", "tls"]), vm("cron", ["tls"])] }),
    });

  it("says in Delete that containers reading it keep their values until their next boot, which waits", async () => {
    const a = credentialsApi({
      secrets: async () => ({ items: [opaque("db", ["password"])] }),
      containers: async () => ({ items: [reader("api", "db"), reader("worker", "db")] }),
    });
    render(<SecretDetail name="db" />, { wrapper: withApi(a) });
    await screen.findByText("Named by 2 containers");
    fireEvent.click(await screen.findByRole("button", { name: /Delete/ }));
    expect(
      within(screen.getByRole("dialog")).getByText(
        "2 containers name it: api, worker. They keep the values they hold until their next boot, which waits for the secret (SecretNotFound).",
      ),
    ).toBeTruthy();
  });

  it("counts the VMs naming it on the list, linking each to its page, beside the containers", async () => {
    const a = api();
    render(<SecretList />, { wrapper: withApi(a) });
    const t = await screen.findByRole("table");
    const row = (n: string) => within(t).getAllByRole("row").find((r) => r.querySelector("td")?.textContent?.startsWith(n))!;
    await waitFor(() => expect(within(row("db")).getAllByRole("link").map((l) => l.textContent)).toEqual(["db", "api", "web"]));
    expect(within(row("db")).getByRole("link", { name: "web" }).getAttribute("href")).toBe("/projects/demo/vms/web");
    expect(within(row("db")).getByText("(VM)")).toBeTruthy();
    expect(within(row("tls")).getAllByRole("link").map((l) => l.textContent)).toEqual(["tls", "cron", "web"]);
    expect(a.calls).toContain("ListVirtualMachines");
  });

  it("says on its page, in Delete and in Replace value what the VMs naming it get", async () => {
    render(<SecretDetail name="db" />, { wrapper: withApi(api()) });
    await screen.findByText("Named by 1 container and 1 VM");
    fireEvent.click(await screen.findByRole("button", { name: /Delete/ }));
    // An opaque secret is no image pull's: a running container keeps its values, a VM's guest asks at each read.
    expect(
      within(screen.getByRole("dialog")).getByText(
        "1 container names it: api. It keeps the values it holds until its next boot, which waits for the secret (SecretNotFound). 1 VM names it: web. Its guest reads 404 from the metadata service at once.",
      ),
    ).toBeTruthy();
    expect(within(screen.getByRole("dialog")).queryByText(/image pull/)).toBeNull();
    cleanup();
    render(<SecretDetail name="tls" />, { wrapper: withApi(api()) });
    fireEvent.click(await screen.findByRole("button", { name: /Delete/ }));
    expect(
      await within(screen.getByRole("dialog")).findByText("2 VMs name it: cron, web. Their guests read 404 from the metadata service at once."),
    ).toBeTruthy();
    cleanup();
    render(<SecretDetail name="tls" />, { wrapper: withApi(api()) });
    await screen.findByText("Named by 2 VMs");
    fireEvent.click(await screen.findByRole("button", { name: /Replace value/ }));
    expect(within(screen.getByRole("dialog")).getByText("VMs cron and web read it; the next read takes the new values.")).toBeTruthy();
  });
});
