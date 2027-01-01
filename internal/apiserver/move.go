package apiserver

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	secretsv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/conditions"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/object"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/customdomain"
	"github.com/YukinaMochizuki/hangar/internal/node/resolver"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// moves serves MoveService (docs/decisions/project-move.md). It moves
// VirtualMachines, with their Machines and the root disks made for them,
// Containers, with their Machines and the endpoints of their public ports,
// Disks, and FileShares, with their servers, and copies the Secrets moved
// Containers name. The Addresses, PortForwards and PublicEndpoints pointing
// at a moved machine move with it when the request asks; anything else
// that touches what moves refuses the move.
type moves struct{ s *Server }

// errMoveUnwritten ends a move's transaction without its writes: a preview,
// or a move refused after it wrote.
var errMoveUnwritten = errors.New("move not written")

// movedKinds are the kinds a request may name.
var movedKinds = []registry.Resource{registry.VirtualMachine, registry.Container, registry.Disk, registry.FileShare}

// movedKindNames are movedKinds in words: "VirtualMachine, Container, Disk
// and FileShare".
var movedKindNames = func() string {
	var names []string
	for _, r := range movedKinds {
		names = append(names, r.Kind)
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}()

// previewKinds are the kinds whose objects, in either project, a move reads
// to decide what it does: its preview is a digest of them all.
var previewKinds = func() []registry.Resource {
	rs := []registry.Resource{
		registry.VirtualMachine, registry.Container, registry.Machine, registry.Disk, registry.FileShare,
		registry.Address, registry.PortForward, registry.PublicEndpoint, registry.EndpointService,
		registry.NetworkEndpoint, registry.Network, registry.SecurityGroup, registry.CustomImage, registry.Secret,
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
	// ipv4Pools, which keeps a placed machine landing on a routed network
	// on its pool's nodes (routedLanding), then those of the kinds that
	// point at a machine, which keep one from being made pointing at a
	// machine as it leaves (addressBinding, portForwardPorts, and
	// customDomains, which an endpoint with hostnames takes), then quota.
	s.ipam.Lock()
	defer s.ipam.Unlock()
	s.attach.Lock()
	defer s.attach.Unlock()
	s.ipv4Pools.Lock()
	defer s.ipv4Pools.Unlock()
	s.addressBinding.Lock()
	defer s.addressBinding.Unlock()
	s.portForwardPorts.Lock()
	defer s.portForwardPorts.Unlock()
	s.customDomains.Lock()
	defer s.customDomains.Unlock()
	s.quota.Lock()
	defer s.quota.Unlock()
	sys := holding(s.system(ctx), &s.ipam, &s.attach, &s.ipv4Pools, &s.addressBinding, &s.portForwardPorts, &s.customDomains, &s.quota)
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
			return invalid("objects[%d].kind: %q cannot be moved; %s can", i, o.GetKind(), movedKindNames)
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
		kind := nic.GetMachine().GetKind()
		if (kind != registry.VirtualMachine.Kind && kind != registry.Container.Kind) || !seen[kind+"/"+nic.GetMachine().GetName()] {
			return invalid("interfaces[%d].machine: not a VirtualMachine or Container this move names", i)
		}
		k := kind + "/" + nic.GetMachine().GetName() + "/" + nic.GetInterface()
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
	shareNets := map[string]bool{}
	for i, sn := range r.GetFileShareNetworks() {
		if !seen[registry.FileShare.Kind+"/"+sn.GetFileShare()] {
			return invalid("file_share_networks[%d].file_share: not a FileShare this move names", i)
		}
		if err := ValidName(sn.GetNetwork()); err != nil {
			return invalid("file_share_networks[%d].network: %v", i, err)
		}
		if sn.GetTargetNetwork() != "" {
			if err := ValidName(sn.GetTargetNetwork()); err != nil {
				return invalid("file_share_networks[%d].target_network: %v", i, err)
			}
		}
		k := sn.GetFileShare() + "/" + sn.GetNetwork()
		if shareNets[k] {
			return invalid("file_share_networks[%d]: network %s of file share %s is given twice", i, sn.GetNetwork(), sn.GetFileShare())
		}
		shareNets[k] = true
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

	owners []*movedMachine
	disks  []*storagev1alpha1.Disk
	shares []*movedShare
	// endpoints are the endpoints moved containers own.
	endpoints []*networkv1alpha1.PublicEndpoint
	// addresses, forwards and userEndpoints are the Addresses, PortForwards
	// and PublicEndpoints made by the user that point at a moved machine, and
	// move with it at the request's recreate_dependents.
	addresses     []*networkv1alpha1.Address
	forwards      []*networkv1alpha1.PortForward
	userEndpoints []*networkv1alpha1.PublicEndpoint
	// in is every object that moves, as "Kind/name".
	in map[string]bool
	// owned is, for each object that moves without being named, and each
	// Secret copied, by "Kind/name", the named object it moves with: what a
	// change of it gives as its owner.
	owned map[string]*tenancyv1alpha1.MoveObject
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

// change records what the move does to the object of kind named name, with
// its owner if it moves without being named, and answers it.
func (mv *move) change(typ tenancyv1alpha1.MoveChangeType, kind, name, what, was, now, note string) *tenancyv1alpha1.MoveChange {
	c := &tenancyv1alpha1.MoveChange{
		Object: &tenancyv1alpha1.MoveObject{Kind: kind, Name: name}, What: what, OldValue: was, NewValue: now, Note: note,
		Type: typ, Owner: mv.owned[kind+"/"+name],
	}
	mv.res.Changes = append(mv.res.Changes, c)
	return c
}

// changed records a value of the object that the move changes.
func (mv *move) changed(kind, name, what, was, now, note string) *tenancyv1alpha1.MoveChange {
	return mv.change(tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_CHANGED, kind, name, what, was, now, note)
}

// kept records a value of the object that the move keeps.
func (mv *move) kept(kind, name, what, value, note string) {
	mv.change(tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_KEPT, kind, name, what, value, value, note)
}

// own records that the object of kind named name moves with owner, a named
// object, without being named itself.
func (mv *move) own(kind, name string, owner *tenancyv1alpha1.MoveObject) {
	mv.owned[kind+"/"+name] = owner
}

// ownedKinds are the kinds of what moves with a named object, in the order
// its changes come in under it.
var ownedKinds = []string{
	registry.Machine.Kind, registry.Disk.Kind, registry.PublicEndpoint.Kind, registry.Address.Kind, registry.PortForward.Kind, registry.Secret.Kind,
}

// order sorts the changes by named object, in the order the request names
// them: its own first, then those of each object it owns, by kind
// (ownedKinds) and name. A named object's kind is not among ownedKinds,
// which puts it first, but a named Disk's, which owns nothing. One object's
// come in the order write records them, which is fixed, and moveObject
// records its MOVES_WITH before the rest.
func (mv *move) order() {
	named := map[string]int{}
	for i, o := range mv.req.GetObjects() {
		named[o.GetKind()+"/"+o.GetName()] = i
	}
	group := func(c *tenancyv1alpha1.MoveChange) int {
		o := cmp.Or(c.GetOwner(), c.GetObject())
		return named[o.GetKind()+"/"+o.GetName()]
	}
	slices.SortStableFunc(mv.res.Changes, func(a, b *tenancyv1alpha1.MoveChange) int {
		return cmp.Or(
			cmp.Compare(group(a), group(b)),
			cmp.Compare(slices.Index(ownedKinds, a.GetObject().GetKind()), slices.Index(ownedKinds, b.GetObject().GetKind())),
			strings.Compare(a.GetObject().GetName(), b.GetObject().GetName()),
		)
	})
}

const movesWith = tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MOVES_WITH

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
	if err := mv.landing(ctx); err != nil {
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
	if err := mv.write(ctx); err != nil {
		return nil, err
	}
	for _, o := range mv.owners {
		meta := proto.Clone(o.meta()).(*metav1.ObjectMeta)
		meta.Project = mv.to()
		if err := s.checkAliasesFree(ctx, mv.to(), holderOf(o.words(), meta, o.nics)); err != nil {
			mv.refuse("%s %s: %s in project %s", o.words(), o.name(), connectMessage(err), mv.to())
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
	mv.order()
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
// and the CustomDomains the source's endpoints' hostnames are under, so it
// changes with any create, delete or change of one. Each counts by all but
// its status, but for the status fields the move reads (decidedStatus): a
// status write it does not read, such as a condition its controller
// reports, leaves a preview standing.
//
// Some reads are of nothing in the digest: the IPv6 addresses machines of
// other projects hold (holders), the hostnames and hostname claims of
// other projects' endpoints (checkEndpointHostnames, takeClaim, the
// claims checkPortEndpoints reads), and the tenant's BillingAccount type
// (poolTermsOf). Each can only add a refusal: what one changes after the
// preview refuses the move, writing nothing, rather than making it do
// other than the preview said.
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
				if err := digestObject(h, decidedStatus(obj)); err != nil {
					return "", err
				}
			}
		}
	}
	domains, err := mv.endpointDomains(ctx, tenant)
	if err != nil {
		return "", err
	}
	for _, d := range domains {
		// Its status, whether it is verified, decides nothing of a move:
		// which domain a hostname is under, and whether it lets a project
		// use it, are its spec's (customdomain.Of, Domain.Allows).
		if err := digestObject(h, withoutStatus(d)); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// endpointDomains are the CustomDomains, by name, that the hostnames of the
// source's endpoints are under: whether a moved endpoint keeps a hostname
// is its domain's spec.projects to say.
func (mv *move) endpointDomains(ctx context.Context, tenant string) ([]*networkv1alpha1.CustomDomain, error) {
	eps, err := mv.s.endpoints(ctx, mv.from())
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(eps, func(ep *networkv1alpha1.PublicEndpoint) bool { return len(ep.GetSpec().GetHostnames()) > 0 }) {
		return nil, nil
	}
	all, err := mv.s.allCustomDomains(ctx)
	if err != nil {
		return nil, err
	}
	views := domainViews(all, nil)
	under := map[string]bool{}
	for _, ep := range eps {
		for _, host := range ep.GetSpec().GetHostnames() {
			if d, ok := customdomain.Of(host, tenant, views); ok {
				under[d.Name] = true
			}
		}
	}
	out := slices.DeleteFunc(all, func(d *networkv1alpha1.CustomDomain) bool { return !under[d.GetMetadata().GetName()] })
	slices.SortFunc(out, func(a, b *networkv1alpha1.CustomDomain) int {
		return strings.Compare(a.GetMetadata().GetName(), b.GetMetadata().GetName())
	})
	return out, nil
}

// decidedStatus is a copy of obj with only the status fields a move reads
// of it, each kept in its case beside where it is read. They are every
// status read of move.run and what it calls, transaction included; one
// read anywhere else must be kept here too, or a preview misses it.
func decidedStatus(obj proto.Message) proto.Message {
	c := withoutStatus(obj)
	switch o := obj.(type) {
	case *computev1alpha1.Machine:
		// phase, observed_generation: whether it has stopped
		// (machineHasStopped).
		c.(*computev1alpha1.Machine).Status = &computev1alpha1.MachineStatus{
			Phase: o.GetStatus().GetPhase(), ObservedGeneration: o.GetStatus().GetObservedGeneration(),
		}
	case *networkv1alpha1.Address:
		// ipv6: the address it keeps (writeAddress) and who holds it
		// (checkRebinding); machine: whether it is being rebound
		// (checkRebinding).
		c.(*networkv1alpha1.Address).Status = &networkv1alpha1.AddressStatus{Ipv6: o.GetStatus().GetIpv6(), Machine: o.GetStatus().GetMachine()}
	case *networkv1alpha1.PortForward:
		// port: the one it keeps (writeForward); machine: whether it is
		// being rebound (checkRebinding); node: kept by the moved one, whose
		// status is written as it is.
		c.(*networkv1alpha1.PortForward).Status = &networkv1alpha1.PortForwardStatus{
			Port: o.GetStatus().GetPort(), Machine: o.GetStatus().GetMachine(), Node: o.GetStatus().GetNode(),
		}
	case *networkv1alpha1.PublicEndpoint:
		// machine: whether it is being rebound (checkRebinding).
		c.(*networkv1alpha1.PublicEndpoint).Status = &networkv1alpha1.PublicEndpointStatus{Machine: o.GetStatus().GetMachine()}
	case *networkv1alpha1.EndpointService:
		// machine: whether it is being rebound (checkRebinding).
		c.(*networkv1alpha1.EndpointService).Status = &networkv1alpha1.EndpointServiceStatus{Machine: o.GetStatus().GetMachine()}
	case *networkv1alpha1.NetworkEndpoint:
		// ipv4: an address of its network no machine may be given
		// (drawAddress, freeAddress, endpointAddresses).
		c.(*networkv1alpha1.NetworkEndpoint).Status = &networkv1alpha1.NetworkEndpointStatus{Ipv4: o.GetStatus().GetIpv4()}
	case *storagev1alpha1.FileShare:
		// node, addresses: kept by the moved share, its addresses rewritten
		// (writeShare), which reads whether it has a status at all; size:
		// what it counts against the target's limits (tally,
		// fileShareAmounts, shareGi).
		if st := o.GetStatus(); st != nil {
			c.(*storagev1alpha1.FileShare).Status = &storagev1alpha1.FileShareStatus{Node: st.GetNode(), Addresses: st.GetAddresses(), Size: st.GetSize()}
		}
	case *storagev1alpha1.Disk:
		// size: what it counts against the target's limits, as a disk, a
		// VM's root and an image's source (tally: diskAmounts, vmAmounts,
		// customImageAmounts; diskGi).
		c.(*storagev1alpha1.Disk).Status = &storagev1alpha1.DiskStatus{Size: o.GetStatus().GetSize()}
	case *computev1alpha1.Container:
		// disk: what its root disk has grown to, which it counts against
		// the target's limits (tally: containerAmounts, grownDisk).
		c.(*computev1alpha1.Container).Status = &computev1alpha1.ContainerStatus{Disk: o.GetStatus().GetDisk()}
	case *storagev1alpha1.CustomImage:
		// The Snapshotted and Ready conditions' status and reason: whether
		// it still holds the disk it captures (heldSources,
		// CustomImageHoldsSource), and whether it failed or is ready
		// (customImageAmounts); disk_size, used_size, virtual_size: what it
		// counts against the target's limits (tally, customImageAmounts).
		st := &storagev1alpha1.CustomImageStatus{
			DiskSize: o.GetStatus().GetDiskSize(), UsedSize: o.GetStatus().GetUsedSize(), VirtualSize: o.GetStatus().GetVirtualSize(),
		}
		for _, typ := range []string{computeapi.CustomImageSnapshotted, computeapi.CustomImageReady} {
			if cond := conditions.Find(o.GetStatus().GetConditions(), typ); cond != nil {
				st.Conditions = append(st.Conditions, &metav1.Condition{Type: typ, Status: cond.GetStatus(), Reason: cond.GetReason()})
			}
		}
		c.(*storagev1alpha1.CustomImage).Status = st
	}
	return c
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

// movedMachine is a VirtualMachine or Container that moves, with the
// Machine it owns: what moves the same way for either.
type movedMachine struct {
	r   registry.Resource
	obj proto.Message // as stored
	// machine is its Machine, nil while it has none.
	machine *computev1alpha1.Machine
	// nics are its interfaces as the target has them (landing).
	nics []*computev1alpha1.NetworkInterface
	// mounts are the networks it mounts each file share it declares from,
	// by share, in the source and in the target (landShares).
	mounts map[string]shareMount
}

// shareMount is the network a machine mounts a share from in the source,
// and the one it mounts it from in the target.
type shareMount struct{ from, to string }

// shares are the file shares o declares: those its Machine declares, and
// those it declares itself that its Machine does not yet, each once.
func (o *movedMachine) shares() []string {
	var out []string
	for _, f := range o.machine.GetSpec().GetFileShares() {
		out = append(out, f.GetFileShare())
	}
	var own []string
	if vm := o.vm(); vm != nil {
		own = vmShares(vm.GetSpec())
	} else {
		own = containerShares(o.container().GetSpec().GetVolumes())
	}
	for _, name := range own {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// movedShare is a FileShare that moves, with its server.
type movedShare struct {
	fs *storagev1alpha1.FileShare
	// server is its server Machine, nil while it has none.
	server *computev1alpha1.Machine
	// landed is, by each network it is on in the source, the network of the
	// target it lands on (landShares).
	landed map[string]string
	// was and now are its server's addresses by network, in the source and
	// in the target (writeShare), without their prefix lengths.
	was, now map[string]string
}

func (sh *movedShare) name() string { return sh.fs.GetMetadata().GetName() }

// networks are the networks it is on in the source, in order.
func (sh *movedShare) networks() []string { return shareNetworks(sh.fs.GetSpec()) }

// targets are the networks it lands on in the target, in the order of
// those it is on in the source.
func (sh *movedShare) targets() []string {
	var out []string
	for _, n := range sh.networks() {
		out = append(out, sh.landed[n])
	}
	return out
}

func (o *movedMachine) meta() *metav1.ObjectMeta { return object.Meta(o.obj) }
func (o *movedMachine) name() string             { return o.meta().GetName() }
func (o *movedMachine) key() string              { return o.r.Kind + "/" + o.name() }
func (o *movedMachine) words() string            { return kindWords(o.r.Kind) }

// vm is the VirtualMachine it is, nil for a Container.
func (o *movedMachine) vm() *computev1alpha1.VirtualMachine {
	vm, _ := o.obj.(*computev1alpha1.VirtualMachine)
	return vm
}

// container is the Container it is, nil for a VirtualMachine.
func (o *movedMachine) container() *computev1alpha1.Container {
	c, _ := o.obj.(*computev1alpha1.Container)
	return c
}

// machineName is the name its controller gives its Machine.
func (o *movedMachine) machineName() string {
	if o.vm() != nil {
		return vmMachineName(o.name())
	}
	return machineName(o.name())
}

// cli is its kind as the hangar CLI takes it.
func (o *movedMachine) cli() string {
	if o.vm() != nil {
		return "vm"
	}
	return "ct"
}

func (o *movedMachine) runs() bool {
	if vm := o.vm(); vm != nil {
		return vmRuns(vm.GetSpec())
	}
	return containerRuns(o.container().GetSpec())
}

func (o *movedMachine) interfaces() []*computev1alpha1.NetworkInterface {
	if vm := o.vm(); vm != nil {
		return vm.GetSpec().GetInterfaces()
	}
	return o.container().GetSpec().GetInterfaces()
}

// startsWith says how the machine learns what the move changed: at its
// next start, from DHCP for a VM's guest.
func (o *movedMachine) startsWith(what string) string {
	if o.vm() != nil {
		return "The guest learns " + what + " from DHCP at its next start"
	}
	return "The container learns " + what + " at its next start"
}

// kindWords is a kind as a refusal says it.
func kindWords(kind string) string {
	switch kind {
	case registry.VirtualMachine.Kind:
		return "virtual machine"
	case registry.PublicEndpoint.Kind:
		return "public endpoint"
	case registry.PortForward.Kind:
		return "port forward"
	case registry.EndpointService.Kind:
		return "endpoint service"
	case registry.FileShare.Kind:
		return "file share"
	}
	return strings.ToLower(kind)
}

// withArticle is words after "a" or "an", as it is said.
func withArticle(words string) string {
	if strings.ContainsRune("aeiou", rune(words[0])) {
		return "an " + words
	}
	return "a " + words
}

// gather reads what is named, and adds what each VM or Container owns: its
// Machine; a VM's root disk made for it from an image; a Container's
// endpoints of its public ports.
func (mv *move) gather(ctx context.Context) error {
	s := mv.s
	mv.in = map[string]bool{}
	mv.owned = map[string]*tenancyv1alpha1.MoveObject{}
	var diskNames []string
	for _, o := range mv.req.GetObjects() {
		key := resource.Key{Project: mv.from(), Name: o.GetName()}
		switch o.GetKind() {
		case registry.VirtualMachine.Kind, registry.Container.Kind:
			r := movedKind(o.GetKind())
			obj, err := s.get(ctx, r, key)
			if err != nil {
				return err
			}
			if obj == nil {
				mv.refuse("%s %s does not exist in project %s", kindWords(r.Kind), o.GetName(), mv.from())
				continue
			}
			owner := &movedMachine{r: r, obj: obj}
			if len(owner.vm().GetSpec().GetDevices()) > 0 && !s.mayGiveDevices(mv.p) {
				return denied("only platform administrators move virtual machine %s: it has devices of its node (spec.devices)", o.GetName())
			}
			mv.owners = append(mv.owners, owner)
			mv.in[owner.key()] = true
			mobj, err := s.get(ctx, registry.Machine, resource.Key{Project: mv.from(), Name: owner.machineName()})
			if err != nil {
				return err
			}
			if m, ok := mobj.(*computev1alpha1.Machine); ok && ownedBy(m.GetMetadata(), owner.meta().GetUid()) {
				owner.machine = m
				mv.in[registry.Machine.Kind+"/"+m.GetMetadata().GetName()] = true
				mv.own(registry.Machine.Kind, m.GetMetadata().GetName(), o)
			}
			if vm := owner.vm(); vm != nil && vm.GetSpec().GetRootDisk().GetFromImage() != nil {
				diskNames = append(diskNames, rootDiskName(o.GetName()))
			}
			if c := owner.container(); c != nil {
				if err := mv.gatherEndpoints(ctx, c); err != nil {
					return err
				}
			}
		case registry.Disk.Kind:
			diskNames = append(diskNames, o.GetName())
		case registry.FileShare.Kind:
			obj, err := s.get(ctx, registry.FileShare, key)
			if err != nil {
				return err
			}
			if obj == nil {
				mv.refuse("file share %s does not exist in project %s", o.GetName(), mv.from())
				continue
			}
			sh := &movedShare{fs: obj.(*storagev1alpha1.FileShare)}
			mv.shares = append(mv.shares, sh)
			mv.in[registry.FileShare.Kind+"/"+o.GetName()] = true
			// Its server, which the platform makes and the caller needs no
			// grant on, as on any Machine.
			mobj, err := s.get(ctx, registry.Machine, resource.Key{Project: mv.from(), Name: shareServerName(o.GetName())})
			if err != nil {
				return err
			}
			if m, ok := mobj.(*computev1alpha1.Machine); ok && ownedBy(m.GetMetadata(), sh.fs.GetMetadata().GetUid()) {
				sh.server = m
				mv.in[registry.Machine.Kind+"/"+m.GetMetadata().GetName()] = true
				mv.own(registry.Machine.Kind, m.GetMetadata().GetName(), o)
			}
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
		vm := slices.IndexFunc(mv.owners, func(o *movedMachine) bool {
			return o.vm() != nil && d.GetMetadata().GetAnnotations()[RootDiskOf] == o.meta().GetUid()
		})
		if !named && vm < 0 {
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
			o := mv.owners[vm]
			mv.own(registry.Disk.Kind, name, &tenancyv1alpha1.MoveObject{Kind: o.r.Kind, Name: o.name()})
		}
		mv.disks = append(mv.disks, d)
		mv.in[registry.Disk.Kind+"/"+name] = true
	}
	if mv.req.GetRecreateDependents() {
		return mv.gatherDependents(ctx)
	}
	return nil
}

// gatherDependents adds each Address, PortForward and PublicEndpoint of the
// source whose target is a VM or Container that moves, but the endpoints a
// moved container owns, which are in already. The caller needs on each the
// grants a named object needs, of its own kind.
func (mv *move) gatherDependents(ctx context.Context) error {
	join := func(r registry.Resource, name, kind, target string) (bool, error) {
		if target == "" || !mv.in[kind+"/"+target] || mv.in[r.Kind+"/"+name] {
			return false, nil
		}
		if err := mv.s.mayMove(mv.p, r, name, mv.from(), mv.to()); err != nil {
			return false, err
		}
		mv.in[r.Kind+"/"+name] = true
		mv.own(r.Kind, name, &tenancyv1alpha1.MoveObject{Kind: kind, Name: target})
		return true, nil
	}
	addrs, err := mv.decodeAll(ctx, registry.Address)
	if err != nil {
		return err
	}
	for _, o := range addrs {
		a := o.(*networkv1alpha1.Address)
		t, _ := targetOf(a.GetSpec())
		if ok, err := join(registry.Address, a.GetMetadata().GetName(), t.kind, t.name); err != nil {
			return err
		} else if ok {
			mv.addresses = append(mv.addresses, a)
		}
	}
	pfs, err := mv.decodeAll(ctx, registry.PortForward)
	if err != nil {
		return err
	}
	for _, o := range pfs {
		pf := o.(*networkv1alpha1.PortForward)
		t, _ := forwardTargetOf(pf.GetSpec())
		if ok, err := join(registry.PortForward, pf.GetMetadata().GetName(), t.kind, t.name); err != nil {
			return err
		} else if ok {
			mv.forwards = append(mv.forwards, pf)
		}
	}
	eps, err := mv.s.endpoints(ctx, mv.from())
	if err != nil {
		return err
	}
	for _, ep := range eps {
		kind, target, _ := endpointTargetOf(ep.GetSpec())
		if ok, err := join(registry.PublicEndpoint, ep.GetMetadata().GetName(), kind, target); err != nil {
			return err
		} else if ok {
			mv.userEndpoints = append(mv.userEndpoints, ep)
		}
	}
	return nil
}

// gatherEndpoints adds the endpoints container c owns, those of its public
// ports (reconcileContainerEndpoints), each of which the caller needs the
// grants on a named object needs.
func (mv *move) gatherEndpoints(ctx context.Context, c *computev1alpha1.Container) error {
	eps, err := mv.s.endpoints(ctx, mv.from())
	if err != nil {
		return err
	}
	for _, ep := range eps {
		if !ownedBy(ep.GetMetadata(), c.GetMetadata().GetUid()) {
			continue
		}
		name := ep.GetMetadata().GetName()
		if err := mv.s.mayMove(mv.p, registry.PublicEndpoint, name, mv.from(), mv.to()); err != nil {
			return err
		}
		mv.endpoints = append(mv.endpoints, ep)
		mv.in[registry.PublicEndpoint.Kind+"/"+name] = true
		mv.own(registry.PublicEndpoint.Kind, name, &tenancyv1alpha1.MoveObject{Kind: registry.Container.Kind, Name: c.GetMetadata().GetName()})
	}
	return nil
}

// check refuses what keeps the set from moving: a machine not stopped, a
// set not closed, something pointing at what moves, a name taken in the
// target.
func (mv *move) check(ctx context.Context) error {
	s := mv.s
	for _, o := range mv.owners {
		name := o.name()
		if o.meta().GetDeleteTime() != nil {
			mv.refuse("%s %s is being deleted", o.words(), name)
		}
		if o.runs() {
			mv.refuse("%s %s is not asked to stop: stop it (hangar stop %s %s), wait until it has stopped, then move", o.words(), name, o.cli(), name)
		} else if m := o.machine; m != nil && !machineHasStopped(m) {
			mv.refuse("%s %s has not been reported stopped yet: wait until it has (hangar stop %s %s --wait)", o.words(), name, o.cli(), name)
		}
		if vm := o.vm(); vm != nil {
			if err := mv.checkVMVolumes(ctx, vm); err != nil {
				return err
			}
		}
		if c := o.container(); c != nil {
			for _, d := range containerDisks(c.GetSpec()) {
				if !mv.in[registry.Disk.Kind+"/"+d] {
					mv.refuse("container %s mounts disk %s, which is not in the move: name it too", name, d)
				}
			}
		}
		for _, fs := range o.shares() {
			if !mv.in[registry.FileShare.Kind+"/"+fs] {
				mv.refuse("%s %s mounts file share %s, which is not in the move: name it too", o.words(), name, fs)
			}
		}
	}
	if err := mv.checkShares(ctx); err != nil {
		return err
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
			if slices.Contains(containerDisks(c.GetSpec()), name) && !mv.in[registry.Container.Kind+"/"+c.GetMetadata().GetName()] {
				mv.refuse("disk %s is mounted by container %s, which is not in the move: name it too, or take the disk off it", name, c.GetMetadata().GetName())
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
	for _, o := range mv.owners {
		if err := mv.checkFree(ctx, o.r, o.name()); err != nil {
			return err
		}
		if m := o.machine; m != nil {
			if err := mv.checkFree(ctx, registry.Machine, m.GetMetadata().GetName()); err != nil {
				return err
			}
		}
		if c := o.container(); c != nil {
			// The endpoints its public ports have yet to get are made in the
			// target, under the target's name.
			ports := slices.DeleteFunc(slices.Clone(c.GetSpec().GetPorts()), func(p *computev1alpha1.ContainerPort) bool {
				return mv.in[registry.PublicEndpoint.Kind+"/"+containerEndpointName(o.name(), p.GetName())]
			})
			if err := validateContainerPorts(mv.to(), o.name(), ports); err != nil {
				mv.refuse("container %s: %s in project %s", o.name(), connectMessage(err), mv.to())
			}
			if err := mv.checkPortEndpoints(ctx, o.name(), ports); err != nil {
				return err
			}
		}
	}
	for _, d := range mv.disks {
		if err := mv.checkFree(ctx, registry.Disk, d.GetMetadata().GetName()); err != nil {
			return err
		}
	}
	for _, sh := range mv.shares {
		// Its server, which its controller makes in the target if it has
		// none yet, takes its name there either way.
		if err := mv.checkFree(ctx, registry.FileShare, sh.name()); err != nil {
			return err
		}
		if err := mv.checkFree(ctx, registry.Machine, shareServerName(sh.name())); err != nil {
			return err
		}
	}
	for _, a := range mv.addresses {
		if err := mv.checkDependent(ctx, registry.Address, a.GetMetadata()); err != nil {
			return err
		}
	}
	for _, pf := range mv.forwards {
		if err := mv.checkDependent(ctx, registry.PortForward, pf.GetMetadata()); err != nil {
			return err
		}
	}
	if err := mv.checkRebinding(ctx); err != nil {
		return err
	}
	for _, ep := range slices.Concat(mv.endpoints, mv.userEndpoints) {
		name := ep.GetMetadata().GetName()
		// Moved, it would take its hostname in the target for good, as it
		// goes.
		if ep.GetMetadata().GetDeleteTime() != nil {
			mv.refuse("public endpoint %s is being deleted: wait until it is gone, then move", name)
		}
		if err := mv.checkFree(ctx, registry.PublicEndpoint, name); err != nil {
			return err
		}
		if err := checkEndpointLabel(endpointLabel(mv.to(), name)); err != nil {
			mv.refuse("public endpoint %s: %s in project %s", name, connectMessage(err), mv.to())
		}
	}
	return nil
}

// checkDependent refuses moving meta's object, of r, pointing at a machine
// that moves, while it is being deleted, or where the target holds one of
// its name.
func (mv *move) checkDependent(ctx context.Context, r registry.Resource, meta *metav1.ObjectMeta) error {
	if meta.GetDeleteTime() != nil {
		mv.refuse("%s %s is being deleted: wait until it is gone, then move", kindWords(r.Kind), meta.GetName())
	}
	return mv.checkFree(ctx, r, meta.GetName())
}

// checkRebinding refuses an Address, PortForward, PublicEndpoint or
// EndpointService being rebound across the move's edge: one that stays
// while its status names a moved machine as the one serving it, or, for an
// Address, a moved machine holds its IPv6 address; and an Address or
// PortForward that moves while its status names a machine that stays, or,
// for an Address, such a machine holds its IPv6 address. Either way the
// object and the machine it names would end in two projects, and the node
// finds each by its project. A PublicEndpoint that moves has its status
// cleared (writeEndpoint); an EndpointService never moves.
func (mv *move) checkRebinding(ctx context.Context) error {
	holders, err := mv.s.holders(ctx)
	if err != nil {
		return err
	}
	moves := func(m string) bool { return mv.in[registry.Machine.Kind+"/"+m] }
	// holder is the machine holding a's IPv6 address, "" for none, and
	// whether it is one of the source.
	holder := func(a *networkv1alpha1.Address) (string, bool) {
		p, err := netip.ParsePrefix(a.GetStatus().GetIpv6())
		if err != nil {
			return "", false
		}
		k, held := holders[p.Addr()]
		if !held {
			return "", false
		}
		return k.Name, k.Project == mv.from()
	}
	stays := func(what, name, machine string) {
		mv.refuse("%s %s is being rebound: machine %s, which moves, still serves it, but it no longer points at what owns that machine: "+
			"wait until its controller has rebound it, then move", what, name, machine)
	}
	leaves := func(what, name, machine string) {
		mv.refuse("%s %s is being rebound: it moves with what it points at, but machine %s, which does not move, still serves it: "+
			"wait until its controller has rebound it, then move", what, name, machine)
	}
	addrs, err := mv.decodeAll(ctx, registry.Address)
	if err != nil {
		return err
	}
	for _, o := range addrs {
		a := o.(*networkv1alpha1.Address)
		name, machine := a.GetMetadata().GetName(), a.GetStatus().GetMachine()
		t, _ := targetOf(a.GetSpec())
		held, here := holder(a)
		switch in := mv.in[registry.Address.Kind+"/"+name]; {
		case !in && mv.in[t.kind+"/"+t.name]:
			// It points at what moves, and is refused as such (checkPointers).
		case !in && moves(machine):
			stays(kindWords(registry.Address.Kind), name, machine)
		case !in && here && moves(held):
			stays(kindWords(registry.Address.Kind), name, held)
		case in && machine != "" && !moves(machine):
			leaves(kindWords(registry.Address.Kind), name, machine)
		case in && held != "" && (!here || !moves(held)):
			leaves(kindWords(registry.Address.Kind), name, held)
		}
	}
	pfs, err := mv.decodeAll(ctx, registry.PortForward)
	if err != nil {
		return err
	}
	for _, o := range pfs {
		pf := o.(*networkv1alpha1.PortForward)
		name, machine := pf.GetMetadata().GetName(), pf.GetStatus().GetMachine()
		t, _ := forwardTargetOf(pf.GetSpec())
		switch in := mv.in[registry.PortForward.Kind+"/"+name]; {
		case !in && mv.in[t.kind+"/"+t.name]:
			// Refused as pointing at what moves.
		case !in && moves(machine):
			stays(kindWords(registry.PortForward.Kind), name, machine)
		case in && machine != "" && !moves(machine):
			leaves(kindWords(registry.PortForward.Kind), name, machine)
		}
	}
	eps, err := mv.s.endpoints(ctx, mv.from())
	if err != nil {
		return err
	}
	for _, ep := range eps {
		name, machine := ep.GetMetadata().GetName(), ep.GetStatus().GetMachine()
		kind, target, _ := endpointTargetOf(ep.GetSpec())
		if !mv.in[registry.PublicEndpoint.Kind+"/"+name] && !mv.in[kind+"/"+target] && moves(machine) {
			stays(kindWords(registry.PublicEndpoint.Kind), name, machine)
		}
	}
	// An EndpointService never moves; its node finds the machine it carries
	// traffic to by its project and status.machine, as a PortForward's does.
	svcs, err := mv.decodeAll(ctx, registry.EndpointService)
	if err != nil {
		return err
	}
	for _, o := range svcs {
		es := o.(*networkv1alpha1.EndpointService)
		name, machine := es.GetMetadata().GetName(), es.GetStatus().GetMachine()
		if t, _ := endpointServiceTargetOf(es.GetSpec()); !mv.in[t.kind+"/"+t.name] && moves(machine) {
			stays(kindWords(registry.EndpointService.Kind), name, machine)
		}
	}
	return nil
}

// checkPortEndpoints refuses moving container, whose public ports ports
// have no endpoint yet, where the endpoint its controller would make for
// one in the target could not be: one of its name is there, or another
// endpoint holds its hostname label.
func (mv *move) checkPortEndpoints(ctx context.Context, container string, ports []*computev1alpha1.ContainerPort) error {
	for _, p := range ports {
		if !p.GetPublic() {
			continue
		}
		name := containerEndpointName(container, p.GetName())
		obj, err := mv.s.get(ctx, registry.PublicEndpoint, resource.Key{Project: mv.to(), Name: name})
		if err != nil {
			return err
		}
		if obj != nil {
			mv.refuse("container %s: project %s already has a public endpoint named %s, the one its public port %s would get there: delete it first",
				container, mv.to(), name, p.GetName())
		}
		claim := endpointClaim(resource.Key{Project: mv.to(), Name: name})
		held, err := mv.s.store.Get(ctx, claim.key)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if string(held.Data) != claim.holder {
			mv.refuse("container %s: the endpoint of its public port %s would have the %s in project %s, which is held by another public endpoint and is never given to another; a move never renames",
				container, p.GetName(), claim.what, mv.to())
		}
	}
	return nil
}

// checkShares refuses a moved share being deleted, or declared by a
// container, virtual machine or machine the move leaves out, one being
// deleted too: each would be left mounting a share of another project. A
// share has no stop of its own; every machine mounting it moves, and so is
// stopped.
func (mv *move) checkShares(ctx context.Context) error {
	for _, sh := range mv.shares {
		name := sh.name()
		if sh.fs.GetMetadata().GetDeleteTime() != nil {
			mv.refuse("file share %s is being deleted", name)
		}
		declarers, err := mv.s.declarersOf(ctx, mv.from(), name)
		if err != nil {
			return err
		}
		for _, d := range declarers {
			kind := registry.Machine.Kind
			switch d.kind {
			case kindWords(registry.VirtualMachine.Kind):
				kind = registry.VirtualMachine.Kind
			case kindWords(registry.Container.Kind):
				kind = registry.Container.Kind
			}
			if mv.in[kind+"/"+d.name] {
				continue
			}
			if kind == registry.Machine.Kind {
				// Whoever owns it: a machine left by a VM being deleted, or one
				// its owner no longer declares the share on but its controller
				// has not rewritten yet, mounts it all the same.
				mv.refuse("file share %s is declared by machine %s, which does not move: wait until its owner has let the share go", name, d.name)
				continue
			}
			mv.refuse("file share %s is mounted by %s, which is not in the move: name it too, or take the share off it", name, d)
		}
		// One in the target declaring a share of the name waits for it, and
		// would mount the moved one on arrival: its server would export the
		// share to it.
		there, err := mv.s.declarersOf(ctx, mv.to(), name)
		if err != nil {
			return err
		}
		for _, d := range there {
			mv.refuse("%s in project %s declares file share %s, and would mount the moved one: take the share off it, or delete it, first", d, mv.to(), name)
		}
	}
	return nil
}

// checkVMVolumes refuses a VM using a disk the move leaves out.
func (mv *move) checkVMVolumes(ctx context.Context, vm *computev1alpha1.VirtualMachine) error {
	name := vm.GetMetadata().GetName()
	for _, d := range vmDisks(vm) {
		if mv.in[registry.Disk.Kind+"/"+d] {
			continue
		}
		obj, err := mv.s.get(ctx, registry.Disk, resource.Key{Project: mv.from(), Name: d})
		if err != nil {
			return err
		}
		// A root disk its controller has yet to make is made in the
		// target.
		if obj != nil || d != rootDiskName(name) || vm.GetSpec().GetRootDisk().GetFromImage() == nil {
			mv.refuse("virtual machine %s uses disk %s, which is not in the move: name it too", name, d)
		}
	}
	return nil
}

// checkPointers refuses objects of kinds that point at a machine pointing
// at a VM or Container that moves, but those moving with it: a Container's
// own endpoints, and at the request's recreate_dependents its Addresses,
// PortForwards and PublicEndpoints (gatherDependents). Each refusal says
// what recreate_dependents would do with the object.
func (mv *move) checkPointers(ctx context.Context) error {
	// target is the kind and name of what an object points at, by which of
	// a VM or a Container its target names.
	target := func(vm, ctr string) (kind, name string) {
		if vm != "" {
			return registry.VirtualMachine.Kind, vm
		}
		return registry.Container.Kind, ctr
	}
	type pointer struct {
		r      registry.Resource
		target func(proto.Message) (kind, name string)
		fix    string
	}
	pointers := []pointer{
		{registry.Address, func(o proto.Message) (string, string) {
			t := o.(*networkv1alpha1.Address).GetSpec().GetTarget()
			return target(t.GetVirtualMachine(), t.GetContainer())
		}, "ask to move the machine's dependents with it, and it moves too, keeping its IPv6 address; or delete it first"},
		{registry.PortForward, func(o proto.Message) (string, string) {
			t := o.(*networkv1alpha1.PortForward).GetSpec().GetTarget()
			return target(t.GetVirtualMachine(), t.GetContainer())
		}, "ask to move the machine's dependents with it, and it moves too, keeping its public port; or delete it first"},
		{registry.PublicEndpoint, func(o proto.Message) (string, string) {
			t := o.(*networkv1alpha1.PublicEndpoint).GetSpec().GetTarget()
			return target(t.GetVirtualMachine(), t.GetContainer())
		}, "ask to move the machine's dependents with it, and it moves too, with a new hostname in project " + mv.to() +
			": its old URL then stops working for good; or delete it first"},
		{registry.EndpointService, func(o proto.Message) (string, string) {
			t := o.(*networkv1alpha1.EndpointService).GetSpec().GetTarget()
			return target(t.GetVirtualMachine(), t.GetContainer())
		}, "an endpoint service never moves, not even with the machine's dependents: it joins networks of its project by a label selector, " +
			"and what that selects in project " + mv.to() + " is for you to decide; delete it first, and make it again in project " + mv.to() + " after the move"},
	}
	for _, pt := range pointers {
		objs, err := mv.decodeIn(ctx, pt.r, mv.from())
		if err != nil {
			return err
		}
		for _, o := range objs {
			if mv.in[pt.r.Kind+"/"+object.Meta(o).GetName()] {
				continue
			}
			if kind, name := pt.target(o); name != "" && mv.in[kind+"/"+name] {
				mv.refuse("%s %s points at %s %s: %s", kindWords(pt.r.Kind), object.Meta(o).GetName(), kindWords(kind), name, pt.fix)
			}
		}
		// One in the target waits for a machine of the name, and would take
		// the moved one for it: its address, or the internet, on arrival.
		if objs, err = mv.decodeIn(ctx, pt.r, mv.to()); err != nil {
			return err
		}
		for _, o := range objs {
			if kind, name := pt.target(o); name != "" && mv.in[kind+"/"+name] {
				mv.refuse("%s %s in project %s names %s %s, and would take the moved one for it: delete it first",
					kindWords(pt.r.Kind), object.Meta(o).GetName(), mv.to(), kindWords(kind), name)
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
		mv.refuse("project %s already has %s named %s: a move never renames; delete the one there first",
			mv.to(), withArticle(kindWords(r.Kind)), name)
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

// landing sets each VM's and Container's interfaces as the target has them:
// on the network the request names for it, "default" if none, in the groups
// it names, the network's default group if none, with its aliases.
func (mv *move) landing(ctx context.Context) error {
	asked := map[string]*tenancyv1alpha1.MoveInterface{}
	for _, nic := range mv.req.GetInterfaces() {
		asked[nic.GetMachine().GetKind()+"/"+nic.GetMachine().GetName()+"/"+nic.GetInterface()] = nic
	}
	for _, o := range mv.owners {
		name := o.name()
		have := o.interfaces()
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
			if a := asked[o.key()+"/"+iface]; a != nil {
				if a.GetNetwork() != "" {
					landed.Network = a.GetNetwork()
				}
				landed.SecurityGroups = slices.Clone(a.GetSecurityGroups())
				delete(asked, o.key()+"/"+iface)
			}
			if other, taken := on[landed.GetNetwork()]; taken {
				twice = true
				mv.refuse("%s %s: %s and %s would both land on network %s of project %s: name another network for %s",
					o.words(), name, other, iface, landed.GetNetwork(), mv.to(), iface)
			}
			on[landed.GetNetwork()] = iface
			nics = append(nics, landed)
		}
		if implicit && len(nics) == 1 && nics[0].GetNetwork() == computeapi.DefaultNetwork && len(nics[0].GetSecurityGroups()) == 0 {
			// Still the one a machine naming none has.
			nics = nil
		}
		if err := mv.s.validateInterfaces(ctx, mv.to(), nics); err != nil && !twice {
			mv.refuse("%s %s: %s in project %s", o.words(), name, connectMessage(err), mv.to())
		}
		o.nics = nics
	}
	for k := range asked {
		kind, rest, _ := strings.Cut(k, "/")
		name, iface, _ := strings.Cut(rest, "/")
		return invalid("interfaces: %s %s has no interface %s", kindWords(kind), name, iface)
	}
	return mv.landShares(ctx)
}

// landShares sets the network of the target each moved share's networks
// land on: the one the request names for it, "default" if none; and the
// network each moved machine mounts each share from there: the one its
// interface on the network it mounts the share from in the source lands on,
// which must be one the share lands on. The move is written past
// admission, so this holds what admission holds of a share's networks
// (validateFileShare) and of where a machine mounts one from
// (settleNetwork).
func (mv *move) landShares(ctx context.Context) error {
	byName := map[string]*movedShare{}
	for _, sh := range mv.shares {
		byName[sh.name()] = sh
	}
	asked := map[string]string{}
	for i, sn := range mv.req.GetFileShareNetworks() {
		sh := byName[sn.GetFileShare()]
		if sh == nil {
			// It does not exist, and is refused as such.
			continue
		}
		if !slices.Contains(sh.networks(), sn.GetNetwork()) {
			return invalid("file_share_networks[%d]: file share %s is not on network %s; it is on %s",
				i, sn.GetFileShare(), sn.GetNetwork(), strings.Join(sh.networks(), ", "))
		}
		asked[sn.GetFileShare()+"/"+sn.GetNetwork()] = cmp.Or(sn.GetTargetNetwork(), computeapi.DefaultNetwork)
	}
	for _, sh := range mv.shares {
		name := sh.name()
		sh.landed = map[string]string{}
		from := map[string]string{} // the source's network by the target's it lands on
		twice := false
		for _, n := range sh.networks() {
			t := cmp.Or(asked[name+"/"+n], computeapi.DefaultNetwork)
			sh.landed[n] = t
			if other, taken := from[t]; taken {
				twice = true
				mv.refuse("file share %s: its networks %s and %s would both land on network %s of project %s: name another network of project %s for %s",
					name, other, n, t, mv.to(), mv.to(), n)
				continue
			}
			from[t] = n
			obj, err := mv.s.get(ctx, registry.Network, resource.Key{Project: mv.to(), Name: t})
			if err != nil {
				return err
			}
			if net, ok := obj.(*networkv1alpha1.Network); !ok || net.GetMetadata().GetDeleteTime() != nil {
				mv.refuse("file share %s: network %s of project %s, where its network %s would land, does not exist or is being deleted: make it, or name another network of project %s for %s",
					name, t, mv.to(), n, mv.to(), n)
			}
		}
		for _, nic := range sh.server.GetSpec().GetInterfaces() {
			if _, on := sh.landed[nic.GetNetwork()]; !on {
				mv.refuse("file share %s: its server is still on network %s, which the share has left: wait until its server has left it too",
					name, nic.GetNetwork())
			}
		}
		if twice {
			continue
		}
		targets := sh.targets()
		if err := mv.s.checkShareRanges(ctx, mv.to(), name, targets, targets, nil); err != nil {
			mv.refuse("%v, in project %s", err, mv.to())
		}
	}
	for _, o := range mv.owners {
		// Its interfaces in the source, and as they land in the target, each
		// by name.
		had := o.machine.GetSpec().GetInterfaces()
		if o.machine == nil {
			had = machineInterfaces(o.interfaces())
		}
		landed := machineInterfaces(o.nics)
		o.mounts = map[string]shareMount{}
		for _, name := range o.shares() {
			sh := byName[name]
			if sh == nil {
				// Not in the move, and refused as such.
				continue
			}
			var m shareMount
			if f := declaredShare(o.machine.GetSpec(), name); f != nil {
				m.from = f.GetNetwork()
			}
			if m.from == "" {
				m.from = mountNetwork(machineNetworks(&computev1alpha1.MachineSpec{Interfaces: had}), sh.networks())
			}
			iface := ""
			for _, nic := range had {
				if nic.GetNetwork() == m.from {
					iface = nic.GetName()
				}
			}
			for _, nic := range landed {
				if iface != "" && nic.GetName() == iface {
					m.to = nic.GetNetwork()
				}
			}
			o.mounts[name] = m
			switch {
			case m.from == "":
				mv.refuse("%s %s declares file share %s, and is on none of its networks (%s) in project %s, so mounts it from none: give it an interface on one of them, or take the share off it, first",
					o.words(), o.name(), name, strings.Join(sh.networks(), ", "), mv.from())
			case iface == "":
				mv.refuse("%s %s mounts file share %s from network %s, which none of its machine's interfaces is on: wait until its controller has rewritten its machine",
					o.words(), o.name(), name, m.from)
			case m.to == "":
				mv.refuse("%s %s mounts file share %s from network %s over its machine's %s, an interface it no longer asks for: wait until its controller has rewritten its machine",
					o.words(), o.name(), name, m.from, iface)
			case !slices.Contains(sh.targets(), m.to):
				mv.refuse("%s %s mounts file share %s from network %s over %s, which lands on network %s of project %s, where the share does not land (it lands on %s): "+
					"land network %s of file share %s on network %s, or %s of %s %s on one of %s",
					o.words(), o.name(), name, m.from, iface, m.to, mv.to(), strings.Join(sh.targets(), ", "),
					m.from, name, m.to, iface, o.words(), o.name(), strings.Join(sh.targets(), ", "))
			}
		}
	}
	return nil
}

// write moves every object, rewritten for the target, copies the Secrets
// moved containers name, and records what changes for the user.
func (mv *move) write(ctx context.Context) error {
	for _, d := range mv.disks {
		moved := proto.Clone(d).(*storagev1alpha1.Disk)
		mv.retarget(moved.GetMetadata())
		if err := mv.moveObject(ctx, registry.Disk, d, moved, volumeKept); err != nil {
			return err
		}
	}
	// Before the machines mounting them, which are told their new addresses.
	for _, sh := range mv.shares {
		if err := mv.writeShare(ctx, sh); err != nil {
			return err
		}
	}
	for _, o := range mv.owners {
		if err := mv.writeOwner(ctx, o); err != nil {
			return err
		}
	}
	for _, ep := range mv.endpoints {
		if _, err := mv.writeEndpoint(ctx, ep); err != nil {
			return err
		}
	}
	for _, a := range mv.addresses {
		if err := mv.writeAddress(ctx, a); err != nil {
			return err
		}
	}
	for _, pf := range mv.forwards {
		if err := mv.writeForward(ctx, pf); err != nil {
			return err
		}
	}
	for _, ep := range mv.userEndpoints {
		moved, err := mv.writeEndpoint(ctx, ep)
		if err != nil || moved == nil {
			return err
		}
		if err := mv.keepHostnames(ctx, moved); err != nil {
			return err
		}
	}
	return mv.copySecrets(ctx)
}

// pointedAt is what a dependent's target names, as a change says it.
func pointedAt(t addressTarget) string { return kindWords(t.kind) + " " + t.name }

// writeAddress moves a, an Address of a moved machine, keeping its uid and
// its status: its IPv6 address, which is of its node's prefix and of no
// project, and which the machine's interface keeps too (writeMachine).
func (mv *move) writeAddress(ctx context.Context, a *networkv1alpha1.Address) error {
	moved := proto.Clone(a).(*networkv1alpha1.Address)
	mv.retarget(moved.GetMetadata())
	t, _ := targetOf(a.GetSpec())
	v6 := a.GetStatus().GetIpv6()
	note := "It points at " + pointedAt(t) + "."
	if v6 == "" {
		note += " It has no IPv6 address yet, and gets one in project " + mv.to() + " as it would have in project " + mv.from() + "."
	}
	if err := mv.moveObject(ctx, registry.Address, a, moved, note); err != nil {
		return err
	}
	if v6 != "" {
		mv.kept(registry.Address.Kind, a.GetMetadata().GetName(), "IPv6 address", v6, ofNodePrefix)
	}
	return nil
}

// writeForward moves pf, a PortForward of a moved machine, keeping its uid
// and its status: its public port, drawn among every project's, and the
// machine and node it leads to, which the node finds it by.
func (mv *move) writeForward(ctx context.Context, pf *networkv1alpha1.PortForward) error {
	moved := proto.Clone(pf).(*networkv1alpha1.PortForward)
	mv.retarget(moved.GetMetadata())
	t, _ := forwardTargetOf(pf.GetSpec())
	if err := mv.moveObject(ctx, registry.PortForward, pf, moved, "It points at "+pointedAt(t)+"."); err != nil {
		return err
	}
	port := fmt.Sprintf("%s/%d", protocolName(pf.GetSpec().GetProtocol()), pf.GetStatus().GetPort())
	mv.kept(registry.PortForward.Kind, pf.GetMetadata().GetName(), "public port", port,
		"At its node's shared IPv4 address, which is of no project.")
	return nil
}

// keepHostnames checks ep's hostnames under custom domains, ep moved and at
// its key in the target, as an apply of it there would
// (checkEndpointHostnames), and says each is kept. One under a CustomDomain
// whose spec.projects does not list the target refuses the move, naming the
// domain and the hostname. The caller holds customDomains.
func (mv *move) keepHostnames(ctx context.Context, ep *networkv1alpha1.PublicEndpoint) error {
	hostnames := ep.GetSpec().GetHostnames()
	if len(hostnames) == 0 {
		return nil
	}
	name := ep.GetMetadata().GetName()
	all, err := mv.s.allCustomDomains(ctx)
	if err != nil {
		return err
	}
	views := domainViews(all, nil)
	tenant := mv.target.GetSpec().GetTenant()
	under := map[string]string{} // domain by hostname
	listed := true
	for _, host := range hostnames {
		d, ok := customdomain.Of(host, tenant, views)
		if !ok {
			continue
		}
		under[host] = d.Name
		if !d.Allows(mv.to()) {
			listed = false
			mv.refuse("public endpoint %s: its hostname %s is under custom domain %s, which does not let project %s use it: "+
				"add project %s to the projects of custom domain %s, or take %s off the endpoint, first", name, host, d.Name, mv.to(), mv.to(), d.Name, host)
		}
	}
	if !listed {
		return nil
	}
	if err := mv.s.checkEndpointHostnames(ctx, ep); err != nil {
		if c := connect.CodeOf(err); c != connect.CodeFailedPrecondition && c != connect.CodeInvalidArgument {
			return err
		}
		mv.refuse("public endpoint %s: %s in project %s", name, connectMessage(err), mv.to())
		return nil
	}
	for _, host := range hostnames {
		mv.kept(registry.PublicEndpoint.Kind, name, "hostname "+host, host,
			"Custom domain "+under[host]+" lets project "+mv.to()+" use it.")
	}
	return nil
}

// writeOwner moves o, a VM or a Container, its interfaces onto o.nics, and
// its Machine; a VM's TPM key is sealed again for its new key. Its changes
// come in this order: its DNS names, each interface's network, security
// groups and addresses, its TPM key, its mounts, its tailnet node.
func (mv *move) writeOwner(ctx context.Context, o *movedMachine) error {
	s := mv.s
	name := o.name()
	moved := proto.Clone(o.obj)
	mv.retarget(object.Meta(moved))
	resealed := false
	switch m := moved.(type) {
	case *computev1alpha1.VirtualMachine:
		m.Spec.Interfaces = o.nics
		if vm := o.vm(); vmHasTPM(vm) {
			if s.cfg.Secrets == nil {
				return connect.NewError(connect.CodeFailedPrecondition, errNoKEKForTPM)
			}
			key, err := s.cfg.Secrets.Open(vmTPMObject(vm), vm.GetSpec().GetTpm().GetSealedKey())
			if err != nil {
				return fmt.Errorf("open the TPM key of virtual machine %s: %w", name, err)
			}
			sealed, err := s.cfg.Secrets.Seal(vmTPMObject(m), key)
			clear(key[tpmKeyEntry])
			if err != nil {
				return fmt.Errorf("seal the TPM key of virtual machine %s: %w", name, err)
			}
			m.Spec.Tpm.SealedKey = sealed
			resealed = true
		}
	case *computev1alpha1.Container:
		m.Spec.Interfaces = o.nics
	}
	if err := mv.moveObject(ctx, o.r, o.obj, moved, ""); err != nil {
		return err
	}
	mv.changed(o.r.Kind, name, "DNS name", dnsName(name, mv.from()), dnsName(name, mv.to()),
		"Other machines reach it by its new name; the old one stops resolving. "+o.startsWith("its new search domain")+".")
	for _, nic := range machineInterfaces(o.nics) {
		for _, a := range nic.GetAliases() {
			mv.changed(o.r.Kind, name, "DNS name (alias on "+nic.GetName()+")", dnsName(a, mv.from()), dnsName(a, mv.to()), "")
		}
	}
	if o.machine != nil {
		if err := mv.writeMachine(ctx, o); err != nil {
			return err
		}
	}
	if resealed {
		mv.changed(o.r.Kind, name, "TPM key", "sealed for project "+mv.from(), "sealed for project "+mv.to(),
			"The TPM's state is kept; only the key it is encrypted with is sealed again.")
	}
	mv.changeMounts(o)
	if ts := o.container().GetSpec().GetTailscale(); ts != nil {
		host := machineTailscale(name, ts).GetHostname()
		mv.kept(o.r.Kind, name, "tailnet node", host,
			"A node that has logged in keeps its identity: its state is on the container's root disk, which moves. "+
				"Only a node that has not logged in yet uses the auth key, secret "+ts.GetAuthSecret()+" of project "+mv.to()+".")
	}
	return nil
}

// writeMachine moves o's Machine, its interfaces onto o.nics: each gets an
// IPv4 address of its network in the target, and keeps its IPv6 address,
// which is of its node's prefix, whatever the project.
func (mv *move) writeMachine(ctx context.Context, o *movedMachine) error {
	name, m := o.name(), o.machine
	moved := proto.Clone(m).(*computev1alpha1.Machine)
	mv.retarget(moved.GetMetadata())
	had := map[string]*computev1alpha1.MachineInterface{}
	for _, nic := range m.GetSpec().GetInterfaces() {
		had[nic.GetName()] = nic
	}
	landed := machineInterfaces(o.nics)
	for _, nic := range landed {
		old := had[nic.GetName()]
		nic.Ipv6 = old.GetIpv6()
		// One interface to a network, so no two of the machine draw from
		// one; an earlier machine of the move is written, so freeAddress
		// sees what it drew.
		if ok, err := mv.drawAddress(ctx, o.words()+" "+name, nic); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		addr := nic.GetIpv4()
		mv.changed(o.r.Kind, name, "network of "+nic.GetName(), mv.from()+"/"+old.GetNetwork(), mv.to()+"/"+nic.GetNetwork(), "")
		mv.changed(o.r.Kind, name, "security groups of "+nic.GetName(),
			ofProject(mv.from(), old.GetSecurityGroups()), ofProject(mv.to(), nic.GetSecurityGroups()),
			"Groups of project "+mv.to()+": their rules may differ from those of the same names in project "+mv.from()+".")
		if addr == old.GetIpv4() {
			mv.kept(o.r.Kind, name, "IPv4 address of "+nic.GetName(), addr,
				"Network "+nic.GetNetwork()+" of project "+mv.to()+" gives it the same address.")
		} else {
			note := o.startsWith("it") + "."
			if o.vm() != nil {
				// Most guests take it from DHCP, so it is not the user's to do.
				note = "The guest gets it from DHCP at its next start. If the guest sets its address itself, change it there by hand."
			}
			mv.changed(o.r.Kind, name, "IPv4 address of "+nic.GetName(), old.GetIpv4(), addr, note)
		}
		if v6 := nic.GetIpv6(); v6 != "" {
			mv.kept(o.r.Kind, name, "IPv6 address of "+nic.GetName(), v6, ofNodePrefix)
		}
	}
	moved.Spec.Interfaces = landed
	if err := mv.routedLanding(ctx, o.words()+" "+name, moved.GetSpec()); err != nil {
		return err
	}
	// It mounts each share from the network it lands on, which the share
	// lands on too (landShares).
	for _, f := range moved.GetSpec().GetFileShares() {
		if to := o.mounts[f.GetFileShare()].to; to != "" {
			f.Network = to
		}
	}
	return mv.moveObject(ctx, registry.Machine, m, moved, "The machine it runs as.")
}

// routedLanding refuses the move of a placed machine, named as what, whose
// interfaces land on a routed network of the target whose pool does not
// name its node, as admission refuses such a machine (checkRoutedPlacement):
// a machine never moves.
func (mv *move) routedLanding(ctx context.Context, what string, spec *computev1alpha1.MachineSpec) error {
	node := spec.GetNode()
	if node == "" {
		return nil
	}
	r, why, err := mv.s.routedNodes(ctx, mv.to(), machineNetworks(spec))
	switch {
	case err != nil:
		return err
	case why != "":
		mv.refuse("%s is on node %s, and in project %s %s", what, node, mv.to(), why)
	case !r.keeps(node):
		mv.refuse("%s is on node %s, and its routed networks in project %s are on %s; a machine never moves", what, node, mv.to(), r)
	}
	return nil
}

// ofProject is names, of objects of project, in words: "web/default,
// web/db".
func ofProject(project string, names []string) string {
	var out []string
	for _, n := range names {
		out = append(out, project+"/"+n)
	}
	return strings.Join(out, ", ")
}

// ofNodePrefix is the note on an IPv6 address a move keeps.
const ofNodePrefix = "It is of the node's prefix, not of the project's."

// volumeKept is the note on a Disk or FileShare that moves.
const volumeKept = "Its volume, and what it holds, stays where it is: nothing is copied."

// drawAddress gives nic, an interface of a machine as it lands in the
// target, the lowest IPv4 address of its network there that no machine
// holds, one the move has written already included. A network with none
// left refuses the move, naming the machine as what, and answers false.
func (mv *move) drawAddress(ctx context.Context, what string, nic *computev1alpha1.MachineInterface) (bool, error) {
	addr, err := mv.s.freeAddress(ctx, mv.to(), nic.GetNetwork())
	var b *blocked
	if errors.As(err, &b) {
		mv.refuse("%s, %s: %s in project %s", what, nic.GetName(), b.message, mv.to())
		return false, nil
	}
	if err != nil {
		return false, err
	}
	nic.Ipv4 = addr
	return true, nil
}

// writeShare moves sh's server, each interface onto the network of the
// target its network lands on, with an address drawn there, and then sh,
// on those networks, its status giving the server's new addresses. Its
// node is kept, with its volume there. The node serves a share's server
// only for a share of its project that owns it, so both move in this one
// write; it boots the server again on its new networks at its next
// converge.
func (mv *move) writeShare(ctx context.Context, sh *movedShare) error {
	name := sh.name()
	sh.was, sh.now = map[string]string{}, map[string]string{}
	var server *computev1alpha1.Machine
	if m := sh.server; m != nil {
		server = proto.Clone(m).(*computev1alpha1.Machine)
		mv.retarget(server.GetMetadata())
		for _, nic := range server.GetSpec().GetInterfaces() {
			if p, err := netip.ParsePrefix(nic.GetIpv4()); err == nil {
				sh.was[nic.GetNetwork()] = p.Addr().String()
			}
			// Its networks land on as many of the target's (landShares).
			nic.Network = sh.landed[nic.GetNetwork()]
			if ok, err := mv.drawAddress(ctx, "file share "+name+"'s server", nic); err != nil || !ok {
				if err != nil {
					return err
				}
				continue
			}
			if p, err := netip.ParsePrefix(nic.GetIpv4()); err == nil {
				sh.now[nic.GetNetwork()] = p.Addr().String()
			}
		}
		if err := mv.routedLanding(ctx, "file share "+name+"'s server", server.GetSpec()); err != nil {
			return err
		}
		if err := mv.moveObject(ctx, registry.Machine, m, server, "The machine that serves the share."); err != nil {
			return err
		}
	}
	moved := proto.Clone(sh.fs).(*storagev1alpha1.FileShare)
	mv.retarget(moved.GetMetadata())
	if targets := sh.targets(); len(sh.fs.GetSpec().GetNetworks()) > 0 || !slices.Equal(targets, []string{computeapi.DefaultNetwork}) {
		moved.Spec.Networks = targets
	}
	if moved.Status != nil {
		moved.Status.Addresses = shareAddresses(moved, server)
	}
	if err := mv.moveObject(ctx, registry.FileShare, sh.fs, moved, volumeKept); err != nil {
		return err
	}
	for _, n := range sh.networks() {
		to := sh.landed[n]
		mv.changed(registry.FileShare.Kind, name, "network "+n, mv.from()+"/"+n, mv.to()+"/"+to, "")
		if sh.server == nil {
			continue
		}
		mv.changed(registry.FileShare.Kind, name, "server address on network "+n, sh.was[n], sh.now[to],
			"Its server boots again on network "+to+" of project "+mv.to()+", at this address. "+
				"Each machine moved with it mounts it there: a container by itself, a virtual machine once its guest is changed.")
	}
	return nil
}

// changeMounts says, for each share o mounts, the address it mounts it at
// before and after the move: a container is given the new one at its next
// start; a VM's guest mounts the share by address, so its fstab names the
// old one until the user changes it there.
func (mv *move) changeMounts(o *movedMachine) {
	for _, sh := range mv.shares {
		m, ok := o.mounts[sh.name()]
		if !ok || sh.server == nil {
			continue
		}
		was, now := sh.was[m.from]+":/", sh.now[m.to]+":/"
		if was == now {
			mv.kept(o.r.Kind, o.name(), "mount of file share "+sh.name(), now, "Its server keeps this address in project "+mv.to()+".")
			continue
		}
		note := "The container mounts the new address at its next start."
		if o.vm() != nil {
			note = "The guest mounts the share by address, and the platform cannot change the guest: change its fstab by hand from " +
				was + " to " + now + ", or the share is not mounted at its next start."
		}
		c := mv.changed(o.r.Kind, o.name(), "mount of file share "+sh.name(), was, now, note)
		c.ActionRequired = o.vm() != nil
	}
}

// writeEndpoint moves ep, an endpoint of a moved container's public port or
// one of the user's pointing at a moved machine, and answers it moved, nil
// if refused: it takes its hostname label in the target for good, as a
// create would (endpointClaim), and leaves the old one claimed for the
// source, so the old URL never serves again. What its status says of where
// it is served is cleared, for its controller to say again.
func (mv *move) writeEndpoint(ctx context.Context, ep *networkv1alpha1.PublicEndpoint) (*networkv1alpha1.PublicEndpoint, error) {
	s := mv.s
	name := ep.GetMetadata().GetName()
	claim := endpointClaim(resource.Key{Project: mv.to(), Name: name})
	if _, err := s.backend(registry.PublicEndpoint).takeClaim(ctx, claim); err != nil {
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			return nil, err
		}
		mv.refuse("public endpoint %s: its %s in project %s is held by another public endpoint, and is never given to another; a move never renames",
			name, claim.what, mv.to())
		return nil, nil
	}
	moved := proto.Clone(ep).(*networkv1alpha1.PublicEndpoint)
	mv.retarget(moved.GetMetadata())
	if st := moved.GetStatus(); st != nil {
		st.Hostname, st.Url, st.Machine, st.Node = "", "", "", ""
	}
	kind, target, _ := endpointTargetOf(ep.GetSpec())
	if err := mv.moveObject(ctx, registry.PublicEndpoint, ep, moved, "It points at "+kindWords(kind)+" "+target+"."); err != nil {
		return nil, err
	}
	url := func(project string) string {
		return "https://" + endpointLabel(project, name) + "." + s.endpointDomain()
	}
	note := "The old URL stops working for good, and its hostname is never given to anyone else: change links to it, and tell its users the new one."
	if !IsPublic(ep) {
		// An endpoint session counts on its host alone
		// (docs/decisions/public-endpoints.md).
		note += " They sign in again at the new URL: a PRIVATE endpoint's sign-in is its hostname's alone."
	}
	c := mv.changed(registry.PublicEndpoint.Kind, name, "URL", url(mv.from()), url(mv.to()), note)
	c.ActionRequired = true
	return moved, nil
}

// copySecrets makes in the target each Secret a moved container or VM names
// that the target does not have, a copy of the source's with a uid of its
// own, its data sealed for its new key; uses one the target has of the same
// type and data; and refuses one it has otherwise. The source's are never
// changed. The caller needs get on Secrets in the source and apply on them
// in the target for each name, and use in the target for each a workload's
// processes read, as applying the workload there would, checked before
// any of them is read: what a preview says of one tells whether it exists,
// and whether its data equals the target's.
func (mv *move) copySecrets(ctx context.Context) error {
	s := mv.s
	var names []string
	users := map[string][]*movedMachine{} // containers and VMs by secret
	used := map[string]bool{}             // read by a workload's processes
	for _, o := range mv.owners {
		var named, read []string
		if c := o.container(); c != nil {
			named = slices.Clone(c.GetSpec().GetImagePullSecrets())
			if ts := c.GetSpec().GetTailscale().GetAuthSecret(); ts != "" {
				named = append(named, ts)
			}
			read = workloadSecretNames(c.GetSpec().GetSecrets(), c.GetSpec().GetEnv())
		} else {
			read = o.vm().GetSpec().GetSecrets()
		}
		for _, n := range read {
			used[n] = true
		}
		named = append(named, read...)
		for _, n := range named {
			if _, seen := users[n]; !seen {
				names = append(names, n)
			}
			if !slices.Contains(users[n], o) {
				users[n] = append(users[n], o)
			}
		}
	}
	b := s.backend(registry.Secret)
	for _, n := range names {
		if err := b.authorize(mv.p, authz.Get, b.target(resource.Key{Project: mv.from(), Name: n}, nil), "secret "+n+" in project "+mv.from()); err != nil {
			return err
		}
		if err := b.authorize(mv.p, authz.Apply, b.target(resource.Key{Project: mv.to(), Name: n}, nil), "secret "+n+" in project "+mv.to()); err != nil {
			return err
		}
		if used[n] && !s.authz.Allowed(mv.p, authz.SecretUse, authz.Target{Project: mv.to()}) {
			by, _ := secretUsersWords(users[n])
			return denied("%s may not have %s read secret %q in project %q: that needs %s there", mv.p, by, n, mv.to(), authz.SecretUse)
		}
	}
	for _, n := range names {
		by, plural := secretUsersWords(users[n])
		naming, using := "names", "uses"
		if plural {
			naming, using = "name", "use"
		}
		// Under the first workload that names it.
		first := users[n][0]
		mv.own(registry.Secret.Kind, n, &tenancyv1alpha1.MoveObject{Kind: first.r.Kind, Name: first.name()})
		secret := func(typ tenancyv1alpha1.MoveChangeType, note string) {
			mv.change(typ, registry.Secret.Kind, n, "secret "+n, "", "", note)
		}
		src, err := mv.liveSecret(ctx, mv.from(), n)
		if err != nil {
			return err
		}
		dst, err := s.get(ctx, registry.Secret, resource.Key{Project: mv.to(), Name: n})
		if err != nil {
			return err
		}
		if dst == nil {
			if src == nil {
				secret(tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MISSING,
					fmt.Sprintf("Neither project %s nor project %s has it, though %s %s it.", mv.from(), mv.to(), by, naming))
				continue
			}
			if err := mv.copySecret(ctx, src); err != nil {
				return err
			}
			secret(tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_COPIED,
				fmt.Sprintf("Copied to project %s for %s, as a secret of its own with the same type and data; the one in project %s stays.", mv.to(), by, mv.from()))
			continue
		}
		have := dst.(*secretsv1alpha1.Secret)
		switch {
		case have.GetMetadata().GetDeleteTime() != nil:
			mv.refuse("project %s has a secret %s that is being deleted, which %s %s: wait until it is gone, then move", mv.to(), n, by, naming)
		case src == nil:
			// Nothing to copy, and what the container finds in the target is
			// the target's.
			secret(tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_REUSED,
				fmt.Sprintf("Project %s has none to copy: %s will use the one project %s has.", mv.from(), by, mv.to()))
		case have.GetSpec().GetType() != src.GetSpec().GetType():
			mv.refuse("project %s already has a secret %s of another type than the one %s %s in project %s: delete it, or name another secret instead",
				mv.to(), n, by, naming, mv.from())
		default:
			same, err := mv.sameSecretData(src, have)
			if err != nil {
				return err
			}
			if !same {
				mv.refuse("project %s already has a secret %s whose data differs from the one %s %s in project %s: give it the same data, delete it, or name another secret instead",
					mv.to(), n, by, naming, mv.from())
				continue
			}
			secret(tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_REUSED,
				fmt.Sprintf("Project %s already has one of the same type and data: %s %s it there.", mv.to(), by, using))
		}
	}
	return nil
}

// secretUsersWords names the workloads that name a Secret, as a move's
// notes say them, such as "containers api, web and virtual machine db",
// and whether they are several.
func secretUsersWords(users []*movedMachine) (string, bool) {
	var parts []string
	for _, kind := range []string{registry.Container.Kind, registry.VirtualMachine.Kind} {
		var names []string
		for _, o := range users {
			if o.r.Kind == kind {
				names = append(names, o.name())
			}
		}
		switch len(names) {
		case 0:
		case 1:
			parts = append(parts, kindWords(kind)+" "+names[0])
		default:
			parts = append(parts, kindWords(kind)+"s "+strings.Join(names, ", "))
		}
	}
	return strings.Join(parts, " and "), len(users) > 1
}

// liveSecret is the Secret name of project, nil if there is none or it is
// being deleted, which a container already reads as none
// (missingPullSecret).
func (mv *move) liveSecret(ctx context.Context, project, name string) (*secretsv1alpha1.Secret, error) {
	obj, err := mv.s.get(ctx, registry.Secret, resource.Key{Project: project, Name: name})
	if err != nil || obj == nil {
		return nil, err
	}
	sec := obj.(*secretsv1alpha1.Secret)
	if sec.GetMetadata().GetDeleteTime() != nil {
		return nil, nil
	}
	return sec, nil
}

// copySecret makes src in the target, as its owner applying it there would:
// a new uid, its data sealed for its new key (sealSecret).
func (mv *move) copySecret(ctx context.Context, src *secretsv1alpha1.Secret) error {
	s := mv.s
	if s.cfg.Secrets == nil {
		return connect.NewError(connect.CodeFailedPrecondition, errNoKEK)
	}
	data, err := s.cfg.Secrets.Open(secretObject(src), src.GetSpec().GetSealed())
	if err != nil {
		return fmt.Errorf("open secret %s of project %s: %w", src.GetMetadata().GetName(), mv.from(), err)
	}
	defer clearData(data)
	_, err = s.backend(registry.Secret).Create(ctx, &secretsv1alpha1.Secret{
		Metadata: &metav1.ObjectMeta{
			Project: mv.to(), Name: src.GetMetadata().GetName(),
			Labels: maps.Clone(src.GetMetadata().GetLabels()), Annotations: maps.Clone(src.GetMetadata().GetAnnotations()),
		},
		Spec: &secretsv1alpha1.SecretSpec{Type: src.GetSpec().GetType(), Data: data},
	})
	return err
}

// sameSecretData reports whether a and b, Secrets of two projects, hold the
// same data: by their content HMACs when both are under the current KEK,
// whose HMACs alone compare, and by their data opened otherwise.
func (mv *move) sameSecretData(a, b *secretsv1alpha1.Secret) (bool, error) {
	kr := mv.s.cfg.Secrets
	if kr == nil {
		return false, connect.NewError(connect.CodeFailedPrecondition, errNoKEK)
	}
	sa, sb := a.GetSpec().GetSealed(), b.GetSpec().GetSealed()
	if sa.GetKekId() == kr.CurrentID() && sb.GetKekId() == kr.CurrentID() && sa.GetContentHmac() != "" && sb.GetContentHmac() != "" {
		return secrets.SameContent(sa.GetContentHmac(), sb.GetContentHmac()), nil
	}
	da, err := kr.Open(secretObject(a), sa)
	if err != nil {
		return false, fmt.Errorf("open secret %s of project %s: %w", a.GetMetadata().GetName(), a.GetMetadata().GetProject(), err)
	}
	defer clearData(da)
	db, err := kr.Open(secretObject(b), sb)
	if err != nil {
		return false, fmt.Errorf("open secret %s of project %s: %w", b.GetMetadata().GetName(), b.GetMetadata().GetProject(), err)
	}
	defer clearData(db)
	return maps.EqualFunc(da, db, bytes.Equal), nil
}

// clearData overwrites a Secret's opened values.
func clearData(data map[string][]byte) {
	for _, v := range data {
		clear(v)
	}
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
// place of was, conditional on was being what the store holds, and records
// that it moves, with note.
func (mv *move) moveObject(ctx context.Context, r registry.Resource, was, moved proto.Message, note string) error {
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
	// True of a move that is then not written too: it is there now.
	mv.s.recordLeaving(mv.from(), was)
	mv.res.Objects = append(mv.res.Objects, &tenancyv1alpha1.MoveObject{Kind: r.Kind, Name: meta.GetName()})
	mv.change(movesWith, r.Kind, meta.GetName(), "project", mv.from(), mv.to(), note)
	return nil
}

// dnsName is the name the resolvers of project answer for name.
func dnsName(name, project string) string {
	return name + "." + project + "." + strings.TrimSuffix(resolver.Zone, ".")
}
