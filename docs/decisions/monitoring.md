# Monitoring: Prometheus on the host, alerts to Telegram, no tenant in a label

Status: accepted, 2026-10; the platform's logs (Loki, Alloy, Grafana) added
2026-11.

## Context

Hangar runs on one host (`ovh-sgp02-01`) that one operator runs, and friends
use it (M4). Until now nothing watched it: the services log to journald,
systemd restarts them, and `deploy/host/verify.sh` checks the host only when
someone runs it. Nothing tells the operator that a disk is filling, an md
mirror has degraded, a certificate is not renewing, the node agent has stopped
reporting, or the API is failing.

The signals Hangar already has: the apiserver's `GET /healthz` (`ok`, no
dependency checks); a Node's `Ready` condition, which the apiserver turns
Unknown when reports stop (`node.proto`); a Machine's phase and its
`MachineReady` reason (`internal/computeapi`); and the edge's certificate and
`/healthz` checks in `85-edge.sh`, run only by `verify.sh`. No status carries a
restart count.

## Decision

- **What is watched.** Four layers:
  - reachability: the API and console over HTTPS, `/healthz`, days left on
    each certificate;
  - the host: CPU, memory, swap, load; each ZFS pool's health, space and
    scrub errors, and `hangar/images` against its quota; the md mirror swap
    is on (`20-swap-raid.sh`); each NVMe disk's SMART health, wear, media
    errors and temperature; time sync;
  - the platform's services: each `hangar-*` unit up and how often it
    restarts; the API's request rate, errors and latency; each Node's
    `Ready`; the edge's requests and errors; the node tunnel;
  - tenants' machines, counted, never named: machines by phase and reason,
    and machines in a crash loop.
- **Alerts are for what the platform did, never for what a tenant's program
  did.** A machine blocked for a reason only the platform causes
  (`DiskFailed`, `NetworkFailed`, a file share's server refusing its export
  `ExportFailed`, …) alerts, and so does a container waiting for its file
  shares' servers (`FileShareNotReady`), past half an hour rather than a
  quarter, as it waits seconds at every boot. A tenant's `Exited`,
  `BootFailed` or crash loop is recorded and shown to the operator but
  alerts no one.
- **Prometheus and Alertmanager on the host.** Collected by
  `node_exporter` (zfs, mdadm, systemd, hwmon collectors), `smartctl_exporter`
  and the services' own `/metrics`. Prometheus keeps 30 days. Every one of
  them listens on loopback only, so the host firewall stays at 22, 80 and 443
  (`front-door.md`). Ad hoc queries use Prometheus's own UI or Grafana
  (below) through an ssh tunnel; the fixed view for whoever runs the
  platform is the console (below).
- **The platform's logs in Loki, shown by Grafana, for the operator.** The
  apiserver writes one access line per Connect call as it ends: the
  procedure, its code and duration, the principal, the project and its
  tenant (a project's or tenant's own calls name it), and the client's
  address. Sign-in's calls and those refused for their credentials have
  no principal. Alloy ships the journal of
  `hangar-apiserver`, `hangar-node` and `hangar-edge` (never a VM's unit) to
  Loki, which keeps 90 days on a dataset of its own; Grafana shows Loki and
  Prometheus. All three are on loopback, installed and checked like the
  rest (`deploy/host/steps/92-logs.sh`). Alloy also ships the host's own
  security record: `ssh` and `systemd-logind`, and, by their syslog
  identifier whatever unit runs them, `sudo`, `su`, the account tools
  (`useradd`, `passwd`, …) and the kernel, each labelled with that
  identifier as its unit. These lines name the operator's own commands and
  the addresses that try to log in to the host; they are the operator's,
  kept as long as the rest. Not `hangar-bootstrap`, whose output carries the
  diff of every file it writes. The journal itself is on disk
  (`Storage=persistent`, at most 16G), so a reboot no longer loses it and the
  access lines no longer push the rest out within a day. All of it stays on
  the host: a root on the host can still erase it, Loki's copy included,
  which only shipping it off the host as it is written would prevent
  (Consequences). This is the operator's ad hoc view
  of who uses the platform and how, live and over the last months: queries
  that change with the question, which the console's fixed queries would
  make a proto change each. Only the control plane is logged: what reaches
  a tenant's public endpoint through the edge (its visitors' addresses, its
  paths) is not, so the host keeps nothing of third parties. Grafana has no
  anonymous access; its admin password is a file on the host. A view for
  tenants of their own use is not this path (Consequences).
- **Installed like the rest of the host.** Each binary is pinned by version
  and sha256 in `deploy/host/versions.env`, as Cloud Hypervisor is, and
  installed by a step of `deploy/host` that `verify.sh` checks: never from
  apt, whose builds lag and sit outside main. The alerting rules are files
  in the repo, checked by `promtool` in CI.
- **Alerts go to one private Telegram chat.** Two severities: `critical` is
  sent at once (a service down, a pool or mirror degraded, a disk failing, a
  filesystem nearly full, a machine the platform has kept from running for a
  quarter of an hour); `warning` is held to one daily window and sent as
  one message (a certificate under 14 days, wear rising). The bot token is
  a file Alertmanager reads (`bot_token_file`), installed from the vault
  like the host's other secrets; the chat id is in the host env file.
- **Shaped for more hosts, collected on one.** Every series a host's
  Prometheus scrapes from that host carries its Node's name as `node`; the
  apiserver's are the platform's and name each node themselves.
  `MonitoringService` answers the host layer per node, and a series names
  the node it is for. How several hosts' series are brought together, and
  how their alerts are kept from repeating, is decided when a second host
  comes: it reopens "loopback only".
- **No outside watcher, for now.** Nothing off the host checks it, so the
  host going down, losing its network, or its monitoring stopping alerts no
  one. The owner accepts this for M4. Alertmanager carries an always-firing
  `Watchdog` alert with no receiver yet, so adding a dead man's switch
  (healthchecks.io or alike) later is one receiver.
- **Hangar's services serve `/metrics` on a listener of their own.**
  `hangar-apiserver`, `hangar-node` and `hangar-edge` each take
  `--metrics-listen`, which must be a loopback address, and serve only
  `/metrics` there, with `prometheus/client_golang`: never on the API's mux,
  so no route change can carry it through the front door. A Prometheus
  cannot scrape a unix socket, hence loopback TCP.
- **No tenant in a label, in Prometheus or in Loki.** A metric's labels,
  and a Loki stream's, hold only values the platform defines and bounds: a procedure, a code, a phase, a reason, a service, the
  control plane or the endpoints, a node's name, a certificate's name in the
  edge's configuration. Never a tenant, project, machine or
  endpoint name, a uid, a hostname, an address, or an email. Metrics then
  carry nothing of a tenant's, and tenants cannot grow the series by making
  names. A node's name may look like a hostname, but it is the platform's
  own: the operator gives it (`--node-name`), one per host, so it carries
  nothing of a tenant's and grows only with the hosts; each Node's `Ready`
  needs it. A test holds every registered metric to this. An alert that counts
  machines says how to list them (`sudo hangar --context local get …` on the
  admin socket) instead of naming them. A log line may name a tenant, a
  project or a person in its text, as the access lines do; Loki's streams
  are labelled with the unit and the node, and with the `job` and
  `service_name` Alloy and Loki add of their own, never with what a line
  says, and a query takes the rest
  from the line (`| logfmt`). `tools/check-logs.sh` holds Alloy's
  configuration to this.
- **The console shows the operator a fixed view, through the API.** A
  platform-level `MonitoringService` in the apiserver answers with typed,
  fixed queries: an overview (each layer's state now), named series over a
  range (the PromQL lives in the apiserver, the name is an enum), and the
  alerts firing (from Alertmanager). It needs `platform.monitoring.read`,
  which `platform.root` and `platform.sponsor` hold (`tenancy-and-iam.md`):
  nothing it answers is a tenant's. There is no PromQL passthrough: the
  browser cannot ask Prometheus anything the API does not name, and changing
  a query never changes the API. An alert names the node its `node` label
  names, empty for the platform's, and no other label. The console shows
  it on the platform's Overview and on each node's page, which only
  administrators and sponsors see (`console-design.md`).
- **What is placed on each node is counted by the apiserver, not by the
  browser.** `ListNodeUsage`, under the same permission, answers each Node's
  machines counted and their vCPUs, memory and disk summed, with the Disks
  and FileShares placed there, as the scheduler counts them: a machine its
  node has stopped counts among the machines and holds its disk, not its
  vCPUs or memory, and those are counted apart, with the memory they take
  back if started (`machine-model.md`). It reads the
  store, not Prometheus, so it answers while Prometheus is down, and it
  names no machine: whoever reads the Nodes pages needs no
  `compute.machines.list` across every project, which would hand them each
  machine's spec. The apiserver reaches Prometheus and
  Alertmanager at `--prometheus-url` and `--alertmanager-url`, which must be
  loopback, with a bounded time and answer size; without them, or when they
  do not answer, the calls fail with `Unavailable`.

## Consequences

- An outage of the whole host is noticed by its users first, until a dead
  man's switch is added.
- Telling which machines an alert counts takes the admin socket.
- A new graph in the console is a change to the proto and the apiserver;
  a new view in Grafana is a query, or a dashboard in
  `deploy/host/monitoring/grafana/`.
- The host keeps 90 days of who called the API, on what and from where.
  It is the operator's to read, by ssh alone; telling users so is the
  operator's too.
- **The logs prove nothing after a root compromise.** The journal and Loki
  are on the host they record, so whoever gains root there can erase or
  rewrite both, and a quiet log after an incident is no evidence that
  nothing happened. Only lines shipped off the host as they are written
  survive that; doing so reopens "loopback only" and is decided when it is
  added.
- **Usage graphs for tenants are not on this path.** A tenant's machine
  numbers cannot go into Prometheus (no tenant in a label) nor into its
  status (`machine-placement.md`). They are a pipeline of their own: the
  node agent samples each VM's cgroup, and a container's guest agent its
  memory, and the apiserver reads them through the tunnel under the
  object's own get permission (`machine-usage.md`).
