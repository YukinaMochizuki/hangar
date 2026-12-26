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

Like a machine's, all of it is in the node agent's memory alone for one hour,
empty after it restarts, and never a Prometheus label.

## Consequences

- A guest that booted before `Stats` answers its memory alone until its next
  boot, and a VMM started before it served an API says nothing of what it
  moved.
- A virtual machine has no pressure, and its disks' space is what they hold on
  the storage, as the platform has no agent in it.
- In the first seconds after a node agent restarts, before it has seen the
  Disks no machine has, a project's storage total leaves them out.
- What a machine used between its last sample and its stop is in no total.
