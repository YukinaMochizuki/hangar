package node

import (
	"strings"
	"testing"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/fake"
)

// TestWhatAMachinesDevicesLack: a machine gets its devices' addresses, and
// waits, told why but not which VM, while one is not offered, cannot be used
// or is still in a VM that is stopping.
func TestWhatAMachinesDevicesLack(t *testing.T) {
	ctx := t.Context()
	gpu := driver.HostDevice{PCIDevice: driver.PCIDevice{Name: "gpu0", Addresses: []string{"0000:01:00.0"}}, Model: "Example GPU"}
	broken := gpu
	broken.Problem = "it does not answer"
	host := fake.New()
	a := &Agent{cfg: Config{Name: "n1", Drivers: &Drivers{Hypervisor: host.Hypervisor(), Devices: host.Devices()}}}
	m := &computev1alpha1.Machine{Spec: &computev1alpha1.MachineSpec{Devices: []*computev1alpha1.MachineDevice{{Node: "n1", Name: "gpu0"}}}}
	lacks := func(what, want string) {
		t.Helper()
		spec := driver.VMSpec{MachineUID: "next"}
		got, err := a.addDevices(ctx, &spec, m)
		if err != nil || (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: lacks %q, %v; want %q", what, got, err, want)
		}
		if len(spec.Devices) != 1 || spec.Devices[0].Name != "gpu0" {
			t.Errorf("%s: the spec has %+v", what, spec.Devices)
		}
	}
	lacks("not offered", "node n1 offers no device gpu0")
	host.SetDevices(broken)
	lacks("broken", "device gpu0 cannot be used: it does not answer")
	host.SetDevices(gpu)
	lacks("free", "")

	vol, err := host.Storage().EnsureVolume(ctx, "root", 1<<30, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Hypervisor().Start(ctx, driver.VMSpec{
		MachineUID: "last", Machine: "p/last", VCPUs: 1, MemoryMiB: 1024, Firmware: true, Disks: []driver.Volume{vol},
		Devices: []driver.PCIDevice{gpu.PCIDevice}, Restart: driver.RestartOnFailure,
	}); err != nil {
		t.Fatal(err)
	}
	lacks("still another's", "device gpu0 is still another VM's, which is stopping")
}
