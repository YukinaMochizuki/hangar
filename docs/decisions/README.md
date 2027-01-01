# Decisions

One file per decision: the context that forced it, what was decided, and what
follows from it. Read the relevant one before proposing to change something it
covers; if the context has genuinely changed, update the file in the same PR as
the change.

| File | Decision |
|---|---|
| `monorepo.md` | Everything in one repo and one Go module |
| `machine-model.md` | Containers and VMs are both microVMs; one internal `Machine` |
| `machine-placement.md` | A container's or VM's status carries its node's `Placement`, the host's hardware and nothing of its load |
| `storage-zfs.md` | ZFS zvols for machine disks, NFS for shared files, no virtio-fs |
| `file-shares.md` | `FileShare`: NFSv4.2 served by a server microVM per share from its own zvol, on one to eight networks; only declaring machines mount it, and the server can only reply |
| `container-volumes.md` | A container mounts Disks as volumes in Compose's long syntax, formatted and filled from the image in the guest; a Disk's status says what it is used as |
| `vm-images.md` | A platform catalogue of disk images, fetched by URL and sha256 and written raw onto a base |
| `custom-images.md` | `CustomImage`: a project's own disk image, captured from a stopped Disk as an independent copy on its node, held to the tenant's disk quota by what it holds |
| `disk-autogrow.md` | A container's root disk, and a Disk it mounts, may grow by itself as it fills, while it runs, up to a max; each step is granted within quota and the node's room and recorded in its status, never its spec |
| `memory-pool.md` | A tenant's machines may share its plan's memory as a pool, never another tenant's: each with `memory_reserved` set aside for it and `memory` as its limit, the plan's `memory_limit_percent` capping their memory, the scheduler holding a pool once per node, a pooled machine billed its reservation |
| `cpu-pool.md` | A tenant's machines may share its plan's CPUs as a pool: their vCPUs adding up to the plan's `cpu_limit_percent` of its `cpu`, the node holding them to its `cpu` together, idle CPUs or not; no CPU reserved per machine, billing unchanged |
| `cpu-credits.md` | A PAY_AS_YOU_GO tenant's machine may be burstable, at a baseline of 20 or 40% of each vCPU: it earns CPU credits below it and spends them above it, its node holding it to the baseline once they are spent; at most 10 of a tenant's machines get launch credits in 24 hours, as the apiserver decides; the node keeps the ledger and checkpoints it in the Machine's status; its vCPUs are billed at its tier's price |
| `machine-sizes.md` | A machine's shape is held to rules (256Mi steps of memory, 512Mi to 8Gi of it per vCPU, a disk of 2Gi or more); `MachineSize`s are the administrator's presets, read by all, never recorded on a machine |
| `api-versioning.md` | Proto packages and `apiVersion` are per group, mapped 1:1 |
| `api-rpc-shape.md` | One typed service per kind, buf STANDARD request/response wrappers |
| `apply-semantics.md` | Apply replaces the spec; field ownership; status subresource |
| `resource-codegen.md` | Resources are declared in proto; codegen and a test do the rest |
| `api-schema.md` | `DiscoveryService` serves the kinds and each kind's JSON Schema, generated from proto with its comments, docs named in them as links at the server's revision; `hangar api-resources` and `hangar explain` read it |
| `sqlite-store.md` | SQLite with a global revision and a replayable event log |
| `buf-breaking-wire-json.md` | WIRE_JSON breaking checks are enforced even in alpha |
| `tenancy-and-iam.md` | Tenant and Project; permissions, roles and bindings |
| `project-move.md` | Stopped VMs and Containers, Disks and FileShares move to another project of the tenant in one write, keeping their uids; the store and the watch say MOVED, never a delete and a create; addresses, DNS names and public hostnames change, sealed data is sealed again, and a preview says all of it first |
| `billing.md` | A tenant's `BillingAccount` is fixed or pay-as-you-go; the apiserver meters what it holds each minute into a table of its own, a `PriceList` rates it, and a `Statement` is made per period of whole months; payment is recorded by root, not collected |
| `authentication.md` | Sign-in through Google and Hangar's own sessions and tokens for people and agents; peer credentials for the node, the edge and root on the host |
| `cloudflare-setup.md` | Cloudflare is DNS alone: DNS-only records at the host, converged by `hangar-cloudflare`, which changes only what its state file records |
| `networking.md` | Per-network namespaces, security groups, routed IPv6; networks reach only the front door's ports of the host |
| `routed-networks.md` | A ROUTED `Network` holds a company network's IPv4 with no NAT, drawn from an administrator's `IPv4Pool`, which says how the company reaches it (a static route to one node, or proxy ARP) and which tenants may draw from it; routed machines run on the pool's nodes, and root's rules stay bounded by the pools |
| `streaming-transport.md` | Bidirectional streams over WebSocket |
| `testing-strategy.md` | Test layers, fakes held honest by conformance tests, a disposable testbed |
| `node-agent.md` | The node agent keeps no state, reads the host back, and sweeps what nothing accounts for |
| `guest-agent.md` | hangar-init: PID 1 from the initramfs, a boot disk, Connect over vsock, a framed console |
| `node-tunnel.md` | The apiserver calls a node over a tunnel the node opens; a container's logs are one stream across its boots; an exec runs as `docker exec` does, as long as its call |
| `guest-kernel.md` | One platform guest kernel and initramfs for containers: LTS only, allnoconfig + fragment, no modules, `quiet` |
| `vm-boot.md` | Virtual machines boot their image's own kernel through EDK2 firmware; serial console as log, power button to stop, no restart policy |
| `container-tailscale.md` | A container joins a tailnet with one spec field, and joins or leaves while it runs, never restarted: hangar-init runs tailscaled from a read-only disk every container gets, splits DNS itself, keeps the node's state on the root disk, and gets the auth key over the guest agent only when it asks for one |
| `secrets.md` | Secrets are write-only and sealed at rest under a KEK file; nodes get a login per pull; a private image is shared only after the machine's own resolve |
| `workload-secrets.md` | An `opaque` Secret a workload reads: a container's at `/run/secrets` on hangar-init's tmpfs or as env, handed over the guest agent at each boot and rotated in place for files; a VM's from its network's metadata service behind a header; naming one needs `secrets.secrets.use`, and a project is the boundary of its values |
| `vm-tpm.md` | A VM's TPM 2.0: `spec.tpm` set at creation only, swtpm built by Hangar in the VM's unit as its user, the state the VM's alone, encrypted with a key sealed under the KEK and given to its node per start; no measured boot |
| `pci-passthrough.md` | An administrator offers a host's PCI device, such as a graphics card, by name, and gives it whole to one VM, which keeps it while stopped; `vfio-pci` has it from boot, all the VM's memory is reserved, and a VM whose device cannot be used waits and says why |
| `serial-console.md` | A VM's serial console is interactive: its helper, as the VM's user, is Cloud Hypervisor's one serial client, logs as before, keeps the screen, and serves clients, many watching and one typing |
| `vm-ssh.md` | `hangar ssh`: minutes-long certificates of one platform CA for the VM's uid, over a WebSocket to port 22 from the network's gateway |
| `front-door.md` | `hangar-edge` is the only listener on :443 and :80, bound by systemd, with certificates over ACME DNS-01; routes by Host to the API, the console and the endpoints; per-client limits; a host firewall that opens 22, 80 and 443 alone |
| `endpoint-services.md` | `EndpointService` and `NetworkEndpoint`: one port of a machine reached from other networks of its project at an address of each one's own range, NATed through the host in three layers, the networks chosen by a label selector and judged by the producer's security groups |
| `port-forward.md` | `:portforward`: a WebSocket to any TCP port of a container or VM through the API, gated by `compute.machines.portforward`; a socket mark lets the node's dial past security groups, and nothing else |
| `public-endpoints.md` | `PublicEndpoint`: `<endpoint>-<project>.hangarlab.dev`, claimed for good; an unprivileged `hangar-edge` signs private ones' callers in itself and reaches machines through the node's dial socket |
| `machine-usage.md` | A Container's or VirtualMachine's CPU and memory over the last hour: its node samples its unit's cgroup every 10 s, and a container's guest its memory, keeps a point a minute in memory alone, and the apiserver reads it through the tunnel under the object's get permission |
| `project-usage.md` | A project's usage over the last hour: each node adds up its machines' CPU, memory, disk and network rates, pressure and disk space as it samples them, and keeps the totals after a machine is gone, each saying how many machines it leaves out; one call answers it from every node, and a watch every 10 s, or 2 s in a project a platform administrator allows |
| `monitoring.md` | Prometheus and Alertmanager on the host, on loopback; alerts to one Telegram chat; services serve `/metrics` on a loopback listener of their own with no tenant in a label; the console shows the operator fixed queries through `MonitoringService` |
| `console-design.md` | The web console: its look, gating by `WhoAmI`, the session cookie and the Origin check as its only credential and CSRF defence, a strict CSP, and its files shipped in the release and served by `hangar-edge` |
