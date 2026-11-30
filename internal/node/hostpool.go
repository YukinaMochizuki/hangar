package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/apimachinery/quantity"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// hostGate keeps what is outside the host memory pool from racing its
// balloons (docs/decisions/node-agent.md "Host memory pool"). Its lock is
// taken after the agent's host lock, never before.
type hostGate struct {
	mu sync.Mutex
	// hostGen counts the reads of a machine wanted running in the host pool;
	// idleGen is hostGen+1 once a squeeze of specs read at hostGen found no
	// host pool, zero once one found one (hostGate.idle).
	hostGen, idleGen atomic.Uint64
	// claims are the starts outside the host pool checked and not yet
	// started, by machine uid: what each will hold. waiting are those that
	// found no room, and since when.
	claims  map[string]memoryShare
	waiting map[string]time.Time
	// granted is the size each tenant's pool is squeezed within while the
	// host pool is active: raised to its own size only once the host has
	// room for it.
	granted map[string]int64
	// sizeMiB is the host pool's size as the last squeeze worked it out,
	// zero for no host pool.
	sizeMiB int64
	// wake has the squeeze look again at once, as a start begins waiting.
	wake chan struct{}
}

func newHostGate() *hostGate {
	return &hostGate{claims: map[string]memoryShare{}, waiting: map[string]time.Time{}, granted: map[string]int64{}, wake: make(chan struct{}, 1)}
}

// idle reports a node with no host pool: a squeeze found none, running or
// read, with no machine of it read since. A host pool VM starts only after
// its machine is read, under the agent's host lock, which the caller holds.
func (g *hostGate) idle() bool {
	return g.idleGen.Load() == g.hostGen.Load()+1
}

// tracked counts a read of a machine's memory, s, for idle. a.host is held.
func (g *hostGate) tracked(s *memoryShare) {
	if s != nil && s.pool != nil && s.pool.Name == driver.HostPool {
		g.hostGen.Add(1)
	}
}

// forget drops the gate's claim of a machine no longer wanted running.
func (g *hostGate) forget(uid string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.claims, uid)
	delete(g.waiting, uid)
}

// started drops a start's claim once its VM was asked to start: from then
// on it is counted as it runs.
func (g *hostGate) started(uid string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.claims, uid)
}

// wanted is what the specs read say of the machines' memory, with the
// claims, which a squeeze's read of the specs may be too early for. g.mu
// is held.
func (g *hostGate) wanted(shares map[string]memoryShare) map[string]memoryShare {
	out := maps.Clone(shares)
	maps.Copy(out, g.claims)
	return out
}

// hostActive reports whether the node has a host pool: some VM runs in it,
// or some machine wanted running is of it.
func hostActive(plans map[string]*poolPlan, wanted map[string]memoryShare) bool {
	if p := plans[driver.HostPool]; p != nil && len(p.members) > 0 {
		return true
	}
	for _, s := range wanted {
		if s.pool != nil && s.pool.Name == driver.HostPool {
			return true
		}
	}
	return false
}

// hostRoom is the node's memory for guests as the host pool sees it, in
// MiB: allocatable, outside the host pool (outsideHostPool), the host
// pool's guests' now, and its members' reservations.
type hostRoom struct {
	allocMiB, outsideMiB, hostNowMiB, hostReservedMiB int64
}

// free is the room no guest has now and nothing outside the host pool
// holds; below zero, what the host pool's guests must give back first.
func (r hostRoom) free() int64 { return r.allocMiB - r.outsideMiB - r.hostNowMiB }

// sizeMiB is the host pool's floating size: what nothing outside it holds,
// but never less than its members' reservations.
func (r hostRoom) sizeMiB() int64 { return max(r.allocMiB-r.outsideMiB, r.hostReservedMiB) }

// outsideHostPool is what everything outside the host pool holds or is about
// to, in MiB, as the scheduler counts it, and at least what pools' guests
// have now (docs/decisions/node-agent.md "Host memory pool").
func outsideHostPool(plans map[string]*poolPlan, vms []driver.VM, wanted map[string]memoryShare, now map[string]int64) int64 {
	inPlan := map[string]bool{}
	for _, p := range plans {
		for _, m := range p.members {
			inPlan[m.UID] = true
		}
	}
	alone := map[string]int64{}
	for _, vm := range vms {
		if vm.State == driver.VMRunning && !inPlan[vm.MachineUID] {
			alone[vm.MachineUID] = vm.MemoryMiB
		}
	}
	type more struct{ memory, reserved, size int64 }
	extra := map[string]*more{}
	for uid, s := range wanted {
		switch {
		case inPlan[uid]:
		case s.pool == nil:
			alone[uid] = max(alone[uid], s.memoryMiB)
		case s.pool.Name == driver.HostPool:
			// The host pool's own, held within its size.
		default:
			e := extra[s.pool.Name]
			if e == nil {
				e = &more{size: s.pool.SizeMiB}
				extra[s.pool.Name] = e
			}
			e.memory += s.memoryMiB
			e.reserved += s.reservedMiB
			e.size = min(e.size, s.pool.SizeMiB)
		}
	}
	var out int64
	for _, m := range alone {
		out += m
	}
	names := map[string]bool{}
	for name := range plans {
		names[name] = name != driver.HostPool
	}
	for name := range extra {
		names[name] = true
	}
	for name, tenant := range names {
		if !tenant {
			continue
		}
		var memory, reserved, base, left, have int64
		if p := plans[name]; p != nil {
			for _, m := range p.members {
				memory += m.MemoryMiB
				n, ok := now[m.UID]
				if !ok {
					n = m.MemoryMiB
				}
				have += n
			}
			reserved, base, left = p.reservedMiB, p.baseMiB, p.leftMiB
		}
		if e := extra[name]; e != nil {
			memory += e.memory
			reserved += e.reserved
			if plans[name] == nil {
				base = e.size
			}
		}
		out += max(min(memory, max(base, reserved)+left), have)
	}
	return out
}

// guestMemoryMiB is the node's memory for guests: its allocatable memory,
// as the agent reports it to the apiserver.
func (a *Agent) guestMemoryMiB() (int64, error) {
	capacity, err := a.cfg.Host()
	if err != nil {
		return 0, fmt.Errorf("reading the host's resources: %w", err)
	}
	r, err := allocatable(capacity, a.cfg.Reserved)
	if err != nil {
		return 0, err
	}
	if r.GetMemory() == "" {
		return 0, errors.New("the host reports no memory")
	}
	b, err := quantity.Bytes(r.GetMemory())
	if err != nil {
		return 0, err
	}
	return int64(b / quantity.MiB), nil
}

// sizesNow is what each member of plans has of its memory now, in MiB: its
// memory less the least its balloon holds, was asked, or is asked by the
// VMM; all of it for a balloon, or a VMM's target, not read.
func (a *Agent) sizesNow(ctx context.Context, plans map[string]*poolPlan) map[string]int64 {
	hv := a.cfg.Drivers.Hypervisor
	now := map[string]int64{}
	for _, p := range plans {
		for _, m := range p.members {
			size := m.MemoryMiB
			// Without the VMM's target, which outlives the agent, the balloon
			// may have been asked to give memory back.
			if b, err := hv.Balloon(ctx, m.UID); err == nil && b.HasTarget {
				held := min(int64(b.Actual>>20), int64(b.Target>>20))
				// What this agent asked may be newer than the target read.
				if asked, ok := a.squeezer.Asked(m.UID, m.Started); ok {
					held = min(held, asked)
				}
				size = m.MemoryMiB - min(max(held, 0), m.MemoryMiB)
			}
			now[m.UID] = size
		}
	}
	return now
}

// hostRoom works out the host pool's room, and what each pool's member has
// now. The gate's lock is held.
func (a *Agent) hostRoom(ctx context.Context, plans map[string]*poolPlan, vms []driver.VM, wanted map[string]memoryShare) (hostRoom, map[string]int64, error) {
	alloc, err := a.guestMemoryMiB()
	if err != nil {
		return hostRoom{}, nil, err
	}
	now := a.sizesNow(ctx, plans)
	r := hostRoom{allocMiB: alloc, outsideMiB: outsideHostPool(plans, vms, wanted, now)}
	if p := plans[driver.HostPool]; p != nil {
		for _, m := range p.members {
			r.hostNowMiB += now[m.UID]
			r.hostReservedMiB += m.ReservedMiB
		}
	}
	return r, now, nil
}

// admitStart is the gate spec's start passes, vm what runs now: a host pool
// VM is given the pool's size; another waits for room the host pool's
// guests do not have, and once let in is claimed. a.host is held.
func (a *Agent) admitStart(ctx context.Context, spec *driver.VMSpec, vm *driver.VM) (*observation, error) {
	g := a.gate
	if p := spec.MemoryPool; p != nil && p.Name == driver.HostPool {
		g.mu.Lock()
		size := g.sizeMiB
		g.mu.Unlock()
		// Until the squeeze sets it, no lower than what this guest may have
		// as it boots.
		spec.MemoryPool = &driver.MemoryPool{Name: driver.HostPool, SizeMiB: max(size, spec.MemoryMiB)}
		return nil, nil
	}
	if g.idle() {
		return nil, nil
	}
	uid := spec.MachineUID
	claim := memoryShare{key: a.memoryShares[uid].key, pool: spec.MemoryPool, memoryMiB: spec.MemoryMiB, reservedMiB: spec.Reserved()}
	hv := a.cfg.Drivers.Hypervisor
	g.mu.Lock()
	defer g.mu.Unlock()
	inPools, err := hv.PoolVMs(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the pools' VMs: %w", err)
	}
	vms, err := hv.VMs(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing VMs: %w", err)
	}
	wanted := g.wanted(a.memoryShares)
	wanted[uid] = claim
	plans := planPools(inPools, vms, wanted)
	if !hostActive(plans, wanted) {
		delete(g.claims, uid)
		delete(g.waiting, uid)
		return nil, nil
	}
	g.claims[uid] = claim
	now := a.cfg.Clock.Now()
	room, _, err := a.hostRoom(ctx, plans, vms, wanted)
	var why string
	switch {
	case err != nil:
		why = fmt.Sprintf("the node cannot tell how much memory is free: %v", err)
	case room.free() < 0:
		why = fmt.Sprintf("waiting for the node's burstable machines to give back %d MiB of memory", -room.free())
	default:
		if since, ok := g.waiting[uid]; ok {
			a.metrics.memoryWaits.Observe(now.Sub(since).Seconds())
			delete(g.waiting, uid)
		}
		return nil, nil
	}
	if _, ok := g.waiting[uid]; !ok {
		g.waiting[uid] = now
		a.cfg.Log.Info("a start waits for the host memory pool's room", "machine_uid", uid, "machine", spec.Machine, "why", why)
		// Once: the squeeze polls hot while any start waits.
		notify(g.wake)
	}
	return notReady(phaseOf(vm), computeapi.ReasonWaitingForMemory, why),
		fmt.Errorf("%w: machine %s: %s", controller.ErrWaiting, spec.Machine, why)
}

// gateStart readies spec's start, vm the machine's VM now: one of another
// spec is stopped between two admitStarts, so it runs on while the start
// waits. It returns the VM left, and what to report while it waits.
func (a *Agent) gateStart(ctx context.Context, spec *driver.VMSpec, vm *driver.VM) (*driver.VM, *observation, error) {
	if vm != nil && spec.Runs(*vm) {
		return vm, nil, nil
	}
	if obs, err := a.admitStart(ctx, spec, vm); err != nil {
		return vm, obs, err
	}
	if vm == nil {
		return nil, nil, nil
	}
	if err := a.stopVM(ctx, spec.MachineUID); err != nil {
		return vm, nil, err
	}
	if obs, err := a.admitStart(ctx, spec, nil); err != nil {
		return nil, obs, err
	}
	return nil, nil, nil
}

// holdHostPool sets in plans the host pool's size and each tenant pool's
// granted size, queues waiting starts once there is room, and says whether
// any still waits. The gate's lock is held.
func (a *Agent) holdHostPool(ctx context.Context, plans map[string]*poolPlan, vms []driver.VM, wanted map[string]memoryShare) (waiting bool) {
	g := a.gate
	if !hostActive(plans, wanted) {
		clear(g.granted)
		g.sizeMiB = 0
		a.metrics.hostPoolSize.Set(0)
		return false
	}
	room, now, err := a.hostRoom(ctx, plans, vms, wanted)
	fits := err == nil && room.free() >= 0
	if err != nil {
		a.cfg.Log.Warn("reading the node's memory for the host memory pool; nothing outside it grows meanwhile", "error", err)
	}
	for name, p := range plans {
		if name == driver.HostPool {
			continue
		}
		target := p.sizeMiB
		size, ok := g.granted[name]
		if !ok {
			var have int64
			for _, m := range p.members {
				n, read := now[m.UID]
				if !read {
					n = m.MemoryMiB
				}
				have += n
			}
			size = min(target, max(have, p.reservedMiB+p.leftMiB))
		}
		if fits {
			size = target
		}
		size = min(size, target)
		g.granted[name], p.sizeMiB = size, size
	}
	for name := range g.granted {
		if plans[name] == nil {
			delete(g.granted, name)
		}
	}
	if p := plans[driver.HostPool]; p != nil {
		if err != nil {
			// What it has now, its members' room unknown.
			var have, reserved int64
			for _, m := range p.members {
				have += m.MemoryMiB
				reserved += m.ReservedMiB
			}
			p.sizeMiB = max(min(p.sizeMiB, have), reserved)
		} else {
			p.sizeMiB = room.sizeMiB()
		}
		g.sizeMiB = p.sizeMiB
	} else if err == nil {
		g.sizeMiB = room.sizeMiB()
	}
	a.metrics.hostPoolSize.Set(float64(g.sizeMiB) * float64(quantity.MiB))
	if fits && len(g.waiting) > 0 && a.requeue != nil {
		var keys []controller.Key
		for _, uid := range slices.Sorted(maps.Keys(g.waiting)) {
			if s, ok := g.claims[uid]; ok {
				keys = append(keys, s.key)
			}
		}
		a.requeue(keys...)
	}
	return len(g.waiting) > 0
}
