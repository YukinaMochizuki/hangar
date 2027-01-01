package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/conditions"
	"github.com/YukinaMochizuki/hangar/internal/apiserver/apiservertest"
	"github.com/YukinaMochizuki/hangar/internal/client"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// applyGPUVM applies a VM with the node's device gpu0.
func (w *world) applyGPUVM(name string, runState computev1alpha1.VirtualMachineRunState) {
	w.t.Helper()
	vm := tpmVMOf(name, nil, runState)
	vm.Spec.Devices = []*computev1alpha1.VirtualMachineDevice{{Node: apiservertest.Node, Name: "gpu0"}}
	if _, err := w.root.Apply(context.Background(), registry.VirtualMachine, vm); err != nil {
		w.t.Fatal(err)
	}
}

// waitDevice waits until the node reports one device, gpu0, usable or not.
func (w *world) waitDevice(usable bool) *computev1alpha1.NodeDevice {
	w.t.Helper()
	var d *computev1alpha1.NodeDevice
	testutil.Eventually(w.t, fmt.Sprintf("the node reports gpu0 usable %t", usable), func() (bool, string) {
		obj, err := w.root.Get(context.Background(), registry.Node, client.Key{Name: apiservertest.Node})
		if err != nil {
			return false, err.Error()
		}
		ds := obj.(*computev1alpha1.Node).GetStatus().GetDevices()
		if len(ds) != 1 {
			return false, fmt.Sprintf("%v", ds)
		}
		d = ds[0]
		return d.GetName() == "gpu0" && d.GetUsable() == usable, fmt.Sprintf("%v", d)
	})
	return d
}

// TestAVirtualMachineWithADevice follows a VM given the node's GPU: it
// starts with every function of it, keeps it while stopped, waits, saying
// why, while the GPU cannot be used, and starts once it can. Deleted, it
// leaves the GPU to the next VM.
func TestAVirtualMachineWithADevice(t *testing.T) {
	t.Parallel()
	gpu := driver.HostDevice{PCIDevice: driver.PCIDevice{Name: "gpu0", Addresses: []string{"0000:01:00.0", "0000:01:00.1"}}, Model: "Example GPU"}
	w := newIdleWorld(t)
	w.host.SetDevices(gpu)
	w.startAgent()
	w.host.AddDiskImage(cloudURL, "sha256:"+cloudSHA, 3*gib)
	w.applyImage("noble", cloudSHA)
	if d := w.waitDevice(true); d.GetModel() != "Example GPU" || len(d.GetAddresses()) != 2 || d.GetMessage() != "" {
		t.Errorf("the node reports %v", d)
	}
	w.applyGPUVM("web", 0)
	w.waitVMReason("web", "Running")
	uid := w.machine2(vmMachineOf("web")).GetMetadata().GetUid()
	if got := w.host.Snapshot().VMs[uid].Spec.Devices; len(got) != 1 || len(got[0].Addresses) != 2 {
		t.Errorf("the VM has %+v", got)
	}

	// Running with it, the VM runs on whatever the GPU's report says, at its
	// next reconcile too.
	broken := gpu
	broken.Problem = "it does not answer: power the host off and on again"
	w.host.SetDevices(broken)
	w.waitDevice(false)
	again := tpmVMOf("web", nil, 0)
	again.Spec.Devices = []*computev1alpha1.VirtualMachineDevice{{Node: apiservertest.Node, Name: "gpu0"}}
	again.Spec.UserData = "#cloud-config\n"
	if _, err := w.root.Apply(context.Background(), registry.VirtualMachine, again); err != nil {
		t.Fatal(err)
	}
	var m *computev1alpha1.Machine
	testutil.Eventually(t, "the node has reconciled the machine", func() (bool, string) {
		m = w.machine2(vmMachineOf("web"))
		return m.GetSpec().GetFirmware().GetCloudInit().GetUserData() != "" && m.GetStatus().GetObservedGeneration() == m.GetMetadata().GetGeneration(), fmt.Sprintf("%v", m.GetStatus())
	})
	if r := conditions.Find(m.GetStatus().GetConditions(), "Ready"); r.GetReason() != "Running" {
		t.Errorf("a machine running with a GPU reported broken is %v", r)
	}
	w.host.SetDevices(gpu)

	stopped := computev1alpha1.VirtualMachineRunState_VIRTUAL_MACHINE_RUN_STATE_STOPPED
	w.applyGPUVM("web", stopped)
	w.waitVMReason("web", computeapi.ReasonStopped)
	w.host.SetDevices(broken)
	w.applyGPUVM("web", 0)
	vm := w.waitVMReason("web", computeapi.ReasonDeviceNotUsable)
	if r := vmReadyOf(w, "web"); !strings.Contains(r.GetMessage(), "gpu0") || !strings.Contains(r.GetMessage(), "power the host off") {
		t.Errorf("the waiting VM %v says %v", vm.GetMetadata().GetName(), r)
	}
	if _, ok := w.host.Snapshot().VMs[uid]; ok {
		t.Error("the VM started with a device that cannot be used")
	}
	if d := w.waitDevice(false); d.GetMessage() != broken.Problem {
		t.Errorf("the node reports %v", d)
	}
	w.host.SetDevices(gpu)
	w.waitVMReason("web", "Running")

	if _, err := w.root.Delete(context.Background(), registry.VirtualMachine, client.Key{Project: project, Name: "web"}); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "web is gone", func() bool {
		_, ok := get[*computev1alpha1.VirtualMachine](w, registry.VirtualMachine, "web")
		return !ok
	})
	w.applyGPUVM("next", 0)
	w.waitVMReason("next", "Running")
}
