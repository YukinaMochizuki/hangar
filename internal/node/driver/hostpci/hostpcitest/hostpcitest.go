// Package hostpcitest makes the part of sysfs a host's PCI devices are in,
// for tests.
package hostpcitest

import (
	"os"
	"path/filepath"
	"testing"
)

// Function is a PCI function of a host. Empty fields leave its attribute
// out.
type Function struct {
	Address, Group, Driver string
	Class, Vendor, Device  string
	ResetMethod            string
	// Config starts its configuration space; nil is an answering device's.
	Config []byte
}

// GPU and Audio are the functions of a graphics card in IOMMU group 13,
// ready for a VM.
var (
	GPU   = Function{Address: "0000:01:00.0", Group: "13", Driver: "vfio-pci", Class: "0x030000", Vendor: "0x10de", Device: "0x2d04", ResetMethod: "flr bus"}
	Audio = Function{Address: "0000:01:00.1", Group: "13", Driver: "vfio-pci", Class: "0x040300", Vendor: "0x10de", Device: "0x22eb"}
)

// Put writes functions into the sysfs at root, each over what was there.
func Put(t testing.TB, root string, functions ...Function) {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	for _, f := range functions {
		dir := filepath.Join(root, "bus/pci/devices", f.Address)
		must(os.RemoveAll(dir))
		must(os.MkdirAll(dir, 0o755))
		for name, v := range map[string]string{"class": f.Class, "vendor": f.Vendor, "device": f.Device, "reset_method": f.ResetMethod} {
			if v != "" {
				must(os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o644))
			}
		}
		config := f.Config
		if config == nil {
			config = []byte{0xde, 0x10, 0x04, 0x2d, 0, 0, 0, 0}
		}
		must(os.WriteFile(filepath.Join(dir, "config"), config, 0o644))
		if f.Driver != "" {
			must(os.Symlink("../../drivers/"+f.Driver, filepath.Join(dir, "driver")))
		}
		if f.Group != "" {
			group := filepath.Join(root, "kernel/iommu_groups", f.Group)
			must(os.MkdirAll(filepath.Join(group, "devices", f.Address), 0o755))
			must(os.Symlink(group, filepath.Join(dir, "iommu_group")))
		}
	}
}
