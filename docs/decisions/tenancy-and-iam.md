# Tenancy and authorization

Status: accepted, 2026-10.

## Context

The first users are a few friends, but Hangar is meant to grow into a public
cloud, and some people fund the hardware and should see more of it.

## Decision

- **Two levels.** A `Tenant` is who: members, identity, billing
  (`billing.md`). A `Project` is where resources live: quotas, networks,
  boundaries. A project records its tenant, which is immutable.
- **Tenant and project names are IDs, never reused.** Like GCP project IDs,
  they are chosen by the user, globally unique, and stay claimed after the
  object is deleted, so a name can never come to mean someone else's object.
  What people read is `display_name`, which is free-form, need not be unique,
  and can change.
- **Clients suggest IDs; the server only checks them.** As the GCP console
  does, `hangar create` (and later the console) makes an ID from the display
  name and six random digits, such as `my-demo-438212`, and asks
  `NameService.CheckName` whether it is free: no object has it now and none
  ever had it. The check needs only platform membership and says nothing of
  who holds a name. The server does not generate names, because apply finds
  an object by its name: a generated one would make every apply of the same
  file a new object. A name taken between the check and the create fails
  the create, or, when the caller may change the object that took it, turns
  it into an update, which `hangar create` reports as an error. The slug is cut to 20
  characters, so an ID leaves room in a hostname label for what is put
  before it, as a PublicEndpoint's hostname does. The one name the server
  makes is that of the tenant and project signing up opens (below): signing
  up is no apply, and happens once. Tenant and project names are claimed
  apart, by kind, so one name serves both.
- **Deleting a tenant or project deletes everything in it.** It is marked as
  being deleted, its contents (projects, resources, role bindings scoped to it)
  are deleted in the background, and only then does it go. A grace period
  before anything is deleted may come later.
- **Permissions, roles, bindings** (GCP IAM style):
  - Permissions are `<group>.<plural>.<verb>`, generated from resource
    declarations (`get`, `list`, `watch`, `apply`, `delete`, `updateStatus`);
    special actions are declared explicitly. Logs, exec, ssh and port
    forwards are capabilities of the machine an object runs as, whatever
    its kind: `compute.machines.logs`, `compute.machines.exec`,
    `compute.machines.ssh` and `compute.machines.portforward`
    (`port-forward.md`), checked in the project of the machine behind
    the Container or VirtualMachine the caller names. With them goes
    `network.publicendpoints.access`, using a private public endpoint
    (`public-endpoints.md`), and `storage.fileshares.browse`, listing
    what a FileShare holds, checked in the share's project
    (`file-shares.md`). The owner and editor roles and `platform.root`
    hold these reach permissions (`machine-model.md`, `node-tunnel.md`,
    `vm-ssh.md`). Holding them is no write to the Machine, which stays
    system-managed.
  - A few permissions are on no kind and are held at the platform alone:
    `platform.monitoring.read`, reading the platform's monitoring
    (`monitoring.md`), which `platform.root` and `platform.sponsor` hold,
    and `platform.devices.give`, giving a VM a host's PCI devices
    (`pci-passthrough.md`), which `platform.root` holds.
  - Roles bundle permissions, and a check compares the permission asked
    for with every bound role's, never a role's name. They are built in
    for now and may become resources later. Below the platform they follow
    GCP's basic roles:
    - `tenant.owner` holds everything in the tenant.
    - `tenant.viewer` reads everything in the tenant: get, list and watch,
      without logs, exec, ssh, endpoint access or browsing a share, since
      output can hold what the spec does not.
    - `project.owner` holds what `tenant.owner` does, in one project,
      including its RoleBindings and deleting the project itself, as a GCP
      project owner may.
    - `project.editor` changes what runs in the project, with logs, exec
      and ssh, which agents need. It does not change who may: it writes no
      RoleBinding, and no ServiceToken, since creating or rotating one
      hands out its secret and with it whatever the token's bindings grant,
      an owner's included. It reads both. Nor does it write the Project
      itself, since deleting it takes everything in it and its name for
      good.
    - `project.viewer` reads the project.

    A role names the one scope level it can be bound at, so whoever may
    write bindings in a project can grant only project roles there.
  - A `RoleBinding` (group `iam`) grants a role to a principal at a scope:
    the platform, a tenant, or a project. The authorizer caches bindings and
    keeps them current through a watch. Its subject is a person's email or
    a service token as `<project>/<name>` (`authentication.md`). A binding
    naming a token can be made only while the token exists, and only by
    someone who may read it; any other token is refused as one that does
    not exist, so a binding reveals no other tenant's tokens. The binding
    is owned by the token as well as by its scope, and cannot be changed
    to name anyone else: deleting the token deletes the binding, and the
    token's own deletion waits for it, so a later token of the same name
    starts with no bindings. Making such a binding, from its check to its
    write, and the token's cascade, from looking for its bindings to
    letting it go, hold one lock per token, so no binding is written
    unseen while its token goes. Its owner reference names the token's
    project, since the binding is global.
- **Members of a tenant or project are its bindings naming a person.**
  `MemberService` (`hangar member list|add|set-role|remove`, with
  `--tenant` or a project) lists, adds, changes and removes them, by
  scope and email. It adds no data and no rules: every write is the
  RoleBinding apply or delete it stands for, made as the caller through
  the same admission, so it needs the RoleBinding permission at the scope
  and grants nothing applying the binding by hand could not. The roles
  are the five built in below the platform; the platform scope is
  refused, since platform membership is an administrator's invitation.
  What it adds is what the caller could not read: each member's
  username, and whether the email is a platform member yet.
  - Everyone who may list RoleBindings at a scope sees, in its member
    list, the username of each person bound there and whether they are a
    platform member: viewers too, not only owners.
  - So any platform member can learn whether an email is a platform
    member, and its username, by binding it in a tenant of their own.
    This is accepted.
  - A binding below the platform naming a person who is not a platform
    member is made all the same, and the answer warns that it takes
    effect once an administrator invites them and they sign up. The
    warning is the same whether or not they were invited, so it does not
    tell who has been. It comes from RoleBinding admission, so an applied
    binding carries it too.
  - Changing a member's role updates the role of their binding in
    place, so the binding keeps its name, subject and scope, and there is
    no moment with no role or two. If they held several bindings at the
    scope (applied by hand), the one already holding the role, or else
    the first, is kept and the others are deleted.
  - Every call brings the authorizer's view up to date with every write
    committed before it, so a role removed or lowered holds from the
    next call on.
  - A watch judges each event by the grants as they stood at the event's
    revision, not as they stand when the watch gets to it. So an owner
    watching their tenant being deleted sees its contents go, though the
    binding that let them see it goes in the same cascade, and nobody sees
    anything from the revision that took their access away on. Every
    event a watch sends is judged this way. For it the authorizer keeps
    what bindings, projects and Users held over the last `EventRetention`
    revisions, the window the store keeps for watches to resume from, and
    none from before it last listed the store, as it does when the
    apiserver starts. A watch that reaches an event this history does
    not cover, resumed from before a restart or from past the window, is
    ended as compacted, as one the store can no longer resume is, and its
    client lists again.
  - A project's member list holds only the bindings at the project; its
    tenant's members reach it too, and are listed with the tenant.
- **A tenant always has an owner, and the owner is a person, unless
  `platform.root` made it otherwise.** A write
  that would leave a tenant with no `tenant.owner` binding naming a
  person (an email) is refused, whether it deletes the binding or changes
  its role, through `MemberService` or RoleBindings, so the tenant's
  owners cannot lock everyone out of managing it. A service token bound
  `tenant.owner` does not count: its binding goes when the token or its
  project is deleted, as the apiserver's own delete, which no check could
  stop, so a person must stay owner beside it. Only `platform.root`, who
  may write bindings at the platform, can leave a tenant without an
  owner: a person bound it, root on the host, which holds it and is bound
  by nobody, or a service token bound it at the platform, which binds only
  itself. Deleting the tenant takes its bindings with it. Every
  RoleBinding write but the apiserver's own holds one lock (`Server.owners`), so two
  owners cannot remove each other at once. A `MemberService` call that
  writes several bindings holds it from its read to its last write and
  checks them as a whole first, so it is not refused half-way.
- **People list only what they reach.** Listing tenants or projects
  answers those the caller holds a role in, and a project role lists its
  project, not its tenant. Of the platform roles only `platform.root`
  reaches every one; `platform.member` and `platform.sponsor` reach none
  by themselves. `hangar project list` lists them and
  `hangar project use NAME` makes one the context's project.
- **A caller asks what it may do with `AccountService.TestPermissions`**,
  so the console shows only the controls the API will take, without
  guessing from member lists, which miss `platform.root` and what a
  tenant's bindings reach in its projects. It names a scope and the
  permissions it cares about, at most 100, and gets back the subset it
  holds there, in the order asked, each once. This is GCP's
  `testIamPermissions` and Kubernetes' `SelfSubjectAccessReview`, chosen
  by the owner over answering with every permission held, which would
  make the permission list itself an API contract. A name that is no
  permission is refused as invalid, which catches typos; the names are
  those the roles are built from (`internal/authz/roles.go`).
  - Each permission is answered by the check its call makes, with the
    same inheritance, so no role table or system-managed kind is kept
    twice: writes to `Machine` and `Node`, and deleting a `User`, are
    held by nobody, and kinds that live at the platform (`Image`,
    `Plan`, `User`, `Invitation`, `Node`, opening a tenant), and the
    permissions on no kind, are answered at the platform whatever the
    scope.
  - A tenant or project answers only when the caller may get it and it
    exists; any other gets the empty subset, so the call tells nothing
    of which tenants and projects there are. A `platform.member` may
    open a tenant from anywhere, and is told so at every scope it can
    see, and at no other.
  - It answers about the caller only, to any platform member or service
    token (not to someone invited who has not signed up), as any other
    call is limited, and writes nothing.
- **Platform membership gates everything.** Signing in (through Google,
  `authentication.md`) only proves who someone is, and only someone invited
  may sign in at all. A platform member holds a platform role
  (`platform.member`, `platform.sponsor` or `platform.root`, which nest in
  that order) and has signed up. Anyone else may do nothing at all, even
  inside a tenant someone shared with them. Service tokens and root on the
  host are not subject to membership: they hold only what is bound to them,
  or `platform.root`, and need no User.
- **Invitation, then onboarding.** An administrator invites a person by
  binding them a platform role on their email, before they ever sign in.
  With it goes an `Invitation` (group `iam`, global, named by the email in
  lower case), which holds what their User starts with: the `plan` their
  tenants get and `max_owned_tenants`, both optional, the plan one that
  exists and the cap at least 1. `hangar admin invite EMAIL [--plan P]
  [--max-tenants N] [--role R]` makes both, keeping a platform binding the
  person already has rather than adding another. `hangar admin
  invitations` lists everyone invited who has not signed up, those bound by
  hand included, and `hangar admin revoke EMAIL` deletes every platform
  binding naming the email and its Invitation. Only
  `platform.root` reads and writes Invitations; there is none for an email
  that has a User. The person then signs up once (`hangar signup --username
  NAME`, later the console's onboarding page), which creates their `User`
  (group `iam`), with their Invitation's values, and deletes the
  Invitation, so every Invitation is one not taken up yet. Until
  then every call refuses them and names `hangar signup`, except
  `AccountService`'s `WhoAmI`, `SignUp` and `UpdateProfile` and checking a
  username with `CheckName`. `WhoAmI` answers anyone signed in, so the
  console can choose between a waiting page, onboarding and the app.
- **Signing up leaves a person ready to work.** In the store transaction
  that creates the User, signing up opens a tenant the person owns (their
  `tenant.owner` binding, and `opened-by` naming them, so it counts toward
  their cap) with their plan, a project in it, and the project's `default`
  network; all of them commit, or none does. Tenant and project are both
  named `<username>-<5 characters>`, the characters from lowercase letters
  and digits but `0 o 1 l i`, drawn again while either name has ever been
  used; the username is cut to 20 characters, as `hangar create`'s slugs
  are. Their display names are the username and `Default`. `hangar signup`
  then makes the project the context's. Every write but the apiserver's
  own waits for the transaction, and the transaction holds the locks its
  writes take from before it starts, so no check outside it reads the store
  as it was without them.
- **A User is a person's account.** Its name is the username they choose:
  a DNS label, global, never reused (like a tenant name), immutable, and not
  a reserved word such as `admin` or `root`. `spec.email` is the email
  the identity provider verified for whoever signed up, never taken from a request and
  never changed. The person's `display_name` is theirs alone, changed
  through `UpdateProfile`: an administrator's apply that leaves it out
  keeps it, and one that sets another is refused. Only `platform.root` sets
  `max_owned_tenants`, the cap on tenants they may own (unset is the
  platform default), and `plan`, the Plan every tenant they open gets as
  its `spec.plan` when it is created (unset is the default plan); changing
  it changes no tenant already open. A person may name their own plan on a
  tenant they open, and no other. An apply of a tenant that leaves
  `spec.plan` empty keeps the stored plan, whoever applies it, so a
  manifest applies again unchanged; one that names another is refused but
  to `platform.root`, who moves a tenant back to the default plan by
  naming it, `plan: default` (`apply-semantics.md`). Only signing up
  creates a User, as the apiserver itself. Otherwise Users go through
  ordinary RBAC: their target is the platform, so only `platform.root`
  reads, lists or changes them, and a person reads their own through
  `WhoAmI`. Bindings stay keyed by email, so an invitation can come before
  the User.
- **A User is never deleted.** No one deletes one through the API, not
  `platform.root` and not root on the host: as with the system-managed
  kinds, no role grants it. One email has one User, for good, and its
  username stays taken.
- **Removing someone is deleting their platform binding.** Their
  membership ends and their User stays; inviting them again restores it.
- Members may create tenants, and creating one grants its creator
  `tenant.owner` (a binding owned by the tenant, so it goes with it). A
  `--bootstrap-admin` flag grants `platform.root` once, on an empty store;
  that invites the first administrator, who then signs up like anyone else.
- Roles carry the scope level they can be bound at, so a tenant owner cannot
  bind a platform role at all, and can grant roles only inside their tenant.
  A binding's scope is immutable: it belongs to that tenant or project.
- A tenant's `plan` is set by platform administrators only, but for the
  plan a new tenant takes from its opener's User; leaving it out of an
  apply changes nothing.
- `Update<Kind>Status` is granted by no role, not even `platform.root`: only
  the node and the apiserver itself write status. A node agent writes the
  status of its own `Node` and of the machines placed on it, nothing else;
  every other status is the apiserver's controllers'.
- Node agents read only part of some objects. A `Machine`'s cloud-init data
  (its guest's user-data and keys) reaches only the node it is on, which
  serves it to the guest; a `VirtualMachine`'s `userData` and
  `sshAuthorizedKeys` reach no node. Every answer to a node is cleared so,
  by its kind's `forNode` hook (`internal/apiserver/admission.go`). Node
  agents read no `Secret` at all, not even its metadata; a node gets a
  registry login only through the node-only RPC, for a machine placed on
  it (`secrets.md`). Nor do they read any `User` or `Invitation`, which
  hold people's emails and which no node needs.
- A `Secret`'s permissions are the generic ones, so the owner and editor
  roles (and `platform.root`) read its metadata and write it, and the viewer
  roles read its metadata; nobody, of any role, reads its values back.
  Naming a secret in a container needs no permission on the secret:
  whoever may apply a container in a project may name any secret in it,
  as in Kubernetes (`secrets.md`). Naming one for a workload's process to
  read, as files or env, needs `secrets.secrets.use` in its project, which
  the owner and editor roles and `platform.root` hold
  (`workload-secrets.md`).
- No role grants apply or delete on system-managed kinds (`Machine`, `Node`);
  see `docs/decisions/apply-semantics.md`.
- **Sponsors** (people who fund the hardware) get `platform.sponsor`: the
  platform's own pages, and nothing of any tenant's. There is one sponsor
  role, not tiers of them. It holds what a member does, and
  `platform.monitoring.read` with get, list and watch on `Node`, so a
  sponsor reads what a platform administrator reads on the console's
  platform pages: the monitoring, which counts tenants' machines and names
  none (`monitoring.md`), each Node, and what is placed on each node,
  summed (`MonitoringService.ListNodeUsage`). It reads no tenant, project
  or machine, no logs, exec or ssh, and lists no tenant but its own.
  Totals of what tenants hold, cost and traffic are not shown to anyone
  yet; per-tenant figures are not for sponsors. Settled with the owner,
  2026-10.
  - `AccountService.WhoAmI` names the caller's platform roles, so the
    console can badge a sponsor (`console-design.md`). The roles say who
    someone is; what they may do is still asked by permission.
  - `TestPermissions` answers nothing at a tenant or project a sponsor
    cannot see, `platform.monitoring.read` included, though the
    monitoring, which is asked at the platform, answers them; it is held
    at the platform, where the console asks it.
- **More quota is not a permission.** A tenant references a `Plan` (a
  platform-level resource defining quota limits), and a sponsor's tenant gets a
  larger plan. See "Quotas" below.
- Platform roles, from most to least powerful: root, maintainer (a future
  operations role whose access to tenant details is audited), sponsor, regular
  user.

### Quotas

The tenant is the team, as on DigitalOcean and Fly, so the budget is the
tenant's: what all its projects together hold, against its Plan.

- `Plan` is a global kind only platform administrators read and write. Its
  `spec.limits` caps cpu, memory, disk, machines, projects, networks,
  addresses, public endpoints, service tokens, file shares, custom
  domains, custom images and calls to machines; a field left unset has
  no limit, but for `machine_calls` (below). A tenant with an empty
  `spec.plan` has the plan `default`, a trial's, which the apiserver makes
  the first time it starts
  on a store, with 8 cpu, 16Gi memory, 100Gi disk, 10 machines, 5
  projects, 5 networks, 5 addresses, 10 public endpoints, 10 service
  tokens, 3 file shares (`fileShares`), 3 custom domains (`domains`) and 5
  custom images (`customImages`). A
  file share's size counts as disk, and its server toward no limit
  (`file-shares.md`). A custom image counts as disk at its source disk's
  size while it is captured, an uploaded one at its file's size and, once
  its node has read the file, at the larger of that and the disk the file
  holds, which the apiserver checks against the limits as it takes the
  node's report, failing the image as `QuotaExceeded` past one; each at
  what it holds once Ready, and as nothing once failed
  (`custom-images.md`). Custom domains are the tenant's, not a project's,
  so as with projects only a Plan limits them (`custom-domains.md`). The
  default limits are data from then on: the administrator changes them
  with apply. Paying users get a larger plan, through their Invitation or
  their User. The default plan, and a plan a tenant, a User or an
  Invitation names, cannot be deleted.
- A Plan's `machine_calls` is not a quota on what a tenant holds but on
  the calls to machines' nodes (logs, exec, ssh, console, port forwards,
  upload chunks, reads and watches of a project's usage) its callers keep
  open at once: together, and each caller alone, so one token may use the
  tenant's whole allowance. Unset is 64, not unlimited; admission takes 1
  to 512, below what one node takes. The apiserver reads it at each call, so
  a change holds from the next one; `usage` does not count it, and a project may not
  set it. How the calls are counted is in `node-tunnel.md`.
- Memory counts two sums of the machines asked to run. `limits.memory`
  holds their reservations, `resources.memory_reserved`, each its memory
  when empty; a Plan's `memory_limit_percent`, from 100 to 400 and only
  with `memory`, holds their memory to that percent of `limits.memory`.
  Unset it is 100, and with no reservation below memory both sums are the
  memory, as before. Above 100 the tenant's machines share its memory as a
  pool, and may reserve less than their memory unless it pays as it
  goes (`memory-pool.md`). A reservation counts only while the tenant has
  such a pool; without one, as after its plan's percent is lowered to 100
  or its account becomes PAY_AS_YOU_GO, its machines count their memory
  in full, as the meter bills them, which may put it over its limit, as a
  lowered limit does. A burstable machine of a PAY_AS_YOU_GO tenant counts
  its memory in full too, though the platform reserves only half of it on
  its node, and bills that half (`memory-pool.md`, "The host pool"). A
  project may not set the percent; its own `memory` holds both sums the
  same way, with its tenant's percent. Each check refuses on its own, the
  second naming the percent. `usage.memory` is the first sum and
  `usage.memory_ceiling` the second.
- CPU counts the vCPUs of the machines asked to run against `limits.cpu`,
  or, for a tenant whose machines share its CPUs as a pool, against
  `limits.cpu` times the Plan's `cpu_limit_percent`, from 100 to 400 and
  only with `cpu` (`cpu-pool.md`). A tenant paying as it goes has no pool,
  and its percent counts as 100. A project may not set the percent; its
  own `cpu` holds its vCPUs with its tenant's percent. `usage.cpu` is the
  vCPUs' sum, which in a pool may read past the plan's `cpu`.
- A tenant owner may give a project `spec.limits`, a budget inside the
  tenant's, such as one to cap an agent's project. It may not be above the
  tenant's limits, and the limits that hold for a project are the smaller of
  the two. Changing it needs apply on projects at the tenant (a grant on the
  tenant or the platform), so a role held on the project alone cannot raise
  its own budget, however broad. `hangar project limits` shows a project's
  own limits beside the plan's, those in effect, its usage and what it may
  still add, and `hangar project set-limits` sets or unsets some of them,
  keeping the rest; the console's Edit limits does the same
  (`console-design.md`).
- A Project's `spec.fastUsageSampling` has a watch of its usage come every
  2 seconds rather than 10 (`project-usage.md`). It costs the nodes, so only
  someone who may apply tenants across the platform changes it, as a
  tenant's `spec.plan`; a project's or tenant's owner reads it, and an apply
  that leaves it out keeps what is stored.
- The plan's limits are shared by all of a tenant's projects, so a project's
  limits in effect are not what it may still get: other projects may hold
  part of them. A project's `status.available` says what it may still add
  in each dimension, the smaller of what its own limits and the plan leave
  once every project of the tenant is counted, as admission counts them,
  written with its usage. A project member reads it without reading the
  tenant, which shows them a sum of the other projects' use and nothing of
  any one of them.
- Containers and VMs count alike, as the machines they become, with the
  defaults and the rounding their controllers apply: what the node is asked
  for. cpu and memory count only machines asked to run; a stopped machine
  counts its disk and its place among machines (the AWS and GCP model), so
  starting one is checked and can be refused. The node it is on frees its
  memory too once it has stopped it, and a start waits there for room
  rather than being refused (`machine-model.md`). Disk is containers' disks,
  Disks, FileShares, and the root disks VMs have made from images. Such a
  root disk counts once, by its VM: the size the VM asks for, or, once the
  Disk exists, the larger of that and the Disk's spec and status sizes. So
  shrinking the VM's size frees nothing the disk still holds, and growing
  the Disk itself raises the VM's count and is checked. A FileShare counts
  as a Disk does, the larger of its spec and status sizes. A project counts
  its `default` network from the moment it is created.
- Admission refuses, with `ResourceExhausted`, a write that would take a
  tenant or project past a limit, naming the limit, its value, the usage and
  what the write would bring it to. Only what the write raises is checked:
  a tenant over a lowered limit can still shrink and change anything else.
  An update counts as what it stores, with the stored uid, owner references
  and reserved annotations, so a manifest applied again unchanged raises
  nothing.
- The apiserver's own writes are not checked; what they add was already
  counted at the user's write that caused them. The default network counts
  from its project's creation. A VM's root disk counts from the VM's
  creation, at the VM's size, which the VM controller makes the Disk at.
- A tenant's `status` holds its plan, the plan's limits and its usage; a
  project's holds the limits that hold for it and its usage. A controller
  writes them, for people to read; admission counts from the store itself.
- The real per-account limit is the number of tenants one person opens,
  because every tenant gets a plan of its own. Each tenant records who
  opened it in the reserved annotation `hangarlab.cloud/opened-by`, which
  the apiserver sets at creation and no one else can set, change or drop;
  the tenant's bindings stay free to change. The live tenants someone opened
  are capped by their User's `spec.maxOwnedTenants`, which only
  `platform.root` sets, or else by the apiserver flag
  `--default-max-owned-tenants` (1, the tenant signing up opens), which
  also caps service tokens.
  Platform root is not capped. The cap is not a Plan field: a Plan is one
  tenant's budget.
- **Concurrent writes cannot together overshoot a limit** because every write
  that can raise a tenant's usage, but the apiserver's own, holds one
  apiserver-wide mutex (`Server.quota`) from counting the tenant's usage in
  the store to the write. This holds only while a single apiserver process
  writes the store. Running more than one apiserver needs another way, such
  as counting and writing in one store transaction, before it ships.
- The lock has a cost: every such write counts its tenant twice (before and
  after), listing each counted kind in each of the tenant's projects, and
  the writes are serialized across all tenants, not per tenant. That is
  cheap at the platform's size today; a tenant with many projects, or many
  tenants writing at once, makes it the place to look first, with a lock per
  tenant (the tenant-count cap would then need one per opener) as the next
  step.

## Consequences

Adding a role is data, not code. Visibility and quota can be granted
independently.
