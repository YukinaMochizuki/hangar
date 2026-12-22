// A VM's Secrets: the opaque Secrets of its project its guest may read
// from the metadata service, at
// http://169.254.169.254/hangar/v1/secrets/<name>/<key> with the header
// Metadata-Flavor: Hangar (docs/decisions/workload-secrets.md). The VM
// names them and nothing else: no key, no file, no mode. Each read asks
// the apiserver, so new data and a delete count at once, and changing the
// names restarts nothing.
//
// The form lists the Secrets as useSecrets answers them, values dropped,
// and shows only their names and keys; the page shows each by reference
// with a curl line per key. Neither ever holds a value.

import { Link } from "@tanstack/react-router";
import { Check, ChevronDown, KeyRound, Plus, X } from "lucide-react";
import { NewOpaqueLink, secretName, useOpaqueSecrets } from "@/components/container-advanced";
import { ErrorNotice, Skeleton } from "@/components/states";
import { Button, Card, CardEmpty, CardHeader, CopyButton } from "@/components/ui";
import { cn } from "@/lib/cn";
import { useSecrets } from "@/lib/credentials";

/** The most Secrets a VM names (internal/apiserver). */
export const maxVmSecrets = 16;

/** Where the guest reads a Secret's key, or with no key the list of its keys. */
export const metadataSecretURL = (name: string, key = "") => `http://169.254.169.254/hangar/v1/secrets/${name}/${key}`;

/** The command a guest reads a URL of the metadata service with, without the URL. */
const curlWithHeader = "curl -H 'Metadata-Flavor: Hangar'";

/** The command a guest reads a Secret's key with. */
export const metadataSecretCurl = (name: string, key = "") => `${curlWithHeader} ${metadataSecretURL(name, key)}`;

/** What keeps the names from being sent. */
export function vmSecretsProblems(names: string[]): string[] {
  const problems: string[] = [];
  if (names.some((n) => !n)) problems.push("A secret row has no secret.");
  const named = names.filter(Boolean);
  if (new Set(named).size < named.length) problems.push("A secret is named twice.");
  if (names.length > maxVmSecrets) problems.push(`A VM names at most ${maxVmSecrets} secrets.`);
  return problems;
}

/**
 * The Secrets a VM names, a row each, its Secret picked from a list of the
 * project's opaque Secrets with their keys, and under it where the guest
 * reads it. Without `editable` (no secrets.secrets.use) the names are shown
 * and kept as they are.
 */
export function VmSecretsField({
  names,
  onChange,
  project,
  editable,
  mayCreateSecrets,
  open,
  onOpen,
}: {
  names: string[];
  onChange: (names: string[]) => void;
  project: string;
  editable: boolean;
  mayCreateSecrets: boolean;
  open: number | null;
  onOpen: (i: number | null) => void;
}) {
  const secrets = useOpaqueSecrets(project, editable);
  const set = (i: number, n: string) => onChange(names.map((x, j) => (j === i ? n : x)));
  return (
    <div className="space-y-3">
      {names.map((name, i) => {
        const chosen = secrets.items.find((s) => secretName(s) === name);
        const keys = chosen?.status?.keys ?? [];
        // A Secret another row names is not offered again: a VM names each once.
        const offered = secrets.items.filter((s) => secretName(s) === name || !names.includes(secretName(s)));
        return (
          <div key={i} className="rounded-lg border bg-background">
            <div className="flex items-center gap-2 px-3 py-3">
              <button
                type="button"
                aria-expanded={open === i}
                aria-label={`Secret ${i + 1}`}
                disabled={!editable}
                onClick={() => onOpen(open === i ? null : i)}
                className={cn(
                  "flex h-8 min-w-0 flex-1 items-center gap-2 rounded-md border bg-surface px-2.5 text-left text-[13px] disabled:text-muted",
                  open === i ? "border-accent ring-1 ring-accent" : "hover:border-border-strong",
                )}
              >
                {name ? (
                  <>
                    <KeyRound className="size-3.5 shrink-0 text-muted" strokeWidth={1.75} />
                    <span className="truncate font-mono text-[12.5px]">{name}</span>
                    {chosen && <span className="shrink-0 text-[12px] text-subtle">{keys.length === 1 ? "1 key" : `${keys.length} keys`}</span>}
                  </>
                ) : (
                  <span className="text-subtle">An opaque secret</span>
                )}
                {editable && <ChevronDown className="ml-auto size-3.5 shrink-0 text-subtle" />}
              </button>
              {editable && (
                <Button type="button" variant="ghost" size="icon" aria-label="Remove secret" onClick={() => onChange(names.filter((_, j) => j !== i))}>
                  <X />
                </Button>
              )}
            </div>
            {open === i && (
              <div role="listbox" aria-label="Secret" className="mx-3 mb-3 rounded-md border">
                {secrets.loading ? (
                  <div className="px-3 py-2.5">
                    <Skeleton className="h-3 w-40" />
                  </div>
                ) : secrets.error ? (
                  <ErrorNotice error={secrets.error} title="The secrets did not load" onRetry={secrets.refetch} className="px-3 py-2" />
                ) : offered.length === 0 ? (
                  <div className="px-3 py-2 text-[12px] text-subtle">
                    {secrets.items.length === 0 ? "This project has no opaque secret." : "This VM names every opaque secret of the project."}
                    {secrets.items.length === 0 && secrets.others.length > 0 && " Its registry logins and Tailscale keys are not read by VMs."}
                    {mayCreateSecrets && <NewOpaqueLink project={project} />}
                  </div>
                ) : (
                  offered.map((s) => {
                    const n = secretName(s);
                    return (
                      <button
                        key={n}
                        type="button"
                        role="option"
                        aria-selected={name === n}
                        onClick={() => {
                          set(i, n);
                          onOpen(null);
                        }}
                        className={cn("flex w-full items-center gap-3 border-b px-3 py-2 text-left text-[13px] last:border-0 hover:bg-surface-2/60", name === n && "bg-accent-soft")}
                      >
                        <span className="w-28 shrink-0 truncate font-mono text-[12.5px] font-medium">{n}</span>
                        <span className="min-w-0 flex-1 truncate font-mono text-[12px] text-muted">{(s.status?.keys ?? []).join(", ")}</span>
                        {name === n && <Check className="size-3.5 shrink-0 text-accent" strokeWidth={2.5} />}
                      </button>
                    );
                  })
                )}
              </div>
            )}
            {name && open !== i && (
              <div className="border-t px-3 py-2 text-[12px] text-subtle">
                <span className="break-all font-mono text-foreground">{metadataSecretURL(name, keys.length === 1 ? keys[0] : "<key>")}</span>
                {keys.length > 1 && (
                  <>
                    , <span className="font-mono">&lt;key&gt;</span> one of <span className="font-mono">{keys.join(", ")}</span>
                  </>
                )}
                . New data is read at once.
                {editable && secrets.loaded && !chosen && (
                  <span className="text-pending">
                    {" "}
                    This project has no opaque secret named <span className="font-mono">{name}</span>: the VM reads not found until it does.
                  </span>
                )}
              </div>
            )}
          </div>
        );
      })}
      {editable && names.length < maxVmSecrets && (
        <Button
          type="button"
          size="sm"
          onClick={() => {
            onChange([...names, ""]);
            onOpen(names.length);
          }}
        >
          <Plus /> Add secret
        </Button>
      )}
    </div>
  );
}

function SecretLink({ project, name }: { project: string; name: string }) {
  return (
    <Link to="/projects/$project/secrets/$name" params={{ project, name }} className="font-mono font-medium text-accent hover:underline">
      {name}
    </Link>
  );
}

/** A VM's Secrets on its page: each by reference, with its keys and how the guest reads each. */
export function VmSecretsCard({ names, project }: { names: string[]; project: string }) {
  const secrets = useSecrets(project, { enabled: names.length > 0 });
  if (names.length === 0) {
    return (
      <Card>
        <CardHeader title="Secrets" />
        <CardEmpty>No secrets.</CardEmpty>
      </Card>
    );
  }
  return (
    <Card>
      <CardHeader
        title={
          <>
            Secrets <span className="ml-1 font-mono text-[11.5px] font-normal text-subtle">{names.length}</span>
          </>
        }
      />
      <p className="border-b px-4 py-2.5 text-[12.5px] text-muted">
        Read from inside the VM, from the metadata service, with the header <span className="font-mono text-foreground">Metadata-Flavor: Hangar</span>. Each read
        asks the apiserver, so new values and a deleted Secret take effect at once.
      </p>
      {secrets.error != null && !secrets.loaded && <ErrorNotice error={secrets.error} title="The secrets did not load" onRetry={secrets.refetch} />}
      <ul className="divide-y">
        {names.map((name) => {
          const s = secrets.items.find((x) => secretName(x) === name);
          const keys = s?.status?.keys ?? [];
          return (
            <li key={name} className="px-4 py-3 text-[13px]">
              <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                <KeyRound className="size-3.5 shrink-0 text-subtle" strokeWidth={1.75} />
                <SecretLink project={project} name={name} />
                {secrets.loading ? (
                  <Skeleton className="h-3 w-24" />
                ) : s ? (
                  <span className="font-mono text-[12px] text-muted">{keys.join(", ")}</span>
                ) : secrets.loaded ? (
                  <span className="text-[12px] text-pending">No opaque secret of this name exists in the project: the VM reads not found until it does.</span>
                ) : null}
              </div>
              {s && keys.length > 0 && (
                <ul className="mt-2 divide-y rounded-md border bg-surface-2/60">
                  {keys.map((k) => (
                    <li key={k} className="flex items-start justify-between gap-2">
                      {/* Wrapped rather than scrolled, the URL whole on a line where it fits: the key the line reads is at its end. */}
                      <pre className="min-w-0 flex-1 whitespace-pre-wrap px-3 py-2 font-mono text-[12px] leading-5">
                        <span className="select-none text-accent">$ </span>
                        {curlWithHeader}{" "}
                        <span className="inline-block max-w-full break-all">{metadataSecretURL(name, k)}</span>
                      </pre>
                      <CopyButton text={metadataSecretCurl(name, k)} className="mr-1.5 mt-1.5 shrink-0" />
                    </li>
                  ))}
                </ul>
              )}
            </li>
          );
        })}
      </ul>
    </Card>
  );
}
