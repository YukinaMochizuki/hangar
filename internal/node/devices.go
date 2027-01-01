package node

import (
	"context"
	"fmt"
	"slices"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// The host's PCI devices, each given whole to one VM
// (docs/decisions/pci-passthrough.md).

// deviceStatuses is what the host offers now; had, what was last reported,
// if that cannot be read.
func (a *Agent) deviceStatuses(ctx context.Context, had []*computev1alpha1.NodeDevice) []*computev1alpha1.NodeDevice {
	offered, err := a.hostDevices(ctx)
	if err != nil {
		a.cfg.Log.Warn("reading the host's PCI devices", "error", err)
		return had
	}
	var out []*computev1alpha1.NodeDevice
	for _, d := range offered {
		out = append(out, &computev1alpha1.NodeDevice{
			Name: d.Name, Model: d.Model, Addresses: d.Addresses, Usable: d.Problem == "", Message: d.Problem,
		})
	}
	return out
}

func (a *Agent) hostDevices(ctx context.Context) ([]driver.HostDevice, error) {
	if a.cfg.Drivers == nil || a.cfg.Drivers.Devices == nil {
		return nil, nil
	}
	return a.cfg.Drivers.Devices.HostDevices(ctx)
}

// addDevices gives spec the PCI devices m lists, and says why it cannot
// start with them now, empty if it can. A VM running with them runs on
// whatever that says.
func (a *Agent) addDevices(ctx context.Context, spec *driver.VMSpec, m *computev1alpha1.Machine) (lacks string, err error) {
	listed := m.GetSpec().GetDevices()
	if len(listed) == 0 {
		return "", nil
	}
	offered, err := a.hostDevices(ctx)
	if err != nil {
		return "", fmt.Errorf("the host's PCI devices: %w", err)
	}
	vms, err := a.cfg.Drivers.Hypervisor.VMs(ctx)
	if err != nil {
		return "", err
	}
	note := func(format string, args ...any) {
		if lacks == "" {
			lacks = fmt.Sprintf(format, args...)
		}
	}
	for _, l := range listed {
		i := slices.IndexFunc(offered, func(d driver.HostDevice) bool { return d.Name == l.GetName() })
		if i < 0 {
			spec.Devices = append(spec.Devices, driver.PCIDevice{Name: l.GetName()})
			note("node %s offers no device %s", a.cfg.Name, l.GetName())
			continue
		}
		d := offered[i]
		spec.Devices = append(spec.Devices, d.PCIDevice)
		if d.Problem != "" {
			note("device %s cannot be used: %s", d.Name, d.Problem)
		}
		// Its machine gone or given up, a VM has its devices until it has
		// stopped. Not named: it may be another tenant's.
		if slices.ContainsFunc(vms, func(vm driver.VM) bool {
			return vm.MachineUID != spec.MachineUID && vm.State == driver.VMRunning && vm.HasAny(d.Addresses)
		}) {
			note("device %s is still another VM's, which is stopping", d.Name)
		}
	}
	return lacks, nil
}
