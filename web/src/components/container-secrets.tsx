// A container's secrets on its page: the files under /run/secrets and the
// env vars that take a value from a Secret, each by reference, never by
// value (docs/decisions/workload-secrets.md). New data in a Secret reaches
// the files of a running container but not its env, so an env var whose
// Secret changed after the container booted holds the older value until it
// restarts: the status says so, as an env HMAC other than the one its files
// hold, and the card states it.

import { Link } from "@tanstack/react-router";
import type { Container, ContainerSecretStatus } from "@hangar/api/hangar/compute/v1alpha1/container_pb";
import { FileKey, KeyRound, RotateCcw } from "lucide-react";
import { Card, CardEmpty, CardHeader } from "@/components/ui";
import { modeText } from "@/components/container-advanced";
import { cn } from "@/lib/cn";

/**
 * The Secrets whose env value is older than the data the container's files
 * hold: the node handed it new data since it booted, which env does not take.
 */
export function staleEnvSecrets(c: Container): string[] {
  const held = c.status?.secrets ?? [];
  return held.filter((s: ContainerSecretStatus) => s.envHmac && s.deliveredHmac && s.envHmac !== s.deliveredHmac).map((s) => s.name);
}

/** A group's head; `below` one that follows a list, which ends without a border. */
function Group({ label, below }: { label: string; below?: boolean }) {
  return (
    <div className={cn("border-b bg-surface-2/60 px-4 py-1.5 text-[11px] font-medium uppercase tracking-wide text-subtle", below && "border-t")}>{label}</div>
  );
}

function SecretLink({ project, name }: { project: string; name: string }) {
  return (
    <Link to="/projects/$project/secrets/$name" params={{ project, name }} className="font-mono text-accent hover:underline">
      {name}
    </Link>
  );
}

export function ContainerSecretsCard({ c, project }: { c: Container; project: string }) {
  const files = c.spec?.secrets ?? [];
  const env = (c.spec?.env ?? []).filter((e) => e.valueFrom?.secretKeyRef);
  const stale = new Set(staleEnvSecrets(c));
  const name = c.metadata?.name ?? "";
  if (files.length === 0 && env.length === 0) {
    return (
      <Card>
        <CardHeader title="Secrets" />
        <CardEmpty>No secrets.</CardEmpty>
      </Card>
    );
  }
  const staleVars = env.filter((e) => stale.has(e.valueFrom?.secretKeyRef?.name ?? ""));
  return (
    <Card>
      <CardHeader
        title={
          <>
            Secrets <span className="ml-1 font-mono text-[11.5px] font-normal text-subtle">{files.length + env.length}</span>
          </>
        }
      />
      {staleVars.length > 0 && (
        <div role="status" className="flex items-start gap-2 border-b bg-pending/5 px-4 py-2.5 text-[12.5px]">
          <RotateCcw className="mt-0.5 size-3.5 shrink-0 text-pending" strokeWidth={2} />
          <span>
            <span className="font-medium text-pending">Needs a restart. </span>
            <span className="text-muted">
              {[...new Set(staleVars.map((e) => e.valueFrom?.secretKeyRef?.name ?? ""))].map((s, i) => (
                <span key={s}>
                  {i > 0 && ", "}
                  <span className="font-mono text-foreground">{s}</span>
                </span>
              ))}{" "}
              changed after {name} booted: {staleVars.map((e) => e.name).join(", ")} {staleVars.length === 1 ? "holds its" : "hold their"} older value until it
              restarts.
            </span>
          </span>
        </div>
      )}
      {files.length > 0 && (
        <>
          <Group label="Files" />
          <ul className="divide-y text-[13px]">
            {files.map((f) => {
              const target = f.target || f.source;
              return (
                <li key={target} className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2.5">
                  <FileKey className="size-3.5 shrink-0 text-subtle" strokeWidth={1.75} />
                  <span className="font-mono text-[12.5px]">
                    /run/secrets/{target}
                    {f.key ? "" : "/"}
                  </span>
                  <span className="text-[12px] text-muted">
                    <SecretLink project={project} name={f.source} />
                    {f.key ? <span className="font-mono">/{f.key}</span> : ", every key"}
                  </span>
                  <span className="ml-auto font-mono text-[11.5px] text-subtle">
                    {modeText(f.mode) || "0400"}
                    {f.uid || f.gid ? ` · ${f.uid}:${f.gid}` : ""}
                  </span>
                </li>
              );
            })}
          </ul>
        </>
      )}
      {env.length > 0 && (
        <>
          <Group label="Environment" below={files.length > 0} />
          <ul className="divide-y text-[13px]">
            {env.map((e) => {
              const ref = e.valueFrom?.secretKeyRef;
              const old = stale.has(ref?.name ?? "");
              return (
                <li key={e.name} className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2.5">
                  <KeyRound className="size-3.5 shrink-0 text-subtle" strokeWidth={1.75} />
                  <span className="font-mono text-[12.5px]">{e.name}</span>
                  <span className="text-[12px] text-muted">
                    secret <SecretLink project={project} name={ref?.name ?? ""} />
                    <span className="font-mono">/{ref?.key}</span>
                  </span>
                  {old && <span className="ml-auto text-[12px] text-pending">older value until restart</span>}
                </li>
              );
            })}
          </ul>
        </>
      )}
    </Card>
  );
}
