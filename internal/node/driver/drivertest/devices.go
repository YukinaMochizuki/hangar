package drivertest

import (
	"reflect"
	"slices"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// pciDevices: a firmware VM has the PCI devices it is started with, and no
// other VM starts with one of them until it has stopped; the refused start
// leaves nothing. One listed with an address the host does not offer, or of
// a VM that does not reserve all its memory, is refused.
func pciDevices(t *testing.T, h Host) {
	ctx := t.Context()
	offered, err := h.Devices.HostDevices(ctx)
	must(t, err)
	i := slices.IndexFunc(offered, func(d driver.HostDevice) bool { return d.Problem == "" })
	if i < 0 {
		t.Skip("the host offers no PCI device that can be used")
	}
	dev := offered[i].PCIDevice
	if dev.Name == "" || len(dev.Addresses) == 0 || offered[i].Model == "" {
		t.Fatalf("offered %+v, with no name, address or model", offered[i])
	}
	must(t, h.Network.EnsureNetwork(ctx, testNet))
	specOf := func(uid string) driver.VMSpec {
		vol, err := h.Storage.EnsureVolume(ctx, uid+"-root", rootSize, "")
		must(t, err)
		nic, err := h.Network.EnsureInterface(ctx, eth0(uid))
		must(t, err)
		t.Cleanup(func() {
			_ = h.Hypervisor.Stop(ctx, uid)
			_ = h.Hypervisor.DeleteLogs(ctx, uid)
			_ = h.Network.DeleteInterfaces(ctx, uid)
			_ = h.Storage.DeleteVolume(ctx, uid+"-root")
		})
		return driver.VMSpec{
			MachineUID: uid, Machine: "test/" + uid, VCPUs: 1, MemoryMiB: 256,
			Disks: []driver.Volume{vol}, Firmware: true, Interfaces: []driver.Interface{nic},
			Devices: []driver.PCIDevice{dev}, Restart: driver.RestartOnFailure,
		}
	}
	one, two := specOf("dev1"), specOf("dev2")
	for what, change := range map[string]func(*driver.VMSpec){
		"an address not offered": func(s *driver.VMSpec) {
			s.Devices = []driver.PCIDevice{{Name: dev.Name, Addresses: []string{"ffff:ff:1f.7"}}}
		},
		"no address": func(s *driver.VMSpec) { s.Devices = []driver.PCIDevice{{Name: dev.Name}} },
		"part of its memory reserved": func(s *driver.VMSpec) {
			s.MemoryPool, s.ReservedMiB = &driver.MemoryPool{Name: "pool", SizeMiB: 256}, 128
		},
	} {
		bad := one
		change(&bad)
		if err := h.Hypervisor.Start(ctx, bad); err == nil {
			t.Errorf("started a VM with a device and %s", what)
			must(t, h.Hypervisor.Stop(ctx, "dev1"))
		}
	}

	must(t, h.Hypervisor.Start(ctx, one))
	if vm, ok := vmOf(t, h, "dev1"); !ok || vm.State != driver.VMRunning || !reflect.DeepEqual(vm.Devices, one.Devices) {
		t.Fatalf("the VM with a device: %+v listed %t", vm, ok)
	}
	if err := h.Hypervisor.Start(ctx, two); err == nil {
		t.Error("two VMs have one device")
	}
	if vm, ok := vmOf(t, h, "dev2"); ok {
		t.Errorf("the VM refused is listed: %+v", vm)
	}
	must(t, h.Hypervisor.Stop(ctx, "dev1"))
	must(t, h.Hypervisor.Start(ctx, two))
	must(t, h.Hypervisor.Stop(ctx, "dev2"))
}
