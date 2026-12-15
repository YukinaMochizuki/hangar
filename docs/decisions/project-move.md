# Moving resources between projects of one tenant

Status: accepted, 2026-12. Built: VirtualMachines and Disks move (#296,
#300, #301, and the change that served MoveService without
`--enable-project-move`); stopped Containers move, with their Machines and
the endpoints of their public ports, and the Secrets they name are copied
(#307); FileShares move, with their servers: containers mounting them get
the new address at their next start, and the preview says what to change
in a VM's guest; the Addresses, PortForwards and PublicEndpoints pointing
at a moved machine move with it when the request sets
`recreate_dependents`; `hangar move` previews, asks on a terminal, and
moves; the console's Move to project page previews and moves
(`console-design.md`, "Moving to another project").

## Context

A tenant wants to move what it has built from one project to another: a VM
it set up in a scratch project, with its disks, into the project it now
belongs in. Today the only way is to make everything again and copy the data
by hand, and a VM's TPM state cannot be copied at all.

On the node, nothing a machine has is named after its project. Every zvol
(`hangar/roots/<machine uid>`, `hangar/disks/<disk uid>`,
`hangar/shares/<share uid>`), network namespace (`hn-<network uid>`), tap
(a hash of `<machine uid>/<iface>`) and VM unit (`hangar-vm-<machine uid>`)
is named after a uid (`docs/decisions/node-agent.md`). An object that kept
its uid would keep its data where it is, with nothing copied.

Above the node, the project is part of an object's identity. The store keys
objects by `(kind, project, name)` (`docs/decisions/sqlite-store.md`), so an
object under a new project is a new row, and a watch sees the old row go.
Two places act on an object going by its uid, and with a uid that lives on
under another key, both would destroy live data:

- **The node's sweep** lists every Machine and every Disk with
  `client.ListAll` and removes what no uid in the lists accounts for. Each
  page of a list is read at its own revision, 100 objects to a page, so a
  uid that changed key between two pages is in neither. The sweep would
  then remove the machine's root disk, interfaces and TPM key, and the
  disk's volume. Today that cannot happen only because a uid never changes
  key.
- **The apiserver's garbage collector** deletes, when an object is
  deleted, everything that names its uid as an owner, found through its
  owner index or, when the index cannot answer, by scanning the store as it
  is now. A VM's Machine, moved with it and still naming the VM's uid,
  could be found under its new key and deleted, and with it its root disk.

Some things a user sees do change with the project, and cannot be kept:
a machine's internal DNS name, `<name>.<project>.hangar.internal`; its
addresses, as a network belongs to one project and its IPAM with it
(`docs/decisions/networking.md`); and a public endpoint's hostname,
`<endpoint>-<project>.hangarlab.dev`, which is claimed for good for the
project and name that made it (`docs/decisions/public-endpoints.md`).
Sealed data is bound to its project too: a Secret's data and a VM's TPM key
are sealed with `secrets.Object(project, name, uid)` as their associated
data (`docs/decisions/secrets.md`, `docs/decisions/vm-tpm.md`).

## Decision

- **A move takes a set of objects from one project to another of the same
  tenant, in one write.** `MoveService.Move` (tenancy group) names the
  source and target projects, the objects by kind and name, how each
  machine interface and each network of a FileShare lands in the target
  (`interfaces` and `file_share_networks`, below), and whether to recreate
  dependents. The kinds that move are VirtualMachine and Container, with
  the Machine each owns, Disk and FileShare. Moving between tenants is not
  offered: quota, billing and every grant are the tenant's, and the
  question of who may give a resource away to another tenant is not one
  this answers.
- **Machines move stopped.** Every VirtualMachine and Container in the set
  must ask to be stopped, and its Machine must have been reported stopped
  (phase `STOPPED` or `FAILED`) at its current generation, as a custom
  image's source must be (`docs/decisions/custom-images.md`). A move does
  not stop anything itself. A running VM's interfaces, TPM state and open
  files would all change under it.
- **A move keeps every moved object's uid.** The volumes, the VM's
  directory and its logs stay as they are, and nothing is copied on the
  node. `metadata.project` changes, and the name stays: a move never
  renames (below). `generation` and `resource_version` go on as for any
  write; `create_time` is kept.
- **The set must be closed.** The apiserver refuses a set, naming what is
  missing, unless both hold: every Disk and FileShare a machine in the set
  uses (its root disk, `disks`, `file_shares`, a container's `volumes`) is
  in the set; and every machine that uses a Disk or FileShare in the set
  (the containers, VMs and Machines declaring a FileShare, those being
  deleted included, rather than its `status.users`, which lags them; the
  machines listing a Disk) is in the set. An object a moved object owns (a VM's
  Machine, its `<vm>-root` Disk, a container's port endpoints, a
  FileShare's server Machine) is in the set without being named.
  A CustomImage is not moved and does not need to be. A Disk made from one
  moves, and keeps naming the image in the project it was made in:
  admission holds `spec.source.image.project` to the disk's own project
  only on create or when the source changes, so the moved disk is applied
  as any other. Its volume needs neither: once made, it is the disk's, and
  the node finds the image's base by the uid it was stamped with.
- **Names in the target must be free.** An object of the same kind and name
  in the target project refuses the move, naming it. Renaming on the way is
  not offered: every reference among the moved objects is by name, and a
  rename would have to rewrite each of them.

### Identity: a move is an event of its own

- **The store gains a move.** `store.Tx` gains `Move(from Key, to Key, data
  []byte, expected int64)`: the object at `from` goes, and `data` is stored
  at `to`, at one revision; `from` and `to` differ only in project, and a
  move to a key that is taken fails with `ErrExists`. It writes one event,
  `EventMoved`, whose `Object` is the object at its new key and whose
  `From` is the old key. A watch of every project sees it once; a watch of
  one project sees it if either key is in that project. `storetest` holds
  every backend to this, as it does to the rest of the contract.
- **The API's watch says so too.** `hangar.meta.v1.EventType` gains
  `EVENT_TYPE_MOVED`, and each kind's watch response gains
  `previous_project`. A watch request gains `moves`: a client that sets it
  is sent MOVED; one that does not is sent DELETED at the old key, with
  the object as it was, and ADDED at the new one, which is what an older
  CLI or console makes sense of. Each side is judged on its own data, by
  the caller's grants and the selector. A watch that sets `moves` is sent
  MOVED when either side is in its project (or it watches every project)
  and the caller may read both sides, so a watch of one project sees an
  object leave for, or arrive from, another as a move. If the caller may
  read one side alone, the watch gets only that side's event, DELETED or
  ADDED, if that side is in its project; a move never shows the caller a
  side it may not read. Without `moves`, a watch gets DELETED and ADDED
  for the sides in its project that the caller may read. The events share
  the move's revision, so a client that resumes from a DELETED's revision
  misses the ADDED; a client that resumes asks for moves. Every
  watch inside Hangar sets it: the controllers' `controller.APISource`,
  the node's, the edge's, the authorizer's cache and the garbage
  collector.
- **Nothing that reads a MOVED takes it for a deletion.** That is the
  point of an event of its own: a move is never one of the events a
  consumer already acts on, so one that does not know about moves does
  nothing with it, rather than the wrong thing. golangci's `exhaustive`
  linter holds every switch marked `//exhaustive:enforce` to every value of
  its enum, and each switch over `store.EventType` or `metav1.EventType` is
  so marked, so one that leaves MOVED out fails `make check`.
  What each does:
  - The garbage collector moves the object's key in its owner index and
    collects nothing: the uid still lives. On the new key it checks owners
    as for a created object, so an object moved without its owner is
    collected, which the closed set prevents in the first place.
  - A controller is queued for both keys. Reconciling the old one finds
    nothing, which every reconcile already reads as nothing to do.
  - The node keeps per-key state (a machine's CPU credits, its memory
    share) under the new key, and reads the rest back by uid as before.
  - `hangar wait`, and `hangar start` and `stop` with `--wait`, end with
    exit code 6 and say which project the object moved to, if the caller
    may read that project: it met neither the condition waited for nor
    `--for=delete`. A caller who may read only the project the object left
    is sent DELETED, as above, and the wait sees the object deleted.
  - The billing meter reads each minute's project, and an hour folded
    keeps a row for each project the object was in during it.
- **The node's sweep decides a uid is gone at one revision.** Before it
  removes anything of a uid it did not see, it confirms the uid is gone
  through a read at a single revision of the store. This is needed with or
  without moves being events of their own: the sweep's lists are paged, and
  their pages read at different revisions.
- **Owner references follow the move.** A reference that names a moved
  object's project (`ownerReferences[].project`) is rewritten to the
  target in the same write; one that leaves the project empty already means
  the object's own.

Not a delete and a create in one transaction, with guards in the garbage
collector and the sweep: that is less to change today, and every watcher
already understands it. But from the events alone a move would look like a
deletion, and the next code that cleans up after a deleted uid would destroy
a moved object's data without anything telling its author to check.

### What the move rewrites

- **Interfaces land on networks of the target.** For each interface the
  request names a network of the target project (`default` when unnamed)
  and its security groups (that network's `default` when unnamed). The
  machine gets an IPv4 address from the target network's IPAM. It keeps its
  public IPv6 /128, which is of its node's prefix and of no network or
  project (`docs/decisions/networking.md`). `aliases` are kept, and must be
  free in the target network as on any apply. The machine's network
  namespace and taps are the target network's: the node makes them at its
  next start, and the sweep removes the source network's namespace once
  nothing uses it.
- **A VM's TPM key is sealed again for its new key** in the same write. The
  apiserver opens it with the old object's associated data and seals it with
  the new one's, under the current KEK. `Keyring.Rewrap` cannot: the data,
  not only its data key, is sealed for the object.
- **Secrets a container names are copied, not moved.** A container's
  `image_pull_secrets`, `tailscale` auth key, `secrets` and env vars'
  `secret_key_ref` name Secrets of its project, which other containers
  there may name too. Each is made in the target with a uid of its own, its
  data sealed for its new key. One the target already has of the same name
  is used if its data is the same, and refuses the move if not. The source
  keeps its Secrets. A Secret the container's processes read needs
  `secrets.secrets.use` in the target, as applying the container there
  would (`workload-secrets.md`).
- **A FileShare's server joins the target's networks.** The share keeps its
  zvol and its node (`status.node` never changes,
  `docs/decisions/file-shares.md`); its `networks` are mapped as a machine's
  interfaces are, and its server gets an address on each. A container in
  the set is told its share's new address at its next start. A VM mounts a
  share itself, by address, so its guest's fstab names the old one until
  the user changes it: the platform cannot, and the preview says so for
  each such VM. The request's `file_share_networks` names, for a network
  the share is on in the source, the target's network it lands on;
  `default` when unnamed, as for an interface. No two of its networks may
  land on one, nor on networks whose ranges overlap, as on any apply. Each
  machine in the set mounts the share from the network its own interface
  lands on, so that must be one the share lands on, or the move is
  refused saying which entry to give. The share and its server move in one
  write: the node serves a server only for a share of its own project that
  owns it.
- **Things that point at a moved machine** are refused unless the request
  asks to recreate them (`recreate_dependents`, `--recreate-dependents` in
  the CLI), and then:
  - An Address moves with its machine and keeps its /128.
  - A PortForward moves with its machine and keeps its port.
  - A PublicEndpoint is made again in the target, which gives it a new
    hostname, `<endpoint>-<target>.hangarlab.dev`. The old one stays claimed
    for the source project and the endpoint's name, so the old URL stops
    working for good. A hostname under a custom domain is kept only if the
    CustomDomain's `spec.projects` lists the target; otherwise the move is
    refused, naming it.
  - An EndpointService or NetworkEndpoint refuses the move whatever the
    request asks: each joins networks of its project by a label selector,
    and what that selects in the target is a question for the user.
  - One being deleted refuses the move until it is gone, and so does one
    being rebound across it: its status names a machine on one side of the
    move while it points at something on the other, and the node finds
    each by its project.

### Who may move, and what it counts against

- **The caller needs delete on each object in the source and apply on each
  in the target**, of the object's own kind: what removing it from one and
  making it in the other would need. Each Secret a moved container names
  needs get on Secrets in the source and apply on them in the target,
  whether or not the source has it: a preview says whether it exists and
  whether its data equals the target's, which a caller who may not read
  it could otherwise learn by guessing. A recreated dependent needs the
  same pair for its own kind.
- **Quota is the tenant's, and a move within it changes no total.** The
  target project's own `spec.limits`, if any, are checked as for an apply,
  counting what arrives; the source's go down by as much.
- **It is one write.** The checks, the IPAM allocations and every object
  written run under the apiserver's `ipam`, `attach`, `addressBinding`,
  `portForwardPorts`, `customDomains` and quota locks, in that order, in one
  `store.Txn`: no Address, PortForward or endpoint with custom hostnames
  is made pointing at a machine between the check and the write. A move
  either happens whole or not at all, and the objects that moved say so in
  their events.
- **Billing follows the project at the minute.** The meter reads each
  project's objects every minute, so a moved object's minutes count toward
  its new project from the move on (`docs/decisions/billing.md`).

### Preview

- **A preview is the same call with `validate_only`.** It runs every check
  and returns, instead of writing, the list of what will change, each item
  with its old and new value where it has one:
  - each machine's IPv4 and IPv6 addresses, and its DNS names;
  - each PublicEndpoint's old and new URL, the old one said to stop working
    for good;
  - each FileShare's server addresses, and for each VM that mounts it, that
    the guest's fstab must be changed by hand;
  - each Secret copied, and whether an existing one is used;
  - each sealed key sealed again;
  - each dependent recreated, and each refusal, with what to do about it.
- **The list is structured, so a client renders it without parsing
  words.** Each change has a `type`: CHANGED (old value becomes new),
  KEPT (stays, where the user may expect it to change: a machine's IPv6
  address, a tailnet node, a custom hostname, and an IPv4 address or a
  share's mount address the target happens to give again), MOVES_WITH (the object
  itself moves, from project to project), and for a Secret a container
  names, COPIED, REUSED (the target's of that name is used) or MISSING
  (neither project has it). Every moved object has one MOVES_WITH change,
  a named Disk too. An object that moves without being named (a machine's
  Machine, a VM's root disk, a container's endpoints, a share's server, a
  dependent) and a Secret copied carry the named object they come with as
  their `owner`. `action_required` marks exactly what the user must do by
  hand: a VM's fstab for a moved FileShare whose address changes, and
  each endpoint's old URL, which stops working for good, so links and
  users must change. A VM's new IPv4 address is not: most guests take it
  from DHCP, and its note says to change it in a guest that sets its own. The changes come grouped by
  named object, in the order the request names them, each followed by
  those of what it owns, and within one object in a fixed order, its
  MOVES_WITH first. A refusal says what to do in words a CLI flag and a
  console field both fit ("name another network for eth0", "ask to move
  the machine's dependents with it"), never a request field's name.
- **What the preview shows is what the move does.** A preview runs the
  move's own transaction to the end, writes included, and ends it without
  them, so it cannot say anything the move would not do. It returns a
  digest of every object the move reads, in both projects, and a move may
  name it: one that does is refused if the digest differs, and the client
  previews again. An object counts by all but its status, and of its
  status only the fields the move decides by, which `decidedStatus` in
  `internal/apiserver/move.go` lists beside where each is read: a
  Machine's phase and observed generation; what an Address, PortForward,
  PublicEndpoint or EndpointService is bound to, and an Address's IPv6
  address and a PortForward's port and node; a NetworkEndpoint's IPv4
  address, which no machine may be given; a FileShare's node, addresses
  and size; a Disk's size and a Container's grown disk; a CustomImage's
  Snapshotted and Ready conditions and its sizes. A controller reporting
  anything else between the preview and the move, such as a condition or
  a CustomDomain becoming verified, which decides where an endpoint serves
  but not what a move does, does not make the preview stale. A few reads
  are of nothing the digest covers: the IPv6 addresses and endpoint
  hostnames of other projects, hostname claims, and the
  tenant's billing type. Each can only add a refusal, so a change in one
  refuses the move rather than making it do other than its preview said.
  A store revision would not do:
  an object deleted since, which can free the address the preview drew,
  leaves no revision behind. `hangar move` previews first and asks before
  it moves; the console shows the same list. How clearly the list says
  what changes is part of what makes this done, not a polish to come
  later.

## Consequences

- Every watch consumer has to handle MOVED, including ones added later.
  `docs/checklists/new-controller.md` gains the question.
- The wire watch gains an enum value and a field. A client that does not
  ask for moves sees what it would understand anyway, so no older CLI or
  console breaks; `buf breaking` at WIRE_JSON allows both additions.
- The node's sweep reads at one revision before it removes anything,
  which also closes the same gap for objects that never move.
- A stopped machine keeps its taps, but not one on a network its spec no
  longer puts it on, whether a move took it to another project's networks
  or an interface was given another network: the node removes those, and
  the address bound there, when it reconciles the stopped machine, not at
  its next start. The address is then free for another machine, and the
  network leaves the host with its last machine.
- A moved machine's DNS names, addresses and public hostname change, and a
  VM's guest has to be told about a FileShare's new address. The preview
  is how a user learns this before it happens.
- Nothing is copied on the node, so a move takes as long as one write,
  whatever the disks hold.
- The work lands as a stack: this document; the store's move and the API's
  core for VMs and Disks; the node's and the controllers' handling of
  MOVED and the sweep's read at one revision, with a testbed run of a VM
  that moves and boots with its data; Containers and Secrets; FileShares;
  dependents; and `hangar move` with the console.

## Rollout

- MoveService was served only with `--enable-project-move` until the
  garbage collector and the node agent handled MOVED: before then, a move
  could delete what it moved, as "Context" says. The flag went once they
  did: every apiserver serves MoveService. What shows a move deletes
  nothing it moved is #300's tests against the paging hazard: the store's
  Snapshot contract (`internal/store/storetest`, `Snapshot` and
  `ListSnapshot`), and `TestASweepKeepsWhatMovesWhileItReads` and
  `TestASweepKeepsTheBaseOfADiskStillToBeMade` (`internal/node`).
  `TestAStoppedVMMovesToAnotherProject` (`test/testbed/flow`) is the smoke
  test on a real host: a stopped VM with a TPM and a second Disk, moved,
  keeps its volumes and TPM state over the agent's sweeps, leaves its old
  project's network, and boots in its new project with both disks' data
  and its TPM's, at the addresses and names the preview said.
  `TestAFileShareMovesToAnotherProject` is its FileShares' twin: a share
  keeps its zvol over the sweeps, is served in its new project at the
  address the preview said, and a container and a VM moved with it read
  its file there, the VM by the new address alone.
  `TestAVMMovesWithItsDependents` moves a stopped VM with an Address, a
  PortForward and a PublicEndpoint: started in its new project, it is
  reached from outside the host at the Address's IPv6 address and at the
  same forwarded port, and through the testbed's edge at the endpoint's
  new hostname, and the old hostname is no longer served.
