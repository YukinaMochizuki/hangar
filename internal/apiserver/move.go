package apiserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/object"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/node/resolver"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// moves serves MoveService (docs/decisions/project-move.md). This layer
// moves VirtualMachines, with their Machines and the root disks made for
// them, and Disks; anything else that touches what moves refuses the move.
type moves struct{ s *Server }

// errMoveUnwritten ends a move's transaction without its writes: a preview,
// or a move refused after it wrote.
var errMoveUnwritten = errors.New("move not written")

// movedKinds are the kinds a request may name.
var movedKinds = []registry.Resource{registry.VirtualMachine, registry.Disk}

// previewKinds are the kinds whose objects, in either project, a move reads
// to decide what it does: its preview is a digest of them all.
var previewKinds = func() []registry.Resource {
	rs := []registry.Resource{
		registry.VirtualMachine, registry.Container, registry.Machine, registry.Disk, registry.FileShare,
		registry.Address, registry.PortForward, registry.PublicEndpoint, registry.EndpointService,
		registry.NetworkEndpoint, registry.Network, registry.SecurityGroup, registry.CustomImage,
	}
	for _, r := range registry.All {
		if _, counted := quotaCounters[r.Kind]; counted && r.ProjectScoped() && !slices.ContainsFunc(rs, func(have registry.Resource) bool { return have.Kind == r.Kind }) {
			rs = append(rs, r)
		}
	}
	slices.SortFunc(rs, func(a, b registry.Resource) int { return strings.Compare(a.Kind, b.Kind) })
	return rs
}()

// Move checks the request and the caller's grants on what it names, then,
// holding every lock a write of what moves takes, decides and writes the
// move in one store transaction. A preview is the same transaction, ended
// without its writes, so what it answers is what a move would do.
func (m moves) Move(ctx context.Context, req *connect.Request[tenancyv1alpha1.MoveRequest]) (*connect.Response[tenancyv1alpha1.MoveResponse], error) {
	s := m.s
	p, err := s.begin(ctx, false)
	if err != nil {
		return nil, err
	}
	r := req.Msg
	if err := validateMoveRequest(r); err != nil {
		return nil, err
	}
	// Grants first, on what the caller named: a refusal says nothing of
	// what either project holds.
	for _, o := range r.GetObjects() {
		if err := s.mayMove(p, movedKind(o.GetKind()), o.GetName(), r.GetSourceProject(), r.GetTargetProject()); err != nil {
			return nil, err
		}
	}
	// In the order every other write takes them: ipam, then attach, then
	// quota.
	s.ipam.Lock()
	defer s.ipam.Unlock()
	s.attach.Lock()
	defer s.attach.Unlock()
	s.quota.Lock()
	defer s.quota.Unlock()
	sys := holding(s.system(ctx), &s.ipam, &s.attach, &s.quota)
	var res *tenancyv1alpha1.MoveResponse
	err = s.atomically(sys, func(ctx context.Context) error {
		mv := &move{s: s, p: p, req: r}
		var err error
		if res, err = mv.run(ctx); err != nil {
			return err
		}
		if r.GetValidateOnly() || len(res.GetRefusals()) > 0 {
			return errMoveUnwritten
		}
		return nil
	})
	if err != nil && !errors.Is(err, errMoveUnwritten) {
		return nil, apiError(err)
	}
	if !r.GetValidateOnly() && len(res.GetRefusals()) > 0 {
		return nil, failedPrecondition("the move is refused:\n- %s", strings.Join(res.GetRefusals(), "\n- "))
	}
	if !r.GetValidateOnly() {
		res.Preview = ""
	}
	return connect.NewResponse(res), nil
}

func validateMoveRequest(r *tenancyv1alpha1.MoveRequest) error {
	if err := ValidName(r.GetSourceProject()); err != nil {
		return invalid("source_project: %v", err)
	}
	if err := ValidName(r.GetTargetProject()); err != nil {
		return invalid("target_project: %v", err)
	}
	if r.GetSourceProject() == r.GetTargetProject() {
		return invalid("target_project: the object is already in project %q", r.GetSourceProject())
	}
	if len(r.GetObjects()) == 0 {
		return invalid("objects: name at least one object to move")
	}
	seen := map[string]bool{}
	for i, o := range r.GetObjects() {
		if movedKind(o.GetKind()).Kind == "" {
			return invalid("objects[%d].kind: %q cannot be moved; VirtualMachine and Disk can", i, o.GetKind())
		}
		if err := ValidName(o.GetName()); err != nil {
			return invalid("objects[%d].name: %v", i, err)
		}
		k := o.GetKind() + "/" + o.GetName()
		if seen[k] {
			return invalid("objects[%d]: %s %s is named twice", i, o.GetKind(), o.GetName())
		}
		seen[k] = true
	}
	ifaces := map[string]bool{}
	for i, nic := range r.GetInterfaces() {
		if nic.GetMachine().GetKind() != registry.VirtualMachine.Kind || !seen[registry.VirtualMachine.Kind+"/"+nic.GetMachine().GetName()] {
			return invalid("interfaces[%d].machine: not a VirtualMachine this move names", i)
		}
		k := nic.GetMachine().GetName() + "/" + nic.GetInterface()
		if ifaces[k] {
			return invalid("interfaces[%d]: interface %s of %s is given twice", i, nic.GetInterface(), nic.GetMachine().GetName())
		}
		ifaces[k] = true
		if nic.GetNetwork() != "" {
			if err := ValidName(nic.GetNetwork()); err != nil {
				return invalid("interfaces[%d].network: %v", i, err)
			}
		}
		if err := validateSecurityGroupNames(i, nic.GetSecurityGroups()); err != nil {
			return err
		}
	}
	return nil
}

// movedKind is the kind of movedKinds named kind, the zero Resource if
// none is.
func movedKind(kind string) registry.Resource {
	for _, r := range movedKinds {
		if r.Kind == kind {
			return r
		}
	}
	return registry.Resource{}
}

// mayMove refuses p moving the object of r named name from one project to
// another unless p may delete it in the first and apply it in the second.
func (s *Server) mayMove(p auth.Principal, r registry.Resource, name, from, to string) error {
	b := s.backend(r)
	asked := fmt.Sprintf("%s %s", strings.ToLower(r.Kind), name)
	if err := b.authorize(p, authz.Delete, b.target(resource.Key{Project: from, Name: name}, nil), asked+" in project "+from); err != nil {
		return err
	}
	return b.authorize(p, authz.Apply, b.target(resource.Key{Project: to, Name: name}, nil), asked+" in project "+to)
}

// move is one Move call's work, in its transaction.
type move struct {
	s   *Server
	p   auth.Principal
	req *tenancyv1alpha1.MoveRequest

	vms      []*computev1alpha1.VirtualMachine
	machines map[string]*computev1alpha1.Machine // by VM name; absent if it has none
	disks    []*storagev1alpha1.Disk
	// in is every object that moves, as "Kind/name".
	in map[string]bool
	// target is the target project, whose uid a moved object's owner
	// reference to its project takes.
	target *tenancyv1alpha1.Project

	res *tenancyv1alpha1.MoveResponse
}

func (mv *move) from() string { return mv.req.GetSourceProject() }
func (mv *move) to() string   { return mv.req.GetTargetProject() }

func (mv *move) refuse(format string, args ...any) {
	mv.res.Refusals = append(mv.res.Refusals, fmt.Sprintf(format, args...))
}

func (mv *move) change(kind, name, what, was, now, note string) {
	mv.res.Changes = append(mv.res.Changes, &tenancyv1alpha1.MoveChange{
		Object: &tenancyv1alpha1.MoveObject{Kind: kind, Name: name}, What: what, OldValue: was, NewValue: now, Note: note,
	})
}

// run decides the move and writes it through the transaction in ctx. It
// answers an error only for what no change to the projects would mend; a
// refusal, which one would, is in the answer, and its caller then ends the
// transaction without the writes.
func (mv *move) run(ctx context.Context) (*tenancyv1alpha1.MoveResponse, error) {
	s := mv.s
	mv.res = &tenancyv1alpha1.MoveResponse{}
	tenant, err := mv.projects(ctx)
	if err != nil {
		return nil, err
	}
	digest, err := mv.digest(ctx, tenant)
	if err != nil {
		return nil, err
	}
	if prev := mv.req.GetPreview(); prev != "" && prev != digest {
		return nil, connect.NewError(connect.CodeAborted, errors.New(
			"something the move reads has changed since its preview; preview it again"))
	}
	if err := mv.gather(ctx); err != nil {
		return nil, err
	}
	if err := mv.check(ctx); err != nil {
		return nil, err
	}
	if len(mv.res.GetRefusals()) > 0 {
		return mv.res, nil
	}
	nics, err := mv.landing(ctx)
	if err != nil {
		return nil, err
	}
	if len(mv.res.GetRefusals()) > 0 {
		return mv.res, nil
	}

	t, err := s.tenant(ctx, tenant)
	if err != nil {
		return nil, err
	}
	_, planLimits, err := s.planOf(ctx, t)
	if err != nil {
		return nil, err
	}
	before, err := s.tally(ctx, tenant, nil)
	if err != nil {
		return nil, err
	}
	if err := mv.write(ctx, nics); err != nil {
		return nil, err
	}
	for _, vm := range mv.vms {
		moved := proto.Clone(vm).(*computev1alpha1.VirtualMachine)
		moved.Metadata.Project = mv.to()
		if err := s.checkAliasesFree(ctx, mv.to(), holderOf("virtual machine", moved.GetMetadata(), nics[vm.GetMetadata().GetName()])); err != nil {
			mv.refuse("virtual machine %s: %s in project %s", vm.GetMetadata().GetName(), connectMessage(err), mv.to())
		}
	}
	after, err := s.tally(ctx, tenant, nil)
	if err != nil {
		return nil, err
	}
	if err := projectFits(mv.to(), tenant, before, after, planLimits.memoryLimitPercent()); err != nil {
		mv.refuse("%s", connectMessage(err))
	}
	if len(mv.res.GetRefusals()) > 0 {
		mv.res.Changes, mv.res.Objects = nil, nil
		return mv.res, nil
	}
	mv.res.Preview = digest
	return mv.res, nil
}

// connectMessage is err's message without the code connect prefixes it
// with.
func connectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// projects checks both projects exist, live, in one tenant, and answers it.
func (mv *move) projects(ctx context.Context) (string, error) {
	var tenants []string
	for i, name := range []string{mv.from(), mv.to()} {
		obj, err := mv.s.get(ctx, registry.Project, resource.Key{Name: name})
		if err != nil {
			return "", err
		}
		if obj == nil {
			return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("project %q does not exist", name))
		}
		proj := obj.(*tenancyv1alpha1.Project)
		if proj.GetMetadata().GetDeleteTime() != nil {
			return "", failedPrecondition("project %q is being deleted", name)
		}
		tenants = append(tenants, proj.GetSpec().GetTenant())
		if i == 1 {
			mv.target = proj
		}
	}
	if tenants[0] != tenants[1] {
		return "", failedPrecondition("projects %q and %q are of different tenants; objects move only between projects of one tenant", mv.from(), mv.to())
	}
	return tenants[0], nil
}

// digest is the preview: a digest of what the move decides by, every object
// of previewKinds in either project, the projects, the tenant and its plan,
// so it changes with any create, delete or change of one. The tenant, its
// plan and the projects count by all but their status, which reports what
// every project of the tenant holds; a Machine by all but its status, of
// which only its phase and the generation it was observed at: the rest,
// such as the CPU credits its node reports every few minutes, would make a
// preview stale for nothing.
func (mv *move) digest(ctx context.Context, tenant string) (string, error) {
	h := sha256.New()
	add := func(r registry.Resource, key resource.Key) error {
		obj, err := mv.s.get(ctx, r, key)
		if err != nil || obj == nil {
			return err
		}
		return digestObject(h, withoutStatus(obj))
	}
	t, err := mv.s.tenant(ctx, tenant)
	if err != nil {
		return "", err
	}
	if err := digestObject(h, withoutStatus(t)); err != nil {
		return "", err
	}
	if err := add(registry.Plan, resource.Key{Name: cmp.Or(t.GetSpec().GetPlan(), DefaultPlan)}); err != nil {
		return "", err
	}
	for _, name := range []string{mv.from(), mv.to()} {
		if err := add(registry.Project, resource.Key{Name: name}); err != nil {
			return "", err
		}
		for _, r := range previewKinds {
			b := mv.s.backend(r)
			objs, _, err := mv.s.store.List(ctx, store.ListOptions{Kind: r.Kind, Project: name})
			if err != nil {
				return "", err
			}
			for _, o := range objs {
				obj, err := b.decode(o)
				if err != nil {
					return "", err
				}
				if m, ok := obj.(*computev1alpha1.Machine); ok {
					m.Status = &computev1alpha1.MachineStatus{
						Phase: m.GetStatus().GetPhase(), ObservedGeneration: m.GetStatus().GetObservedGeneration(),
					}
				}
				if err := digestObject(h, obj); err != nil {
					return "", err
				}
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// withoutStatus is a copy of obj with no status.
func withoutStatus(obj proto.Message) proto.Message {
	c := proto.Clone(obj)
	m := c.ProtoReflect()
	if fd := m.Descriptor().Fields().ByName("status"); fd != nil {
		m.Clear(fd)
	}
	return c
}

// digestObject adds obj to h, all but its resource version, which any write
// bumps.
func digestObject(h hash.Hash, obj proto.Message) error {
	c := proto.Clone(obj)
	object.Meta(c).ResourceVersion = 0
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(c)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(h, "%T %d\n", c, len(b))
	_, _ = h.Write(b)
	return nil
}

// gather reads what is named, and adds what each VM owns: its Machine, and
// the root disk made for it from an image.
func (mv *move) gather(ctx context.Context) error {
	s := mv.s
	mv.machines = map[string]*computev1alpha1.Machine{}
	mv.in = map[string]bool{}
	var diskNames []string
	for _, o := range mv.req.GetObjects() {
		key := resource.Key{Project: mv.from(), Name: o.GetName()}
		switch o.GetKind() {
		case registry.VirtualMachine.Kind:
			obj, err := s.get(ctx, registry.VirtualMachine, key)
			if err != nil {
				return err
			}
			if obj == nil {
				mv.refuse("virtual machine %s does not exist in project %s", o.GetName(), mv.from())
				continue
			}
			vm := obj.(*computev1alpha1.VirtualMachine)
			mv.vms = append(mv.vms, vm)
			mv.in[registry.VirtualMachine.Kind+"/"+o.GetName()] = true
			mobj, err := s.get(ctx, registry.Machine, resource.Key{Project: mv.from(), Name: vmMachineName(o.GetName())})
			if err != nil {
				return err
			}
			if m, ok := mobj.(*computev1alpha1.Machine); ok && ownedBy(m.GetMetadata(), vm.GetMetadata().GetUid()) {
				mv.machines[o.GetName()] = m
				mv.in[registry.Machine.Kind+"/"+m.GetMetadata().GetName()] = true
			}
			if vm.GetSpec().GetRootDisk().GetFromImage() != nil {
				diskNames = append(diskNames, rootDiskName(o.GetName()))
			}
		case registry.Disk.Kind:
			diskNames = append(diskNames, o.GetName())
		}
	}
	for _, name := range diskNames {
		if mv.in[registry.Disk.Kind+"/"+name] {
			continue
		}
		obj, err := s.get(ctx, registry.Disk, resource.Key{Project: mv.from(), Name: name})
		if err != nil {
			return err
		}
		if obj == nil {
			if !slices.ContainsFunc(mv.req.GetObjects(), func(o *tenancyv1alpha1.MoveObject) bool {
				return o.GetKind() == registry.Disk.Kind && o.GetName() == name
			}) {
				// The root disk of a VM its controller has yet to make.
				continue
			}
			mv.refuse("disk %s does not exist in project %s", name, mv.from())
			continue
		}
		d := obj.(*storagev1alpha1.Disk)
		named := slices.ContainsFunc(mv.req.GetObjects(), func(o *tenancyv1alpha1.MoveObject) bool {
			return o.GetKind() == registry.Disk.Kind && o.GetName() == name
		})
		// The VM's own, as its controller has it (ensureRootDisk): made for
		// it, whether or not it is to outlive it.
		if !named && !slices.ContainsFunc(mv.vms, func(vm *computev1alpha1.VirtualMachine) bool {
			return d.GetMetadata().GetAnnotations()[RootDiskOf] == vm.GetMetadata().GetUid()
		}) {
			// Of the VM's root disk's name, but not made for it: checked as
			// any other disk it uses.
			continue
		}
		if !named {
			// It moves without being named: the caller still needs the
			// grants on it a named one needs.
			if err := s.mayMove(mv.p, registry.Disk, name, mv.from(), mv.to()); err != nil {
				return err
			}
		}
		mv.disks = append(mv.disks, d)
		mv.in[registry.Disk.Kind+"/"+name] = true
	}
	return nil
}

// check refuses what keeps the set from moving: a machine not stopped, a
// set not closed, something pointing at what moves, a name taken in the
// target.
func (mv *move) check(ctx context.Context) error {
	s := mv.s
	for _, vm := range mv.vms {
		name := vm.GetMetadata().GetName()
		if vm.GetMetadata().GetDeleteTime() != nil {
			mv.refuse("virtual machine %s is being deleted", name)
		}
		if vmRuns(vm.GetSpec()) {
			mv.refuse("virtual machine %s is not asked to stop: stop it (hangar stop vm %s), wait until it has stopped, and move it then", name, name)
		} else if m := mv.machines[name]; m != nil && !machineHasStopped(m) {
			mv.refuse("virtual machine %s has not been reported stopped yet: wait until it has (hangar stop vm %s --wait)", name, name)
		}
		for _, d := range vmDisks(vm) {
			if mv.in[registry.Disk.Kind+"/"+d] {
				continue
			}
			obj, err := s.get(ctx, registry.Disk, resource.Key{Project: mv.from(), Name: d})
			if err != nil {
				return err
			}
			// A root disk its controller has yet to make is made in the
			// target.
			if obj != nil || d != rootDiskName(name) || vm.GetSpec().GetRootDisk().GetFromImage() == nil {
				mv.refuse("virtual machine %s uses disk %s, which is not in the move: name it too", name, d)
			}
		}
		for _, fs := range vm.GetSpec().GetFileShares() {
			mv.refuse("virtual machine %s mounts file share %s: virtual machines with file shares cannot be moved yet", name, fs.GetName())
		}
	}
	vms, err := mv.decodeAll(ctx, registry.VirtualMachine)
	if err != nil {
		return err
	}
	containers, err := mv.decodeAll(ctx, registry.Container)
	if err != nil {
		return err
	}
	machines, err := mv.decodeAll(ctx, registry.Machine)
	if err != nil {
		return err
	}
	held, err := s.heldSources(ctx, mv.from())
	if err != nil {
		return err
	}
	for _, d := range mv.disks {
		name := d.GetMetadata().GetName()
		if d.GetMetadata().GetDeleteTime() != nil {
			mv.refuse("disk %s is being deleted", name)
		}
		if image, ok := held[name]; ok {
			mv.refuse("disk %s is being captured by custom image %s: wait until the image is ready", name, image)
		}
		for _, o := range vms {
			vm := o.(*computev1alpha1.VirtualMachine)
			if slices.Contains(vmDisks(vm), name) && !mv.in[registry.VirtualMachine.Kind+"/"+vm.GetMetadata().GetName()] {
				mv.refuse("disk %s is used by virtual machine %s, which is not in the move: name it too, or take the disk off it", name, vm.GetMetadata().GetName())
			}
		}
		for _, o := range containers {
			c := o.(*computev1alpha1.Container)
			if slices.Contains(containerDisks(c.GetSpec()), name) {
				mv.refuse("disk %s is mounted by container %s: containers cannot be moved yet; take the disk off it first", name, c.GetMetadata().GetName())
			}
		}
		for _, o := range machines {
			m := o.(*computev1alpha1.Machine)
			// Whoever owns it: a machine left by a VM being deleted, or one
			// its owner no longer lists the disk on but its controller has
			// not rewritten yet, has the disk all the same.
			if listsDisk(m.GetSpec(), name) && !mv.in[registry.Machine.Kind+"/"+m.GetMetadata().GetName()] {
				mv.refuse("disk %s is attached to machine %s, which does not move: wait until its owner has let the disk go", name, m.GetMetadata().GetName())
			}
		}
	}
	if err := mv.checkPointers(ctx); err != nil {
		return err
	}
	for _, vm := range mv.vms {
		if err := mv.checkFree(ctx, registry.VirtualMachine, vm.GetMetadata().GetName()); err != nil {
			return err
		}
		if m := mv.machines[vm.GetMetadata().GetName()]; m != nil {
			if err := mv.checkFree(ctx, registry.Machine, m.GetMetadata().GetName()); err != nil {
				return err
			}
		}
	}
	for _, d := range mv.disks {
		if err := mv.checkFree(ctx, registry.Disk, d.GetMetadata().GetName()); err != nil {
			return err
		}
	}
	return nil
}

// checkPointers refuses objects of kinds that point at a machine, and do
// not move in this layer, pointing at a VM that does.
func (mv *move) checkPointers(ctx context.Context) error {
	type pointer struct {
		r   registry.Resource
		vm  func(proto.Message) string
		fix string
	}
	pointers := []pointer{
		{registry.Address, func(o proto.Message) string {
			return o.(*networkv1alpha1.Address).GetSpec().GetTarget().GetVirtualMachine()
		}, "addresses cannot move yet; delete it, and make it again in the target after the move, which gives it another address"},
		{registry.PortForward, func(o proto.Message) string {
			return o.(*networkv1alpha1.PortForward).GetSpec().GetTarget().GetVirtualMachine()
		}, "port forwards cannot move yet; delete it, and make it again in the target after the move, which gives it another port"},
		{registry.PublicEndpoint, func(o proto.Message) string {
			return o.(*networkv1alpha1.PublicEndpoint).GetSpec().GetTarget().GetVirtualMachine()
		}, "public endpoints cannot move yet; a public endpoint made again in the target has another hostname, and the old one stops working for good"},
		{registry.EndpointService, func(o proto.Message) string {
			return o.(*networkv1alpha1.EndpointService).GetSpec().GetTarget().GetVirtualMachine()
		}, "an endpoint service never moves: what its network endpoints reach in the target is for you to decide; delete it first"},
	}
	for _, pt := range pointers {
		objs, err := mv.decodeIn(ctx, pt.r, mv.from())
		if err != nil {
			return err
		}
		for _, o := range objs {
			if vm := pt.vm(o); vm != "" && mv.in[registry.VirtualMachine.Kind+"/"+vm] {
				mv.refuse("%s %s points at virtual machine %s: %s", strings.ToLower(pt.r.Kind), object.Meta(o).GetName(), vm, pt.fix)
			}
		}
		// One in the target waits for a machine of the name, and would take
		// the moved VM for it: its address, or the internet, on arrival.
		if objs, err = mv.decodeIn(ctx, pt.r, mv.to()); err != nil {
			return err
		}
		for _, o := range objs {
			if vm := pt.vm(o); vm != "" && mv.in[registry.VirtualMachine.Kind+"/"+vm] {
				mv.refuse("%s %s in project %s names virtual machine %s, and would take the moved one for it: delete it first",
					strings.ToLower(pt.r.Kind), object.Meta(o).GetName(), mv.to(), vm)
			}
		}
	}
	return nil
}

// checkFree refuses moving an object of r named name where the target holds
// one of that name.
func (mv *move) checkFree(ctx context.Context, r registry.Resource, name string) error {
	obj, err := mv.s.get(ctx, r, resource.Key{Project: mv.to(), Name: name})
	if err != nil {
		return err
	}
	if obj != nil {
		mv.refuse("project %s already has a %s named %s: a move never renames; delete or rename the one there first",
			mv.to(), strings.ToLower(r.Kind), name)
	}
	return nil
}

// decodeAll is every object of r in the source project.
func (mv *move) decodeAll(ctx context.Context, r registry.Resource) ([]proto.Message, error) {
	return mv.decodeIn(ctx, r, mv.from())
}

// decodeIn is every object of r in project.
func (mv *move) decodeIn(ctx context.Context, r registry.Resource, project string) ([]proto.Message, error) {
	b := mv.s.backend(r)
	objs, _, err := mv.s.store.List(ctx, store.ListOptions{Kind: r.Kind, Project: project})
	if err != nil {
		return nil, err
	}
	out := make([]proto.Message, 0, len(objs))
	for _, o := range objs {
		m, err := b.decode(o)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// landing is each VM's interfaces as the target has them, by VM name: on
// the network the request names for it, "default" if none, in the groups it
// names, the network's default group if none, with its aliases.
func (mv *move) landing(ctx context.Context) (map[string][]*computev1alpha1.NetworkInterface, error) {
	asked := map[string]*tenancyv1alpha1.MoveInterface{}
	for _, nic := range mv.req.GetInterfaces() {
		asked[nic.GetMachine().GetName()+"/"+nic.GetInterface()] = nic
	}
	out := map[string][]*computev1alpha1.NetworkInterface{}
	for _, vm := range mv.vms {
		name := vm.GetMetadata().GetName()
		have := vm.GetSpec().GetInterfaces()
		implicit := len(have) == 0
		if implicit {
			have = []*computev1alpha1.NetworkInterface{{Network: computeapi.DefaultNetwork}}
		}
		var nics []*computev1alpha1.NetworkInterface
		on := map[string]string{} // interface by network
		twice := false
		for i, nic := range have {
			iface := fmt.Sprintf("eth%d", i)
			landed := &computev1alpha1.NetworkInterface{Network: computeapi.DefaultNetwork, Aliases: slices.Clone(nic.GetAliases())}
			if a := asked[name+"/"+iface]; a != nil {
				if a.GetNetwork() != "" {
					landed.Network = a.GetNetwork()
				}
				landed.SecurityGroups = slices.Clone(a.GetSecurityGroups())
				delete(asked, name+"/"+iface)
			}
			if other, taken := on[landed.GetNetwork()]; taken {
				twice = true
				mv.refuse("virtual machine %s: %s and %s would both land on network %s of project %s: name another network for one of them in interfaces",
					name, other, iface, landed.GetNetwork(), mv.to())
			}
			on[landed.GetNetwork()] = iface
			nics = append(nics, landed)
		}
		if implicit && len(nics) == 1 && nics[0].GetNetwork() == computeapi.DefaultNetwork && len(nics[0].GetSecurityGroups()) == 0 {
			// Still the one a VM naming none has.
			nics = nil
		}
		if err := mv.s.validateInterfaces(ctx, mv.to(), nics); err != nil && !twice {
			mv.refuse("virtual machine %s: %s in project %s", name, connectMessage(err), mv.to())
		}
		out[name] = nics
	}
	for k := range asked {
		vm, iface, _ := strings.Cut(k, "/")
		return nil, invalid("interfaces: virtual machine %s has no interface %s", vm, iface)
	}
	return out, nil
}

// write moves every object, rewritten for the target, and records what
// changes for the user.
func (mv *move) write(ctx context.Context, nics map[string][]*computev1alpha1.NetworkInterface) error {
	s := mv.s
	for _, d := range mv.disks {
		moved := proto.Clone(d).(*storagev1alpha1.Disk)
		mv.retarget(moved.GetMetadata())
		if err := mv.moveObject(ctx, registry.Disk, d, moved); err != nil {
			return err
		}
	}
	for _, vm := range mv.vms {
		name := vm.GetMetadata().GetName()
		moved := proto.Clone(vm).(*computev1alpha1.VirtualMachine)
		mv.retarget(moved.GetMetadata())
		moved.Spec.Interfaces = nics[name]
		if vmHasTPM(vm) {
			if s.cfg.Secrets == nil {
				return connect.NewError(connect.CodeFailedPrecondition, errNoKEKForTPM)
			}
			key, err := s.cfg.Secrets.Open(vmTPMObject(vm), vm.GetSpec().GetTpm().GetSealedKey())
			if err != nil {
				return fmt.Errorf("open the TPM key of virtual machine %s: %w", name, err)
			}
			sealed, err := s.cfg.Secrets.Seal(vmTPMObject(moved), key)
			clear(key[tpmKeyEntry])
			if err != nil {
				return fmt.Errorf("seal the TPM key of virtual machine %s: %w", name, err)
			}
			moved.Spec.Tpm.SealedKey = sealed
			mv.change(registry.VirtualMachine.Kind, name, "TPM key", "sealed for project "+mv.from(), "sealed for project "+mv.to(),
				"The TPM's state is kept; only the key it is encrypted with is sealed again.")
		}
		if err := mv.moveObject(ctx, registry.VirtualMachine, vm, moved); err != nil {
			return err
		}
		mv.change(registry.VirtualMachine.Kind, name, "DNS name", dnsName(name, mv.from()), dnsName(name, mv.to()),
			"Other machines reach it by its new name; the old one stops resolving. The guest learns its new search domain from DHCP at its next start.")
		for _, nic := range machineInterfaces(nics[name]) {
			for _, a := range nic.GetAliases() {
				mv.change(registry.VirtualMachine.Kind, name, "DNS name (alias on "+nic.GetName()+")", dnsName(a, mv.from()), dnsName(a, mv.to()), "")
			}
		}
		if m := mv.machines[name]; m != nil {
			if err := mv.writeMachine(ctx, vm, m, nics[name]); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeMachine moves m, VM vm's machine, its interfaces onto nics: each
// gets an IPv4 address of its network in the target, and keeps its IPv6
// address, which is of its node's prefix, whatever the project.
func (mv *move) writeMachine(ctx context.Context, vm *computev1alpha1.VirtualMachine, m *computev1alpha1.Machine, nics []*computev1alpha1.NetworkInterface) error {
	vmName := vm.GetMetadata().GetName()
	moved := proto.Clone(m).(*computev1alpha1.Machine)
	mv.retarget(moved.GetMetadata())
	had := map[string]*computev1alpha1.MachineInterface{}
	for _, nic := range m.GetSpec().GetInterfaces() {
		had[nic.GetName()] = nic
	}
	landed := machineInterfaces(nics)
	for _, nic := range landed {
		old := had[nic.GetName()]
		nic.Ipv6 = old.GetIpv6()
		addr, err := mv.s.freeAddress(ctx, mv.to(), nic.GetNetwork())
		var b *blocked
		if errors.As(err, &b) {
			mv.refuse("virtual machine %s, %s: %s in project %s", vmName, nic.GetName(), b.message, mv.to())
			continue
		}
		if err != nil {
			return err
		}
		// One interface to a network, so no two of the machine draw from
		// one; an earlier machine of the move is written, so freeAddress
		// sees what it drew.
		nic.Ipv4 = addr
		mv.change(registry.VirtualMachine.Kind, vmName, "network of "+nic.GetName(), mv.from()+"/"+old.GetNetwork(), mv.to()+"/"+nic.GetNetwork(), "")
		mv.change(registry.VirtualMachine.Kind, vmName, "security groups of "+nic.GetName(),
			strings.Join(old.GetSecurityGroups(), ", "), strings.Join(nic.GetSecurityGroups(), ", "),
			"The groups of the network in the target, whose rules may differ from those of the same name in "+mv.from()+".")
		mv.change(registry.VirtualMachine.Kind, vmName, "IPv4 address of "+nic.GetName(), old.GetIpv4(), addr,
			"The guest gets it from DHCP at its next start; an address set by hand inside the guest has to be changed there.")
		if v6 := nic.GetIpv6(); v6 != "" {
			mv.change(registry.VirtualMachine.Kind, vmName, "IPv6 address of "+nic.GetName(), v6, v6, "Kept: it is of the node's prefix, not of the project.")
		}
	}
	moved.Spec.Interfaces = landed
	return mv.moveObject(ctx, registry.Machine, m, moved)
}

// retarget puts meta in the target project, with every owner reference
// naming the source: one to an object in it, and the one to the source
// Project itself, which would otherwise delete the moved object with it.
func (mv *move) retarget(meta *metav1.ObjectMeta) {
	meta.Project = mv.to()
	for _, ref := range meta.GetOwnerReferences() {
		if ref.GetProject() == mv.from() {
			ref.Project = mv.to()
		}
		if ref.GetKind() == registry.Project.Kind && ref.GetName() == mv.from() {
			ref.Name, ref.Uid = mv.to(), mv.target.GetMetadata().GetUid()
		}
	}
}

// moveObject writes moved, an object of r, at its key in the target in
// place of was, conditional on was being what the store holds.
func (mv *move) moveObject(ctx context.Context, r registry.Resource, was, moved proto.Message) error {
	b := mv.s.backend(r)
	meta := object.Meta(moved)
	if !object.SpecEqual(was, moved) {
		meta.Generation++
	}
	data, err := encode(moved)
	if err != nil {
		return err
	}
	from := b.storeKey(resource.Key{Project: mv.from(), Name: meta.GetName()})
	to := b.storeKey(resource.Key{Project: mv.to(), Name: meta.GetName()})
	if _, err := txOf(ctx).Move(ctx, from, to, data, object.Meta(was).GetResourceVersion()); err != nil {
		return err
	}
	mv.res.Objects = append(mv.res.Objects, &tenancyv1alpha1.MoveObject{Kind: r.Kind, Name: meta.GetName()})
	return nil
}

// dnsName is the name the resolvers of project answer for name.
func dnsName(name, project string) string {
	return name + "." + project + "." + strings.TrimSuffix(resolver.Zone, ".")
}
