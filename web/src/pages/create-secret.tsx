// A new secret: a registry login, or an opaque secret's keys for
// containers to read (docs/decisions/workload-secrets.md), sent in one
// create-only ApplySecret. Values are write-only (docs/decisions/secrets.md):
// they live in this page's state, and in a ref from its submit until the
// call reads it; leaving the page empties the ref and drops the state. Its
// command names files, never a value, so the page shows no manifest.

import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { Input } from "@/components/form";
import { Choice, CreateGate, FormManifest, FormPage, FormSection, FormSummary } from "@/components/form-page";
import { OpaqueValuesFields, SecretValuesFields, useOpaqueValuesForm, useSecretValuesForm } from "@/components/secret-values";
import { useProjectName } from "@/components/shell";
import { checkName } from "@/lib/create";
import { commands, perms, useCreateSecret, useSecrets, type SecretValues } from "@/lib/credentials";
import { useCan } from "@/lib/permissions";

export type NewSecretType = "registry" | "opaque";

const types: { id: NewSecretType; label: string; detail: string }[] = [
  { id: "registry", label: "Registry login", detail: "Pulls a container's image from a private registry." },
  { id: "opaque", label: "Opaque", detail: "Keys of your own, which containers read as files or env." },
];

/** CreateSecret is the New secret page, on the type `type` names, a registry login unless it names another. */
export function CreateSecret({ type = "registry" }: { type?: NewSecretType }) {
  const project = useProjectName();
  const perm = useCan({ level: "project", name: project }, [perms.secretApply]);
  const crumbs = [
    <Link key="list" to="/projects/$project/secrets" params={{ project }} className="hover:text-foreground">
      Secrets
    </Link>,
    "New secret",
  ];
  return (
    <CreateGate crumbs={crumbs} title="New secret" perm={perm} may={perm.can(perms.secretApply)} refusal="creating secrets">
      <SecretForm crumbs={crumbs} project={project} initialType={type} />
    </CreateGate>
  );
}

function SecretForm({ crumbs, project, initialType }: { crumbs: ReactNode[]; project: string; initialType: NewSecretType }) {
  const navigate = useNavigate();
  const secrets = useSecrets(project);
  const [name, setName] = useState("");
  const [type, setType] = useState<NewSecretType>(initialType);
  const login = useSecretValuesForm();
  const opaque = useOpaqueValuesForm();
  const form = type === "opaque" ? opaque : login;
  const valuesRef = useRef<SecretValues | null>(null);
  const create = useCreateSecret(project, valuesRef);
  useEffect(() => {
    const ref = valuesRef;
    return () => {
      ref.current = null;
    };
  }, []);
  const nameCheck = checkName(name, "secret", {
    loading: secrets.loading,
    error: secrets.error,
    names: secrets.items.map((s) => s.metadata?.name ?? ""),
  });
  const problems: string[] = [];
  if (!nameCheck.ok) problems.push(nameCheck.reason);
  problems.push(...form.problems);
  const send = () => {
    if (problems.length > 0) return;
    valuesRef.current = form.values();
    create.mutate(name, {
      onSuccess: () => {
        valuesRef.current = null;
        void navigate({ to: "/projects/$project/secrets/$name", params: { project, name }, replace: true });
      },
    });
  };
  return (
    <FormPage
      crumbs={crumbs}
      title="New secret"
      onSubmit={send}
      side={
        <>
          <FormSummary
            summary={
              type === "opaque" ? (
                <>
                  <div className="text-[15px] font-medium">Opaque</div>
                  <div className="mt-0.5 truncate text-[12px] text-muted">
                    {opaque.keys.filter(Boolean).length === 0 ? (
                      "no key"
                    ) : (
                      <span className="font-mono">{opaque.keys.filter(Boolean).join(", ")}</span>
                    )}
                  </div>
                </>
              ) : (
                <>
                  <div className="text-[15px] font-medium">Registry login</div>
                  <div className="mt-0.5 truncate text-[12px] text-muted">
                    {login.mode === "login" ? <span className="font-mono">{login.registry || "no registry"}</span> : "From a Docker config"}
                  </div>
                </>
              )
            }
            problems={problems}
            error={create.error}
            failed="Creating the secret failed"
            pending={create.isPending}
            pendingLabel="Creating…"
            label={secrets.loading ? "Loading names…" : "Create secret"}
            cancelTo={`/projects/${project}/secrets`}
          />
          <FormManifest
            cli={[
              type === "opaque"
                ? commands.createOpaqueSecret(project, nameCheck.ok ? name : "", opaque.keys)
                : commands.createSecret(project, nameCheck.ok ? name : ""),
            ]}
          />
        </>
      }
    >
      <FormSection n={1} title="Type">
        <div role="radiogroup" aria-label="Type" className="grid max-w-xl grid-cols-1 gap-3 sm:grid-cols-2">
          {types.map((t) => (
            <Choice key={t.id} selected={type === t.id} onClick={() => setType(t.id)}>
              <div className="text-[13.5px] font-medium">{t.label}</div>
              <div className="mt-1 text-[12px] text-muted">{t.detail}</div>
            </Choice>
          ))}
        </div>
      </FormSection>
      <FormSection n={2} title={type === "opaque" ? "Keys" : "Registry login"} hint="Write-only">
        <div className="max-w-2xl">
          {type === "opaque" ? (
            <>
              <OpaqueValuesFields form={opaque} />
              <p className="mt-2 text-[11.5px] text-subtle">Each key is a file name, as a container reads it under /run/secrets. At most 64 KiB in all.</p>
            </>
          ) : (
            <SecretValuesFields form={login} />
          )}
        </div>
      </FormSection>
      <FormSection n={3} title="Secret name">
        <div className="max-w-xl">
          <Input
            value={name}
            onChange={(e) => setName(e.target.value)}
            aria-label="Secret name"
            spellCheck={false}
            placeholder={type === "opaque" ? "db-creds" : "registry-login"}
          />
        </div>
      </FormSection>
    </FormPage>
  );
}
