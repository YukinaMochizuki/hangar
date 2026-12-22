package apiserver

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// rootDiskOfVM makes VM name from image noble at 20Gi and waits for its
// root disk to be bound to n1 at that size.
func rootDiskOfVM(t *testing.T, s *Server, system, user context.Context, vm *computev1alpha1.VirtualMachine) {
	t.Helper()
	if _, err := s.backend(registry.VirtualMachine).Apply(user, vm); err != nil {
		t.Fatal(err)
	}
	name := rootDiskName(vm.GetMetadata().GetName())
	waitDisk(t, s, system, name, "bound at 20Gi", func(d *storagev1alpha1.Disk) bool {
		return d.GetStatus().GetNode() == "n1" && d.GetStatus().GetSize() == "20Gi"
	})
}

// growDisk applies the disk name as get returns it, at size.
func growDisk(t *testing.T, s *Server, user context.Context, name, size string) error {
	t.Helper()
	obj, err := s.backend(registry.Disk).Get(user, resource.Key{Project: "web", Name: name})
	if err != nil {
		t.Fatal(err)
	}
	d := obj.(*storagev1alpha1.Disk)
	d.Spec.Size = size
	_, err = s.backend(registry.Disk).Apply(user, d)
	return err
}

func wantRefused(t *testing.T, err error, msg, what string) {
	t.Helper()
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), msg) {
		t.Errorf("%s: %v, want InvalidArgument saying %q", what, err, msg)
	}
}

// TestAVMsRootDiskGrowsOnlyThroughTheVM: the root disk a VM makes from an
// image takes its size from the VM alone. Growing the disk itself is
// refused, saying where the size is set, rather than taken and then written
// back by the VM's controller; growing the VM grows it; and the VM cannot
// ask for less than the disk has.
func TestAVMsRootDiskGrowsOnlyThroughTheVM(t *testing.T) {
	// Writing the root disk races its controllers' writes to it, and loses on
	// a revision conflict.
	testutil.Quarantine(t, "#335")
	t.Parallel()
	s, system, user := controlled(t, "n1")
	nodeSized(t, s, system, "n1", 8192, 100)
	if _, err := s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
	rootDiskOfVM(t, s, system, user, vmFromImage("web", "noble"))

	const pointer = `disk web-root is the root disk of virtual machine "web", which sets its size; change the virtual machine's spec.root_disk.from_image.size (now 20Gi) instead`
	wantRefused(t, growDisk(t, s, user, "web-root", "30Gi"), pointer, "growing the root disk as get returned it")
	_, err := s.backend(registry.Disk).Apply(user, diskOf("web-root", "30Gi", "noble"))
	wantRefused(t, err, pointer, "growing the root disk from a manifest")
	// The same size, its labels changed, is no growth.
	obj, err := s.backend(registry.Disk).Get(user, resource.Key{Project: "web", Name: "web-root"})
	if err != nil {
		t.Fatal(err)
	}
	d := obj.(*storagev1alpha1.Disk)
	d.Metadata.Labels = map[string]string{"tier": "boot"}
	if _, err := s.backend(registry.Disk).Apply(user, d); err != nil {
		t.Errorf("labelling the root disk: %v", err)
	}

	// Through the VM it grows.
	vm := vmFromImage("web", "noble")
	vm.Spec.RootDisk.GetFromImage().Size = "30Gi"
	if _, err := s.backend(registry.VirtualMachine).Apply(user, vm); err != nil {
		t.Fatal(err)
	}
	waitDisk(t, s, system, "web-root", "grown to 30Gi", func(d *storagev1alpha1.Disk) bool {
		return d.GetSpec().GetSize() == "30Gi" && d.GetStatus().GetSize() == "30Gi"
	})

	// Back to 20Gi is a shrink, refused when the VM is applied, not later
	// on its root disk.
	vm.Spec.RootDisk.GetFromImage().Size = "20Gi"
	_, err = s.backend(registry.VirtualMachine).Apply(user, vm)
	wantRefused(t, err, "spec.root_disk.from_image.size 20Gi is smaller than the 30Gi its root disk web-root has", "shrinking the VM's root disk")
	waitSettled(t, s)
	if r := vmReady(getVM(t, s, system, "web")); r.GetReason() == "RootDiskRefused" {
		t.Errorf("the VM is stuck: %v", r)
	}
}

// TestARootDiskNoLiveVMSizesGrowsItself: a retained root disk whose VM is
// gone, and then booted by name by a new VM, is sized as any disk is.
func TestARootDiskNoLiveVMSizesGrowsItself(t *testing.T) {
	t.Parallel()
	// No node takes the machines, so nothing waits for one to go.
	s, system, user := controlled(t)
	if _, err := s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
	vms := s.backend(registry.VirtualMachine)
	if _, err := vms.Apply(user, retainedVM("kept")); err != nil {
		t.Fatal(err)
	}
	waitDisk(t, s, system, "kept-root", "made", func(*storagev1alpha1.Disk) bool { return true })
	if _, err := vms.Delete(user, resource.Key{Project: "web", Name: "kept"}, nil); err != nil {
		t.Fatal(err)
	}
	waitGone(t, s, system, registry.VirtualMachine, "kept")
	waitSettled(t, s)
	if err := growDisk(t, s, user, "kept-root", "30Gi"); err != nil {
		t.Errorf("growing a retained root disk whose VM is gone: %v", err)
	}

	// A VM of the name booting it by name does not size it.
	if _, err := vms.Apply(user, vmOfDisk("kept", "kept-root")); err != nil {
		t.Fatal(err)
	}
	waitMachine(t, s, system, "vm-kept", "booting it", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetFirmware().GetRootDisk() == "kept-root"
	})
	waitSettled(t, s)
	if err := growDisk(t, s, user, "kept-root", "40Gi"); err != nil {
		t.Errorf("growing the disk a VM boots by name: %v", err)
	}
	waitSettled(t, s)
	if d := getDisk(t, s, system, "kept-root"); d.GetSpec().GetSize() != "40Gi" {
		t.Errorf("the disk a VM boots by name was put back to %s", d.GetSpec().GetSize())
	}
}
