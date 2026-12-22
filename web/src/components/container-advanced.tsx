// A new container's process, as a Compose service writes it: its
// entrypoint and command, its restart policy, its environment and the
// secrets it reads as files. Folded on the create page; every field may
// stay as it is, the image's own defaults then counting. Ports are not
// here yet: a port that is not public opens nothing, which a form would
// have to say plainly first.
//
// An env var takes a value or a key of one of the project's opaque
// Secrets, and a secret is a file or a directory under /run/secrets
// (docs/decisions/workload-secrets.md). Both name a Secret and never hold
// its value: the form lists the Secrets as useSecrets answers them,
// values dropped, and shows only their names and keys. Naming one needs
// secrets.secrets.use, so without it neither control is drawn.
//
// Compose's words, not the API's: Compose's entrypoint is the API's
// spec.command and Compose's command its spec.args, as Kubernetes names
// them. Each field says which it is, since the manifest beside the form
// shows the API's.

import { create } from "@bufbuild/protobuf";
import {
  ContainerSecretSchema,
  EnvVarSchema,
  RestartPolicy,
  type ContainerSecret,
  type EnvVar,
} from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import { SecretType, type Secret } from "@hangar/api/hangar/secrets/v1alpha1/secret_pb";
import { ArrowUpRight, Check, ChevronDown, ChevronRight, FileKey, Info, KeyRound, Plus, Trash2, X } from "lucide-react";
import { Input, Select } from "@/components/form";
import { ErrorNotice, Skeleton } from "@/components/states";
import { Button } from "@/components/ui";
import { cn } from "@/lib/cn";
import { useSecrets } from "@/lib/credentials";
import { splitWords } from "@/lib/shell-words";
import { useState } from "react";
import { Link } from "@tanstack/react-router";

export type Restart = "always" | "on-failure" | "no";
/** An env var: a value, or with `from` a key of a Secret, `value` then unused. */
export type EnvRow = { id: number; name: string; value: string; from?: { secret: string; key: string } };
/** A secret under /run/secrets; `mode` as typed in octal, empty the default 0400, and uid and gid kept as read. */
export type SecretRow = { id: number; source: string; key: string; target: string; mode: string; uid: number; gid: number };
export type Advanced = { entrypoint: string; command: string; restart: Restart; env: EnvRow[]; secrets: SecretRow[] };

export const noAdvanced: Advanced = { entrypoint: "", command: "", restart: "always", env: [], secrets: [] };

/** The most secrets a container names. */
const maxSecrets = 16;

// A Secret's key and a secret's target are file names (docs/decisions/workload-secrets.md).
const fileName = /^[-._a-zA-Z0-9]+$/;
const isFileName = (s: string) => fileName.test(s) && s !== "." && !s.startsWith("..") && s.length <= 253;

const restarts: { id: Restart; label: string; detail: string }[] = [
  { id: "always", label: "always", detail: "Boot again whenever the process ends. The default." },
  { id: "on-failure", label: "on-failure", detail: "Boot again only when it exits non-zero." },
  { id: "no", label: "no", detail: "Leave it off once the process ends." },
];

const envName = /^[A-Za-z_][A-Za-z0-9_]*$/;

/** What the fields amount to in a ContainerSpec, and what keeps them from being sent. */
export function advancedSpec(a: Advanced): {
  command: string[];
  args: string[];
  restartPolicy: RestartPolicy;
  env: EnvVar[];
  secrets: ContainerSecret[];
  problems: string[];
} {
  const problems: string[] = [];
  const entry = splitWords(a.entrypoint);
  const cmd = splitWords(a.command);
  if (entry.error) problems.push(`Entrypoint: ${entry.error}`);
  if (cmd.error) problems.push(`Command: ${cmd.error}`);
  const env = a.env.filter((e) => e.name !== "" || e.value !== "" || e.from);
  const envNames = new Set<string>();
  for (const e of env) {
    if (!envName.test(e.name)) problems.push(`The variable name "${e.name}" is not a name: letters, digits and _, not starting with a digit.`);
    else if (envNames.has(e.name)) problems.push(`The variable ${e.name} is set twice.`);
    envNames.add(e.name);
    if (e.from && (!e.from.secret || !e.from.key)) problems.push(`The variable ${e.name || "without a name"} has no secret and key chosen.`);
  }
  const targets = new Set<string>();
  a.secrets.forEach((s, i) => {
    const which = `Secret ${i + 1}`;
    const target = s.target || s.source;
    if (!s.source) problems.push(`${which} has no source.`);
    else if (!isFileName(target)) problems.push(`${which}'s target is not a file name: letters, digits, - . and _, not starting with ..`);
    else if (targets.has(target)) problems.push(`Two secrets are at /run/secrets/${target}.`);
    targets.add(target);
    if (s.mode && !/^0?[0-7]{1,3}$/.test(s.mode)) problems.push(`${which}'s mode is not an octal mode up to 0777.`);
  });
  if (a.secrets.length > maxSecrets) problems.push(`A container names at most ${maxSecrets} secrets.`);
  return {
    command: entry.words ?? [],
    args: cmd.words ?? [],
    // Always is the default, so it is left out of the manifest.
    restartPolicy: a.restart === "on-failure" ? RestartPolicy.ON_FAILURE : a.restart === "no" ? RestartPolicy.NEVER : RestartPolicy.UNSPECIFIED,
    env: env.map((e) =>
      e.from
        ? create(EnvVarSchema, { name: e.name, valueFrom: { secretKeyRef: { name: e.from.secret, key: e.from.key } } })
        : create(EnvVarSchema, { name: e.name, value: e.value }),
    ),
    secrets: a.secrets.map((s) =>
      create(ContainerSecretSchema, { source: s.source, target: s.target, key: s.key, uid: s.uid, gid: s.gid, mode: s.mode ? parseInt(s.mode, 8) : 0 }),
    ),
    problems,
  };
}

/** A mode as the field shows it: four octal digits, empty for the default. */
export const modeText = (mode: number) => (mode ? `0${mode.toString(8).padStart(3, "0")}` : "");

/** Whether a Secret is one a container may read: only an opaque one reaches a workload. */
export const isOpaque = (s: Secret) => s.spec?.type === SecretType.OPAQUE;

/** The folded section's one line: what differs from the image's defaults. */
function summary(a: Advanced): string[] {
  const out: string[] = [];
  if (a.entrypoint.trim()) out.push("entrypoint");
  if (a.command.trim()) out.push("command");
  out.push(`restart: ${a.restart}`);
  const env = a.env.filter((e) => e.name !== "").length;
  if (env) out.push(`${env} env`);
  if (a.secrets.length) out.push(`${a.secrets.length} ${a.secrets.length === 1 ? "secret" : "secrets"}`);
  return out;
}

let nextId = 1;

export function ContainerAdvanced({
  value: a,
  onChange,
  open,
  onToggle,
  project,
  maySecrets,
  mayCreateSecrets = false,
}: {
  value: Advanced;
  onChange: (a: Advanced) => void;
  open: boolean;
  onToggle: () => void;
  project: string;
  /** Whether the caller holds secrets.secrets.use: without it no control names a Secret. */
  maySecrets: boolean;
  /** Whether the caller may create a secret, for the empty list's link to New secret. */
  mayCreateSecrets?: boolean;
}) {
  const set = (patch: Partial<Advanced>) => onChange({ ...a, ...patch });
  const [sourceOpen, setSourceOpen] = useState<number | null>(null);
  return (
    <div className="rounded-lg border bg-surface">
      <button
        type="button"
        aria-expanded={open}
        onClick={onToggle}
        className="flex w-full items-center gap-3 px-4 py-3 text-left hover:bg-surface-2/60"
      >
        {open ? <ChevronDown className="size-4 shrink-0 text-muted" /> : <ChevronRight className="size-4 shrink-0 text-muted" />}
        <span className="text-[13px] font-medium">Entrypoint, command, restart, environment{maySecrets || a.secrets.length ? ", secrets" : ""}</span>
        <span className="ml-auto flex min-w-0 flex-wrap justify-end gap-1.5">
          {summary(a).map((s) => (
            <span key={s} className="rounded border bg-background px-1.5 py-0.5 font-mono text-[11px] text-muted">
              {s}
            </span>
          ))}
        </span>
      </button>
      {open && (
        <div className="divide-y border-t">
          <div className="space-y-4 px-4 py-4">
            <WordsField
              label="Entrypoint"
              api="spec.command"
              replaces="ENTRYPOINT"
              value={a.entrypoint}
              onChange={(entrypoint) => set({ entrypoint })}
              placeholder="the image's ENTRYPOINT"
            />
            <WordsField
              label="Command"
              api="spec.args"
              replaces="CMD"
              value={a.command}
              onChange={(command) => set({ command })}
              placeholder="the image's CMD"
            />
          </div>

          <div className="px-4 py-4">
            <div className="flex items-baseline gap-2">
              <span className="text-[12.5px] font-medium">Restart</span>
              <span className="font-mono text-[11px] text-subtle">spec.restartPolicy</span>
            </div>
            <div role="radiogroup" aria-label="Restart" className="mt-2 grid grid-cols-1 gap-2 sm:grid-cols-3">
              {restarts.map((r) => (
                <button
                  key={r.id}
                  type="button"
                  role="radio"
                  aria-checked={a.restart === r.id}
                  onClick={() => set({ restart: r.id })}
                  className={cn(
                    "flex flex-col items-start justify-start rounded-md border px-3 py-2 text-left transition-colors",
                    a.restart === r.id ? "border-accent bg-accent-soft ring-1 ring-accent" : "hover:border-border-strong",
                  )}
                >
                  <div className="font-mono text-[12.5px] font-medium">{r.label}</div>
                  <div className="mt-0.5 text-[11.5px] text-muted">{r.detail}</div>
                </button>
              ))}
            </div>
            {a.restart === "always" && !a.entrypoint.trim() && !a.command.trim() && (
              <p className="mt-2 flex items-start gap-1.5 text-[11.5px] text-muted">
                <Info className="mt-0.5 size-3.5 shrink-0" strokeWidth={1.75} />
                <span>
                  An image whose own command ends at once, as a shell such as ubuntu's bash does with no terminal, boots again
                  and again under always; a command that keeps running, such as{" "}
                  <code className="whitespace-nowrap font-mono text-foreground">sleep infinity</code>, stays up.
                </span>
              </p>
            )}
          </div>

          <div className="px-4 py-4">
            <div className="flex items-baseline gap-2">
              <span className="text-[12.5px] font-medium">Environment</span>
              <span className="font-mono text-[11px] text-subtle">spec.env</span>
            </div>
            {a.env.length > 0 && (
              <div className="mt-2 space-y-2">
                {a.env.map((e, i) => (
                  <EnvField
                    key={e.id}
                    row={e}
                    i={i}
                    project={project}
                    maySecrets={maySecrets}
                    mayCreateSecrets={mayCreateSecrets}
                    onChange={(r) => set({ env: a.env.map((x, j) => (j === i ? r : x)) })}
                    onRemove={() => set({ env: a.env.filter((_, j) => j !== i) })}
                  />
                ))}
              </div>
            )}
            <AddButton onClick={() => set({ env: [...a.env, { id: nextId++, name: "", value: "" }] })}>Add variable</AddButton>
            <p className="mt-1.5 text-[11.5px] text-subtle">
              A value is kept in the spec as written: anyone who can read the container reads it.
              {maySecrets && " A secret's value is not; as a file under Secrets it also takes new data without a restart, which env does not."}
            </p>
          </div>

          {(maySecrets || a.secrets.length > 0) && (
            <div className="px-4 py-4">
              <div className="flex items-baseline gap-2">
                <span className="text-[12.5px] font-medium">Secrets</span>
                <span className="font-mono text-[11px] text-subtle">spec.secrets</span>
              </div>
              <SecretFiles
                rows={a.secrets}
                onChange={(secrets) => set({ secrets })}
                project={project}
                editable={maySecrets}
                mayCreateSecrets={mayCreateSecrets}
                open={sourceOpen}
                onOpen={setSourceOpen}
              />
            </div>
          )}
        </div>
      )}
    </div>
  );
}

/** The project's opaque Secrets, listed only for a caller who may name one. */
export function useOpaqueSecrets(project: string, enabled: boolean) {
  const all = useSecrets(project, { enabled });
  return { ...all, items: all.items.filter(isOpaque), others: all.items.filter((s) => !isOpaque(s)) };
}

export const secretName = (s: Secret) => s.metadata?.name ?? "";

/** New secret on an opaque secret, in a tab of its own: leaving this form would drop what it holds. */
export function NewOpaqueLink({ project }: { project: string }) {
  return (
    <>
      {" "}
      <Link
        to="/projects/$project/new/secret"
        params={{ project }}
        search={{ type: "opaque" }}
        target="_blank"
        className="inline-flex items-center gap-0.5 font-medium text-accent hover:underline"
      >
        New opaque secret
        <ArrowUpRight className="size-3" />
      </Link>
    </>
  );
}

/** One env var: its name, and a value or a Secret's key, chosen by a two-way switch. */
function EnvField({
  row: e,
  i,
  project,
  maySecrets,
  mayCreateSecrets,
  onChange,
  onRemove,
}: {
  row: EnvRow;
  i: number;
  project: string;
  maySecrets: boolean;
  mayCreateSecrets: boolean;
  onChange: (r: EnvRow) => void;
  onRemove: () => void;
}) {
  const secrets = useOpaqueSecrets(project, maySecrets && !!e.from);
  const chosen = e.from ? secrets.items.find((s) => secretName(s) === e.from?.secret) : undefined;
  const keys = chosen?.status?.keys ?? [];
  const listing = maySecrets && !!e.from;
  const none = listing && secrets.loaded && secrets.items.length === 0 && !e.from?.secret;
  const loading = listing && secrets.loading;
  // A Secret named that the project lacks is admitted; the container waits for it at boot.
  const missing = listing && secrets.loaded && !!e.from?.secret && !chosen;
  // On a phone the name and the remove button share a line, the switch and a
  // value the next, and a Secret's two pickers a line of their own.
  return (
    <div>
      <div className="flex flex-wrap items-center gap-2 sm:flex-nowrap">
        <Input
          value={e.name}
          onChange={(ev) => onChange({ ...e, name: ev.target.value })}
          placeholder="NAME"
          aria-label={`Variable ${i + 1} name`}
          spellCheck={false}
          className="order-1 min-w-0 flex-1 sm:order-none sm:w-56 sm:flex-none sm:shrink-0"
        />
        <span className="hidden font-mono text-[13px] text-subtle sm:inline">=</span>
        {maySecrets && (
          <div
            role="radiogroup"
            aria-label={`Variable ${i + 1} takes`}
            className="order-3 flex h-9 shrink-0 rounded-md border border-border-strong p-0.5 text-[12px] sm:order-none"
          >
            {([
              ["value", false],
              ["secret", true],
            ] as const).map(([label, from]) => (
              <button
                key={label}
                type="button"
                role="radio"
                aria-checked={!!e.from === from}
                onClick={() => onChange(from ? { ...e, from: e.from ?? { secret: "", key: "" } } : { ...e, from: undefined })}
                className={cn("rounded px-2", !!e.from === from ? "bg-surface-2 font-medium text-foreground" : "text-muted hover:text-foreground")}
              >
                {label}
              </button>
            ))}
          </div>
        )}
        {none ? (
          <div className="order-4 flex h-9 min-w-0 flex-1 basis-40 items-center rounded-md border border-dashed px-2.5 text-[12.5px] text-subtle sm:order-none">
            No opaque secret
          </div>
        ) : e.from ? (
          <div className="order-5 flex w-full min-w-0 items-center gap-2 sm:order-none sm:w-auto sm:flex-1">
            <KeyRound className="hidden size-3.5 shrink-0 text-subtle sm:block" strokeWidth={1.75} />
            <Select
              value={e.from.secret}
              onChange={(ev) => onChange({ ...e, from: { secret: ev.target.value, key: "" } })}
              aria-label={`Variable ${i + 1} secret`}
              disabled={!maySecrets || loading}
              className="min-w-0 flex-1"
            >
              <option value="" disabled>
                {loading ? "loading…" : "secret"}
              </option>
              {/* One named that is not in the list (yet) stays shown as it is named. */}
              {e.from.secret && !chosen && <option value={e.from.secret}>{e.from.secret}</option>}
              {secrets.items.map((s) => (
                <option key={secretName(s)} value={secretName(s)}>
                  {secretName(s)}
                </option>
              ))}
            </Select>
            <span className="font-mono text-[13px] text-subtle">/</span>
            <Select
              value={e.from.key}
              onChange={(ev) => onChange({ ...e, from: { secret: e.from?.secret ?? "", key: ev.target.value } })}
              aria-label={`Variable ${i + 1} key`}
              disabled={!maySecrets || !e.from.secret}
              className="min-w-0 flex-1"
            >
              <option value="" disabled>
                key
              </option>
              {e.from.key && !keys.includes(e.from.key) && <option value={e.from.key}>{e.from.key}</option>}
              {keys.map((k) => (
                <option key={k} value={k}>
                  {k}
                </option>
              ))}
            </Select>
          </div>
        ) : (
          <Input
            value={e.value}
            onChange={(ev) => onChange({ ...e, value: ev.target.value })}
            placeholder="value"
            aria-label={`Variable ${i + 1} value`}
            spellCheck={false}
            className="order-4 min-w-0 flex-1 basis-40 sm:order-none"
          />
        )}
        <div className="order-2 sm:order-none">
          <RemoveButton label={`Remove variable ${e.name || i + 1}`} onClick={onRemove} />
        </div>
      </div>
      {none && (
        <p className="mt-1.5 text-[11.5px] text-subtle sm:pl-[15.25rem]">
          This project has no opaque secret.{secrets.others.length > 0 && " Its registry logins and Tailscale keys are not read by containers."}
          {mayCreateSecrets && <NewOpaqueLink project={project} />}
        </p>
      )}
      {missing && !none && (
        <p className="mt-1.5 text-[11.5px] text-pending sm:pl-[15.25rem]">
          This project has no opaque secret named <span className="font-mono">{e.from?.secret}</span>: the container waits for it at boot.
        </p>
      )}
      {listing && secrets.error != null && (
        <ErrorNotice error={secrets.error} title="The secrets did not load" onRetry={secrets.refetch} className="mt-1.5 sm:ml-[15.25rem]" />
      )}
    </div>
  );
}

/**
 * The secrets a container reads as files, laid out as its volumes are: a
 * row each, its source picked from a list of the project's opaque Secrets
 * with their keys, then the key, the target and the mode, and under it
 * where it is.
 */
function SecretFiles({
  rows,
  onChange,
  project,
  editable,
  mayCreateSecrets,
  open,
  onOpen,
}: {
  rows: SecretRow[];
  onChange: (rows: SecretRow[]) => void;
  project: string;
  editable: boolean;
  mayCreateSecrets: boolean;
  open: number | null;
  onOpen: (i: number | null) => void;
}) {
  const secrets = useOpaqueSecrets(project, editable);
  const set = (i: number, r: Partial<SecretRow>) => onChange(rows.map((x, j) => (j === i ? { ...x, ...r } : x)));
  return (
    <div className="mt-2 max-w-2xl space-y-3">
      {rows.map((r, i) => {
        const chosen = secrets.items.find((s) => secretName(s) === r.source);
        const keys = chosen?.status?.keys ?? [];
        const target = r.target || r.source;
        return (
          <div key={r.id} className="rounded-lg border bg-background">
            <div className="flex flex-wrap items-end gap-3 px-3 py-3">
              <div className="block min-w-0 flex-1 basis-48">
                <span className="text-[12px] text-muted">Source</span>
                <button
                  type="button"
                  aria-expanded={open === i}
                  aria-label={`Source of secret ${i + 1}`}
                  disabled={!editable}
                  onClick={() => onOpen(open === i ? null : i)}
                  className={cn(
                    "mt-1 flex h-8 w-full items-center gap-2 rounded-md border bg-surface px-2.5 text-left text-[13px]",
                    open === i ? "border-accent ring-1 ring-accent" : "hover:border-border-strong",
                  )}
                >
                  {r.source ? (
                    <>
                      <KeyRound className="size-3.5 text-muted" strokeWidth={1.75} />
                      <span className="font-mono text-[12.5px]">{r.source}</span>
                      {chosen && <span className="text-[12px] text-subtle">{keys.length === 1 ? "1 key" : `${keys.length} keys`}</span>}
                    </>
                  ) : (
                    <span className="text-subtle">An opaque secret</span>
                  )}
                  <ChevronDown className="ml-auto size-3.5 text-subtle" />
                </button>
              </div>
              <label className="block w-36">
                <span className="text-[12px] text-muted">Key</span>
                <Select
                  value={r.key}
                  onChange={(e) => set(i, { key: e.target.value })}
                  aria-label="Key"
                  disabled={!editable || !r.source}
                  className="mt-1 h-8 text-[12.5px]"
                >
                  <option value="">every key</option>
                  {r.key && !keys.includes(r.key) && <option value={r.key}>{r.key}</option>}
                  {keys.map((k) => (
                    <option key={k} value={k}>
                      {k}
                    </option>
                  ))}
                </Select>
              </label>
              <label className="block w-36">
                <span className="text-[12px] text-muted">Target</span>
                <Input
                  value={r.target}
                  onChange={(e) => set(i, { target: e.target.value })}
                  aria-label="Target"
                  placeholder={r.source || "source"}
                  disabled={!editable}
                  className="mt-1 h-8 text-[12.5px]"
                  spellCheck={false}
                />
              </label>
              <label className="block w-20">
                <span className="text-[12px] text-muted">Mode</span>
                <Input
                  value={r.mode}
                  onChange={(e) => set(i, { mode: e.target.value })}
                  aria-label="Mode"
                  placeholder="0400"
                  disabled={!editable}
                  className="mt-1 h-8 text-[12.5px]"
                  spellCheck={false}
                />
              </label>
              {editable && (
                <Button type="button" variant="ghost" size="icon" aria-label="Remove secret" onClick={() => onChange(rows.filter((_, j) => j !== i))}>
                  <X />
                </Button>
              )}
            </div>
            {open === i && (
              <div role="listbox" aria-label="Source" className="mx-3 mb-3 rounded-md border">
                {secrets.loading ? (
                  <div className="px-3 py-2.5">
                    <Skeleton className="h-3 w-40" />
                  </div>
                ) : secrets.error ? (
                  <ErrorNotice error={secrets.error} title="The secrets did not load" onRetry={secrets.refetch} className="px-3 py-2" />
                ) : secrets.items.length === 0 ? (
                  <div className="px-3 py-2 text-[12px] text-subtle">
                    This project has no opaque secret.
                    {secrets.others.length > 0 && " Its registry logins and Tailscale keys are not read by containers."}
                    {mayCreateSecrets && <NewOpaqueLink project={project} />}
                  </div>
                ) : (
                  secrets.items.map((s) => {
                    const n = secretName(s);
                    return (
                      <button
                        key={n}
                        type="button"
                        role="option"
                        aria-selected={r.source === n}
                        onClick={() => {
                          set(i, { source: n, key: r.source === n ? r.key : "" });
                          onOpen(null);
                        }}
                        className={cn("flex w-full items-center gap-3 border-b px-3 py-2 text-left text-[13px] last:border-0 hover:bg-surface-2/60", r.source === n && "bg-accent-soft")}
                      >
                        <span className="w-28 shrink-0 truncate font-mono text-[12.5px] font-medium">{n}</span>
                        <span className="min-w-0 flex-1 truncate font-mono text-[12px] text-muted">{(s.status?.keys ?? []).join(", ")}</span>
                        {r.source === n && <Check className="size-3.5 shrink-0 text-accent" strokeWidth={2.5} />}
                      </button>
                    );
                  })
                )}
              </div>
            )}
            {r.source && open !== i && (
              <div className="flex items-center gap-1.5 border-t px-3 py-2 text-[12px] text-subtle">
                <FileKey className="size-3.5 shrink-0" strokeWidth={1.75} />
                <span>
                  {r.key ? (
                    <>
                      <span className="font-mono text-foreground">/run/secrets/{target}</span>, a file holding <span className="font-mono">{r.key}</span>
                    </>
                  ) : (
                    <>
                      <span className="font-mono text-foreground">/run/secrets/{target}/</span>, a file per key
                    </>
                  )}
                  , mode <span className="font-mono">{r.mode || "0400"}</span>
                  {r.uid || r.gid ? (
                    <>
                      , owned by <span className="font-mono">{r.uid}:{r.gid}</span>
                    </>
                  ) : null}
                  . New data reaches it without a restart.
                  {editable && secrets.loaded && !chosen && (
                    <span className="text-pending">
                      {" "}
                      This project has no opaque secret named <span className="font-mono">{r.source}</span>: the container waits for it at boot.
                    </span>
                  )}
                </span>
              </div>
            )}
          </div>
        );
      })}
      {editable && rows.length < maxSecrets && (
        <Button
          type="button"
          size="sm"
          onClick={() => {
            onChange([...rows, { id: nextId++, source: "", key: "", target: "", mode: "", uid: 0, gid: 0 }]);
            onOpen(rows.length);
          }}
        >
          <Plus /> Add secret
        </Button>
      )}
    </div>
  );
}

/** A command line as one line, and the words it splits into under it. */
function WordsField({
  label,
  api,
  replaces,
  value,
  onChange,
  placeholder,
}: {
  label: string;
  api: string;
  replaces: string;
  value: string;
  onChange: (v: string) => void;
  placeholder: string;
}) {
  const split = splitWords(value);
  const words = split.words ?? [];
  return (
    <div>
      <label className="block">
        <span className="flex items-baseline gap-2">
          <span className="text-[12.5px] font-medium">{label}</span>
          <span className="font-mono text-[11px] text-subtle">{api}</span>
        </span>
        <Input
          value={value}
          onChange={(e) => onChange(e.target.value)}
          placeholder={placeholder}
          spellCheck={false}
          aria-invalid={!!split.error}
          className={cn("mt-1.5", split.error && "border-fail focus:border-fail")}
        />
      </label>
      <div className="mt-1.5 flex min-h-5 flex-wrap items-center gap-1 text-[11.5px]">
        {split.error ? (
          <span className="text-fail">{split.error}</span>
        ) : words.length === 0 ? (
          <span className="text-subtle">Empty keeps the image's {replaces}. Split as a shell splits it; quote a word with spaces.</span>
        ) : (
          <>
            <span className="mr-0.5 text-subtle">Replaces the image's {replaces} with</span>
            {words.map((w, i) => (
              <span key={i} className="rounded border bg-surface-2 px-1.5 font-mono text-[11px] text-foreground">
                {w === "" ? <span className="text-subtle">""</span> : w}
              </span>
            ))}
          </>
        )}
      </div>
    </div>
  );
}

function AddButton({ onClick, children }: { onClick: () => void; children: string }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="mt-2 flex h-7 items-center gap-1.5 rounded-md px-2 text-[12px] text-muted hover:bg-surface-2 hover:text-foreground"
    >
      <Plus className="size-3.5" />
      {children}
    </button>
  );
}

function RemoveButton({ label, onClick }: { label: string; onClick: () => void }) {
  return (
    <button
      type="button"
      onClick={onClick}
      aria-label={label}
      className="flex size-8 shrink-0 items-center justify-center rounded-md text-subtle hover:bg-surface-2 hover:text-fail"
    >
      <Trash2 className="size-3.5" />
    </button>
  );
}
