package apiserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/quantity"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// maxDevices bounds the host PCI devices of a VM.
const maxDevices = 4

// deviceRef names a host PCI device; VirtualMachineDevice and MachineDevice
// are ones.
type deviceRef interface {
	GetNode() string
	GetName() string
}

// device is a deviceRef as a value, for comparing.
type device struct{ node, name string }

func (d device) String() string { return fmt.Sprintf("device %q of node %q", d.name, d.node) }

func devicesOf[D deviceRef](refs []D) []device {
	var out []device
	for _, r := range refs {
		out = append(out, device{r.GetNode(), r.GetName()})
	}
	return out
}

// mayGiveDevices says whether p may give a VM host devices, take them from
// it, or move it with them.
func (s *Server) mayGiveDevices(p auth.Principal) bool {
	return s.authz.Allowed(p, authz.DevicesGive, authz.Target{})
}

// checkDeviceNames checks the shape of devices, the field named field: at
// most maxDevices, each once, all of one node.
func checkDeviceNames(field string, devices []device) error {
	if len(devices) > maxDevices {
		return invalid("%s: %d, at most %d", field, len(devices), maxDevices)
	}
	for i, d := range devices {
		if err := ValidName(d.node); err != nil {
			return invalid("%s[%d].node: %v", field, i, err)
		}
		if err := ValidName(d.name); err != nil {
			return invalid("%s[%d].name: %v", field, i, err)
		}
		if slices.Contains(devices[:i], d) {
			return invalid("%s[%d]: %v is given twice", field, i, d)
		}
		if d.node != devices[0].node {
			return invalid("%s[%d]: %v, but the first is of node %q; a VM runs on one node, which all its devices are of", field, i, d, devices[0].node)
		}
	}
	return nil
}

// validateVMDevices checks a VM's spec.devices, memory being its memory in
// bytes: who sets them, and each one it did not have before against its
// node and every other VM. The caller holds s.attach until the VM is
// written.
func (s *Server) validateVMDevices(ctx context.Context, p auth.Principal, old, vm *computev1alpha1.VirtualMachine, memory uint64) error {
	devices, had := devicesOf(vm.GetSpec().GetDevices()), devicesOf(old.GetSpec().GetDevices())
	// Who may not set them learns nothing of the nodes from the refusal.
	if !slices.Equal(devices, had) && !s.mayGiveDevices(p) {
		return denied("only platform administrators set or change spec.devices")
	}
	if len(devices) == 0 {
		return nil
	}
	if err := checkDeviceNames("spec.devices", devices); err != nil {
		return err
	}
	res := vm.GetSpec().GetResources()
	if b := canonicalBaseline(res.GetCpuBaseline()); b != 0 {
		return invalid("spec.resources.cpu_baseline %d: a VM with devices is not burstable, as its memory cannot be shared", b)
	}
	if reserved, err := reservedMemory(res.GetMemoryReserved(), memory); err != nil {
		return invalid("spec.resources.memory_reserved: %v", err)
	} else if reserved < memory {
		return invalid("spec.resources.memory_reserved %s is below spec.resources.memory %s: a VM with devices holds all its memory; leave it empty",
			res.GetMemoryReserved(), quantity.FormatMemory(memory))
	}
	meta := vm.GetMetadata()
	for _, d := range devices {
		if slices.Contains(had, d) {
			continue
		}
		if err := s.checkDeviceOffered(ctx, d); err != nil {
			return err
		}
		holder, err := s.deviceHolder(ctx, d, old.GetMetadata().GetUid())
		if err != nil {
			return err
		}
		if holder != "" {
			return failedPrecondition("%v is held by %s; a device is one VM's at a time, whether or not the VM runs", d, holder)
		}
	}
	if old == nil {
		return nil
	}
	obj, err := s.get(ctx, registry.Machine, resource.Key{Project: meta.GetProject(), Name: vmMachineName(meta.GetName())})
	if err != nil {
		return err
	}
	m, _ := obj.(*computev1alpha1.Machine)
	if ownedBy(m.GetMetadata(), old.GetMetadata().GetUid()) {
		return checkDevicesNode("virtual machine "+meta.GetName(), m.GetSpec().GetNode(), devices)
	}
	return nil
}

// checkDevicesNode refuses devices of a node other than node, the one what
// was placed on, if it was: a machine never moves.
func checkDevicesNode(what, node string, devices []device) error {
	if node == "" || len(devices) == 0 || devices[0].node == node {
		return nil
	}
	return invalid("%s runs on node %s and never moves, and %v is not there", what, node, devices[0])
}

// checkDeviceOffered refuses a device its node does not report.
func (s *Server) checkDeviceOffered(ctx context.Context, d device) error {
	obj, err := s.get(ctx, registry.Node, resource.Key{Name: d.node})
	if err != nil {
		return err
	}
	n, ok := obj.(*computev1alpha1.Node)
	if !ok {
		return failedPrecondition("node %q does not exist", d.node)
	}
	if offers(n, d.name) {
		return nil
	}
	var names []string
	for _, o := range n.GetStatus().GetDevices() {
		names = append(names, o.GetName())
	}
	if len(names) == 0 {
		return failedPrecondition("node %q offers no devices, so not %q; its host's settings name what it offers", d.node, d.name)
	}
	return failedPrecondition("node %q offers no device %q, only %s", d.node, d.name, strings.Join(names, ", "))
}

func offers(n *computev1alpha1.Node, name string) bool {
	return slices.ContainsFunc(n.GetStatus().GetDevices(), func(d *computev1alpha1.NodeDevice) bool { return d.GetName() == name })
}

// deviceHolder is, in words, who has d in any project besides the VM of uid
// and its machine: a VM that lists it, running or not, or a machine that
// still does; empty for none. One being deleted has it until it is gone.
func (s *Server) deviceHolder(ctx context.Context, d device, uid string) (string, error) {
	objs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.VirtualMachine.Kind})
	if err != nil {
		return "", err
	}
	for _, o := range objs {
		vm, ok := decodeVM(o)
		if !ok {
			return "", fmt.Errorf("decode virtual machine %s/%s", o.Project, o.Name)
		}
		if (uid == "" || vm.GetMetadata().GetUid() != uid) && slices.Contains(devicesOf(vm.GetSpec().GetDevices()), d) {
			return fmt.Sprintf("virtual machine %s of project %s", o.Name, o.Project), nil
		}
	}
	return s.deviceMachine(ctx, d, func(_ store.Object, m *computev1alpha1.Machine) bool {
		return uid != "" && ownedBy(m.GetMetadata(), uid)
	})
}

// deviceMachine is, in words, a machine that lists d, besides those except
// says; empty for none.
func (s *Server) deviceMachine(ctx context.Context, d device, except func(store.Object, *computev1alpha1.Machine) bool) (string, error) {
	objs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Machine.Kind})
	if err != nil {
		return "", err
	}
	for _, o := range objs {
		m, ok := decodeMachine(o)
		if !ok {
			return "", fmt.Errorf("decode machine %s/%s", o.Project, o.Name)
		}
		if slices.Contains(devicesOf(m.GetSpec().GetDevices()), d) && !except(o, m) {
			return fmt.Sprintf("machine %s of project %s", o.Name, o.Project), nil
		}
	}
	return "", nil
}

// checkMachineDevices checks the devices a machine lists, old its stored
// spec, nil on create. Its VM's admission has checked the same of the VMs;
// this keeps it true of the machines, which are what the nodes run. The
// caller holds s.attach until the machine is written.
func (s *Server) checkMachineDevices(ctx context.Context, meta *metav1.ObjectMeta, old, spec *computev1alpha1.MachineSpec) error {
	project, name := meta.GetProject(), meta.GetName()
	devices := devicesOf(spec.GetDevices())
	if old != nil && old.GetNode() == "" && spec.GetNode() != "" {
		// Placed by what it listed before its VM was given a device, it
		// could not get the device nor move to it.
		if now, ok, err := s.vmDevices(ctx, meta); err != nil {
			return err
		} else if ok && !slices.Equal(now, devices) {
			return failedPrecondition("machine %s is placed once it lists the devices its virtual machine has now", name)
		}
	}
	if len(devices) == 0 {
		return nil
	}
	if spec.GetFirmware() == nil {
		return invalid("spec.devices: only a firmware machine has devices")
	}
	if err := checkDeviceNames("spec.devices", devices); err != nil {
		return err
	}
	if err := checkDevicesNode("machine "+name, spec.GetNode(), devices); err != nil {
		return err
	}
	had := devicesOf(old.GetDevices())
	for _, d := range devices {
		if slices.Contains(had, d) {
			continue
		}
		holder, err := s.deviceMachine(ctx, d, func(o store.Object, _ *computev1alpha1.Machine) bool { return o.Project == project && o.Name == name })
		if err != nil {
			return err
		}
		if holder != "" {
			// The VM's status shows this to its project, which the other's
			// name is not for.
			return failedPrecondition("%v is another machine's", d)
		}
	}
	return nil
}

// vmDevices is what the VM whose machine meta is of has now; ok is false for
// a machine of no VM.
func (s *Server) vmDevices(ctx context.Context, meta *metav1.ObjectMeta) (devices []device, ok bool, err error) {
	for _, ref := range meta.GetOwnerReferences() {
		if !ref.GetController() || ref.GetKind() != registry.VirtualMachine.Kind {
			continue
		}
		obj, err := s.get(ctx, registry.VirtualMachine, resource.Key{Project: meta.GetProject(), Name: ref.GetName()})
		if err != nil {
			return nil, false, err
		}
		vm, _ := obj.(*computev1alpha1.VirtualMachine)
		return devicesOf(vm.GetSpec().GetDevices()), vm.GetMetadata().GetUid() == ref.GetUid(), nil
	}
	return nil, false, nil
}

// machineDeviceNode is the node m must go to for its devices, empty for a
// machine with none. why, if not empty, says what keeps m from being placed
// there. The caller holds s.attach until m is placed.
func (s *Server) machineDeviceNode(ctx context.Context, m *computev1alpha1.Machine) (node, why string, err error) {
	devices := devicesOf(m.GetSpec().GetDevices())
	if now, ok, err := s.vmDevices(ctx, m.GetMetadata()); err != nil {
		return "", "", err
	} else if ok && !slices.Equal(now, devices) {
		return "", "its virtual machine's devices have just changed", nil
	}
	if len(devices) == 0 {
		return "", "", nil
	}
	node = devices[0].node
	obj, err := s.get(ctx, registry.Node, resource.Key{Name: node})
	if err != nil {
		return "", "", err
	}
	n, _ := obj.(*computev1alpha1.Node)
	for _, d := range devices {
		if !offers(n, d.name) {
			return "", fmt.Sprintf("node %s does not offer its device %s", node, d.name), nil
		}
	}
	return node, "", nil
}

// checkNodeStatus checks what a node reports that others are shown or that
// is looked up by name.
func checkNodeStatus(status proto.Message) error {
	st := status.(*computev1alpha1.NodeStatus)
	if err := computeapi.CheckPlacement(st.GetPlacement()); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, d := range st.GetDevices() {
		if err := ValidName(d.GetName()); err != nil {
			return fmt.Errorf("devices: name %w", err)
		}
		if seen[d.GetName()] {
			return fmt.Errorf("devices: %q is listed twice", d.GetName())
		}
		seen[d.GetName()] = true
		if !d.GetUsable() && d.GetMessage() == "" {
			return errors.New("devices: " + d.GetName() + " is not usable, and no message says why")
		}
	}
	return nil
}
