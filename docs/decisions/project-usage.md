# A project's usage: totals kept on each node, apart from its machines'

Status: accepted, 2026-12.

## Context

A client that watches a project wants how busy it is, how that changed over
the last hour, and which machine is responsible
([hangar#354](https://github.com/YukinaMochizuki/hangar/issues/354)). A
machine's own usage (`machine-usage.md`) has its CPU and memory alone, and is
forgotten once the machine stops, so adding machines up loses what the gone
ones used.

## Decision

- **The sampler that reads each machine reads all of it.** On its 10-second
  pass a node reads, beside a machine's CPU and memory:
  - what its devices moved, from Cloud Hypervisor's `vm.counters`: bytes and
    operations of all its disks, bytes of all its interfaces, as the guest
    sees them. They match the guest's own `/proc/diskstats` and `eth0`
    counters;
  - from a container's guest, in one `Stats` call to hangar-init: its
    memory, its `/proc/pressure` totals, and its root's and read-write
    volumes' filesystems as they are now. `RootUsage` and `VolumeUsage`
    answer the most used in the last half minute, which growing a disk needs
    and a graph does not.

  Every minute, apart from those passes, it asks ZFS what each root disk and
  Disk holds (`logicalreferenced`). Up to 16 machines are read at once, each
  one's guest and VMM together, and one of either that lets a call run out
  its 2 seconds is left alone for a minute, so one that hangs holds up
  nobody.
- **A rate is what a counter grew by between two reads of one boot.** The
  first read of a boot, one more than two polls after the last, and one gone
  back measure nothing. Unknown is unset, never zero.
- **Pressure is the guest's own, so only a container has it.** Waiting for a
  CPU as the host measures it would tell a tenant how busy its neighbours
  are (`machine-placement.md`); what a guest's kernel counts, the tenant can
  read in it already. A project's pressure is the highest of its machines':
  shares of time do not add up.
- **Disk space is of two kinds, never added.** A disk a running container
  mounts read-write counts by what its filesystem says is used. Every other,
  a virtual machine's, one mounted read-only, a stopped container's root and
  a Disk no machine has, counts by the data it holds on the storage: before
  compression, its image's data included, and what its guest deleted until
  the guest discards it. Each disk is in one of the two. A container's disk
  its guest does not answer for is in neither, and its machine is counted as
  left out. A FileShare's volume and its server are in no total.
- **Network counts all a machine sends and receives**, to its project's other
  machines and to FileShares included. A project's sum therefore counts
  traffic between two of its machines twice, once as sent and once as
  received, each in its own total.
- **A project's totals are kept as they are sampled.** Each pass adds up the
  machines running then, and a minute is its passes' mean by time, so a
  machine that ran for a sixth of a minute counts for a sixth of what it
  used. They stay for the hour after the machine stops, moves or is deleted.
  Disk space is the last known in the minute, and pressure the highest of the
  machines' means over it.
- **A total says how many running machines it leaves out**, value by value,
  the most at once in a minute. A minute in which a project ran nothing has a
  point that says so; a minute the node did not sample has none.
- **A pass ends the minute for every machine and project at once.** The
  answer names the minute being gathered, and those before it do not change,
  so a caller that asks only for what is newer than its last point misses
  nothing.
- **One call answers the project, from every node.**
  `ProjectCapabilityService.ProjectUsage` answers the totals and each running
  machine by kind and name, for the hour and for the last sample; `since`
  leaves out what the caller has. The apiserver asks every connected node, as
  one with nothing of the project's now may keep what a deleted machine used,
  at most as many at once as the tenant's `machine_calls`, and gives each 5
  seconds. A node that takes no more calls, whoever holds them, is one not
  read; the call is refused only when the caller or its tenant has no call
  left. A minute is answered once every node sampling lately is done with it.
- **What a total leaves out is counted, by machine and by node.** A machine
  that runs and is in no node's last sample is counted as left out. So is a
  node that holds one of the project's machines or Disks and says nothing for
  a time: one not connected, or whose agent has no sample then, as before it
  restarted. For a minute so is a node that held one in the last hour, deleted
  or moved since: the apiserver remembers, in memory, which nodes reported on
  each project's machines and Disks, and had those that moved. A total of
  nothing but unknowns is unset, though other nodes, with nothing of the
  project's, say zero.
- **Access is the objects' own get, as a machine's usage has it.** A caller
  who may get Containers or VirtualMachines in the project may ask, and gets
  the project's totals whole; the running machines of a kind it may not get
  are summed into `other`, unnamed. Nothing says which nodes there are, what
  they hold or how busy they are, only how many of the project's own were not
  read.
- **A watch is the same answer again at each interval.**
  `WatchProjectUsage` sends the kept hour, then every 10 seconds the last
  sample and the minutes finished since. The apiserver asks the nodes for
  each message, over one call it holds at each node for the watch, which
  counts in the tenant's `machine_calls`; so a node that drops comes back by
  itself. One that lets an ask run out its time is not asked again for 10
  seconds. The caller's grants are read again for each message, and at the
  stream's recheck (`authentication.md`).
- **Every 2 seconds is for projects the platform allows**, by the Project's
  `spec.fastUsageSampling`: off by default, changed by platform
  administrators alone, and kept by an apply that leaves it out, as a
  tenant's plan is (`tenancy-and-iam.md`). A watch of any other project is
  not refused but answers every 10 seconds; each message says its interval.
  The setting is read for each message too, so a change of it speeds up or
  slows down the watches open, and ends none.
- **A node samples a project fast only while it is asked to**: for 10
  seconds after each ask that says so. No watcher is counted, so none that
  dies without closing is left counted, and any number of them share one
  sampling. It is a second sampler with its own counters, of those projects'
  machines alone: the hour, a machine's own usage, the CPU pools and the
  credits go on being read every 10 seconds, the same whether anyone
  watches. Its samples are answered as the latest and kept nowhere. ZFS is
  asked no more often.

Like a machine's, all of it is in the node agent's memory alone for one hour,
empty after it restarts, and never a Prometheus label.

`hangar project usage` prints it, and `--watch` goes on printing it.

## Consequences

- After a node's agent restarts, the project's hour there starts empty. With
  one node, the minutes before have no points; with others, theirs say one
  node is missing. An idle minute has a point of zeros, so the two are told
  apart.
- For an hour after the apiserver restarts, it may not know which nodes a
  project's deleted or moved machines were on: one of those that is then not
  read is left out of the minutes with nothing said.
- While a node is not read, the minutes answered leave it out, and a caller
  that asks only for newer points keeps them so: it asks for the whole hour
  again once `nodes_unread` is back to zero. A watch's client does
  too, as the table of `hangar project usage --watch` does; with `-o json`
  that is its reader's to do.
- Sampling fast costs little: on the testbed, with 6 idle containers watched,
  the node agent went from about 0.004 to 0.008 CPUs, the watch's answers
  included, and each VMM with its guest from about 0.0043 to 0.0061. The
  setting is there because it grows with the machines, on a host the tenants
  share.
- A guest that booted before `Stats` answers its memory alone until its next
  boot, and a VMM started before it served an API says nothing of what it
  moved.
- A virtual machine has no pressure, and its disks' space is what they hold on
  the storage, as the platform has no agent in it.
- In the first seconds after a node agent restarts, before it has seen the
  Disks no machine has, a project's storage total leaves them out.
- What a machine used between its last sample and its stop is in no total.
