package node

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	dto "github.com/prometheus/client_model/go"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/squeeze"
)

// hostAgent is an agent on a host of allocMiB for guests running, in the
// host pool, b1 and b2, each of 4096 reserved 2048 and using 1000, their
// balloons empty: all their memory theirs.
func hostAgent(t *testing.T, allocMiB int64) (*Agent, *poolHost) {
	t.Helper()
	a, h := newPoolAgent(t)
	clear(h.vms)
	h.alone = map[string]int64{}
	for _, uid := range []string{"b1", "b2"} {
		h.vms[uid] = &poolVM{
			launched: driver.PoolVM{
				MachineUID: uid, Pool: driver.MemoryPool{Name: driver.HostPool, SizeMiB: allocMiB}, MemoryMiB: 4096, ReservedMiB: 2048,
				Started: a.cfg.Clock.Now().Add(-time.Hour),
			},
			inSlice: true, useMiB: 1000,
		}
		a.memoryShares[uid] = share(uid, driver.HostPool, 0, 4096, 2048)
	}
	hostOf(a, allocMiB)
	return a, h
}

// hostOf has a's host report allocMiB of memory, none kept back.
func hostOf(a *Agent, allocMiB int64) {
	a.cfg.Host = func() (*computev1alpha1.NodeResources, error) {
		return &computev1alpha1.NodeResources{Cpu: "8", Memory: fmt.Sprintf("%dMi", allocMiB)}, nil
	}
	a.cfg.Reserved = &computev1alpha1.NodeResources{}
}

// dedicated is the spec of a VM of memoryMiB in no pool, its machine read
// as wanted running.
func dedicated(a *Agent, uid string, memoryMiB int64) driver.VMSpec {
	a.memoryShares[uid] = share(uid, "", 0, memoryMiB, memoryMiB)
	return driver.VMSpec{MachineUID: uid, Machine: "p/" + uid, VCPUs: 1, MemoryMiB: memoryMiB}
}

// sizes is what the members of the host pool's guests have now, together.
func hostSizes(h *poolHost) int64 {
	var n int64
	for _, v := range h.vms {
		if v.launched.Pool.Name == driver.HostPool {
			n += v.launched.MemoryMiB - v.balloonMiB
		}
	}
	return n
}

// waitsForMemory reports whether an admitStart answer is a start told to
// wait for the host pool's room.
func waitsForMemory(obs *observation, err error) bool {
	return errors.Is(err, controller.ErrWaiting) && obs != nil && len(obs.conds) == 1 && obs.conds[0].GetReason() == computeapi.ReasonWaitingForMemory
}

func TestOutsideTheHostPool(t *testing.T) {
	t.Parallel()
	member := func(uid string, memory, reserved int64) poolPlanMember { return poolPlanMember{uid, memory, reserved} }
	for name, c := range map[string]struct {
		plans  map[string]*poolPlan
		vms    []driver.VM
		wanted map[string]memoryShare
		now    map[string]int64
		want   int64
	}{
		"a VM in no pool, a file share's server among them, at its memory": {
			vms:  []driver.VM{{MachineUID: "d", State: driver.VMRunning, MemoryMiB: 1024}, {MachineUID: "srv", State: driver.VMRunning, MemoryMiB: 256, FileShareServer: true}},
			want: 1280,
		},
		"one exited holds nothing": {
			vms:  []driver.VM{{MachineUID: "d", State: driver.VMExited, MemoryMiB: 1024}},
			want: 0,
		},
		"one growing, at the larger": {
			vms:    []driver.VM{{MachineUID: "d", State: driver.VMRunning, MemoryMiB: 1024}},
			wanted: map[string]memoryShare{"d": share("d", "", 0, 2048, 2048)},
			want:   2048,
		},
		"one wanted, not running yet": {
			wanted: map[string]memoryShare{"d": share("d", "", 0, 2048, 2048)},
			want:   2048,
		},
		"the host pool's own, running or wanted, are not outside it": {
			plans:  map[string]*poolPlan{driver.HostPool: plan(driver.HostPool, 0, member("b1", 4096, 2048))},
			vms:    []driver.VM{{MachineUID: "b1", State: driver.VMRunning, MemoryMiB: 4096}},
			wanted: map[string]memoryShare{"b2": share("b2", driver.HostPool, 0, 4096, 2048)},
			want:   0,
		},
		"a tenant's pool at its size": {
			plans: map[string]*poolPlan{"acme": plan("acme", 2048, member("t1", 4096, 1024), member("t2", 4096, 1024))},
			now:   map[string]int64{"t1": 1024, "t2": 1024},
			want:  2048,
		},
		"a tenant's pool at its machines' memory, if less": {
			plans: map[string]*poolPlan{"acme": plan("acme", 8192, member("t1", 4096, 1024))},
			now:   map[string]int64{"t1": 1024},
			want:  4096,
		},
		"a tenant's pool with one wanted, not running yet": {
			plans:  map[string]*poolPlan{"acme": plan("acme", 4096, member("t1", 2048, 1024))},
			wanted: map[string]memoryShare{"t2": share("t2", "acme", 4096, 4096, 1024)},
			now:    map[string]int64{"t1": 2048},
			want:   4096,
		},
		"a tenant's pool none of whose machines runs yet": {
			wanted: map[string]memoryShare{"t1": share("t1", "acme", 2048, 2048, 512), "t2": share("t2", "acme", 2048, 2048, 512)},
			want:   2048,
		},
		"a tenant's pool whose guests have more than its size now": {
			plans: map[string]*poolPlan{"acme": plan("acme", 1024, member("t1", 4096, 1024))},
			now:   map[string]int64{"t1": 3000},
			want:  3000,
		},
		"a tenant's pool's guest not read, at all its memory": {
			plans: map[string]*poolPlan{"acme": plan("acme", 1024, member("t1", 4096, 1024))},
			want:  4096,
		},
	} {
		if got := outsideHostPool(c.plans, c.vms, c.wanted, c.now); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}

// poolPlanMember is a running member of a plan, by its memory and
// reservation.
type poolPlanMember struct {
	uid              string
	memory, reserved int64
}

func squeezeMember(m poolPlanMember) squeeze.Member {
	return squeeze.Member{UID: m.uid, MemoryMiB: m.memory, ReservedMiB: m.reserved}
}

// plan is the plan planPools makes of a pool of baseMiB whose members all
// run in its slice.
func plan(name string, baseMiB int64, members ...poolPlanMember) *poolPlan {
	p := &poolPlan{name: name, inSlice: map[string]bool{}, belongs: true, baseMiB: baseMiB}
	for _, m := range members {
		p.members = append(p.members, squeezeMember(m))
		p.inSlice[m.uid] = true
		p.reservedMiB += m.reserved
	}
	p.sizeMiB = max(p.baseMiB, p.reservedMiB)
	return p
}

// TestTheHostPoolFloats: the host pool is shared what no machine outside it
// holds, its slice held to that once its guests fit, and never less than
// its members' reservations.
func TestTheHostPoolFloats(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 12288)
	// A Dedicated VM, and a tenant's pool of 2048 whose one machine has
	// 4096.
	dedicated(a, "d", 2048)
	h.alone["d"] = 2048
	h.vms["t1"] = &poolVM{
		launched: driver.PoolVM{MachineUID: "t1", Pool: driver.MemoryPool{Name: "acme", SizeMiB: 2048}, MemoryMiB: 4096, ReservedMiB: 1024, Started: a.cfg.Clock.Now().Add(-time.Hour)},
		inSlice:  true, balloonMiB: 2048, useMiB: 500,
	}
	a.memoryShares["t1"] = share("t1", "acme", 2048, 4096, 1024)
	a.squeeze(t.Context(), false)
	if h.limits[driver.HostPool] != 8192 || h.limits["acme"] != 2048 || hostSizes(h) != 8192 {
		t.Errorf("host pool held to %d, acme to %d, the host pool's guests have %d; want 8192, 2048, 8192", h.limits[driver.HostPool], h.limits["acme"], hostSizes(h))
	}
	var g dto.Metric
	if err := a.metrics.hostPoolSize.Write(&g); err != nil || g.GetGauge().GetValue() != 8192<<20 {
		t.Errorf("the size's gauge says %v, want %d", g.GetGauge().GetValue(), 8192<<20)
	}

	// A machine wanted running outside it: its guests give it back, and its
	// slice comes down as they do.
	dedicated(a, "e", 2048)
	for range 6 {
		a.squeeze(t.Context(), true)
	}
	if h.limits[driver.HostPool] != 6144 || hostSizes(h) != 6144 {
		t.Errorf("with e wanted: held to %d, the guests have %d; want 6144 both", h.limits[driver.HostPool], hostSizes(h))
	}

	// Never less than what its members reserve together.
	hostOf(a, 4096)
	for range 6 {
		a.squeeze(t.Context(), true)
	}
	if err := a.metrics.hostPoolSize.Write(&g); err != nil || g.GetGauge().GetValue() != 4096<<20 || hostSizes(h) != 4096 {
		t.Errorf("on a host of 4096: size %v, the guests have %d; want %d, 4096", g.GetGauge().GetValue(), hostSizes(h), 4096<<20)
	}
}

// TestAStartOutsideTheHostPoolWaitsForItsRoom: a VM outside the host pool
// starts only once its guests have given back its room, which the squeeze
// takes back once it waits; it says why it waits, it is queued again once
// there is room, and how long it waited is counted. A start let in holds
// its room, whatever the specs the squeeze read.
func TestAStartOutsideTheHostPoolWaitsForItsRoom(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	clock := a.cfg.Clock.(*clockwork.FakeClock)
	var requeued []controller.Key
	a.requeue = func(keys ...controller.Key) { requeued = append(requeued, keys...) }
	spec := dedicated(a, "d", 2048)
	if obs, err := a.admitStart(t.Context(), &spec, nil); !waitsForMemory(obs, err) {
		t.Fatalf("let in with the host pool's guests at 8192 of 8192: %v, %v", obs, err)
	}
	// Queued again once its room is free, and let in then.
	for i := 0; len(requeued) == 0; i++ {
		if i == 10 {
			t.Fatalf("never queued again; the guests have %d", hostSizes(h))
		}
		a.squeeze(t.Context(), true)
		clock.Advance(time.Second)
	}
	if have := hostSizes(h); len(requeued) != 1 || requeued[0].Name != "d" || have > 6144 {
		t.Fatalf("requeued %v with the guests at %d; want d at 6144 or less", requeued, have)
	}
	if _, err := a.admitStart(t.Context(), &spec, nil); err != nil {
		t.Fatalf("queued again, but: %v", err)
	}
	var waits dto.Metric
	if err := a.metrics.memoryWaits.Write(&waits); err != nil || waits.GetHistogram().GetSampleCount() != 1 || waits.GetHistogram().GetSampleSum() < 1 {
		t.Errorf("waits counted %v, want one of a second or more", waits.GetHistogram())
	}

	// A squeeze that read the specs before d's was read still keeps its room.
	delete(a.memoryShares, "d")
	for range 3 {
		a.squeeze(t.Context(), true)
	}
	if have := hostSizes(h); have > 6144 {
		t.Errorf("a squeeze gave d's room back to the guests before it started: %d", have)
	}
	// Started, it is counted as it runs.
	a.gate.started("d")
	h.alone["d"] = 2048
	for range 3 {
		a.squeeze(t.Context(), true)
	}
	if have := hostSizes(h); have > 6144 {
		t.Errorf("d running: the guests have %d, past 6144", have)
	}
}

// TestAGateCountsWhatABalloonWasAskedToGiveBack: a guest whose balloon was
// asked to give memory back counts at that, though the balloon has not yet.
func TestAGateCountsWhatABalloonWasAskedToGiveBack(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	h.vms["b1"].balloonMiB = 2048
	h.vms["b1"].stuck = true
	// The squeeze gives b1 back the 2048 nobody holds; its balloon is slow.
	a.squeeze(t.Context(), false)
	if asked, ok := a.squeezer.Asked("b1", h.vms["b1"].launched.Started); !ok || asked != 0 {
		t.Fatalf("b1 asked %d (%t), want 0", asked, ok)
	}
	spec := dedicated(a, "d", 2048)
	if obs, err := a.admitStart(t.Context(), &spec, nil); !waitsForMemory(obs, err) {
		t.Errorf("let in while b1 was asked to take all its memory: %v, %v", obs, err)
	}
}

// TestARestartedAgentCountsWhatABalloonWasAskedToGiveBack: an agent
// started again, which asked nothing itself, counts a guest whose balloon
// was asked to give memory back at that, as the VMM says it was asked.
func TestARestartedAgentCountsWhatABalloonWasAskedToGiveBack(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	h.vms["b1"].balloonMiB = 2048
	h.vms["b1"].stuck = true
	a.squeeze(t.Context(), false)
	spec := dedicated(a, "d", 2048)
	if obs, err := a.admitStart(t.Context(), &spec, nil); !waitsForMemory(obs, err) {
		t.Fatalf("let in by the agent that asked: %v, %v", obs, err)
	}

	again, _ := newPoolAgent(t)
	again.cfg.Drivers = a.cfg.Drivers
	hostOf(again, 8192)
	again.memoryShares = map[string]memoryShare{"b1": a.memoryShares["b1"], "b2": a.memoryShares["b2"]}
	spec = dedicated(again, "d", 2048)
	if obs, err := again.admitStart(t.Context(), &spec, nil); !waitsForMemory(obs, err) {
		t.Errorf("let in by an agent started again while b1 was asked to take all its memory: %v, %v", obs, err)
	}
}

// TestARestartedAgentCountsAGuestWithNoTargetWhole: an agent started again,
// which asked nothing itself, counts a guest whose VMM does not say what its
// balloon was asked at all its memory: it may have been asked to give some
// back.
func TestARestartedAgentCountsAGuestWithNoTargetWhole(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	h.vms["b1"].balloonMiB = 2048
	h.vms["b1"].stuck = true
	a.squeeze(t.Context(), false)

	h.vms["b1"].noTarget = true
	again, _ := newPoolAgent(t)
	again.cfg.Drivers = a.cfg.Drivers
	hostOf(again, 8192)
	again.memoryShares = map[string]memoryShare{"b1": a.memoryShares["b1"], "b2": a.memoryShares["b2"]}
	spec := dedicated(again, "d", 2048)
	if obs, err := again.admitStart(t.Context(), &spec, nil); !waitsForMemory(obs, err) {
		t.Errorf("let in by an agent started again, b1's VMM saying nothing of its balloon's target: %v, %v", obs, err)
	}
}

// TestTwoStartsAtOnce: of two starts with room for one, the second waits,
// counting the first from when it was let in.
func TestTwoStartsAtOnce(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	h.vms["b1"].balloonMiB, h.vms["b2"].balloonMiB = 2048, 2048
	first := dedicated(a, "d1", 2048)
	if _, err := a.admitStart(t.Context(), &first, nil); err != nil {
		t.Fatalf("d1, with room for it: %v", err)
	}
	// Read only once d1 was let in, as its reconcile came first; and before
	// any squeeze read it.
	second := dedicated(a, "d2", 4096)
	delete(a.memoryShares, "d1")
	if obs, err := a.admitStart(t.Context(), &second, nil); !waitsForMemory(obs, err) {
		t.Errorf("d2 let in beside d1: %v, %v", obs, err)
	}
	a.gate.started("d1")
	h.alone["d1"] = 2048
	if obs, err := a.admitStart(t.Context(), &second, nil); !waitsForMemory(obs, err) {
		t.Errorf("d2 let in beside d1 running: %v, %v", obs, err)
	}
}

// TestAnUnresponsiveBalloonCountsAtWhatItsGuestHas: a guest whose balloon
// does not follow counts at all it has: the start waits until the others
// make its room.
func TestAnUnresponsiveBalloonCountsAtWhatItsGuestHas(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	clock := a.cfg.Clock.(*clockwork.FakeClock)
	h.vms["b1"].stuck = true
	spec := dedicated(a, "d", 2048)
	let := false
	for range 12 {
		a.squeeze(t.Context(), true)
		clock.Advance(10 * time.Second)
		_, err := a.admitStart(t.Context(), &spec, nil)
		if err == nil {
			let = true
			break
		}
	}
	if !let || h.vms["b1"].balloonMiB != 0 || h.vms["b2"].balloonMiB != 2048 || !a.squeezer.Unresponsive("b1") {
		t.Errorf("let in %t, balloons b1 %d, b2 %d, b1 unresponsive %t; want d let in once b2 is at its reservation",
			let, h.vms["b1"].balloonMiB, h.vms["b2"].balloonMiB, a.squeezer.Unresponsive("b1"))
	}
}

// TestAnUnreadBalloonCountsAtAllItsMemory: a guest whose balloon cannot be
// read counts at all its memory.
func TestAnUnreadBalloonCountsAtAllItsMemory(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	h.vms["b1"].balloonMiB, h.vms["b2"].balloonMiB = 2048, 2048
	h.vms["b1"].unreadable = true
	spec := dedicated(a, "d", 4096)
	if obs, err := a.admitStart(t.Context(), &spec, nil); !waitsForMemory(obs, err) {
		t.Errorf("let in beside a guest that may have all its 4096: %v, %v", obs, err)
	}
}

// TestARestartedAgentStillWaits: an agent started again while a start waits
// knows nothing of it until it reads the machine, and then waits as the one
// before did.
func TestARestartedAgentStillWaits(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	spec := dedicated(a, "d", 2048)
	if obs, err := a.admitStart(t.Context(), &spec, nil); !waitsForMemory(obs, err) {
		t.Fatalf("let in: %v, %v", obs, err)
	}
	a.squeeze(t.Context(), true)

	again, _ := newPoolAgent(t)
	again.cfg.Drivers = a.cfg.Drivers
	hostOf(again, 8192)
	again.memoryShares = map[string]memoryShare{"b1": a.memoryShares["b1"], "b2": a.memoryShares["b2"]}
	again.squeeze(t.Context(), false)
	spec = dedicated(again, "d", 2048)
	clock := again.cfg.Clock.(*clockwork.FakeClock)
	let := false
	for range 10 {
		_, err := again.admitStart(t.Context(), &spec, nil)
		if err == nil {
			let = true
			break
		}
		again.squeeze(t.Context(), true)
		clock.Advance(time.Second)
	}
	if !let || hostSizes(h) > 6144 {
		t.Errorf("let in %t with the guests at %d; want let in at 6144 or less", let, hostSizes(h))
	}
}

// TestATenantsPoolGrowsOnlyIntoRoomTheHostPoolGaveBack: a tenant's pool
// whose size is raised keeps its guests within what it had until the host
// pool's guests have given the rest back, however slow their balloons; at
// no poll do the guests of both have more than the host's memory.
func TestATenantsPoolGrowsOnlyIntoRoomTheHostPoolGaveBack(t *testing.T) {
	t.Parallel()
	a, h := hostAgent(t, 8192)
	h.vms["t1"] = &poolVM{
		launched: driver.PoolVM{MachineUID: "t1", Pool: driver.MemoryPool{Name: "acme", SizeMiB: 2048}, MemoryMiB: 4096, ReservedMiB: 1024, Started: a.cfg.Clock.Now().Add(-time.Hour)},
		inSlice:  true, balloonMiB: 2048, useMiB: 500,
	}
	a.memoryShares["t1"] = share("t1", "acme", 2048, 4096, 1024)
	h.vms["b1"].balloonMiB, h.vms["b2"].balloonMiB = 1024, 1024
	a.squeeze(t.Context(), false)

	a.memoryShares["t1"] = share("t1", "acme", 4096, 4096, 1024)
	// The host pool's balloons take three polls to begin to follow.
	h.vms["b1"].stuck, h.vms["b2"].stuck = true, true
	for i := range 10 {
		if i == 3 {
			h.vms["b1"].stuck, h.vms["b2"].stuck = false, false
		}
		a.squeeze(t.Context(), true)
		if all := hostSizes(h) + 4096 - h.vms["t1"].balloonMiB; all > 8192 {
			t.Fatalf("poll %d: the guests have %d of 8192 (t1's balloon %d)", i, all, h.vms["t1"].balloonMiB)
		}
	}
	if h.vms["t1"].balloonMiB != 0 || h.limits["acme"] != 4096 {
		t.Errorf("t1's balloon %d, acme held to %d; want 0, 4096", h.vms["t1"].balloonMiB, h.limits["acme"])
	}
}

// TestWithoutTheHostPoolNothingWaits: with no machine of the host pool,
// nothing is held back, even on a host that reports too little, and a
// tenant's pool is shared its own size.
func TestWithoutTheHostPoolNothingWaits(t *testing.T) {
	t.Parallel()
	a, h := newPoolAgent(t)
	hostOf(a, 1024)
	a.memoryShares = map[string]memoryShare{"a": share("a", "acme", 4096, 4096, 1024), "s": share("s", "acme", 4096, 4096, 1024)}
	spec := dedicated(a, "d", 4096)
	if _, err := a.admitStart(t.Context(), &spec, nil); err != nil || len(a.gate.claims) != 0 {
		t.Errorf("a start waited, or was claimed: %v, %v", err, a.gate.claims)
	}
	a.squeeze(t.Context(), false)
	var g dto.Metric
	if err := a.metrics.hostPoolSize.Write(&g); err != nil || g.GetGauge().GetValue() != 0 || h.limits["acme"] != 4096 {
		t.Errorf("host pool size %v, acme held to %d; want 0, 4096", g.GetGauge().GetValue(), h.limits["acme"])
	}
}

// TestWithoutTheHostPoolAStartListsNothing: once a squeeze has seen no
// host pool, a start outside it is let in without the gate's lock or a
// look at the host; before any squeeze, or once a machine of the host pool
// is read, it is checked.
func TestWithoutTheHostPoolAStartListsNothing(t *testing.T) {
	t.Parallel()
	a, h := newPoolAgent(t)
	hostOf(a, 16384)
	a.memoryShares = map[string]memoryShare{"a": share("a", "acme", 4096, 4096, 1024), "s": share("s", "acme", 4096, 4096, 1024)}
	admit := func() int {
		t.Helper()
		spec := dedicated(a, "d", 2048)
		before := h.lists
		a.host.Lock()
		defer a.host.Unlock()
		if _, err := a.admitStart(t.Context(), &spec, nil); err != nil {
			t.Fatal(err)
		}
		return h.lists - before
	}
	if n := admit(); n == 0 {
		t.Error("before any squeeze, a start was let in unchecked")
	}
	a.squeeze(t.Context(), false)
	if n := admit(); n != 0 {
		t.Errorf("with no host pool, a start listed the host %d times", n)
	}
	a.host.Lock()
	a.trackMemory("b1", &memoryShare{key: controller.Key{Project: "p", Name: "b1"}, pool: &driver.MemoryPool{Name: driver.HostPool}, memoryMiB: 4096, reservedMiB: 2048})
	a.host.Unlock()
	if n := admit(); n == 0 {
		t.Error("with a machine of the host pool read, a start was let in unchecked")
	}
	// Its VM runs on while it stops, its machine no longer wanted running.
	h.vms["b1"] = &poolVM{
		launched: driver.PoolVM{MachineUID: "b1", Pool: driver.MemoryPool{Name: driver.HostPool, SizeMiB: 8192}, MemoryMiB: 4096, ReservedMiB: 2048, Started: a.cfg.Clock.Now()},
		inSlice:  true,
	}
	a.squeeze(t.Context(), false)
	a.host.Lock()
	a.trackMemory("b1", nil)
	a.host.Unlock()
	if n := admit(); n == 0 {
		t.Error("with the host pool's VM stopping, a start was let in unchecked")
	}
	delete(h.vms, "b1")
	a.squeeze(t.Context(), false)
	if n := admit(); n != 0 {
		t.Errorf("with the host pool's VM gone, a start listed the host %d times", n)
	}
	// Read and started while a squeeze lists the host, past what it saw.
	h.listed = func() {
		a.host.Lock()
		defer a.host.Unlock()
		a.trackMemory("b2", &memoryShare{key: controller.Key{Project: "p", Name: "b2"}, pool: &driver.MemoryPool{Name: driver.HostPool}, memoryMiB: 4096, reservedMiB: 2048})
		h.vms["b2"] = &poolVM{
			launched: driver.PoolVM{MachineUID: "b2", Pool: driver.MemoryPool{Name: driver.HostPool, SizeMiB: 8192}, MemoryMiB: 4096, ReservedMiB: 2048, Started: a.cfg.Clock.Now()},
			inSlice:  true,
		}
	}
	a.squeeze(t.Context(), false)
	if n := admit(); n == 0 {
		t.Error("with a host pool VM started as a squeeze looked, a start was let in unchecked")
	}
}

// TestAHostPoolVMStartsWithItsSize: a VM of the host pool starts with the
// size the squeeze last worked out for it, or at least its own memory.
func TestAHostPoolVMStartsWithItsSize(t *testing.T) {
	t.Parallel()
	a, _ := hostAgent(t, 12288)
	spec := driver.VMSpec{MachineUID: "b3", MemoryMiB: 4096, MemoryPool: &driver.MemoryPool{Name: driver.HostPool}, ReservedMiB: 2048}
	if _, err := a.admitStart(t.Context(), &spec, nil); err != nil || spec.MemoryPool.SizeMiB != 4096 {
		t.Errorf("before a squeeze: %v, size %d; want 4096", err, spec.MemoryPool.SizeMiB)
	}
	a.squeeze(t.Context(), false)
	spec.MemoryPool = &driver.MemoryPool{Name: driver.HostPool}
	if _, err := a.admitStart(t.Context(), &spec, nil); err != nil || spec.MemoryPool.SizeMiB != 12288 {
		t.Errorf("after: %v, size %d; want 12288", err, spec.MemoryPool.SizeMiB)
	}
}
