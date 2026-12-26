package apiserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/quantity"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
)

const (
	// projectUsageMinutes is how many minutes are answered, as many as a
	// node keeps: an hour.
	projectUsageMinutes = 60
	// defaultProjectUsageTimeout is how long a node has to answer, from its
	// memory, before the rest is answered without it.
	defaultProjectUsageTimeout = 5 * time.Second
	// projectUsageAsks is how many nodes one call asks at once, at most.
	projectUsageAsks = 16
	// maxProjectUsageMessage bounds a node's answer: some 15 KiB for a
	// machine's hour, more with many disks.
	maxProjectUsageMessage = 32 << 20
)

// projectCapabilities serves ProjectCapabilityService.
type projectCapabilities struct{ s *Server }

// ProjectUsage answers what the project's machines and disks used over the
// last hour, together and each, as the nodes keep it
// (docs/decisions/project-usage.md).
func (h projectCapabilities) ProjectUsage(ctx context.Context, req *connect.Request[tenancyv1alpha1.ProjectUsageRequest]) (*connect.Response[tenancyv1alpha1.ProjectUsageResponse], error) {
	s := h.s
	name := req.Msg.GetProject()
	since := req.Msg.GetSince()
	if since != nil {
		if err := since.CheckValid(); err != nil {
			return nil, invalid("since: %v", err)
		}
	}
	p, project, err := s.projectToRead(ctx, name)
	if err != nil {
		return nil, err
	}
	view, err := s.projectView(ctx, name)
	if err != nil {
		return nil, apiError(err)
	}
	view.nodes, err = s.askProjectUsage(ctx, p, project.GetSpec().GetTenant(), &nodev1.ProjectUsageRequest{Project: name, Since: since})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(view.answer(func(kind string) bool { return s.readsKindIn(p, kind, name) })), nil
}

// mayReadProjectUsage says who asks, if they may read the project's usage.
func (s *Server) mayReadProjectUsage(ctx context.Context, project string) (auth.Principal, error) {
	b := s.backend(registry.Project)
	p, err := b.begin(ctx)
	if err != nil {
		return p, err
	}
	if err := b.checkKey(resource.Key{Name: project}); err != nil {
		return p, err
	}
	if !s.readsKindIn(p, registry.Container.Kind, project) && !s.readsKindIn(p, registry.VirtualMachine.Kind, project) {
		return p, denied("%s may not get containers or virtual machines in project %q", p, project)
	}
	return p, nil
}

// projectToRead is the project, for a caller who may read its usage.
func (s *Server) projectToRead(ctx context.Context, name string) (auth.Principal, *tenancyv1alpha1.Project, error) {
	p, err := s.mayReadProjectUsage(ctx, name)
	if err != nil {
		return p, nil, err
	}
	project, err := s.get(ctx, registry.Project, resource.Key{Name: name})
	if err != nil {
		return p, nil, apiError(err)
	}
	if project == nil {
		// Only a caller over every project gets this far for one that does
		// not exist.
		return p, nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("project %q not found", name))
	}
	return p, project.(*tenancyv1alpha1.Project), nil
}

// readsKindIn says whether p may get the objects of kind in project; those
// of a kind that is not run as machines a caller sees, never.
func (s *Server) readsKindIn(p auth.Principal, kind, project string) bool {
	r, ok := poolKinds[kind]
	return ok && s.backend(r).allowed(p, authz.Get, authz.Target{Project: project})
}

// projectNodes remembers when each node last reported on a machine or a Disk
// of each project, which it does at least as it releases a deleted one, or
// had one that moved to another: for an hour from then, it may keep what
// that used. It lives in memory.
type projectNodes struct {
	mu   sync.Mutex
	last map[projectNode]time.Time
}

type projectNode struct{ project, node string }

func (n *projectNodes) record(project, node string, at time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.last == nil {
		n.last = map[projectNode]time.Time{}
	}
	n.last[projectNode{project, node}] = at
}

// after is the nodes that had something of project after at; it forgets
// what was before.
func (n *projectNodes) after(project string, at time.Time) map[string]bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	maps.DeleteFunc(n.last, func(_ projectNode, last time.Time) bool { return !last.After(at) })
	out := map[string]bool{}
	for k := range n.last {
		if k.project == project {
			out[k.node] = true
		}
	}
	return out
}

// countsInUsage says whether obj is something a project's usage counts: a
// Container's or VirtualMachine's machine, or a Disk.
func countsInUsage(obj proto.Message) bool {
	switch o := obj.(type) {
	case *computev1alpha1.Machine:
		_, ok := poolKinds[ownerOfMachine(o).kind]
		return ok
	case *storagev1alpha1.Disk:
		return true
	}
	return false
}

// recordLeaving records the node was is on, as it leaves its project for
// another: no report of the node's says that it had it.
func (s *Server) recordLeaving(project string, was proto.Message) {
	if !countsInUsage(was) {
		return
	}
	var node string
	switch o := was.(type) {
	case *computev1alpha1.Machine:
		node = o.GetSpec().GetNode()
	case *storagev1alpha1.Disk:
		node = o.GetStatus().GetNode()
	}
	if node != "" {
		s.projectNodes.record(project, node, s.clock.Now())
	}
}

// projectUsageView is what a project's usage is answered from: its
// machines and Disks as they are stored, and what each node said.
type projectUsageView struct {
	// machines are the project's Containers' and VirtualMachines' machines,
	// by uid, whatever their phase.
	machines map[string]usedMachine
	// disks are its Disks' names, by uid.
	disks map[string]string
	// holders are the nodes any of either is on, and lately those that had
	// any in the last hour, maybe deleted or moved since.
	holders, lately map[string]bool
	// nodes is what each node read said, by name.
	nodes map[string]*nodev1.ProjectUsageResponse
}

type usedMachine struct {
	kind, name string
	running    bool
	vcpus      int32
	memory     int64
	memoryKind computev1alpha1.MachineMemoryKind
}

// memoryKindOf is what a machine's memory counts, by the kind that runs it.
func memoryKindOf(kind string) computev1alpha1.MachineMemoryKind {
	if kind == registry.VirtualMachine.Kind {
		return computev1alpha1.MachineMemoryKind_MACHINE_MEMORY_KIND_HOST_HELD
	}
	return computev1alpha1.MachineMemoryKind_MACHINE_MEMORY_KIND_GUEST_USED
}

// projectView is the project's machines and Disks, no node asked yet.
func (s *Server) projectView(ctx context.Context, project string) (*projectUsageView, error) {
	v := &projectUsageView{
		machines: map[string]usedMachine{}, disks: map[string]string{}, holders: map[string]bool{},
	}
	machines, err := s.listWith(ctx, registry.Machine, project, nil)
	if err != nil {
		return nil, err
	}
	for _, obj := range machines {
		m := obj.(*computev1alpha1.Machine)
		owner := ownerOfMachine(m)
		if _, ok := poolKinds[owner.kind]; !ok || m.GetSpec().GetNode() == "" {
			continue // a FileShare's server, which no node counts either
		}
		v.holders[m.GetSpec().GetNode()] = true
		vcpus, err1 := quantity.CPU(m.GetSpec().GetResources().GetCpu())
		memory, _, err2 := memoryOf(m)
		if err := errors.Join(err1, err2); err != nil {
			// As in memoryPoolMachines, one machine fails nobody's answer.
			s.log.Warn("a machine's size is not known to its project's usage", "project", project, "machine", m.GetMetadata().GetName(), "error", err)
		}
		v.machines[m.GetMetadata().GetUid()] = usedMachine{
			kind: owner.kind, name: owner.name, vcpus: vcpus, memory: int64(memory),
			memoryKind: memoryKindOf(owner.kind),
			running:    m.GetStatus().GetPhase() == computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING,
		}
	}
	disks, err := s.listWith(ctx, registry.Disk, project, nil)
	if err != nil {
		return nil, err
	}
	for _, obj := range disks {
		d := obj.(*storagev1alpha1.Disk)
		v.disks[d.GetMetadata().GetUid()] = d.GetMetadata().GetName()
		if node := d.GetStatus().GetNode(); node != "" {
			v.holders[node] = true
		}
	}
	// After the lists, so that what leaves meanwhile is in one or the other;
	// and a minute more, as the oldest answered began up to that before.
	v.lately = s.projectNodes.after(project, s.clock.Now().Add(-(projectUsageMinutes+1)*time.Minute))
	return v, nil
}

// usageOfProject names a read of project's usage in a call's errors.
func usageOfProject(project string) string { return "project " + project + "'s usage" }

// askProjectUsage asks every node for req, as p, each by a call of its own.
func (s *Server) askProjectUsage(ctx context.Context, p auth.Principal, tenant string, req *nodev1.ProjectUsageRequest) (map[string]*nodev1.ProjectUsageResponse, error) {
	what := usageOfProject(req.GetProject())
	maxCalls, err := s.machineCallsOf(ctx, tenant, what)
	if err != nil {
		return nil, apiError(err)
	}
	// Never more at once than the tenant may hold open.
	return s.askNodesProjectUsage(ctx, req.GetProject(), min(projectUsageAsks, maxCalls), func(node string) (*nodev1.ProjectUsageResponse, error) {
		call, err := s.callNode(ctx, p, tenant, node, what)
		if err != nil {
			return nil, err
		}
		defer call.release()
		return call.projectUsage(ctx, req, s.projectUsageTimeout)
	})
}

// askNodesProjectUsage asks every node what it keeps of project, by ask,
// atOnce of them at once: one with nothing of it now may keep what a
// machine deleted since used. A node that fails to say, as one not
// connected or that takes no more calls, is left out; the error is that the
// caller, or the tenant, may open no more.
func (s *Server) askNodesProjectUsage(ctx context.Context, project string, atOnce int, ask func(node string) (*nodev1.ProjectUsageResponse, error)) (map[string]*nodev1.ProjectUsageResponse, error) {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		read = map[string]*nodev1.ProjectUsageResponse{}
		// refused are the nodes there was no call left for.
		refused []string
		slots   = make(chan struct{}, atOnce)
	)
	askOne := func(node string) error {
		used, err := ask(node)
		mu.Lock()
		defer mu.Unlock()
		if err == nil {
			read[node] = used
			return nil
		}
		s.log.Debug("reading a project's usage from a node", "project", project, "node", node, "error", err)
		if spent := (*callsSpentError)(nil); errors.As(err, &spent) {
			refused = append(refused, node)
			return err
		}
		return nil
	}
	for _, node := range s.cfg.Nodes {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			_ = askOne(node)
		})
	}
	wg.Wait()
	// Those above may have taken each other's last calls: with them done,
	// one is enough for the rest in turn.
	for _, node := range slices.Clone(refused) {
		if err := askOne(node); err != nil {
			return read, cmp.Or(ctx.Err(), err)
		}
	}
	return read, ctx.Err()
}

// projectUsage asks the node for req, given timeout.
func (c *nodeCall) projectUsage(ctx context.Context, req *nodev1.ProjectUsageRequest, timeout time.Duration) (*nodev1.ProjectUsageResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	used, err := c.reading(maxProjectUsageMessage).ProjectUsage(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, c.failed(err)
	}
	return used.Msg, nil
}

// answer is the project's usage as the nodes said it, naming the machines
// of the kinds readable says the caller may get.
func (v *projectUsageView) answer(readable func(kind string) bool) *tenancyv1alpha1.ProjectUsageResponse {
	res := &tenancyv1alpha1.ProjectUsageResponse{}
	// A minute is answered once every node sampling lately is done with it.
	// One that is not sampling holds nothing up: it says nothing for the
	// minutes it missed.
	var gathering time.Time
	for _, n := range v.nodes {
		if at := n.GetGathering().AsTime(); n.GetLatest() != nil && (gathering.IsZero() || at.Before(gathering)) {
			gathering = at
		}
	}
	done := func(at time.Time) bool { return gathering.IsZero() || at.Before(gathering) }

	minutes := map[time.Time]map[string]*nodev1.ProjectUsagePoint{}
	latest := map[string]*nodev1.ProjectUsagePoint{}
	for node, n := range v.nodes {
		if n.GetLatest() != nil {
			latest[node] = n.GetLatest()
		}
		for _, pt := range n.GetPoints() {
			at := pt.GetTime().AsTime()
			if !done(at) {
				continue
			}
			if minutes[at] == nil {
				minutes[at] = map[string]*nodev1.ProjectUsagePoint{}
			}
			minutes[at][node] = pt
		}
	}
	var first time.Time
	for _, at := range lastOf(slices.SortedFunc(maps.Keys(minutes), time.Time.Compare), projectUsageMinutes) {
		if first.IsZero() {
			first = at
		}
		res.Points = append(res.Points, sumNodes(minutes[at], v.holders, v.lately).point(at))
	}

	total, other := sumNodes(latest, v.holders), &projectSum{}
	add := func(m usedMachine, used *nodev1.ProjectMachineUsage) {
		if !readable(m.kind) {
			other.addMachine(m, used.GetLatest())
			return
		}
		out := &tenancyv1alpha1.ProjectMachine{
			Kind: m.kind, Name: m.name, Vcpus: m.vcpus, MemoryLimitBytes: m.memory, MemoryKind: m.memoryKind, Latest: v.machinePoint(used.GetLatest()),
		}
		for _, pt := range used.GetPoints() {
			if at := pt.GetTime().AsTime(); done(at) && !at.Before(first) {
				out.Points = append(out.Points, v.machinePoint(pt))
			}
		}
		res.Machines = append(res.Machines, out)
	}
	sampled := map[string]bool{}
	for _, n := range v.nodes {
		for _, used := range n.GetMachines() {
			sampled[used.GetMachineUid()] = used.GetLatest() != nil
			m, ok := v.machines[used.GetMachineUid()]
			if !ok {
				// Deleted since it was sampled: no longer anyone's to read.
				m.memoryKind = memoryKindOf("")
			}
			m.vcpus, m.memory = used.GetVcpus(), atMostInt64(used.GetMemoryLimit())
			if used.GetMemorySource() == nodev1.MemorySource_MEMORY_SOURCE_HOST_HELD {
				m.memoryKind = computev1alpha1.MachineMemoryKind_MACHINE_MEMORY_KIND_HOST_HELD
			}
			if used.GetLatest() == nil && !m.running {
				continue
			}
			add(m, used)
		}
	}
	for uid, m := range v.machines {
		fresh, listed := sampled[uid]
		if !m.running || fresh {
			continue
		}
		// Running, and in no node's last sample: it only just started, or
		// its node is not read.
		total.addMachine(m, nil)
		if !listed {
			add(m, nil)
		}
	}
	slices.SortFunc(res.Machines, func(a, b *tenancyv1alpha1.ProjectMachine) int {
		return cmp.Or(cmp.Compare(a.GetKind(), b.GetKind()), cmp.Compare(a.GetName(), b.GetName()))
	})

	for node := range union(v.holders, v.lately) {
		if v.nodes[node] == nil || v.holders[node] && latest[node] == nil {
			res.NodesUnread++
		}
	}
	var oldest time.Time
	for _, pt := range latest {
		if at := pt.GetTime().AsTime(); oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
	}
	if !oldest.IsZero() {
		res.Latest = total.point(oldest)
		if other.machines > 0 {
			res.Other = other.point(oldest)
		}
	}
	return res
}
