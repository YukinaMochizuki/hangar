package chvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/hostpci"
)

// defaultVFIO is where the host has its VFIO devices: vfioContainer, and one
// per IOMMU group, named by its number.
const (
	defaultVFIO   = "/dev/vfio"
	vfioContainer = "vfio"
)

// errDevice marks a VM that cannot start for its PCI devices: starting it
// again changes nothing until the host's administrator acts.
var errDevice = errors.New("a PCI device cannot be used")

// exitStatusSet is systemd's RestartPreventExitStatus=.
type exitStatusSet struct{ Codes, Signals []int32 }

// checkDevices refuses devices no VM of spec can be given.
func checkDevices(s driver.VMSpec) error {
	if len(s.Devices) == 0 {
		return nil
	}
	if !s.Firmware {
		return fmt.Errorf("machine %s: only a firmware VM has PCI devices", s.MachineUID)
	}
	// Its memory is locked whole, so none of it can be given back.
	if s.Reserved() < s.MemoryMiB {
		return fmt.Errorf("machine %s has PCI devices and reserves %d of its %d MiB of memory, not all", s.MachineUID, s.Reserved(), s.MemoryMiB)
	}
	var all []string
	for _, d := range s.Devices {
		if len(d.Addresses) == 0 {
			return fmt.Errorf("machine %s: PCI device %q has no address", s.MachineUID, d.Name)
		}
		for _, a := range d.Addresses {
			if !hostpci.IsAddress(a) || slices.Contains(all, a) {
				return fmt.Errorf("machine %s: PCI device %q's address %q is none, or is given twice", s.MachineUID, d.Name, a)
			}
			all = append(all, a)
		}
	}
	return nil
}

func addressesOf(devices []driver.PCIDevice) []string {
	var out []string
	for _, d := range devices {
		out = append(out, d.Addresses...)
	}
	return out
}

// deviceHolder is another machine whose VM runs, or is about to again, with
// one of spec's devices; empty for none.
func (h *Hypervisor) deviceHolder(ctx context.Context, spec driver.VMSpec) (string, error) {
	want := addressesOf(spec.Devices)
	units, err := h.sd.list(ctx)
	if err != nil {
		return "", fmt.Errorf("listing units: %w", err)
	}
	for _, u := range units {
		uid, ok := uidOfUnit(u.Name)
		if !ok || uid == spec.MachineUID || !running(u) {
			continue
		}
		ln, err := readLaunch(h.dir(uid))
		if err != nil {
			return "", fmt.Errorf("what PCI devices machine %s has: %w", uid, err)
		}
		if slices.ContainsFunc(addressesOf(ln.Spec.Devices), func(a string) bool { return slices.Contains(want, a) }) {
			return uid, nil
		}
	}
	return "", nil
}

// devicesFree refuses PCI devices that cannot be used, or that another VM
// has. The caller holds h.devices until spec's unit has started.
func (h *Hypervisor) devicesFree(ctx context.Context, spec driver.VMSpec) error {
	holder, err := h.deviceHolder(ctx, spec)
	if err != nil {
		return err
	}
	if holder != "" {
		return fmt.Errorf("machine %s's PCI devices are in use by machine %s's VM", spec.MachineUID, holder)
	}
	for _, d := range spec.Devices {
		if err := hostpci.Check(h.cfg.sysfs, d.Addresses); err != nil {
			return fmt.Errorf("PCI device %s: %w", d.Name, err)
		}
	}
	return nil
}

// giveDevices makes the VFIO devices of spec's PCI devices user's alone, and
// returns what its unit may open.
func (h *Hypervisor) giveDevices(spec driver.VMSpec, user uint32) ([]string, error) {
	nodes := []string{filepath.Join(h.cfg.vfio, vfioContainer)}
	for _, d := range spec.Devices {
		group, err := hostpci.Group(h.cfg.sysfs, d.Addresses[0])
		if err != nil {
			return nil, fmt.Errorf("PCI device %s: %w", d.Name, err)
		}
		node := filepath.Join(h.cfg.vfio, group.Number)
		if err := h.giveNode(node, int(user)); err != nil {
			return nil, fmt.Errorf("PCI device %s: %w", d.Name, err)
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

// takeDevices makes root's again the VFIO devices ln's VM was given. Another
// VM's since are left. The caller holds h.devices.
func (h *Hypervisor) takeDevices(ln launch) error {
	for _, d := range ln.Spec.Devices {
		if len(d.Addresses) == 0 {
			continue
		}
		group, err := hostpci.Group(h.cfg.sysfs, d.Addresses[0])
		if err != nil {
			// Gone from the host, and its VFIO device with it.
			continue
		}
		node := filepath.Join(h.cfg.vfio, group.Number)
		var st unix.Stat_t
		if err := unix.Lstat(node, &st); errors.Is(err, unix.ENOENT) || err == nil && st.Uid != ln.VMUser {
			continue
		}
		if err := h.giveNode(node, 0); err != nil {
			return fmt.Errorf("PCI device %s: %w", d.Name, err)
		}
	}
	return nil
}

// giveNode makes the VFIO device at path uid's alone.
func giveNode(path string, uid int) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return fmt.Errorf("%s is no character device", path)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return os.Lchown(path, uid, 0)
}

// deviceArgs is the --device of a VM's PCI devices, each function of each.
func deviceArgs(s driver.VMSpec) []string {
	if len(s.Devices) == 0 {
		return nil
	}
	args := []string{"--device"}
	for _, a := range addressesOf(s.Devices) {
		args = append(args, "path=/sys/bus/pci/devices/"+a+"/")
	}
	return args
}
