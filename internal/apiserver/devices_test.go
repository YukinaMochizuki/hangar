package apiserver

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// nodeOffering reports a node ready with memMiB of memory and 200 GiB of
// disk, offering a usable device of each name.
func nodeOffering(t *testing.T, s *Server, system context.Context, node string, memMiB int64, names ...string) {
	t.Helper()
	nodeSized(t, s, system, node, memMiB, 200)
	obj, err := s.get(system, registry.Node, resource.Key{Name: node})
	if err != nil {
		t.Fatal(err)
	}
	status := proto.Clone(obj.(*computev1alpha1.Node).GetStatus()).(*computev1alpha1.NodeStatus)
	for _, n := range names {
		status.Devices = append(status.Devices, &computev1alpha1.NodeDevice{Name: n, Model: "Example GPU", Addresses: []string{"0000:01:00.0"}, Usable: true})
	}
	if _, err := s.backend(registry.Node).UpdateStatus(asNode(system, node), resource.Key{Name: node}, status, nil); err != nil {
		t.Fatal(err)
	}
}

// vmWith is a VM of the disk "<name>-root" given devices, each "node/name".
func vmWith(name string, devices ...string) *computev1alpha1.VirtualMachine {
	vm := vmOfDisk(name, name+"-root")
	for _, d := range devices {
		node, dev, _ := strings.Cut(d, "/")
		vm.Spec.Devices = append(vm.Spec.Devices, &computev1alpha1.VirtualMachineDevice{Node: node, Name: dev})
	}
	return vm
}

func wantRefusedSaying(t *testing.T, err error, code connect.Code, says ...string) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Errorf("got %v, want %s", err, code)
		return
	}
	for _, w := range says {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("refused with %q, which does not say %q", err, w)
		}
	}
}

// TestOnlyAdministratorsGiveDevices: a project's owner neither gives a VM a
// device, takes it away nor moves the VM, and changes the rest of it.
func TestOnlyAdministratorsGiveDevices(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, func(c *Config) { c.Nodes = []string{"n1"} })
	waitNode(t, s, "n1")
	nodeOffering(t, s, system, "n1", 8192, "gpu0")
	root := asRoot(t, s, system)
	project(t, s, user, "ops")
	b := s.backend(registry.VirtualMachine)

	_, err := b.Apply(user, vmWith("a", "n1/gpu0"))
	wantRefusedSaying(t, err, connect.CodePermissionDenied, "only platform administrators")
	// Nor does the refusal tell what there is.
	_, err = b.Apply(user, vmWith("a", "n9/gpu9"))
	wantRefusedSaying(t, err, connect.CodePermissionDenied, "only platform administrators")

	if _, err := b.Apply(root, vmWith("a", "n1/gpu0")); err != nil {
		t.Fatal(err)
	}
	stopped := vmWith("a", "n1/gpu0")
	stopped.Spec.RunState = computev1alpha1.VirtualMachineRunState_VIRTUAL_MACHINE_RUN_STATE_STOPPED
	if _, err := b.Apply(user, stopped); err != nil {
		t.Errorf("its project's owner stopping a VM with a device: %v", err)
	}
	_, err = b.Apply(user, vmWith("a"))
	wantRefusedSaying(t, err, connect.CodePermissionDenied, "only platform administrators")

	if _, err := callMove(s, user, moveReq(true, "VirtualMachine/a")); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("its project's owner moving a VM with a device: %v, want it denied", err)
	}
	if _, err := callMove(s, root, moveReq(true, "VirtualMachine/a")); connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Errorf("an administrator moving a VM with a device: %v", err)
	}
	if _, err := b.Apply(root, vmWith("a")); err != nil {
		t.Errorf("an administrator taking a device away: %v", err)
	}
}

func TestDeviceAdmission(t *testing.T) {
	t.Parallel()
	s, system, _ := runningWith(t, func(c *Config) { c.Nodes = []string{"n1", "n2"} })
	waitNode(t, s, "n1")
	waitNode(t, s, "n2")
	nodeOffering(t, s, system, "n1", 8192, "gpu0", "gpu1")
	root := asRoot(t, s, system)
	b := s.backend(registry.VirtualMachine)
	resources := func(r *computev1alpha1.VirtualMachineResources) *computev1alpha1.VirtualMachine {
		vm := vmWith("a", "n1/gpu0")
		vm.Spec.Resources = r
		return vm
	}
	for name, tt := range map[string]struct {
		vm   *computev1alpha1.VirtualMachine
		code connect.Code
		says string
	}{
		"a node that is none":       {vmWith("a", "n9/gpu0"), connect.CodeFailedPrecondition, `node "n9" does not exist`},
		"a node with no devices":    {vmWith("a", "n2/gpu0"), connect.CodeFailedPrecondition, "offers no devices"},
		"a device that is none":     {vmWith("a", "n1/gpu7"), connect.CodeFailedPrecondition, "only gpu0, gpu1"},
		"no name":                   {vmWith("a", "n1/"), connect.CodeInvalidArgument, "spec.devices[0].name"},
		"no node":                   {vmWith("a", "/gpu0"), connect.CodeInvalidArgument, "spec.devices[0].node"},
		"a device twice":            {vmWith("a", "n1/gpu0", "n1/gpu0"), connect.CodeInvalidArgument, "given twice"},
		"devices of two nodes":      {vmWith("a", "n1/gpu0", "n2/gpu0"), connect.CodeInvalidArgument, "one node"},
		"more devices than allowed": {vmWith("a", "n1/a", "n1/b", "n1/c", "n1/d", "n1/e"), connect.CodeInvalidArgument, "at most 4"},
		"burstable":                 {resources(&computev1alpha1.VirtualMachineResources{CpuBaseline: 20}), connect.CodeInvalidArgument, "not burstable"},
		"part of its memory reserved": {
			resources(&computev1alpha1.VirtualMachineResources{Memory: "2Gi", MemoryReserved: "1Gi"}), connect.CodeInvalidArgument, "holds all its memory",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := b.Apply(root, tt.vm)
			wantRefusedSaying(t, err, tt.code, tt.says)
		})
	}
	if _, err := b.Apply(root, resources(&computev1alpha1.VirtualMachineResources{Cpu: "1", Memory: "2Gi", MemoryReserved: "2Gi"})); err != nil {
		t.Errorf("a VM with a device and all its memory reserved: %v", err)
	}
	// What it has is its own, whatever its node says since.
	nodeSized(t, s, system, "n1", 8192, 200)
	again := vmWith("a", "n1/gpu0")
	again.Spec.RunState = computev1alpha1.VirtualMachineRunState_VIRTUAL_MACHINE_RUN_STATE_STOPPED
	if _, err := b.Apply(root, again); err != nil {
		t.Errorf("a VM keeping a device its node no longer offers: %v", err)
	}
}

// TestADeviceIsOneVMs: a VM of any project is refused a device another has,
// told who has it, running or not, and gets it once the other lists it no
// more or is gone.
func TestADeviceIsOneVMs(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, func(c *Config) { c.Nodes = []string{"n1"} })
	waitNode(t, s, "n1")
	nodeOffering(t, s, system, "n1", 8192, "gpu0", "gpu1")
	root := asRoot(t, s, system)
	project(t, s, user, "ops")
	b := s.backend(registry.VirtualMachine)
	second := func() *computev1alpha1.VirtualMachine {
		vm := vmWith("b", "n1/gpu0")
		vm.Metadata.Project = "ops"
		return vm
	}

	first := vmWith("a", "n1/gpu0")
	first.Spec.RunState = computev1alpha1.VirtualMachineRunState_VIRTUAL_MACHINE_RUN_STATE_STOPPED
	res, err := b.Apply(root, first)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.Apply(root, second())
	wantRefusedSaying(t, err, connect.CodeFailedPrecondition, "virtual machine a of project web", "whether or not the VM runs")

	// Its machine has the device until its controller has written it.
	m := vmMachine("a", "a-root", "n1", computev1alpha1.MachineRunState_MACHINE_RUN_STATE_RUNNING)
	ref := vmRef(res.Object.(*computev1alpha1.VirtualMachine))
	ref.Controller = true
	m.Metadata.OwnerReferences = []*metav1.OwnerReference{ref}
	m.Spec.Devices = []*computev1alpha1.MachineDevice{{Node: "n1", Name: "gpu0"}}
	madeDisk(t, s, system, user, "a-root", "n1", "10Gi")
	mres, err := s.backend(registry.Machine).Apply(system, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Apply(root, vmWith("a", "n1/gpu1")); err != nil {
		t.Fatalf("a VM changing its device: %v", err)
	}
	_, err = b.Apply(root, second())
	wantRefusedSaying(t, err, connect.CodeFailedPrecondition, "machine vm-a of project web")
	// Which its own VM may have back.
	if _, err := b.Apply(root, first); err != nil {
		t.Errorf("a VM taking back the device its machine still has: %v", err)
	}
	if _, err := b.Apply(root, vmWith("a", "n1/gpu1")); err != nil {
		t.Fatal(err)
	}

	other := machine("other", "")
	other.Spec.Boot = &computev1alpha1.MachineSpec_Firmware{Firmware: &computev1alpha1.FirmwareBoot{RootDisk: "other-root"}}
	other.Spec.Devices = []*computev1alpha1.MachineDevice{{Node: "n1", Name: "gpu0"}}
	madeDisk(t, s, system, user, "other-root", "n1", "10Gi")
	_, err = s.backend(registry.Machine).Apply(system, other)
	wantRefusedSaying(t, err, connect.CodeFailedPrecondition, "another machine's")

	rewritten := proto.Clone(mres.Object).(*computev1alpha1.Machine)
	rewritten.Spec.Devices = []*computev1alpha1.MachineDevice{{Node: "n1", Name: "gpu1"}}
	if _, err := s.backend(registry.Machine).Apply(system, rewritten); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Apply(root, second()); err != nil {
		t.Errorf("a device no VM or machine has any more: %v", err)
	}
}

// TestAVMGoesToItsDevicesNode: a VM given a device runs on the device's
// node however much room others have, with all its memory held there, and
// says so when it cannot; once placed it takes no device of another.
func TestAVMGoesToItsDevicesNode(t *testing.T) {
	t.Parallel()
	s, system, user := controlled(t, "n1", "n2")
	nodeOffering(t, s, system, "n1", 4096, "gpu0", "gpu1")
	nodeOffering(t, s, system, "n2", 65536, "gpu0")
	root := asRoot(t, s, system)
	if _, err := s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
	b := s.backend(registry.VirtualMachine)
	withDevice := func(name, mem, node, dev string) *computev1alpha1.VirtualMachine {
		vm := vmFromImage(name, "noble")
		vm.Spec.Resources = &computev1alpha1.VirtualMachineResources{Cpu: "1", Memory: mem}
		vm.Spec.Devices = []*computev1alpha1.VirtualMachineDevice{{Node: node, Name: dev}}
		return vm
	}
	if _, err := b.Apply(root, withDevice("a", "3Gi", "n1", "gpu0")); err != nil {
		t.Fatal(err)
	}
	waitMachine(t, s, system, "vm-a", "placed on its device's node", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "n1" && len(m.GetSpec().GetDevices()) == 1 && m.GetSpec().GetDevices()[0].GetName() == "gpu0"
	})
	_, err := b.Apply(root, withDevice("a", "3Gi", "n2", "gpu0"))
	wantRefusedSaying(t, err, connect.CodeInvalidArgument, "runs on node n1 and never moves")

	if _, err := b.Apply(root, withDevice("b", "2Gi", "n1", "gpu1")); err != nil {
		t.Fatal(err)
	}
	waitMachine(t, s, system, "vm-b", "waiting for its device's node to have room", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "" && strings.Contains(scheduled(m).GetMessage(), "2048Mi of memory free; it goes only to node n1, for its device gpu1")
	})
	// Nor is it placed once the node offers the device no more.
	nodeOffering(t, s, system, "n1", 65536, "gpu0")
	waitMachine(t, s, system, "vm-b", "waiting for its device to be offered", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "" && scheduled(m).GetMessage() == "node n1 does not offer its device gpu1"
	})

	// A disk elsewhere keeps it from both.
	if _, err := s.backend(registry.Disk).Apply(user, disk("far-root", "10Gi")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.backend(registry.Disk).UpdateStatus(system, resource.Key{Project: "web", Name: "far-root"},
		&storagev1alpha1.DiskStatus{Node: "n1", Size: "10Gi"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Apply(root, vmWith("far", "n2/gpu0")); err != nil {
		t.Fatal(err)
	}
	waitMachine(t, s, system, "vm-far", "kept between its disk and its device", func(m *computev1alpha1.Machine) bool {
		return scheduled(m).GetMessage() == "its disks live on node n1 and its devices are of node n2"
	})
}

// diskBinds is a store that runs bound as a disk is written onto a node.
type diskBinds struct {
	store.Store
	bound func()
}

func (d *diskBinds) Update(ctx context.Context, key store.Key, data []byte, expected int64) (int64, error) {
	if key.Kind == registry.Disk.Kind {
		if disk, ok := decodeDisk(store.Object{Key: key, Data: data}); ok && disk.GetStatus().GetNode() != "" {
			d.bound()
		}
	}
	return d.Store.Update(ctx, key, data, expected)
}

// TestNoDeviceIsGivenAsAVMsDiskIsBound: no VM is written while a VM's disk
// is bound to the node it is placed on, so it is not given a device of
// another node that the disk then keeps it from for good.
func TestNoDeviceIsGivenAsAVMsDiskIsBound(t *testing.T) {
	t.Parallel()
	var s *Server
	var binds, open atomic.Int32
	s, system, user := runningWith(t, func(c *Config) {
		c.DisableControllers = true
		c.Nodes = []string{"n1"}
		c.Store = &diskBinds{Store: c.Store, bound: func() {
			binds.Add(1)
			if s.attach.TryLock() {
				s.attach.Unlock()
				open.Add(1)
			}
		}}
	})
	waitNode(t, s, "n1")
	nodeOffering(t, s, system, "n1", 8192)
	if _, err := s.backend(registry.Disk).Apply(user, disk("a-root", "10Gi")); err != nil {
		t.Fatal(err)
	}
	res, err := s.backend(registry.Machine).Apply(system, vmMachine("a", "a-root", "", computev1alpha1.MachineRunState_MACHINE_RUN_STATE_RUNNING))
	if err != nil {
		t.Fatal(err)
	}
	placed, node, why, err := s.place(system, res.Object.(*computev1alpha1.Machine))
	if err != nil || placed == nil || node != "n1" {
		t.Fatalf("placed on %q: %s, %v", node, why, err)
	}
	if binds.Load() != 1 || open.Load() != 0 {
		t.Errorf("%d disks were bound, %d of them with VMs free to change; want 1 and 0", binds.Load(), open.Load())
	}
}

// TestAVMWithDevicesIsInNoPool: the machine of a VM given a device leaves
// its tenant's memory pool, so its node holds all its memory, and joins it
// again once the device is taken away.
func TestAVMWithDevicesIsInNoPool(t *testing.T) {
	t.Parallel()
	s, system, _ := controlled(t, "n1")
	nodeOffering(t, s, system, "n1", 16384, "gpu0")
	setDefaultPlan(t, s, pooledLimits("8Gi", 200))
	root := asRoot(t, s, system)
	if _, err := s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
	vm := vmFromImage("a", "noble")
	pool := &computev1alpha1.MemoryPool{Name: "acme", Size: "8192Mi"}
	for _, step := range []struct {
		what    string
		devices []*computev1alpha1.VirtualMachineDevice
		pool    *computev1alpha1.MemoryPool
	}{
		{"without a device", nil, pool},
		{"given a device", []*computev1alpha1.VirtualMachineDevice{{Node: "n1", Name: "gpu0"}}, nil},
		{"its device taken away", nil, pool},
	} {
		vm.Spec.Devices = step.devices
		if _, err := s.backend(registry.VirtualMachine).Apply(root, proto.Clone(vm)); err != nil {
			t.Fatalf("%s: %v", step.what, err)
		}
		waitMachine(t, s, system, vmMachineName("a"), step.what, func(m *computev1alpha1.Machine) bool {
			return m.GetSpec().GetNode() == "n1" && len(m.GetSpec().GetDevices()) == len(step.devices) && proto.Equal(m.GetSpec().GetMemoryPool(), step.pool)
		})
	}
}

func TestNodeDevicesAreChecked(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		devices []*computev1alpha1.NodeDevice
		ok      bool
	}{
		"none":             {nil, true},
		"two":              {[]*computev1alpha1.NodeDevice{{Name: "gpu0", Usable: true}, {Name: "gpu1", Message: "it did not reset"}}, true},
		"a bad name":       {[]*computev1alpha1.NodeDevice{{Name: "GPU 0", Usable: true}}, false},
		"one name twice":   {[]*computev1alpha1.NodeDevice{{Name: "gpu0", Usable: true}, {Name: "gpu0", Usable: true}}, false},
		"unusable, unsaid": {[]*computev1alpha1.NodeDevice{{Name: "gpu0"}}, false},
	} {
		if err := checkNodeStatus(&computev1alpha1.NodeStatus{Devices: tt.devices}); (err == nil) != tt.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestMachineDevicesAreChecked: a machine lists devices only to boot
// firmware and only of its own node, and a VM's is placed only once it
// lists what the VM has now, which keeps it off a node the device is not in.
func TestMachineDevicesAreChecked(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, func(c *Config) { c.Nodes = []string{"n1", "n2"} })
	waitNode(t, s, "n1")
	waitNode(t, s, "n2")
	nodeOffering(t, s, system, "n1", 8192, "gpu0")
	root := asRoot(t, s, system)
	vms, machines := s.backend(registry.VirtualMachine), s.backend(registry.Machine)
	gpu := []*computev1alpha1.MachineDevice{{Node: "n1", Name: "gpu0"}}

	ct := machine("ct", "")
	ct.Spec.Devices = gpu
	_, err := machines.Apply(system, ct)
	wantRefusedSaying(t, err, connect.CodeInvalidArgument, "only a firmware machine")

	res, err := vms.Apply(root, vmWith("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.backend(registry.Disk).Apply(user, disk("a-root", "10Gi")); err != nil {
		t.Fatal(err)
	}
	m := vmMachine("a", "a-root", "", computev1alpha1.MachineRunState_MACHINE_RUN_STATE_RUNNING)
	ref := vmRef(res.Object.(*computev1alpha1.VirtualMachine))
	ref.Controller = true
	m.Metadata.OwnerReferences = []*metav1.OwnerReference{ref}
	if _, err := machines.Apply(system, m); err != nil {
		t.Fatal(err)
	}
	if _, err := vms.Apply(root, vmWith("a", "n1/gpu0")); err != nil {
		t.Fatal(err)
	}
	if _, why, err := s.machineDeviceNode(system, m); err != nil || why == "" {
		t.Errorf("the scheduler goes on with a machine its VM has changed: %q, %v", why, err)
	}
	placed := func(node string, devices []*computev1alpha1.MachineDevice) error {
		p := proto.Clone(m).(*computev1alpha1.Machine)
		p.Metadata.ResourceVersion = 0
		p.Spec.Node, p.Spec.Devices = node, devices
		_, err := machines.Apply(system, p)
		return err
	}
	wantRefusedSaying(t, placed("n2", nil), connect.CodeFailedPrecondition, "the devices its virtual machine has now")
	wantRefusedSaying(t, placed("n2", gpu), connect.CodeInvalidArgument, "runs on node n2 and never moves")
	if err := placed("n1", gpu); err != nil {
		t.Errorf("placing it on its device's node: %v", err)
	}
}
