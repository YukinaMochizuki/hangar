# hangar-init: PID 1 and agent of every container's guest

Status: accepted, 2026-10.

## Context

A container is an OCI image booted as the root disk of a microVM (see
`machine-model.md`). Something in the guest must mount that disk, set up the
network, run the image's process, and answer the node: whether the guest is
up, and later exec, logs, and snapshot hooks. Images are the user's, so
nothing may be installed into them, and the node is stateless and may be
down at any moment (`node-agent.md`), so a guest must not need it to boot or
to boot again. The one exception is a container that uses Secrets, whose
values never go on its boot disk: it waits for them from the node at each
boot (`workload-secrets.md`).

## Decision

- **hangar-init comes in the platform's initramfs**, built and shipped with
  the guest kernel, holding nothing else but a static `mke2fs` for the
  container's volumes (`container-volumes.md`). It mounts the root disk
  (`/dev/vda`), switches to it, and stays PID 1. Images are never modified;
  upgrading the agent means a new initramfs.
- **What to run comes on a boot disk** (`/dev/vdb`, `internal/guest/bootdisk`):
  a `hangar.guest.v1.BootConfig` with the process (args, env, working
  directory, user), the interfaces by MAC, the hostname and the resolvers.
  The guest needs nothing else, so it boots again, after a crash or a
  restore, without the node. Not the kernel command line, which is short and
  readable by any process in the guest; not files written into the image.
- **A Shared container of a memory pool waits for its boot balloon**
  (`memory-pool.md`): its boot disk says the memory it boots with
  (`boot_memory_mib`), its reservation, which its balloon, inflated by the
  guest's driver as it boots, leaves it, and hangar-init reads MemTotal every
  50 ms until it is down to that and 64 MiB, before the network, the volumes
  and the process: nothing the container does can take more memory first.
  The driver takes some seconds (3.9 to 5.7 s on a testbed for 3 GiB of a
  4 GiB guest); past 15 s hangar-init goes on all the same, saying so on the
  console, and says how long it waited either way. Any other machine's boot
  disk has no such memory, and it never waits. A firmware VM's operating
  system is its own, and does not wait.
- **A container's volumes are mounted before the switch to the root
  disk**, from the list the boot disk holds: a blank one formatted, a new
  one copied into from the image, as `container-volumes.md` says. The
  network comes up first, since a FileShare's volume is mounted over it,
  as the NFS client the machine's uid names (`file-shares.md`).
- **A boot disk naming a FileShare's server makes hangar-init that
  server** instead of a container's PID 1 (`file-shares.md`).
- **The agent speaks Connect over vsock**, port 1024, with the service in
  `proto/hangar/guest/v1`. It is internal but versioned with buf breaking,
  since a guest keeps the hangar-init it booted with while the node is
  upgraded. The node reaches it through Cloud Hypervisor's hybrid vsock
  socket (`internal/node/driver/chguest`). An exec lasts until the process
  ends and the caller has closed its side; if the caller goes away first,
  the process group is killed. Stdin is queued in the guest, so a signal
  or a resize is not held up behind input the process has yet to read. Past
  4 MiB queued the caller waits, its signals with it, as over ssh: stdin is
  never dropped, since a pipe's must arrive whole.
- **The agent serves the host alone.** A container's `USER` is a privilege
  boundary inside the guest, as it is under Docker: a process running as
  `nobody` must not become root in its own guest. The agent would be the
  way around it, since Exec runs as whatever user its caller names, and
  Stop and SetIPv6 act on the whole guest. So there are two layers, each
  enough on its own:
  - hangar-init answers only connections whose peer is the host, CID 2
    (`VMADDR_CID_HOST`), and closes any other before reading from it
    (`internal/guest/agent` `HostOnly`), logging refusals at most once a
    minute;
  - the guest kernel has no vsock loopback (`CONFIG_VSOCKETS_LOOPBACK` off,
    `docs/decisions/guest-kernel.md`), so no process in the guest can
    connect to a vsock port of its own guest at all, through CID 1 or the
    guest's own CID. One connecting to CID 2 reaches the host, never the
    agent.

  Both exist because each can be lost without anyone noticing: the kernel's
  is a config line a fragment change, a kernel bump or another kernel (as
  the testbed can boot) undoes, and it covers every vsock listener the
  guest will ever have, not only this one; the agent's holds whatever
  kernel the guest boots, and depends only on the peer address the kernel
  reports, which no unprivileged process can choose. The testbed checks
  from a `USER nobody` container that nothing in the guest reaches the
  agent (`docs/runbook/testbed.md`); the agent's check has a unit test.
- **The node reads and grows the root filesystem through the agent.**
  `RootUsage` answers its size and use, in bytes and in inodes, as statfs
  gives them; `GrowRoot`
  grows the mounted ext4 to its device once the host has grown the device
  while the guest runs, as hangar-init does at every boot
  (`disk-autogrow.md`). A guest asserts its own usage: one that lies grows
  its own disk, within its own quota, and nothing else.
- **The node asks the agent what the guest uses of its memory.**
  `MemoryUsage` answers MemTotal and MemAvailable of `/proc/meminfo`, for a
  container's usage graph (`machine-usage.md`). Like the root's usage, it is
  what the guest asserts, and shown to its own tenant alone. `Stats` answers
  it together with how long the guest's tasks waited for CPU, memory and IO,
  and how full its filesystems are now (`project-usage.md`).
- **Output goes to the virtio console, framed** (`internal/guest/console`):
  every write of the container's stdout and stderr, hangar-init's own
  messages, and, last, how the process ended. Cloud Hypervisor hands the
  console to the VM's launcher, which keeps it in a file on the host
  (`node-agent.md`), so the logs and the exit code are there however the
  guest ended and whether or not the node was up. The console
  is a tty, so hangar-init sets it raw; nothing is written after the exit
  record. The kernel's own console stays on the serial port, quiet.
- **When the container's process ends, the guest powers off.** hangar-init
  records the exit, stops what is left, leaves the disk clean, and powers
  off; the host's restart policy decides whether it boots again. A restart
  is a fresh boot on the same root disk, as restarting a Docker container
  keeps its filesystem.
- **Stopping a container is docker stop** (`Stop`): hangar-init sends
  SIGTERM to the process group of the container's process, and SIGKILL to
  it once the grace period the node gives has passed, unless the process
  has ended; it then records the exit and powers off as when the process
  ends by itself. It answers once SIGTERM is sent; a stop asked for before
  the process starts applies as it starts. The node gives 10 seconds for
  now, and kills the VM if the guest is not off a few seconds after; a
  `stopGracePeriod` field may come later. A VM's launcher asks the same
  when the host shuts down (`node-agent.md`).
- **The platform provides `/etc/hostname`, `/etc/hosts` and
  `/etc/resolv.conf`** as Docker does: written to `/run/hangar` and mounted
  over the image's files, so the image's own are never written. The
  resolvers are those of the machine's networks, at their gateways
  (`networking.md`), as the boot disk lists them.
- **A container that joins a tailnet**, as it boots or later as the agent
  tells it (`SetTailnet`), has hangar-init run tailscaled beside its
  process, from a read-only disk of the platform's, and answer the DNS of
  its `/etc/resolv.conf` itself; the auth key comes through the agent,
  never the boot disk (`container-tailscale.md`).
- **A container that reads Secrets waits for them** (`workload-secrets.md`).
  Its boot disk names them (`secrets` and `secret_env`, names, keys,
  targets, owners and modes, never a value), and is written with its own
  magic, `HANGARBOOT2`: a hangar-init from before secrets, whose reader
  takes `HANGARBOOT1` alone, refuses such a disk, exits 255 and powers off,
  rather than run the process without its values. hangar-init serves the
  agent, then holds the process, saying so on the console, until
  `SetSecrets` has given every Secret and key the boot disk names; a stop
  asked for meanwhile ends the boot with the process never run. It writes
  the files onto a tmpfs of its own at `/run/secrets`, through a directory
  it opened before mounting that tmpfs again over itself read-only, so the
  container's processes that are not root read the files and cannot write
  them (root in the guest can unmount the read-only mount, as it can
  anything in its own guest), while hangar-init still can: each delivery,
  in as many `SetSecrets` calls as it takes, a new directory, `..data`
  swapped to it in one rename once its last call has come, the one before
  removed by the name hangar-init gave it (`internal/guest/secretfs`).
  The env values are
  set over the process's env, and an exec gets each it does not set itself.
  Later values rewrite the files and leave the env alone. `SecretsStatus`
  says whether the process started and the content HMAC each Secret's
  files and env hold. A guest answering neither, as an older hangar-init
  that somehow read the disk would, is stopped by the node and reported
  `GuestTooOld`; it boots again on the node's initramfs.
- **Cgroups are laid out for Docker in the guest**: hangar-init in `/agent`,
  everything it starts in `/workload`, with every controller enabled, since
  the root cgroup has no limits to give.
- **One reaper does all the reaping.** As PID 1, hangar-init inherits every
  orphan; one reaper collects every exit and hands each to whoever started
  that process (`internal/guest/supervise`). Nothing in hangar-init uses
  `os/exec`'s `Wait`, which would race it. Signals go to a process through
  its pidfd, never to a later one given the same pid.
- **No signal ends hangar-init.** Go's runtime exits on SIGTERM and its
  like, which would panic the kernel as PID 1, so hangar-init catches every
  signal and ignores it. Stopping a container is the node's to do, through
  the agent or the hypervisor.

## Consequences

- Everything a guest needs is on its two disks and in the initramfs, which
  is what makes a snapshot restore or a node restart harmless to it.
- Exit codes that never came from the process: 127 when its program is not
  found, 126 when it cannot be run, 255 when the guest could
  not boot it; hangar-init's console messages, or the exec's stderr, say
  why.
- **The guest is not trusted by the host.** Its root is the tenant's, who
  can replace the agent's answers or write their own frames to the console,
  forged exit records included. So the node bounds what it reads from a
  guest (each agent message to 1 MiB, the vsock handshake to a line and a
  deadline), reads the console as the tenant's data, and bounds the console
  file's size itself: Cloud Hypervisor does not. The exit code and the log
  are whatever the guest asserts: a guest forging records, or a header
  whose payload takes in hangar-init's exit record, sets its own exit code
  and garbles its own log, which harms only itself (`node-agent.md`).
- Root in a guest is not held back by any of this: it is the tenant's,
  can replace hangar-init's answers (above), and needs no agent to do what
  the agent does. The boundary is between users inside one guest; the one
  between the guest and the host is the hypervisor's
  (`docs/decisions/node-agent.md`).
- What needs root in the guest (mounting, switching root, the network) is
  exercised on the testbed (`docs/decisions/testing-strategy.md`, L4); the
  rest is tested in any workspace.
