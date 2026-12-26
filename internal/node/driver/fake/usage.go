package fake

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// bootCPU is the CPU time a VM's unit has used once it booted.
const bootCPU = 100 * time.Millisecond

// bootMoved is what a VM's devices have moved once it booted.
var bootMoved = driver.VMThroughput{DiskRead: 1 << 20, DiskReads: 16}

// A VM's unit uses CPU as RunCPU and SpinCPU say, from bootCPU each boot,
// and memory as HoldMemory says; a container's guest has the VM's memory
// and uses what UseGuestMemory says, or a quarter of it.

func (d hypervisor) Usage(_ context.Context, machineUID string) (driver.VMUsage, error) {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	v, ok := d.h.vms[machineUID]
	if !ok || v.State != driver.VMRunning {
		return driver.VMUsage{}, fmt.Errorf("machine %s: %w", machineUID, errUnknownVM)
	}
	held, ok := d.h.memHeld[machineUID]
	if !ok {
		held = uint64(v.spec.MemoryMiB) << 20 / 2
	}
	held = min(held, uint64(v.spec.MemoryMiB)<<20-v.balloon)
	return driver.VMUsage{CPU: v.cpuNow(), Memory: held}, nil
}

// cpuNow is the CPU time the VM's unit has used in its current boot: what
// it spins, as far as its own CPU limit lets it.
func (v *vm) cpuNow() time.Duration {
	if v.spin == 0 {
		return v.cpu
	}
	cores := v.spin * float64(max(v.spec.VCPUs, 1))
	if v.cpuLimit > 0 {
		cores = min(cores, float64(v.cpuLimit)/1000)
	}
	return v.cpu + time.Duration(cores*float64(time.Since(v.spinFrom)))
}

func (d hypervisor) SetCPULimit(_ context.Context, machineUID string, milliCPU int64) error {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	v, ok := d.h.vms[machineUID]
	if !ok || v.State != driver.VMRunning {
		return fmt.Errorf("machine %s: %w", machineUID, errUnknownVM)
	}
	v.cpu, v.spinFrom = v.cpuNow(), time.Now()
	v.cpuLimit = max(milliCPU, 0)
	return nil
}

// CPULimit is the millicores the machine's VM's own unit is held to now,
// zero for none or for no VM.
func (h *Host) CPULimit(machineUID string) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if v, ok := h.vms[machineUID]; ok {
		return v.cpuLimit
	}
	return 0
}

// SpinCPU has the machine's running VM's unit keep its vCPUs busy, share
// of them all from now on, by the real clock, until told another share.
func (h *Host) SpinCPU(machineUID string, share float64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.vms[machineUID]
	if !ok || v.State != driver.VMRunning {
		return fmt.Errorf("no running VM for machine %s", machineUID)
	}
	v.cpu, v.spin, v.spinFrom = v.cpuNow(), share, time.Now()
	return nil
}

// awaitGuest waits for ctx to end, and returns its error, while the
// machine's guest hangs.
func (h *Host) awaitGuest(ctx context.Context, machineUID string) error {
	h.mu.Lock()
	hung := h.hung[machineUID]
	h.mu.Unlock()
	if !hung {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (d guest) MemoryUsage(ctx context.Context, machineUID string) (driver.GuestMemory, error) {
	if err := d.h.awaitGuest(ctx, machineUID); err != nil {
		return driver.GuestMemory{}, err
	}
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	return d.h.guestMemoryLocked(machineUID)
}

// Stats answers a guest's memory as MemoryUsage does, and its root and
// volumes as RootUsage and VolumeUsage do, uncounted in RootCalls.
func (d guest) Stats(ctx context.Context, machineUID string) (driver.GuestStats, error) {
	if err := d.h.awaitGuest(ctx, machineUID); err != nil {
		return driver.GuestStats{}, err
	}
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	mem, err := d.h.guestMemoryLocked(machineUID)
	if err != nil {
		return driver.GuestStats{}, err
	}
	if d.h.oldStatsGuests[machineUID] {
		return driver.GuestStats{}, fmt.Errorf("%w: its stats", driver.ErrGuestCannot)
	}
	v, p := d.h.vms[machineUID], d.h.pressures[machineUID]
	fs := map[string]driver.FSUsage{"": usage(uint64(max(v.guestFS, 0)), d.h.rootUsed[machineUID], 0)}
	for _, m := range v.spec.Mounts {
		if m.Share.IsValid() || m.ReadOnly {
			continue
		}
		fs["/dev/"+computeapi.VirtioDevice(computeapi.FirstContainerDisk+m.Disk)] = usage(uint64(max(v.guestVolFS[m.Disk], 0)), d.h.volumeUsed[v.spec.Disks[m.Disk].DiskUID], 0)
	}
	return driver.GuestStats{Memory: mem, Pressure: &p, Filesystems: fs}, nil
}

// guestMemoryLocked is what the machine's guest says of its memory. Callers
// hold h.mu.
func (h *Host) guestMemoryLocked(machineUID string) (driver.GuestMemory, error) {
	v, ok := h.vms[machineUID]
	switch {
	case !ok || v.State != driver.VMRunning:
		return driver.GuestMemory{}, errUnknownVM
	case v.spec.Firmware:
		return driver.GuestMemory{}, errors.New("a firmware VM has no guest agent")
	case h.silent[machineUID]:
		return driver.GuestMemory{}, fmt.Errorf("the guest agent of machine %s does not answer", machineUID)
	case h.oldMemGuests[machineUID] || v.spec.FileShareServer != nil:
		return driver.GuestMemory{}, fmt.Errorf("%w: its memory", driver.ErrGuestCannot)
	}
	total := uint64(v.spec.MemoryMiB) << 20
	used, ok := h.guestMemUsed[machineUID]
	if !ok {
		used = total / 4
	}
	return driver.GuestMemory{Total: total, Available: total - min(used, total)}, nil
}

// RunCPU has the machine's running VM's unit use d more CPU time.
func (h *Host) RunCPU(machineUID string, d time.Duration) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.vms[machineUID]
	if !ok || v.State != driver.VMRunning {
		return fmt.Errorf("no running VM for machine %s", machineUID)
	}
	v.cpu += d
	return nil
}

// HoldMemory has the machine's VM's unit hold held bytes of memory.
func (h *Host) HoldMemory(machineUID string, held uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.memHeld[machineUID] = held
}

// UseGuestMemory has the machine's guest use used bytes of its memory, or
// all of it if that is less.
func (h *Host) UseGuestMemory(machineUID string, used uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.guestMemUsed[machineUID] = used
}

// OldMemoryGuest makes the machine's guest one that cannot say its memory,
// as a hangar-init from before it could; false makes it able again.
func (h *Host) OldMemoryGuest(machineUID string, old bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.oldMemGuests[machineUID] = old
}

// Throughput is what MoveData said the VM moved in its current boot.
func (d hypervisor) Throughput(_ context.Context, machineUID string) (driver.VMThroughput, error) {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	v, ok := d.h.vms[machineUID]
	if !ok || v.State != driver.VMRunning {
		return driver.VMThroughput{}, fmt.Errorf("machine %s: %w", machineUID, errUnknownVM)
	}
	if d.h.noVMMAPI[machineUID] {
		return driver.VMThroughput{}, fmt.Errorf("machine %s's VMM serves no API", machineUID)
	}
	return v.moved, nil
}

// Space is each disk's size and what HoldSpace said it holds.
func (d storage) Space(context.Context) (driver.Space, error) {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	if err := d.h.listErr[ListSpace]; err != nil {
		return driver.Space{}, err
	}
	s := driver.Space{Roots: map[string]driver.DiskSpace{}, Volumes: map[string]driver.DiskSpace{}}
	for uid, r := range d.h.roots {
		s.Roots[uid] = driver.DiskSpace{Size: r.Size, Used: d.h.spaceUsed[uid]}
	}
	for uid, v := range d.h.volumes {
		s.Volumes[uid] = driver.DiskSpace{Size: v.Size, Used: d.h.spaceUsed[uid]}
	}
	return s, nil
}

// MoveData has the machine's running VM's devices move m more.
func (h *Host) MoveData(machineUID string, m driver.VMThroughput) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.vms[machineUID]
	if !ok || v.State != driver.VMRunning {
		return fmt.Errorf("no running VM for machine %s", machineUID)
	}
	v.moved.DiskRead += m.DiskRead
	v.moved.DiskWritten += m.DiskWritten
	v.moved.DiskReads += m.DiskReads
	v.moved.DiskWrites += m.DiskWrites
	v.moved.NetReceived += m.NetReceived
	v.moved.NetTransmitted += m.NetTransmitted
	return nil
}

// NoVMMAPI makes the machine's VM one whose VMM serves no API, as one
// started before it did; false makes it serve one again.
func (h *Host) NoVMMAPI(machineUID string, none bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.noVMMAPI[machineUID] = none
}

// PressGuest has tasks of the machine's guest wait p longer, until its next
// boot.
func (h *Host) PressGuest(machineUID string, p driver.GuestPressure) {
	h.mu.Lock()
	defer h.mu.Unlock()
	was := h.pressures[machineUID]
	h.pressures[machineUID] = driver.GuestPressure{CPU: was.CPU + p.CPU, Memory: was.Memory + p.Memory, IO: was.IO + p.IO}
}

// OldStatsGuest makes the machine's guest one that says its memory and
// nothing else of what it uses, as a hangar-init from before Stats; false
// makes it able.
func (h *Host) OldStatsGuest(machineUID string, old bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.oldStatsGuests[machineUID] = old
}

// HoldSpace has the root disk of the machine, or the volume of the Disk, of
// uid hold used bytes of data.
func (h *Host) HoldSpace(uid string, used int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.spaceUsed[uid] = used
}
