# PCI devices given whole to a virtual machine

Status: accepted, 2027-01.

## Context

Some work needs a graphics card: CUDA, rendering, models. A card can be
shared among guests only with vendor support (SR-IOV, NVIDIA vGPU) that
consumer cards lack, so a VM gets a whole one, as EC2's and GCE's GPU
machines do. Cloud Hypervisor (v54, as pinned) passes a PCI device through
with VFIO (`--device`): the guest drives the hardware itself, through the
host's IOMMU, which keeps the device to that guest's memory.

What that hardware asks:

- The unit of isolation is the IOMMU group, not the device. A card's audio
  function is in its group, and goes where the card goes.
- The device reads and writes the guest's memory at any time, so all of it is
  locked on the host while the VM runs.
- A reset between two VMs is what clears the last one's state, and some
  cards do not always come back from one: an RTX 5060 Ti has been reported
  to stay off its bus until the host's power was cut
  (NVIDIA/open-gpu-kernel-modules#1599).

## Decision

- **An administrator offers a device by a name, and a VM asks for it by node
  and name.** The host env file says `HANGAR_PCI_DEVICES="gpu0=0000:01:00.0"`
  (`hangar-node --pci-device`), the Node's `status.devices` lists it with its
  model and addresses, and the VM's `spec.devices` holds `{node, name}`.
  Addresses stay out of the VM's spec: they are the host's wiring, and one
  given by hand could name the host's own disk. The rest of the IOMMU group
  comes along without being named.
- **Only platform administrators change `spec.devices`**: those who hold
  `platform.devices.give`, which `platform.root` alone does. A card is worth
  more than the rest of a VM and has no quota or price yet. The project's
  members still start, stop and change the rest of the VM, and only an
  administrator moves one with a device to another project. Anyone who can
  read the VM sees what it has.
- **One VM has a device, from when its spec names it until it no longer
  does, running or stopped**, as with a Disk. A second VM is refused when it
  is applied, and told which VM has it. So no start of a stopped VM fails for
  a device taken meanwhile; it may still wait for memory, which a stop gives
  back (`machine-model.md`). To hand one over, take it off the first VM or
  delete that VM.
- **The VM runs on the device's node.** Placement takes it from the spec; a
  VM whose disks are on another node waits, its `Scheduled` condition saying
  so, and a device of another node than the one it is placed on is refused.
- **All of its memory is reserved.** A VM with a device is not burstable and
  sets no partial `memory_reserved`. It is in no memory pool, its tenant's nor
  the host's: it locks all its memory as it starts, which a pool's other
  machines may not have given back yet, and the kernel would kill one of
  them. Its node holds its memory besides the pool's, and its tenant's quota
  counts it as ever. It has no balloon: inflating one, or free page
  reporting, would have the host take back pages the device may write to.
- **The host gives its devices to `vfio-pci` at boot, before its own drivers
  load** (deploy/host's `pci` step): `vfio-pci`'s ids and a softdep of each
  driver that would take them, in the initramfs too. The step never moves a
  device on a running host. Taking a card from a driver at work, and giving
  it back after each VM, are where cards hang.
- **The agent says what it sees, from sysfs alone.** With each heartbeat it
  checks that every function is `vfio-pci`'s, that it still answers on the
  bus, and that the host can reset it. One that fails is `usable: false`,
  with a message that says what to do. It never opens a device to find out,
  since each VFIO open and close resets it.
- **A VM whose device cannot be used waits**, `Ready` false with the reason
  `DeviceNotUsable` and that message, and starts by itself once it can. The
  launcher checks again before each boot, and ends the unit with a code its
  restart policy does not cover. A device that passes those checks and still
  does not start is not told from a VM that crashes: it is tried again after
  a second, then ever later, up to a minute apart, each try resetting it,
  until the VM is stopped.
- **Cloud Hypervisor stays the VM's own user, with no capability**
  (`docs/decisions/node-agent.md`). The agent gives that user the group's
  VFIO device for the VM's run and takes it back once it has stopped; the
  unit may open that device and the VFIO container besides what every VM's
  may, and its memory lock limit is lifted, its `MemoryMax` bounding it.

## Consequences

- **No live migration and no saved run state, ever, for such a VM.** The
  card's state is in the card. Neither exists for other VMs yet either.
- **The guest brings its own driver.** NVIDIA's open kernel module drives the
  card; `docs/runbook/host-bootstrap.md` has what was run, and the option
  CUDA needed there.
- **The host's console is gone from a card it gives away.** With no other
  graphics, the screen stops at the boot; SSH is the way in.
- **Cards of one model go together.** `vfio-pci` takes devices by vendor and
  device id, so the step refuses to give one away and keep its twin.
- **A guest with a device is trusted with the hardware.** It can flash a
  card's firmware, which a reset does not undo. That is one more reason only
  administrators give one out.
- **Not done:** sharing a card, containers with devices, a quota or a price,
  a list of tenants who may take a card, and a pool of cards a VM takes any
  of.
