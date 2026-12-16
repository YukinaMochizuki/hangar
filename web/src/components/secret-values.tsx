// A secret's value as a form takes it, the same on New secret and in
// Replace value: a registry-auth secret's registry login, or a Docker config
// as docker login writes it; an opaque secret's keys, each typed or read
// from a file (docs/decisions/workload-secrets.md). The values live in the
// form's state alone (docs/decisions/secrets.md); the form hands them to its
// call through a ref.

import { FileText, Plus, Upload, X } from "lucide-react";
import { useRef, useState } from "react";
import { FormField, Input, Textarea } from "@/components/form";
import { Button } from "@/components/ui";
import { cn } from "@/lib/cn";
import { type SecretValues } from "@/lib/credentials";
import { formatNumber } from "@/lib/quantity";

/** The value fields' state, what stops it being sent, and the values it makes. */
export function useSecretValuesForm() {
  const [mode, setMode] = useState<"login" | "config">("login");
  const [registry, setRegistry] = useState("");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [config, setConfig] = useState("");
  const problems: string[] = [];
  if (mode === "login" && !(registry && username && password)) problems.push("The registry, username and password are not all given.");
  if (mode === "config" && !config.trim()) problems.push("The Docker config is empty.");
  const values = (): SecretValues => (mode === "login" ? { mode, registry, username, password } : { mode, config });
  return { mode, setMode, registry, setRegistry, username, setUsername, password, setPassword, config, setConfig, problems, values };
}

export type SecretValuesForm = ReturnType<typeof useSecretValuesForm>;

/** An opaque secret's key and its value: typed, or the bytes of a file read in the browser. */
export type OpaqueRow = { id: number; key: string; text: string; file?: { name: string; bytes: Uint8Array } };

/** The most a secret holds, all its values together (docs/decisions/secrets.md). */
const maxBytes = 64 * 1024;

// A key is a file name: it is one under /run/secrets (docs/decisions/workload-secrets.md).
const keyPattern = /^[-._a-zA-Z0-9]+$/;

/** Why a key is not one, or nothing. */
export function keyProblem(key: string): string | undefined {
  if (!keyPattern.test(key) || key === "." || key.startsWith("..") || key.length > 253) {
    return `The key "${key}" is not a file name: letters, digits, - . and _, not . and not starting with ..`;
  }
  return undefined;
}

const bytesOf = (r: OpaqueRow) => r.file?.bytes ?? new TextEncoder().encode(r.text);

let nextRow = 1;

/**
 * An opaque secret's rows, what stops them being sent, and the values they
 * make. `keys` starts a row for each, its value empty: a secret's values
 * are never read back, so a replace takes each again.
 */
export function useOpaqueValuesForm(keys: string[] = []) {
  const [rows, setRows] = useState<OpaqueRow[]>(() => (keys.length ? keys : [""]).map((key) => ({ id: nextRow++, key, text: "" })));
  const problems: string[] = [];
  const seen = new Set<string>();
  rows.forEach((r, i) => {
    if (!r.key) problems.push(`Key ${i + 1} has no name.`);
    else if (keyProblem(r.key)) problems.push(keyProblem(r.key)!);
    else if (seen.has(r.key)) problems.push(`The key ${r.key} is given twice.`);
    else if (!r.file && !r.text) problems.push(`The key ${r.key} has no value.`);
    seen.add(r.key);
  });
  if (rows.length === 0) problems.push("The secret holds no key.");
  const total = rows.reduce((n, r) => n + bytesOf(r).length, 0);
  if (total > maxBytes) problems.push(`Its values come to ${formatNumber(Math.ceil(total / 1024))} KiB; a secret holds at most 64 KiB.`);
  const values = (): SecretValues => ({ mode: "opaque", data: Object.fromEntries(rows.map((r) => [r.key, bytesOf(r)])) });
  const add = () => setRows((was) => [...was, { id: nextRow++, key: "", text: "" }]);
  const set = (id: number, patch: Partial<OpaqueRow>) => setRows((was) => was.map((r) => (r.id === id ? { ...r, ...patch } : r)));
  const remove = (id: number) => setRows((was) => was.filter((r) => r.id !== id));
  return { rows, problems, values, add, set, remove, keys: rows.map((r) => r.key) };
}

export type OpaqueValuesForm = ReturnType<typeof useOpaqueValuesForm>;

const sizeText = (n: number) => (n < 1024 ? `${n} B` : `${formatNumber(Math.round((n / 1024) * 10) / 10)} KiB`);

/**
 * An opaque secret's keys: a row each, its key, then its value as a masked
 * field or a file read here; nothing is shown of a value once typed. A key
 * that is not a file name is said under its row.
 */
export function OpaqueValuesFields({ form }: { form: OpaqueValuesForm }) {
  return (
    <div className="space-y-2">
      {form.rows.map((r, i) => (
        <OpaqueRowField key={r.id} r={r} i={i} form={form} />
      ))}
      <Button type="button" size="sm" onClick={form.add}>
        <Plus /> Add key
      </Button>
    </div>
  );
}

function OpaqueRowField({ r, i, form }: { r: OpaqueRow; i: number; form: OpaqueValuesForm }) {
  const fileInput = useRef<HTMLInputElement>(null);
  const bad = r.key ? keyProblem(r.key) : undefined;
  const read = (f: File | undefined) => {
    if (!f) return;
    void f.arrayBuffer().then((b) => form.set(r.id, { file: { name: f.name, bytes: new Uint8Array(b) }, text: "", key: r.key || f.name }));
  };
  return (
    <div>
      <div className="flex flex-wrap items-center gap-2 sm:flex-nowrap">
        <Input
          value={r.key}
          onChange={(e) => form.set(r.id, { key: e.target.value })}
          aria-label={`Key ${i + 1}`}
          aria-invalid={!!bad}
          placeholder="key"
          spellCheck={false}
          className={cn("order-1 min-w-0 flex-1 basis-[calc(100%-2.5rem)] sm:order-none sm:w-52 sm:flex-none sm:shrink-0 sm:basis-auto", bad && "border-fail focus:border-fail")}
        />
        <span className="hidden font-mono text-[13px] text-subtle sm:inline">=</span>
        {r.file ? (
          <div className="order-3 flex h-9 min-w-0 flex-1 basis-40 items-center gap-2 rounded-md border bg-surface-2/60 px-2.5 text-[12.5px] sm:order-none">
            <FileText className="size-3.5 shrink-0 text-muted" strokeWidth={1.75} />
            <span className="truncate font-mono">{r.file.name}</span>
            <span className="shrink-0 text-subtle">{sizeText(r.file.bytes.length)}</span>
            <button
              type="button"
              aria-label={`Clear the file of key ${i + 1}`}
              onClick={() => form.set(r.id, { file: undefined })}
              className="ml-auto flex size-6 items-center justify-center rounded text-subtle hover:bg-surface-2 hover:text-foreground"
            >
              <X className="size-3.5" />
            </button>
          </div>
        ) : (
          // Not a password for this site: "off" asks the browser neither to suggest one nor to offer saving it.
          <Input
            type="password"
            value={r.text}
            onChange={(e) => form.set(r.id, { text: e.target.value })}
            aria-label={`Value of key ${i + 1}`}
            placeholder="value"
            autoComplete="off"
            className="order-3 min-w-0 flex-1 basis-40 sm:order-none"
          />
        )}
        <input ref={fileInput} type="file" className="hidden" aria-label={`File for key ${i + 1}`} onChange={(e) => read(e.target.files?.[0])} />
        <Button type="button" size="sm" className="order-4 h-9 sm:order-none" onClick={() => fileInput.current?.click()}>
          <Upload /> File
        </Button>
        <button
          type="button"
          aria-label={`Remove key ${r.key || i + 1}`}
          onClick={() => form.remove(r.id)}
          className="order-2 flex size-8 shrink-0 items-center justify-center rounded-md text-subtle hover:bg-surface-2 hover:text-fail sm:order-none"
        >
          <X className="size-3.5" />
        </button>
      </div>
      {bad && <p className="mt-1 text-[11.5px] text-fail">{bad}</p>}
    </div>
  );
}

/** The value's fields: which form it is given in, then the login or the config. */
export function SecretValuesFields({ form }: { form: SecretValuesForm }) {
  return (
    <>
      <div role="radiogroup" aria-label="Values from" className="flex h-8 w-fit items-center rounded-md border bg-surface p-0.5">
        {(
          [
            ["login", "Registry and password"],
            ["config", "Docker config"],
          ] as const
        ).map(([id, label]) => (
          <button
            key={id}
            type="button"
            role="radio"
            aria-checked={form.mode === id}
            onClick={() => form.setMode(id)}
            className={cn(
              "flex h-full items-center rounded px-2.5 text-[12.5px]",
              form.mode === id ? "bg-surface-2 font-medium text-foreground" : "text-muted hover:text-foreground",
            )}
          >
            {label}
          </button>
        ))}
      </div>
      {form.mode === "login" ? (
        <div className="mt-4">
          <FormField label="Registry" hint="Docker Hub is index.docker.io.">
            <Input value={form.registry} onChange={(e) => form.setRegistry(e.target.value)} spellCheck={false} placeholder="registry.example.com" />
          </FormField>
          <FormField label="Username">
            <Input value={form.username} onChange={(e) => form.setUsername(e.target.value)} spellCheck={false} />
          </FormField>
          <FormField label="Password or access token">
            {/* Not a password for this site: "off" asks the browser neither to suggest a generated one nor to offer saving it. */}
            <Input type="password" value={form.password} onChange={(e) => form.setPassword(e.target.value)} autoComplete="off" />
          </FormField>
        </div>
      ) : (
        <FormField label="Docker config" hint="~/.docker/config.json, as docker login writes it." className="mt-4">
          <Textarea
            value={form.config}
            onChange={(e) => form.setConfig(e.target.value)}
            spellCheck={false}
            rows={5}
            placeholder={'{"auths": {"registry.example.com": {"auth": "…"}}}'}
            className="text-[12px]"
          />
        </FormField>
      )}
    </>
  );
}
