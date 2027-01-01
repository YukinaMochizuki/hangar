package apiserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/conditions"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/quantity"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/secgroup"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

const (
	// NodeCleanupFinalizer keeps a deleted machine in place until its node
	// has freed what it held, which the node reports with Released.
	NodeCleanupFinalizer = registry.Domain + "/node-cleanup"
	// MachineScheduled and MachineReleased are described in computeapi.
	MachineScheduled = computeapi.MachineScheduled
	MachineReleased  = computeapi.MachineReleased
	// ContainerReady is the Container condition saying its machine runs the
	// current spec on a node that is reporting.
	ContainerReady = "Ready"
	// ContainerStopped is the Container condition saying a stop asked for
	// with spec.run_state has taken effect: the machine's VM is down for
	// good, its disk kept. False while the container is asked to run.
	ContainerStopped = "Stopped"
)

func (s *Server) newControllers() []*controller.Controller {
	return []*controller.Controller{
		{
			Name: "container", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileContainer),
			Watches: append([]controller.Watch{
				{Kind: registry.Container.Kind, Map: controller.Self},
				// A machine on a node changing may make room for a resize
				// another container is waiting on, and a machine going frees
				// its address.
				{Kind: registry.Machine.Kind, Map: s.machineOwnerAndNeighbours, SkipResync: true},
				// A node going quiet changes what its containers report.
				{Kind: registry.Node.Kind, Map: s.containersOnNode, SkipResync: true},
				// A network appearing unblocks containers waiting for an address.
				{Kind: registry.Network.Kind, Map: s.containersInProject, SkipResync: true},
				// A disk going may make room for a resize.
				{Kind: registry.Disk.Kind, Map: s.containersOnDiskNode, SkipResync: true},
				// A disk made or let go unblocks the containers mounting it, and a
				// file share made or put on a node those declaring it.
				{Kind: registry.Disk.Kind, Map: s.containersMountingDisk, SkipResync: true},
				{Kind: registry.FileShare.Kind, Map: s.containersMountingShare, SkipResync: true},
				// An Address binding, moving or going changes the interfaces
				// of the containers it binds or leaves.
				{Kind: registry.Address.Kind, Map: s.targetsOfAddress(registry.Container), SkipResync: true},
				// A secret appearing or going is what a container waiting on
				// one reports.
				{Kind: registry.Secret.Kind, Map: s.containersInProject, SkipResync: true},
				// What a tenant or a project holds, or may hold, changing may
				// let through a root disk's growth waiting on quota.
				{Kind: registry.Tenant.Kind, Map: s.containersWaitingOnQuota, SkipResync: true},
				{Kind: registry.Project.Kind, Map: s.containersWaitingOnQuota, SkipResync: true},
			}, poolWatches(s, registry.Container)...),
		},
		{
			Name: "secret", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileSecret),
			Watches:    []controller.Watch{{Kind: registry.Secret.Kind, Map: controller.Self}},
		},
		{
			Name: "virtualmachine", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileVirtualMachine),
			Watches: append([]controller.Watch{
				{Kind: registry.VirtualMachine.Kind, Map: controller.Self},
				{Kind: registry.Machine.Kind, Map: s.vmOfMachineAndNeighbours, SkipResync: true},
				// A node going quiet changes what its VMs report.
				{Kind: registry.Node.Kind, Map: s.vmsOnNode, SkipResync: true},
				// A network appearing unblocks VMs waiting for an address, a
				// disk changing those that boot from it or keep it.
				{Kind: registry.Network.Kind, Map: s.vmsInProject, SkipResync: true},
				{Kind: registry.Disk.Kind, Map: s.vmsInProject, SkipResync: true},
				// A file share made unblocks the VMs declaring it.
				{Kind: registry.FileShare.Kind, Map: s.vmsInProject, SkipResync: true},
				// An image fixed lets a root disk be made of it.
				{Kind: registry.Image.Kind, Map: s.vmsOfImage, SkipResync: true},
				// So does a custom image Ready, and one snapshotted lets the
				// machine with its source disk start.
				{Kind: registry.CustomImage.Kind, Map: s.vmsInProject, SkipResync: true},
				{Kind: registry.Address.Kind, Map: s.targetsOfAddress(registry.VirtualMachine), SkipResync: true},
			}, poolWatches(s, registry.VirtualMachine)...),
		},
		{
			Name: "address", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileAddress),
			Watches: []controller.Watch{
				{Kind: registry.Address.Kind, Map: controller.Self},
				{Kind: registry.Machine.Kind, Map: s.addressesOfMachine, SkipResync: true},
				// A node's prefix is what an address is reserved from.
				{Kind: registry.Node.Kind, Map: s.addressesOnNode, SkipResync: true},
			},
		},
		{
			Name: "portforward", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcilePortForward),
			Watches: []controller.Watch{
				{Kind: registry.PortForward.Kind, Map: controller.Self},
				// Its target's machine coming, going, moving or given its
				// address.
				{Kind: registry.Machine.Kind, Map: s.portForwardsOfMachine, SkipResync: true},
				// A node's shared address is where its ports open.
				{Kind: registry.Node.Kind, Map: s.portForwardsOnNode, SkipResync: true},
			},
		},
		{
			Name: "endpointservice", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileEndpointService),
			Watches: []controller.Watch{
				{Kind: registry.EndpointService.Kind, Map: controller.Self},
				// Its target's machine coming, going, moving or given its
				// address.
				{Kind: registry.Machine.Kind, Map: s.endpointServicesOfMachine, SkipResync: true},
			},
		},
		{
			Name: "networkendpoint", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileNetworkEndpoint),
			Watches: []controller.Watch{
				{Kind: registry.NetworkEndpoint.Kind, Map: controller.Self},
				// Its service ready, moving or going.
				{Kind: registry.EndpointService.Kind, Map: s.networkEndpointsOfService, SkipResync: true},
				// Its network's labels, which the service's selector reads.
				{Kind: registry.Network.Kind, Map: s.networkEndpointsOfNetwork, SkipResync: true},
				// A machine of its network taking or leaving its name.
				{Kind: registry.Machine.Kind, Map: s.networkEndpointsOfMachine, SkipResync: true},
			},
		},
		{
			Name: "publicendpoint", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcilePublicEndpoint),
			Watches: []controller.Watch{
				{Kind: registry.PublicEndpoint.Kind, Map: controller.Self},
				// Its target's machine coming, going, running or moving.
				{Kind: registry.Machine.Kind, Map: s.endpointsOfMachine, SkipResync: true},
				// A node going quiet changes whether its endpoints serve.
				{Kind: registry.Node.Kind, Map: s.endpointsOnNode, SkipResync: true},
				// A custom domain verified makes the hostnames under it serve.
				{Kind: registry.CustomDomain.Kind, Map: s.endpointsUnderDomain, SkipResync: true},
			},
		},
		s.customDomainController(),
		{
			Name: "container-endpoints", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileContainerEndpoints),
			Watches: []controller.Watch{
				{Kind: registry.Container.Kind, Map: controller.Self},
				// An endpoint it owns changed or deleted, or one holding a name
				// it wants gone.
				{Kind: registry.PublicEndpoint.Kind, Map: s.containersOfEndpoint, SkipResync: true},
			},
		},
		{
			Name: "disk", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileDisk),
			Watches: []controller.Watch{
				{Kind: registry.Disk.Kind, Map: controller.Self},
				{Kind: registry.Machine.Kind, Map: s.disksOfMachineAndWaiting},
				// Any node change may make room for a disk to grow.
				{Kind: registry.Node.Kind, Map: s.disksWaitingForRoom, SkipResync: true},
				// What a tenant or a project holds, or may hold, changing may
				// let through a growth by itself waiting on quota.
				{Kind: registry.Tenant.Kind, Map: s.disksWaitingOnQuota, SkipResync: true},
				{Kind: registry.Project.Kind, Map: s.disksWaitingOnQuota, SkipResync: true},
			},
		},
		{
			Name: "fileshare", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileFileShare),
			Watches: append([]controller.Watch{
				{Kind: registry.FileShare.Kind, Map: s.shareAndWaiting},
				// Its server, and the machines declaring it, are its status.
				{Kind: registry.Machine.Kind, Map: s.sharesOfMachine, SkipResync: true},
				// A node going quiet changes whether its shares are served, and
				// any node change may make room for one to grow; so may a disk
				// going or shrinking.
				{Kind: registry.Node.Kind, Map: s.sharesOnNode, SkipResync: true},
				{Kind: registry.Disk.Kind, Map: s.sharesWaitingForRoom, SkipResync: true},
				// A network appearing gives a server waiting for it an address.
				{Kind: registry.Network.Kind, Map: s.sharesInProject, SkipResync: true},
			}, poolWatches(s, registry.FileShare)...),
		},
		{
			Name: "project-networks", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileProject),
			Watches: []controller.Watch{
				{Kind: registry.Project.Kind, Map: controller.Self},
				{Kind: registry.Network.Kind, Map: projectOfNetwork},
			},
		},
		{
			Name: "network", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileNetwork),
			Watches: []controller.Watch{
				{Kind: registry.Network.Kind, Map: controller.Self},
				{Kind: registry.Machine.Kind, Map: networksOfMachine},
			},
		},
		{
			Name: "ipv4pool", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileIPv4Pool),
			Watches: []controller.Watch{
				{Kind: registry.IPv4Pool.Kind, Map: controller.Self},
				// A routed network made or gone changes what its pool holds.
				{Kind: registry.Network.Kind, Map: poolOfNetwork, SkipResync: true},
			},
		},
		{
			Name: "scheduler", Source: controller.StoreSource{Store: s.store}, Clock: s.clock, Log: s.log,
			Reconciler: controller.ReconcilerFunc(s.reconcileMachine),
			Watches: []controller.Watch{
				{Kind: registry.Machine.Kind, Map: s.machineAndWaiting},
				// Any node change may make room for a machine nobody could take.
				{Kind: registry.Node.Kind, Map: s.unscheduledMachines},
				// So may a disk going or shrinking, and a disk is where some
				// machines must go.
				{Kind: registry.Disk.Kind, Map: s.unscheduledMachines, SkipResync: true},
				// And a file share going, whose volume its node keeps until then.
				{Kind: registry.FileShare.Kind, Map: s.unscheduledMachines, SkipResync: true},
				// And a pool naming other nodes, which are where its routed
				// networks' machines must go.
				{Kind: registry.IPv4Pool.Kind, Map: s.unscheduledMachines, SkipResync: true},
			},
		},
		s.usageController(),
		s.billingController(),
	}
}

// machineName is the machine a container runs as: prefixed so it cannot
// collide with machines made from other kinds, and shortened with a hash when
// the prefix would push it past a DNS label.
func machineName(container string) string {
	const prefix = "ct-"
	if len(prefix)+len(container) <= 63 {
		return prefix + container
	}
	sum := sha256.Sum256([]byte(container))
	return prefix + container[:63-len(prefix)-9] + "-" + hex.EncodeToString(sum[:])[:8]
}

func decodeMachine(o store.Object) (*computev1alpha1.Machine, bool) {
	var m computev1alpha1.Machine
	return &m, proto.Unmarshal(o.Data, &m) == nil
}

func containerOf(project string, m *computev1alpha1.Machine) []controller.Key {
	for _, ref := range m.GetMetadata().GetOwnerReferences() {
		if ref.GetController() && ref.GetKind() == registry.Container.Kind {
			return []controller.Key{{Project: project, Name: ref.GetName()}}
		}
	}
	return nil
}

// machineOwnerAndNeighbours maps a machine to its container and, when it sits
// on a node, to the containers of every machine on that node.
func (s *Server) machineOwnerAndNeighbours(ctx context.Context, o store.Object) []controller.Key {
	m, ok := decodeMachine(o)
	if !ok {
		return nil
	}
	keys := containerOf(o.Project, m)
	if node := m.GetSpec().GetNode(); node != "" {
		keys = append(keys, s.containersOnNode(ctx, store.Object{Key: store.Key{Name: node}})...)
	}
	keys = append(keys, s.containersWaitingForAddress(ctx, o.Project)...)
	// A machine letting go of an Address's address is what its target
	// waits on.
	return append(keys, s.addressTargets(ctx, o.Project, registry.Container)...)
}

// containersWaitingForAddress maps to the containers in a project told their
// network is full: a machine going frees an address without changing the
// network.
func (s *Server) containersWaitingForAddress(ctx context.Context, project string) []controller.Key {
	objs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Container.Kind, Project: project})
	if err != nil {
		s.log.Error("listing containers failed", "error", err)
		return nil
	}
	var keys []controller.Key
	for _, o := range objs {
		var c computev1alpha1.Container
		if proto.Unmarshal(o.Data, &c) != nil {
			continue
		}
		if conditions.Find(c.GetStatus().GetConditions(), ContainerReady).GetReason() == ReasonNoAddressLeft {
			keys = append(keys, controller.Key{Project: o.Project, Name: o.Name})
		}
	}
	return keys
}

// containersInProject maps an object to every container in its project.
func (s *Server) containersInProject(ctx context.Context, o store.Object) []controller.Key {
	objs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Container.Kind, Project: o.Project})
	if err != nil {
		s.log.Error("listing containers failed", "error", err)
		return nil
	}
	keys := make([]controller.Key, 0, len(objs))
	for _, c := range objs {
		keys = append(keys, controller.Key{Project: c.Project, Name: c.Name})
	}
	return keys
}

// listMachines decodes every machine; a failure is logged and the next resync
// maps everything again.
func (s *Server) listMachines(ctx context.Context) []store.Object {
	objs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Machine.Kind})
	if err != nil {
		s.log.Error("listing machines failed", "error", err)
		return nil
	}
	return objs
}

// containersOnNode maps a node to the containers whose machines it runs.
func (s *Server) containersOnNode(ctx context.Context, n store.Object) []controller.Key {
	var keys []controller.Key
	for _, o := range s.listMachines(ctx) {
		if m, ok := decodeMachine(o); ok && m.GetSpec().GetNode() == n.Name {
			keys = append(keys, containerOf(o.Project, m)...)
		}
	}
	return keys
}

func (s *Server) unscheduledMachines(ctx context.Context, _ store.Object) []controller.Key {
	var keys []controller.Key
	for _, o := range s.listMachines(ctx) {
		if m, ok := decodeMachine(o); ok && m.GetSpec().GetNode() == "" {
			keys = append(keys, controller.Key{Project: o.Project, Name: o.Name})
		}
	}
	return keys
}

// machineAndWaiting maps a machine to itself and, when it sits on a node, to
// every machine waiting for room: it shrinking or going may make some.
func (s *Server) machineAndWaiting(ctx context.Context, o store.Object) []controller.Key {
	keys := controller.Self(ctx, o)
	if m, ok := decodeMachine(o); ok && m.GetSpec().GetNode() != "" {
		keys = append(keys, s.unscheduledMachines(ctx, o)...)
	}
	return keys
}

// get reads an object of kind r as the system; a missing object is nil.
func (s *Server) get(ctx context.Context, r registry.Resource, key resource.Key) (proto.Message, error) {
	b := s.backend(r)
	o, err := s.store.Get(ctx, b.storeKey(key))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return b.decode(o)
}

// blocked is a reconcile that cannot go on until someone changes something.
// It is reported on the object rather than retried.
type blocked struct{ reason, message string }

func (b *blocked) Error() string { return b.message }

// heldBack is a blocked reconcile whose cause may pass by itself, such as a
// disk not made yet or still attached elsewhere: reported, and checked
// again.
type heldBack struct{ *blocked }

func (h heldBack) Unwrap() error { return h.blocked }

// stillWaiting is what a reconcile that reported err returns once it has:
// controller.ErrWaiting for a heldBack, so the key is checked again; nil
// otherwise.
func stillWaiting(err error) error {
	var h heldBack
	if errors.As(err, &h) {
		return fmt.Errorf("%w: %s", controller.ErrWaiting, h.message)
	}
	return nil
}

// reconcileContainer keeps a container's machine in line with its spec, and
// reports the machine's state back on the container.
func (s *Server) reconcileContainer(ctx context.Context, k controller.Key) error {
	key := resource.Key{Project: k.Project, Name: k.Name}
	obj, err := s.get(ctx, registry.Container, key)
	if err != nil || obj == nil {
		return err
	}
	c := obj.(*computev1alpha1.Container)
	// Deleting cascades to the machine through its owner reference; a new
	// machine for a container on its way out would only be collected again.
	if c.GetMetadata().GetDeleteTime() != nil {
		return nil
	}
	mobj, err := s.get(ctx, registry.Machine, resource.Key{Project: k.Project, Name: machineName(k.Name)})
	if err != nil {
		return err
	}
	var m *computev1alpha1.Machine
	if mobj != nil {
		m = mobj.(*computev1alpha1.Machine)
		if c, err = s.growContainerDisk(ctx, c, m); err != nil {
			return err
		}
	}
	m, err = s.ensureMachine(ctx, c, m)
	var stuck *blocked
	if errors.As(err, &stuck) {
		waiting := stillWaiting(err)
		node, err := s.nodeOf(ctx, m)
		if err != nil {
			return err
		}
		return cmp.Or(s.reportContainer(ctx, c, m, node, stuck, ""), waiting)
	}
	// An Address moving to it is waited on, and the container reported
	// meanwhile.
	waiting, err := splitWaiting(err)
	if err != nil {
		return err
	}
	node, err := s.nodeOf(ctx, m)
	if err != nil {
		return err
	}
	missing, err := s.missingPullSecret(ctx, c)
	if err != nil {
		return err
	}
	return cmp.Or(s.reportContainer(ctx, c, m, node, nil, missing), waiting)
}

// nodeOf reads the node m is placed on: nil while it is on none, or if the
// node is gone.
func (s *Server) nodeOf(ctx context.Context, m *computev1alpha1.Machine) (*computev1alpha1.Node, error) {
	name := m.GetSpec().GetNode()
	if name == "" {
		return nil, nil
	}
	obj, err := s.get(ctx, registry.Node, resource.Key{Name: name})
	node, _ := obj.(*computev1alpha1.Node)
	return node, err
}

// placementOf is the placement the owner of uid reports: that of the node
// its machine m is on, as the node describes itself now. Nil while m is
// not its owner's or is on no node. A copy of the node's Placement, which
// holds nothing about the host but its hardware, is all of the node that
// reaches the owner's tenant.
func placementOf(uid string, m *computev1alpha1.Machine, node *computev1alpha1.Node) *computev1alpha1.Placement {
	p := node.GetStatus().GetPlacement()
	if p == nil || !ownedBy(m.GetMetadata(), uid) || m.GetSpec().GetNode() != node.GetMetadata().GetName() {
		return nil
	}
	return proto.Clone(p).(*computev1alpha1.Placement)
}

// splitWaiting splits err into what is waited on, wrapping
// controller.ErrWaiting, and any other error.
func splitWaiting(err error) (waiting, other error) {
	if errors.Is(err, controller.ErrWaiting) {
		return err, nil
	}
	return nil, err
}

// ensureMachine brings m, the container's machine as read (nil if there is
// none), in line with the container. Every write is conditional on m.
func (s *Server) ensureMachine(ctx context.Context, c *computev1alpha1.Container, m *computev1alpha1.Machine) (*computev1alpha1.Machine, error) {
	want, err := machineSpec(c.GetMetadata().GetName(), c.GetSpec(), c.GetStatus())
	if err != nil {
		return m, &blocked{"InvalidResources", err.Error()}
	}
	// Which data its Secrets hold, for its node to see a change by; the
	// container is queued again on every Secret event of its project.
	if want.GetContainer().SecretContents, err = s.secretContents(ctx, c.GetMetadata().GetProject(), want.GetContainer()); err != nil {
		return m, err
	}
	return s.ensureMachineOf(ctx, registry.Container, c.GetMetadata(), machineName(c.GetMetadata().GetName()), want, m)
}

// ensureMachineOf brings m, the machine name as read (nil if there is
// none), in line with want, for its owner, an object of kind r. Every write
// is conditional on m. Admission refusing want is what the owner reports
// (MachineRefused), not retried: it refuses it again until the owner
// changes.
func (s *Server) ensureMachineOf(ctx context.Context, r registry.Resource, meta *metav1.ObjectMeta, name string, want *computev1alpha1.MachineSpec, m *computev1alpha1.Machine) (*computev1alpha1.Machine, error) {
	key := resource.Key{Project: meta.GetProject(), Name: name}
	owner := ipv6Owner{project: meta.GetProject(), kind: r.Kind, name: meta.GetName(), machine: name}
	// A FileShare's server is in no pool: it counts toward no quota, so
	// its memory would come out of its tenant's reservations unseen, and
	// its CPU out of its tenant's CPUs, slowing every client of the share.
	if r.Kind != registry.FileShare.Kind {
		pools, err := s.poolsOf(ctx, meta.GetProject())
		if err != nil {
			return m, err
		}
		want.MemoryPool, want.CpuPool = pools.memoryOf(want), pools.cpu
		if want.GetMemoryPool().GetHost() {
			if err := withHostReservation(want); err != nil {
				return m, &blocked{"InvalidResources", err.Error()}
			}
		}
		if err := s.decideLaunch(ctx, meta.GetProject(), meta.GetUid(), m, want); err != nil {
			return m, err
		}
	}
	if m == nil {
		// Addresses are chosen and written as one decision.
		s.ipam.Lock()
		defer s.ipam.Unlock()
		if err := s.assignAddresses(ctx, owner, nil, want); err != nil {
			return nil, err
		}
		created := &computev1alpha1.Machine{
			Metadata: &metav1.ObjectMeta{
				Project: meta.GetProject(), Name: name,
				Finalizers: []string{NodeCleanupFinalizer},
				OwnerReferences: []*metav1.OwnerReference{{
					ApiVersion: r.APIVersion(), Kind: r.Kind,
					Name: meta.GetName(), Uid: meta.GetUid(), Controller: true,
				}},
			},
			Spec: want,
		}
		res, err := s.backend(registry.Machine).Create(s.system(ctx), created)
		if err != nil {
			return nil, refusedMachine(err)
		}
		return res.Object.(*computev1alpha1.Machine), nil
	}
	if !ownedBy(m.GetMetadata(), meta.GetUid()) {
		return nil, &blocked{"MachineNameInUse", fmt.Sprintf(
			"machine %s belongs to another object, such as an earlier %s of this name still being deleted",
			m.GetMetadata().GetName(), strings.ToLower(r.Kind))}
	}
	if m.GetMetadata().GetDeleteTime() != nil {
		return m, nil
	}
	// The node is the scheduler's to set, and addresses the machine already
	// has stay; everything else follows the container. The networks it
	// mounts its file shares from are admission's to keep (settleNetwork).
	want.Node = m.GetSpec().GetNode()
	s.ipam.Lock()
	defer s.ipam.Unlock()
	// An Address still moving from another machine leaves the interface as
	// it is, and the rest is written all the same; the address follows on a
	// later reconcile.
	moving := s.assignAddresses(ctx, owner, m.GetSpec(), want)
	if moving != nil && !errors.Is(moving, errAddressMoving) {
		return m, moving
	}
	was, err := machineHeld(m.GetSpec())
	if err != nil {
		return nil, fmt.Errorf("machine %s: %w", key.Name, err)
	}
	now, err := machineHeld(want)
	if err != nil {
		return nil, err
	}
	// A placed machine's disk never shrinks. Admission lets a container
	// withdraw a growth its machine never got, so one that races the growth
	// landing can ask for less than the machine has; the machine keeps its
	// disk. An unplaced machine has no disk yet.
	if want.GetNode() != "" && now.disk < was.disk {
		want.Resources.Disk, now.disk = m.GetSpec().GetResources().GetDisk(), was.disk
	}
	if proto.Equal(want, m.GetSpec()) {
		return m, moving
	}
	// A machine asked to stop asks for no memory, and gives its node's back
	// once stopped (machineHolds); a start asks for all of it again, whether
	// or not the stop had taken effect.
	starts := asksToStop(m.GetSpec()) && !asksToStop(want)
	if starts {
		was.memory = 0
	}
	if asksToStop(want) {
		now.memory = 0
	}
	// A change of pool, as when its tenant's plan changes or it moves into or
	// out of the host pool, is held to the node's room as a resize is: it may
	// raise what the machine holds.
	poolChanged := now.pool != was.pool || now.poolSize != was.poolSize || now.host != was.host
	if node := want.GetNode(); node != "" && (now.memory > was.memory || now.disk > was.disk || poolChanged) {
		// The check and the write are one decision, as a placement is.
		s.capacity.Lock()
		defer s.capacity.Unlock()
		if err := s.resizeFits(ctx, node, key, was, now, starts); err != nil {
			return m, err
		}
	}
	updated := proto.Clone(m).(*computev1alpha1.Machine)
	updated.Spec = want
	res, err := s.backend(registry.Machine).Apply(s.system(ctx), updated)
	if err != nil {
		return m, refusedMachine(err)
	}
	return res.Object.(*computev1alpha1.Machine), moving
}

// refusedMachine makes admission refusing a machine as asked for what its
// owner reports. A precondition, such as a disk that does not exist yet or
// is still attached elsewhere, is reported and waited on; other errors are
// retried.
func refusedMachine(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument:
		return &blocked{"MachineRefused", err.Error()}
	case connect.CodeFailedPrecondition:
		return heldBack{&blocked{"MachineHeldBack", err.Error()}}
	}
	return err
}

func ownedBy(meta *metav1.ObjectMeta, uid string) bool {
	return slices.ContainsFunc(meta.GetOwnerReferences(), func(r *metav1.OwnerReference) bool {
		return r.GetController() && r.GetUid() == uid
	})
}

// machineSpec is what the spec of container name asks of its machine, in
// canonical quantities, with the disk its root disk has grown to by itself
// as its status says, if larger; node is left for the scheduler.
func machineSpec(name string, cs *computev1alpha1.ContainerSpec, st *computev1alpha1.ContainerStatus) (*computev1alpha1.MachineSpec, error) {
	sz, err := containerSizes(cs.GetResources())
	if err != nil {
		return nil, err
	}
	sz.disk = max(sz.disk, grownDisk(st)*quantity.GiB)
	reserved, err := reservedMemory(cs.GetResources().GetMemoryReserved(), sz.memory)
	if err != nil {
		return nil, fmt.Errorf("spec.resources.memory_reserved: %w", err)
	}
	resources := sz.canonical()
	resources.MemoryReserved = canonicalReserved(reserved, sz.memory)
	resources.CpuBaseline = canonicalBaseline(cs.GetResources().GetCpuBaseline())
	if g := cs.GetResources().GetDiskGrow(); g != nil {
		resources.DiskGrow = proto.Clone(g).(*computev1alpha1.DiskGrow)
	}
	restart := cs.GetRestartPolicy()
	if restart == computev1alpha1.RestartPolicy_RESTART_POLICY_UNSPECIFIED {
		restart = computev1alpha1.RestartPolicy_RESTART_POLICY_ALWAYS
	}
	runState := computev1alpha1.MachineRunState_MACHINE_RUN_STATE_RUNNING
	if cs.GetRunState() == computev1alpha1.ContainerRunState_CONTAINER_RUN_STATE_STOPPED {
		runState = computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED
	}
	disks, shares, mounts := machineVolumes(cs.GetVolumes())
	return &computev1alpha1.MachineSpec{
		Resources: resources,
		RunState:  runState,
		Boot: &computev1alpha1.MachineSpec_Container{Container: &computev1alpha1.ContainerBoot{
			Image: cs.GetImage(), Command: cs.GetCommand(), Args: cs.GetArgs(), Env: cs.GetEnv(),
			ImagePullSecrets: slices.Clone(cs.GetImagePullSecrets()),
			Volumes:          mounts,
			Tailscale:        machineTailscale(name, cs.GetTailscale()),
			Secrets:          machineSecrets(cs.GetSecrets()),
		}},
		Interfaces:    machineInterfaces(cs.GetInterfaces()),
		RestartPolicy: restart,
		Disks:         disks,
		FileShares:    shares,
	}, nil
}

// machineInterfaces are the interfaces asked for, named by position, or one
// on the default network if none is, each in the groups it names or, naming
// none, in the network's implicit default group, and with its aliases.
func machineInterfaces(nics []*computev1alpha1.NetworkInterface) []*computev1alpha1.MachineInterface {
	if len(nics) == 0 {
		nics = []*computev1alpha1.NetworkInterface{{Network: computeapi.DefaultNetwork}}
	}
	out := make([]*computev1alpha1.MachineInterface, len(nics))
	for i, nic := range nics {
		groups := slices.Clone(nic.GetSecurityGroups())
		if len(groups) == 0 {
			groups = []string{secgroup.Default}
		}
		out[i] = &computev1alpha1.MachineInterface{Name: fmt.Sprintf("eth%d", i), Network: nic.GetNetwork(), SecurityGroups: groups,
			Aliases: slices.Clone(nic.GetAliases())}
	}
	return out
}

// reportContainer writes the container's status, conditional on c as read:
// from a reconcile that is stuck, or else from its machine and that
// machine's node, whose placement it carries either way. A container not
// ready that names an image pull secret that does not exist, missingSecret,
// says so instead: its image cannot be pulled with it.
func (s *Server) reportContainer(ctx context.Context, c *computev1alpha1.Container, m *computev1alpha1.Machine, node *computev1alpha1.Node, stuck *blocked, missingSecret string) error {
	gen := c.GetMetadata().GetGeneration()
	var ready, stopped *metav1.Condition
	if stuck != nil {
		ready = &metav1.Condition{Type: ContainerReady, Status: metav1.ConditionStatus_CONDITION_STATUS_FALSE, Reason: stuck.reason, Message: stuck.message}
		stopped = &metav1.Condition{Type: ContainerStopped, Status: metav1.ConditionStatus_CONDITION_STATUS_FALSE, Reason: stuck.reason, Message: stuck.message}
	} else {
		ready = machineReadiness(m, node)
		if missingSecret != "" && ready.GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE {
			ready = &metav1.Condition{
				Type: ContainerReady, Status: metav1.ConditionStatus_CONDITION_STATUS_FALSE, Reason: ReasonImagePullSecretNotFound,
				Message: fmt.Sprintf("image pull secret %q does not exist in project %q", missingSecret, c.GetMetadata().GetProject()),
			}
		}
		stopped = machineStopped(c.GetSpec().GetRunState() == computev1alpha1.ContainerRunState_CONTAINER_RUN_STATE_STOPPED, "container", m, node)
	}
	ready.ObservedGeneration = gen
	stopped.ObservedGeneration = gen
	status := &computev1alpha1.ContainerStatus{}
	if c.GetStatus() != nil {
		status = proto.Clone(c.GetStatus()).(*computev1alpha1.ContainerStatus)
	}
	status.ObservedGeneration = gen
	status.Conditions = conditions.Set(status.GetConditions(), ready, s.clock.Now())
	status.Conditions = conditions.Set(status.GetConditions(), stopped, s.clock.Now())
	status.Placement = placementOf(c.GetMetadata().GetUid(), m, node)
	// Whether its root disk grew while it ran is the node's to say, on the
	// machine (docs/decisions/disk-autogrow.md); the container says it as is.
	status.Conditions = slices.DeleteFunc(status.Conditions, func(x *metav1.Condition) bool { return x.GetType() == computeapi.RootGrowth })
	if g := conditions.Find(m.GetStatus().GetConditions(), computeapi.RootGrowth); g != nil && ownedBy(m.GetMetadata(), c.GetMetadata().GetUid()) {
		status.Conditions = append(status.Conditions, proto.Clone(g).(*metav1.Condition))
	}
	status.Conditions = s.withTailnetJoined(status.Conditions, c, m)
	status.Secrets = containerSecretStatus(c, m)
	if proto.Equal(status, c.GetStatus()) {
		return nil
	}
	rv := c.GetMetadata().GetResourceVersion()
	key := resource.Key{Project: c.GetMetadata().GetProject(), Name: c.GetMetadata().GetName()}
	_, err := s.backend(registry.Container).UpdateStatus(s.system(ctx), key, status, &rv)
	return err
}

// machineReadiness says whether the machine runs its current spec on a node
// that is reporting; node is the machine's node, nil if it has none.
func machineReadiness(m *computev1alpha1.Machine, node *computev1alpha1.Node) *metav1.Condition {
	notReady := func(reason, msg string) *metav1.Condition {
		return &metav1.Condition{Type: ContainerReady, Status: metav1.ConditionStatus_CONDITION_STATUS_FALSE, Reason: reason, Message: msg}
	}
	st := m.GetStatus()
	if sched := conditions.Find(st.GetConditions(), MachineScheduled); sched.GetStatus() == metav1.ConditionStatus_CONDITION_STATUS_FALSE {
		return notReady("Unschedulable", sched.GetMessage())
	}
	if name := m.GetSpec().GetNode(); name != "" && !conditions.IsTrue(node.GetStatus().GetConditions(), NodeReady) {
		// What the node last said may no longer be true.
		return &metav1.Condition{
			Type: ContainerReady, Status: metav1.ConditionStatus_CONDITION_STATUS_UNKNOWN,
			Reason: "NodeNotReporting", Message: "node " + name + " is not reporting",
		}
	}
	// What stands in the way, as the node says, for the current spec.
	nodeSays := conditions.Find(st.GetConditions(), computeapi.MachineReady)
	if nodeSays.GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_FALSE || nodeSays.GetObservedGeneration() != m.GetMetadata().GetGeneration() {
		nodeSays = nil
	}
	if nodeSays != nil {
		return notReady(nodeSays.GetReason(), nodeSays.GetMessage())
	}
	if st.GetObservedGeneration() < m.GetMetadata().GetGeneration() {
		return notReady("Updating", "the node has not yet applied the latest change")
	}
	switch st.GetPhase() {
	case computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING:
		return &metav1.Condition{Type: ContainerReady, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: "Running"}
	case computev1alpha1.MachinePhase_MACHINE_PHASE_UNSPECIFIED:
		return notReady("Pending", "")
	}
	phase := strings.TrimPrefix(st.GetPhase().String(), "MACHINE_PHASE_")
	return notReady(strings.ToUpper(phase[:1])+strings.ToLower(phase[1:]), "")
}

// machineStopped says whether an owner, what it is in words, asked to stop
// (stopAsked) has: its node has stopped the machine at the machine's
// current spec. An owner asked to run is never Stopped; Ready says whether
// it runs.
func machineStopped(stopAsked bool, what string, m *computev1alpha1.Machine, node *computev1alpha1.Node) *metav1.Condition {
	cond := func(status metav1.ConditionStatus, reason, msg string) *metav1.Condition {
		return &metav1.Condition{Type: ContainerStopped, Status: status, Reason: reason, Message: msg}
	}
	if !stopAsked {
		return cond(metav1.ConditionStatus_CONDITION_STATUS_FALSE, "RunStateRunning", "the "+what+" is asked to run")
	}
	if name := m.GetSpec().GetNode(); name != "" && !conditions.IsTrue(node.GetStatus().GetConditions(), NodeReady) {
		return cond(metav1.ConditionStatus_CONDITION_STATUS_UNKNOWN, "NodeNotReporting", "node "+name+" is not reporting")
	}
	// m is in line with its owner, so asked to stop too. The node
	// observes a machine's generation only once it has applied it, and
	// applying a stop is the VM being down.
	if m.GetStatus().GetObservedGeneration() == m.GetMetadata().GetGeneration() {
		return cond(metav1.ConditionStatus_CONDITION_STATUS_TRUE, computeapi.ReasonStopped, "")
	}
	return cond(metav1.ConditionStatus_CONDITION_STATUS_FALSE, "Stopping", "the node has not yet stopped the machine")
}

// reconcileMachine places an unplaced machine on a node, and lets a deleted
// one go once its node has released it.
func (s *Server) reconcileMachine(ctx context.Context, k controller.Key) error {
	key := resource.Key{Project: k.Project, Name: k.Name}
	obj, err := s.get(ctx, registry.Machine, key)
	if err != nil || obj == nil {
		return err
	}
	return s.scheduleMachine(ctx, key, obj.(*computev1alpha1.Machine))
}

// scheduleMachine acts on m as read; every write is conditional on it.
func (s *Server) scheduleMachine(ctx context.Context, key resource.Key, m *computev1alpha1.Machine) error {
	if m.GetMetadata().GetDeleteTime() != nil {
		if m.GetSpec().GetNode() == "" || conditions.IsTrue(m.GetStatus().GetConditions(), MachineReleased) {
			return s.RemoveFinalizer(ctx, registry.Machine, key, NodeCleanupFinalizer)
		}
		return nil
	}
	if m.GetSpec().GetNode() != "" {
		return s.setScheduled(ctx, key, m, &metav1.Condition{
			Type: MachineScheduled, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: "Placed",
			Message: "running on node " + m.GetSpec().GetNode(),
		})
	}
	placed, node, why, err := s.place(ctx, m)
	if err != nil {
		return err
	}
	if placed == nil {
		return s.setScheduled(ctx, key, m, &metav1.Condition{
			Type: MachineScheduled, Status: metav1.ConditionStatus_CONDITION_STATUS_FALSE, Reason: "NoNodeAvailable", Message: why,
		})
	}
	return s.setScheduled(ctx, key, placed, &metav1.Condition{
		Type: MachineScheduled, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: "Placed",
		Message: "running on node " + node,
	})
}

// place picks a node for m and writes it, as one decision about the node's
// memory and disk: the node its bound disks, its file shares and its
// devices are on, if any, or for a share's server the node its share goes to
// (serverPlacement). The disks m lists that live on no node yet are bound
// to it first, and so is the share a server serves, and the IPv6 addresses
// of the node's prefix are given with it, so the machine starts with them.
// Without a fit it returns no machine and says why.
func (s *Server) place(ctx context.Context, m *computev1alpha1.Machine) (*computev1alpha1.Machine, string, string, error) {
	s.ipam.Lock()
	defer s.ipam.Unlock()
	s.capacity.Lock()
	defer s.capacity.Unlock()
	disksOn, unbound, why, err := s.machineDisks(ctx, m)
	if err != nil || why != "" {
		return nil, "", why, err
	}
	sharesOn, why, err := s.machineShares(ctx, m)
	if err != nil || why != "" {
		return nil, "", why, err
	}
	if disksOn != "" && sharesOn != "" && disksOn != sharesOn && m.GetSpec().GetContainer() != nil {
		return nil, "", fmt.Sprintf("its disks live on node %s and its file shares on node %s", disksOn, sharesOn), nil
	}
	// Held until m is written, so its VM is given no device of another node
	// once a disk of m's is bound to this one.
	s.attach.Lock()
	defer s.attach.Unlock()
	devicesOn, why, err := s.machineDeviceNode(ctx, m)
	if err != nil || why != "" {
		return nil, "", why, err
	}
	if disksOn != "" && devicesOn != "" && disksOn != devicesOn {
		return nil, "", fmt.Sprintf("its disks live on node %s and its devices are of node %s", disksOn, devicesOn), nil
	}
	disksOn = cmp.Or(disksOn, devicesOn, sharesOn)
	var extra uint64
	var share *storagev1alpha1.FileShare
	if m.GetSpec().GetFileShareServer() != nil {
		if disksOn, share, why, err = s.serverPlacement(ctx, m); err != nil || why != "" {
			return nil, "", why, err
		}
		if share != nil {
			b, err := shareBytes(share.GetSpec())
			if err != nil {
				return nil, "", "", fmt.Errorf("file share %s: %w", share.GetMetadata().GetName(), err)
			}
			extra = wholeGi(b) * quantity.GiB
		}
	}
	for _, d := range unbound {
		b, err := diskBytes(d.GetSpec())
		if err != nil {
			return nil, "", "", fmt.Errorf("disk %s: %w", d.GetMetadata().GetName(), err)
		}
		extra = add(extra, wholeGi(b)*quantity.GiB)
	}
	routed, why, err := s.routedNodes(ctx, m.GetMetadata().GetProject(), machineNetworks(m.GetSpec()))
	if err != nil || why != "" {
		return nil, "", why, err
	}
	node, why, err := s.pickNode(ctx, m, disksOn, routed, extra)
	if why != "" && devicesOn != "" {
		why += fmt.Sprintf("; it goes only to node %s, for its device %s", devicesOn, m.GetSpec().GetDevices()[0].GetName())
	}
	if err != nil || node == "" {
		return nil, "", why, err
	}
	// A disk bound to a node the machine then fails to be written to only
	// sends the machine there next time.
	if err := s.bindDisks(ctx, node, unbound); err != nil {
		return nil, "", "", err
	}
	if share != nil {
		if err := s.bindShare(ctx, node, share); err != nil {
			return nil, "", "", err
		}
	}
	placed := proto.Clone(m).(*computev1alpha1.Machine)
	placed.Spec.Node = node
	// An Address still moving from another machine follows once placed.
	if err := s.assignIPv6(ctx, ownerOfMachine(m), m.GetSpec(), placed.GetSpec()); err != nil && !errors.Is(err, errAddressMoving) {
		return nil, "", "", err
	}
	res, err := s.backend(registry.Machine).Apply(holding(s.system(ctx), &s.attach), placed)
	if err != nil {
		return nil, "", "", err
	}
	return res.Object.(*computev1alpha1.Machine), node, "", nil
}

// setScheduled records the scheduler's condition on m as read, leaving the
// rest of the status, which the node owns, as it is.
func (s *Server) setScheduled(ctx context.Context, key resource.Key, m *computev1alpha1.Machine, c *metav1.Condition) error {
	c.ObservedGeneration = m.GetMetadata().GetGeneration()
	old := conditions.Find(m.GetStatus().GetConditions(), MachineScheduled)
	if old != nil && old.GetStatus() == c.GetStatus() && old.GetReason() == c.GetReason() &&
		old.GetMessage() == c.GetMessage() && old.GetObservedGeneration() == c.GetObservedGeneration() {
		return nil
	}
	status := &computev1alpha1.MachineStatus{}
	if m.GetStatus() != nil {
		status = proto.Clone(m.GetStatus()).(*computev1alpha1.MachineStatus)
	}
	status.Conditions = conditions.Set(status.GetConditions(), c, s.clock.Now())
	if status.GetPhase() == computev1alpha1.MachinePhase_MACHINE_PHASE_UNSPECIFIED {
		status.Phase = computev1alpha1.MachinePhase_MACHINE_PHASE_PENDING
	}
	rv := m.GetMetadata().GetResourceVersion()
	_, err := s.backend(registry.Machine).UpdateStatus(s.system(ctx), key, status, &rv)
	if connect.CodeOf(err) == connect.CodeAborted {
		return fmt.Errorf("machine %s changed while recording %s: %w", key.Name, MachineScheduled, err)
	}
	return err
}

// asksToStop says whether a machine's spec asks it to stay stopped.
func asksToStop(spec *computev1alpha1.MachineSpec) bool {
	return spec.GetRunState() == computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED
}

// machineHolds is what m holds on its node: its root disk always, as its
// disks stay there, and its memory, in its memory pool if it has one,
// unless its node has stopped it at a spec asking it to stay stopped. Until
// the node has, the VM may still run.
func machineHolds(m *computev1alpha1.Machine) (held, error) {
	h, err := machineHeld(m.GetSpec())
	if machineHasStopped(m) {
		h.memory = 0
	}
	return h, err
}

// nodeUsage returns every node and what machines, disks and file shares
// hold on each (machineHolds), the machines of a tenant's memory pool
// together no more than its size, and those of the host pool their
// reservations. One still being deleted holds its part until
// released. Disks are sparse, so a machine holds the root disk size it
// declares, and a disk or a share the size it has, not what was written to
// them.
//
// A pool's machines on several nodes hold up to its size on each: more
// than the pool can use, never less.
func (s *Server) nodeUsage(ctx context.Context, except resource.Key) ([]*computev1alpha1.Node, map[string]nodeHeld, error) {
	nodeObjs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Node.Kind})
	if err != nil {
		return nil, nil, err
	}
	machineObjs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Machine.Kind})
	if err != nil {
		return nil, nil, err
	}
	used := map[string]nodeHeld{}
	for _, o := range machineObjs {
		if o.Project == except.Project && o.Name == except.Name {
			continue
		}
		m, ok := decodeMachine(o)
		if !ok {
			return nil, nil, fmt.Errorf("decode machine %s", o.Name)
		}
		n := m.GetSpec().GetNode()
		if n == "" {
			continue
		}
		h, err := machineHolds(m)
		if err != nil {
			return nil, nil, fmt.Errorf("machine %s/%s: %w", o.Project, o.Name, err)
		}
		u := used[n]
		u.take(h)
		used[n] = u
	}
	diskObjs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.Disk.Kind})
	if err != nil {
		return nil, nil, err
	}
	for _, o := range diskObjs {
		d, ok := decodeDisk(o)
		if !ok {
			return nil, nil, fmt.Errorf("decode disk %s/%s", o.Project, o.Name)
		}
		n := d.GetStatus().GetNode()
		if n == "" {
			continue
		}
		size, err := diskHeld(d)
		if err != nil {
			return nil, nil, err
		}
		u := used[n]
		u.disk = add(u.disk, size)
		used[n] = u
	}
	shareObjs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.FileShare.Kind})
	if err != nil {
		return nil, nil, err
	}
	for _, o := range shareObjs {
		fs, ok := decodeFileShare(o)
		if !ok {
			return nil, nil, fmt.Errorf("decode file share %s/%s", o.Project, o.Name)
		}
		n := fs.GetStatus().GetNode()
		if n == "" {
			continue
		}
		size, err := optionalBytes(fs.GetStatus().GetSize())
		if err != nil {
			return nil, nil, fmt.Errorf("file share %s/%s status.size: %w", o.Project, o.Name, err)
		}
		u := used[n]
		u.disk = add(u.disk, wholeGi(size)*quantity.GiB)
		used[n] = u
	}
	nodes := make([]*computev1alpha1.Node, 0, len(nodeObjs))
	for _, o := range nodeObjs {
		var n computev1alpha1.Node
		if err := proto.Unmarshal(o.Data, &n); err != nil {
			return nil, nil, err
		}
		nodes = append(nodes, &n)
	}
	return nodes, used, nil
}

// resizeFits says whether a machine placed on node can grow from was to now:
// each amount that grows must fit in what the node has left besides this
// machine, its memory as much as it raises what the node holds
// (nodeHeld.memoryFor), which in a memory pool may be none. A node that
// reports no disk is not checked for disk. When starts, too little memory
// is a start waiting for room (StartDoesNotFit).
func (s *Server) resizeFits(ctx context.Context, node string, machine resource.Key, was, now held, starts bool) error {
	nodes, used, err := s.nodeUsage(ctx, machine)
	if err != nil {
		return err
	}
	var room nodeRoom
	for _, n := range nodes {
		if n.GetMetadata().GetName() == node {
			if room, err = roomOf(n); err != nil {
				// Retrying cannot help until the node reports again, which
				// brings the container back here.
				return &blocked{"NodeSizeUnreadable", err.Error() + "; the change is not applied"}
			}
		}
	}
	u := used[node]
	needWas, needNow := u.memoryFor(was), u.memoryFor(now)
	if mem := free(room.memory, u.memory()); needNow > needWas && needNow > mem {
		if starts {
			return &blocked{computeapi.ReasonStartDoesNotFit, fmt.Sprintf(
				"node %s has %s of memory free for this machine, not %s; it starts once there is room",
				node, quantity.FormatMemory(mem), quantity.FormatMemory(needNow))}
		}
		return &blocked{"ResizeDoesNotFit", fmt.Sprintf(
			"node %s has %s of memory free for this machine, not %s; the change is not applied",
			node, quantity.FormatMemory(mem), quantity.FormatMemory(needNow))}
	}
	if disk := free(room.disk, u.disk); room.hasDisk && now.disk > was.disk && now.disk > disk {
		return &blocked{"ResizeDoesNotFit", fmt.Sprintf(
			"node %s has %s of disk free for this machine, not %s; the change is not applied",
			node, quantity.FormatDisk(disk), quantity.FormatDisk(now.disk))}
	}
	return nil
}

// pickNode chooses the ready, schedulable node with the most free memory that
// fits the machine's memory, as much as it raises what the node holds
// (nodeHeld.memoryFor), and its disk, and extra bytes of disk besides.
// Memory and disk cannot be overcommitted, but within a tenant's own memory
// pool, or past the reservations of the host pool's machines, which their
// node makes room for; vCPUs are shared. If only is not empty,
// the node of that name is the only one considered; if routed is not nil,
// only the nodes it keeps are. With no fit, it says why.
func (s *Server) pickNode(ctx context.Context, m *computev1alpha1.Machine, only string, routed *routedPlacement, extra uint64) (string, string, error) {
	if routed == nil {
		if only == "" {
			return s.pickNodeAmong(ctx, m, nil, "", extra)
		}
		return s.pickNodeAmong(ctx, m, func(n *computev1alpha1.Node) bool { return n.GetMetadata().GetName() == only },
			fmt.Sprintf("its disks, file shares or devices are on node %s, which is not registered", only), extra)
	}
	none := fmt.Sprintf("its routed networks are on %s, which is not registered", routed)
	if only != "" {
		none = fmt.Sprintf("its disks, file shares or devices are on node %s, and its routed networks are on %s", only, routed)
	}
	node, why, err := s.pickNodeAmong(ctx, m, func(n *computev1alpha1.Node) bool {
		name := n.GetMetadata().GetName()
		return (only == "" || name == only) && routed.keeps(name)
	}, none, extra)
	if why != "" && why != none {
		why += "; its routed networks are on " + routed.String()
	}
	return node, why, err
}

// pickNodeAmong is pickNode among the registered nodes keep keeps, all
// if nil; none says why there is no fit when it keeps none.
func (s *Server) pickNodeAmong(ctx context.Context, m *computev1alpha1.Machine, keep func(*computev1alpha1.Node) bool, none string, extra uint64) (string, string, error) {
	nodes, used, err := s.nodeUsage(ctx, resource.Key{})
	if err != nil {
		return "", "", err
	}
	need, err := machineHeld(m.GetSpec())
	if err != nil {
		return "", "", fmt.Errorf("machine %s: %w", m.GetMetadata().GetName(), err)
	}
	need.disk = add(need.disk, extra)
	// The least memory it needs on any node, for saying why none fits.
	leastMemory := need.memory
	if keep != nil {
		nodes = slices.DeleteFunc(nodes, func(n *computev1alpha1.Node) bool { return !keep(n) })
		if len(nodes) == 0 {
			return "", none, nil
		}
	}
	type candidate struct {
		name string
		free uint64
	}
	var fits []candidate
	ready, schedulable, memoryFits, diskFits := 0, 0, 0, 0
	var unreadable []string
	for _, n := range nodes {
		if !conditions.IsTrue(n.GetStatus().GetConditions(), NodeReady) {
			continue
		}
		ready++
		if n.GetSpec().GetUnschedulable() {
			continue
		}
		schedulable++
		name := n.GetMetadata().GetName()
		room, err := roomOf(n)
		if err != nil {
			unreadable = append(unreadable, err.Error())
			continue
		}
		u := used[name]
		mem, needMemory := free(room.memory, u.memory()), u.memoryFor(need)
		leastMemory = min(leastMemory, needMemory)
		memoryFit := mem >= needMemory
		diskFit := !room.hasDisk || free(room.disk, u.disk) >= need.disk
		if memoryFit {
			memoryFits++
		}
		if diskFit {
			diskFits++
		}
		if memoryFit && diskFit {
			fits = append(fits, candidate{name, mem})
		}
	}
	if len(fits) == 0 {
		mem, disk := quantity.FormatMemory(leastMemory), quantity.FormatDisk(need.disk)
		switch {
		case len(nodes) == 0:
			return "", "no nodes are registered", nil
		case ready == 0:
			return "", "no node is ready", nil
		case schedulable == 0:
			return "", "every ready node is cordoned", nil
		case len(unreadable) == schedulable:
			return "", "no ready node reports sizes that can be read: " + strings.Join(unreadable, "; "), nil
		}
		var why string
		switch {
		case memoryFits == 0 && diskFits == 0:
			why = fmt.Sprintf("no ready node has %s of memory or %s of disk free", mem, disk)
		case memoryFits == 0:
			why = fmt.Sprintf("no ready node has %s of memory free", mem)
		case diskFits == 0:
			why = fmt.Sprintf("no ready node has %s of disk free", disk)
		default:
			why = fmt.Sprintf("no ready node has both %s of memory and %s of disk free", mem, disk)
		}
		if len(unreadable) > 0 {
			why += "; not counted, as its sizes cannot be read: " + strings.Join(unreadable, "; ")
		}
		return "", why, nil
	}
	sort.Slice(fits, func(i, j int) bool {
		if fits[i].free != fits[j].free {
			return fits[i].free > fits[j].free
		}
		return fits[i].name < fits[j].name
	})
	return fits[0].name, "", nil
}
