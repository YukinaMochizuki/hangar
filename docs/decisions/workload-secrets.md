# Workload secrets: an opaque Secret a container reads as files or env, and a VM from its metadata service

Status: accepted, 2026-12, settled with the owner. Phase 1 (containers) is
built. Phase 2 (VMs) is being built: its API, admission,
`WorkloadSecretService` for firmware machines and the metadata service,
then the console.

## Context

Users have nowhere to keep their applications' own secrets: an S3 key, a
Cloudflare tunnel token, a database password. They have put them in
FileShares, which any machine declaring the share reads and any project
editor can declare (`file-shares.md`), or in `spec.env`, which the console
shows to everyone who can read the container, or in a VM's `userData`,
which is plaintext in its spec.

The `Secret` kind already holds credentials safely (`secrets.md`): write-only
through the API, sealed at rest under the KEK, hidden from node agents, and
given to a node one value per use through a node-only RPC checked against
the machine's placement. But its two types, `registry-auth` and
`tailscale-auth`, are for the platform to use: a pull login never reaches
the guest, and the auth key reaches only hangar-init. Nothing lets a
workload's own process read a Secret, and `secrets.md` left `opaque` to
follow.

Three things constrain how it can be done:

- A container's boot disk is a file on the host for as long as its VM lives,
  read again at every restart, so a value written there is a value at rest
  outside the seal. `container-tailscale.md` already keeps the auth key off
  it for that reason.
- Naming a Secret in a container needs no permission on the Secret today:
  whoever may apply a container may name any Secret of its project. That is
  harmless for a pull login, which gives the container an image and never
  the login, and is exactly the hole a Secret the process reads would open.
- A VM has nothing of the platform inside (`vm-boot.md`). Its only channel
  is the network's metadata service at 169.254.169.254, which already knows
  each VM by the address a request comes from, sound because a tap can send
  from no address but its own (`networking.md`).

## Decision

### The type

- **`opaque` is a new `SecretType`**, holding any keys the user chooses,
  each a file name (`[-._a-zA-Z0-9]+`, at most 253 bytes, neither `.`
  nor starting with `..`, as Kubernetes takes a Secret's keys: names
  starting with `..` are the guest's own under `/run/secrets`, such as
  its `..data`), each value any bytes, at most 64 KiB in all as every
  Secret.
  Everything `secrets.md` says of a Secret holds: write-only, every apply
  carries the data, sealed with a data key of its own under the KEK, its
  status saying its keys and a keyed HMAC, never a value.
  `hangar create secret opaque NAME` makes one from `--from-file
  [KEY=]FILE` and `--from-literal KEY=VALUE`, each repeated as kubectl's
  are (a literal stays in shell history, which its help says), and the
  console's New secret from typed values or files; neither echoes a value.
- **Only an `opaque` Secret reaches a workload.** A container or VM naming a
  `registry-auth` or `tailscale-auth` Secret as one of its secrets is
  refused at apply: those stay the platform's to use, so a pull login or an
  auth key never reaches a process by being named in the wrong field. A
  Secret made later under a name already named is checked where it is
  used: `WorkloadSecretService` answers no Secret of another type, and the
  workload waits as for a missing one, its message saying the type.

### Who may name one

- **Naming a Secret for a workload to read needs `secrets.secrets.use`** in
  the workload's project: a special action, as `storage.fileshares.browse`
  is (`tenancy-and-iam.md`). Admission checks it at every apply that names
  a Secret in `spec.secrets` or an env var's `secretKeyRef`, for each
  Secret named, whether it exists or not. `project.owner`,
  `project.editor`, `tenant.owner` and `platform.root` hold it; the viewer
  roles do not. A role that may deploy but not use secrets, such as one for
  a CI token, is a role added as data later. A role added with
  `compute.containers.apply` and `use` but not `secrets.secrets.get`
  learns a Secret's existence, type and key names from admission's
  refusals and warnings; every built-in role that holds `use` holds `get`.
- **`imagePullSecrets` is unchanged**: it gives the container an image,
  never the login, and needs no `use`.
- **What `use` does not hold back.** `project.editor` holds exec, ssh and
  logs on every machine of the project, and an exec inherits the
  container's environment and sees its files: whoever may exec into a
  machine that uses a Secret can read the Secret. So a project is the
  boundary for a Secret's values, as a Kubernetes namespace is. A Secret to
  keep from a project's editors lives in another project. A per-Secret
  allowlist and per-object role bindings were weighed and not taken: both
  cost more than they hold back, since exec into a legitimate consumer
  reads the value either way.

### What a container writes

The container takes Compose's shape, as its volumes do
(`container-volumes.md`): a Compose service's `secrets:` in its long syntax,
named as the API names fields.

- **`spec.secrets[]`: `source`, `target`, `key`, `uid`, `gid`, `mode`.**
  `source` names an `opaque` Secret of the container's project. `target`
  is a file name as a key is (so neither a path nor starting with `..`),
  unique in the list, `source` when empty. The
  secret is at `/run/secrets/<target>`, as Compose puts it:
  - with `key`, `/run/secrets/<target>` is a file holding that key's value;
  - without, `/run/secrets/<target>/` is a directory holding a file per key.

  Files are owned by `uid`:`gid` (root's when unset) with `mode` (`0400`
  when unset, at most `0777`), directories `0500` with the same owner. A
  container names at most 16. A Secret volume at any path, as Kubernetes
  mounts one, is not offered: a program that wants its credentials
  elsewhere is pointed at `/run/secrets` by its own configuration or a
  symlink in its image.
- **`/run/secrets` is a tmpfs of hangar-init's**, under the platform's
  `/run` that volumes may not target, mounted read-only for the process,
  never on any disk in the guest or on the host. The image's own
  `/run/secrets`, if any, is hidden under it. hangar-init mounts the tmpfs
  again over itself read-only, and writes through a directory it opened
  before, which reaches the writable mount beneath: the container and its
  execs see only the read-only one, so a process that is not root cannot
  write the files, and hangar-init can still rotate them. Root in the
  guest can unmount it and reach the files beneath, as it can do anything
  in its own guest (`guest-agent.md`). Each target is a symlink into
  `..data`.
- **An env var may take its value from a Secret**: `EnvVar` gains
  `valueFrom.secretKeyRef {name, key}`, exclusive with `value`, as in
  Kubernetes. `envFrom` (every key as a variable) is not offered. An
  exec's env takes values alone.
- **Changing which Secrets a container names restarts it**, as changing
  its volumes does: its `secrets` and which env vars come from which
  Secret are on its boot disk, part of what its VM runs. New data in a
  Secret it names restarts nothing (below).
- **The docs recommend files.** An environment is inherited by every child
  the process starts and every exec, lands in crash reports and debug pages,
  and cannot change while the process runs; a file is read when wanted,
  can be rotated in place (below), and its mode says who may read it.
- **Clients show the reference, never a value.** The console's environment
  table shows `secret <name>/<key>` where a value would be; neither the
  console nor the CLI ever asks for a value, as no API answers one.

### How the values reach the guest

- **Never through the boot disk.** The boot disk says which secrets the
  container has and where (names, keys, targets, owners and modes, env
  names), never a value.
- **The node asks `WorkloadSecretService`**, a node-only RPC the apiserver
  serves on the node socket, as `TailscaleAuthKeyService` is: it answers
  only a node agent this apiserver runs, only for a machine placed on that
  node and not being deleted, and only with the `opaque` Secrets that
  machine names, each with its content HMAC, and of a Secret it does not
  mount whole only the keys its env and files read. Every refusal reads
  the same, so a node learns nothing of machines not its own. A Secret
  named that is missing, of another type, or does not open is answered
  with the reason and no data, so the node can say which one the
  container waits for. The apiserver logs each answer (node, machine,
  Secret, HMAC), never a value. The node keeps the values in memory for
  the call that hands them on, and never writes or logs them.
- **The node hands them to hangar-init over the agent** (`SetSecrets`), on
  its first sight of each boot, as it tells a boot its tailnet
  (`container-tailscale.md`). hangar-init holds the container's process
  until they have come: it writes the files onto its tmpfs and puts the
  env values into the process's environment, then starts it. An exec gets
  each secret env var it does not set itself. A stop asked for while it
  waits ends the boot with the process never run.
- **An older guest never runs the process without its values.** A boot
  disk naming Secrets is written with a magic of its own (`HANGARBOOT2`,
  `internal/guest/bootdisk`): a hangar-init from before secrets, which
  knows only the first, refuses the disk, says so on the console, exits 255
  and powers off, rather than run the process without them. A disk naming
  none keeps the first magic, so such a guest boots any other container as
  before. As a backstop, a guest that answers `SetSecrets` as unknown is
  stopped by the node as it first sees it, with `Ready=False`,
  `GuestTooOld`; started again, it boots on the node's initramfs.
- **So a container that uses Secrets needs its node agent and the
  apiserver to boot**, a restart of its restart policy included. While it
  waits it reads `Ready=False`, `WaitingForSecrets`, and says so on its
  log: the node reports its machine running, but not ready, where it would
  report it ready once its agent answers, until the guest says it has
  started the process (`SecretsStatus`). A container that names no Secret
  is as before: it boots, and boots again, without the node
  (`guest-agent.md`). Keeping the values on the
  boot disk sealed under a key of the launcher's was weighed and not
  taken: a second keyring, ciphertext at rest on the host, and a boot disk
  to rewrite at every rotation, for seconds of availability on one host.

### A Secret missing, or deleted

- **Naming a Secret that does not exist is admitted**, with a warning that
  names it, since making the container first is an order people use. So is
  a `key` the Secret does not hold.
- **At boot, a missing Secret or key holds the process**: `Ready=False`,
  `SecretNotFound` or `SecretKeyNotFound`, naming it. The node asks again,
  10 seconds on and then twice as long each time up to five minutes, as for
  a tailnet key, and the container starts by itself once it is there.
- **Deleting a Secret in use is allowed.** Its answer warns, naming the
  containers and VMs that still name it for their processes to read
  (`DeleteSecretResponse.warnings`). What runs keeps the values it
  holds; the next boot waits as above. Refusing the delete, as a Plan in use
  is refused, was weighed and not taken: a leaked credential should be
  deletable at once, and a Secret cannot be renamed (its name is its ID),
  so "renaming" one is a delete and a create, which must not be stuck.
- **There is no `optional`** for now: a Secret named is a Secret needed.

### Rotation

- **Applying new data to a Secret reaches a running container's files, not
  its env.** The container's controller writes, for each Secret its machine
  names, the Secret's content HMAC onto the Machine
  (`spec.container.secret_contents`, empty for a Secret missing or not
  opaque); that is no part of what the VM runs (`driver.VMSpec.Runs`), so
  it restarts nothing, though it is a new generation of the Machine, which
  the container reads as `Updating` until its node has seen it. The node
  sees the HMAC change, asks `WorkloadSecretService` again and hands the new
  values over `SetSecrets`, in several calls where they are too large for
  one, each but the last saying more follow. hangar-init keeps them in
  memory until the last, then writes them all into a new directory of its
  tmpfs and swaps a `..data` symlink to it once, as the kubelet does, so a
  reader sees every old file or every new one, never a mix, and then
  removes the old directory. A program that reads its file again gets the new
  value; nothing is signalled.
- **Env changes only at the next boot.** A process's environment cannot be
  changed from outside it. Nothing restarts by itself: restarting every
  container of a Secret at once, with no rollout, is the user's decision to
  take, not the platform's.
- **The status says what each container holds.** The node reports, for each
  Secret, the HMAC it last handed this boot's guest and the one its env was
  booted with; the container copies them (`status.secrets`). The console and
  CLI show a container whose env holds an older value than its Secret as
  needing a restart.

### Phase 2: VMs, through the metadata service

- **A VM names its Secrets in `spec.secrets`** (names of `opaque` Secrets
  of its project), under the same `use` permission. Not `userData`, which
  is plaintext in the spec and read by cloud-init once.
- **The network's metadata service serves them**
  (`internal/node/metadata`), at `/hangar/v1/secrets/<name>/<key>`, beside
  the NoCloud documents, the value as it is
  (`application/octet-stream`); `/hangar/v1/secrets/<name>/` lists the
  Secret's keys, one per line, as GCE's metadata server lists a
  directory. It knows the VM by the address the request comes from, as it
  already does, over IPv4 only, as the service listens: there is no IPv6
  metadata endpoint. It answers only a VM's machine on its own node, and
  only for Secrets that VM's spec names; any other, and a Secret that does
  not exist, is not opaque or lacks the key, is the same 404, whether it
  exists or not, a name the VM does not declare answered without asking
  the apiserver. It asks `WorkloadSecretService` for the one Secret at
  each request, its answer bounded by 5 seconds, and keeps nothing, so a
  rotated value is served at once and a deleted Secret is 404 at once.
  The apiserver logs each answer as it does a container's (node, machine,
  Secret, HMAC); the node logs the Secret and key asked for at debug;
  neither logs a value.
- **A container's machine is not served there**, though the same
  service serves its NoCloud documents: its Secrets come over its agent
  (above), and its env values would otherwise be readable as files over
  HTTP.
- **Each source may ask 10 times a second, 20 at once**, past which it is
  answered 429: a guest reading in a loop would otherwise have the
  apiserver open and log a Secret at every request.
- **Naming them restarts nothing**: the VM's machine carries the names
  (`spec.firmware.secrets`), which are no part of what its VM runs.
- **A request must carry `Metadata-Flavor: Hangar` and no
  `X-Forwarded-For`**, or it is refused (403), as GCE's metadata server
  does: a server-side request forgery in the VM's application usually sets
  the URL, not the headers, and one relayed through a proxy says so. An
  IMDSv2-style session token was weighed and not taken: state in the
  service and a step in every script, for little more on a host with no
  NAT between the VM and the service.
- **Every process of the VM can read them**, as on every cloud: who may
  reach the metadata service inside a VM is the VM's own business. A
  script reads one with curl:

  ```sh
  curl -sf -H 'Metadata-Flavor: Hangar' \
    http://169.254.169.254/hangar/v1/secrets/db/password
  ```

  and a systemd unit fetches it at boot into a file on `/run`, a tmpfs,
  for a service started after it to read:

  ```ini
  # /etc/systemd/system/db-password.service
  [Unit]
  Description=Fetch the database password from the metadata service
  Wants=network-online.target
  After=network-online.target
  Before=app.service

  [Service]
  Type=oneshot
  RemainAfterExit=yes
  UMask=0077
  ExecStart=/bin/sh -c 'curl -sf --retry 5 -H "Metadata-Flavor: Hangar" \
    http://169.254.169.254/hangar/v1/secrets/db/password > /run/db-password'

  [Install]
  WantedBy=multi-user.target
  ```

### Elsewhere

- **Moving a container or VM to another project** copies the Secrets it
  names to the target, as its image pull secrets are copied
  (`project-move.md`): one of the same name there is used if it has the
  same type and data, and refuses the move if not. The caller needs
  `secrets.secrets.use` in the target for each Secret the workload's
  processes read, as applying it there would.
- **Security-sensitive**, as `secrets.md` is: the `use` check, the RPC's
  checks, the type check, the metadata service's identity and header
  checks, and the fact that no value reaches a boot disk, a log or an
  answer, each have a test aimed at it, checked by mutating it, and the
  implementation takes a third-party review.

## Consequences

- A container that uses Secrets cannot boot while the apiserver is down;
  on one host that is the seconds of an apiserver restart.
- Editors of a project can read every Secret a workload of the project
  uses. Keeping a Secret from them means another project.
- A program reading its credentials from env keeps the old value after a
  rotation until it is restarted; the status says so, nothing enforces it.
- The metadata service now holds values in flight, and its identity check
  (the taps' source filters) guards Secrets, not only cloud-init data.
- Names, keys and target paths of a container's secrets are in its spec and
  its boot disk, readable by whoever reads the container; values are not.
