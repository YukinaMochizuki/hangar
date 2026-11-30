package e2e

import (
	"fmt"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/apiserver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// hostPoolWorld is a world whose apiserver puts burstable machines in their
// node's host pool, its tenant paying as it goes, its node's host of
// memory, its agent started.
func hostPoolWorld(t *testing.T, memory string) *world {
	t.Helper()
	w := newIdleWorldWith(t, func(c *apiserver.Config) { c.HostMemoryPool = true })
	w.hostMemory = memory
	w.startAgent()
	w.paysAsItGoes()
	return w
}

// TestADedicatedStartWaitsForTheHostPool: two burstable containers share
// their node's host pool, booted at their reservations and then given all
// the node's memory, which no one else holds; a Standard container placed
// beside them starts only once their balloons have given its memory back,
// saying meanwhile that it waits for it. An agent started again picks the
// host pool's VMs up as they run.
func TestADedicatedStartWaitsForTheHostPool(t *testing.T) {
	t.Parallel()
	w := hostPoolWorld(t, "8Gi")
	uids := map[string]string{}
	for _, name := range []string{"b1", "b2"} {
		c := cpuContainer(name, "1", "4Gi")
		c.Spec.Resources.CpuBaseline = 20
		w.apply(c)
	}
	for _, name := range []string{"b1", "b2"} {
		w.waitReason(name, "Running")
		uid := w.machine(name).GetMetadata().GetUid()
		uids[name] = uid
		vm := w.host.Snapshot().VMs[uid]
		if p := vm.Spec.MemoryPool; p == nil || p.Name != driver.HostPool || vm.Spec.ReservedMiB != 2048 {
			t.Fatalf("%s launched in %+v, reserved %d; want the host pool, 2048", name, p, vm.Spec.ReservedMiB)
		}
	}
	testutil.Eventually(t, "the burstable guests given the node's memory", func() (bool, string) {
		b1, b2 := w.host.BalloonOf(uids["b1"]), w.host.BalloonOf(uids["b2"])
		size, _ := w.host.MemoryPool(driver.HostPool)
		return b1 == 0 && b2 == 0 && size == 8192, fmt.Sprintf("balloons %d, %d; pool %d", b1, b2, size)
	})

	// Their balloons slow, a Standard container waits, saying so.
	w.host.UnresponsiveBalloon(uids["b1"])
	w.host.UnresponsiveBalloon(uids["b2"])
	w.apply(cpuContainer("d", "1", "4Gi"))
	w.waitReason("d", "WaitingForMemory")
	d := w.machine("d").GetMetadata().GetUid()
	if _, started := w.host.Snapshot().VMs[d]; started {
		t.Fatal("d started while the burstable guests had all the node's memory")
	}
	w.host.ResponsiveBalloon(uids["b1"])
	w.host.ResponsiveBalloon(uids["b2"])
	w.waitReason("d", "Running")
	if had, ok := w.host.GuestsHadAtStart(d); !ok || had > 4096 {
		t.Errorf("d started with the others' guests at %d MiB (%t), want 4096 or less", had, ok)
	}
	testutil.Eventually(t, "the host pool held to what d leaves", func() (bool, string) {
		size, _ := w.host.MemoryPool(driver.HostPool)
		return size == 4096, fmt.Sprintf("pool %d", size)
	})

	// An agent started again runs on with them.
	launched := map[string]string{}
	for name, uid := range uids {
		launched[name] = fmt.Sprint(w.host.Snapshot().VMs[uid].Started)
	}
	w.stopAgent()
	w.startAgent()
	w.waitSettled()
	for name, uid := range uids {
		if vm := w.host.Snapshot().VMs[uid]; vm.Boots != 1 || fmt.Sprint(vm.Started) != launched[name] {
			t.Errorf("%s: boots %d, started %v; want it run on as launched", name, vm.Boots, vm.Started)
		}
	}
	w.waitReason("d", "Running")
	if vm := w.host.Snapshot().VMs[d]; vm.Boots != 1 {
		t.Errorf("d: boots %d, want 1", vm.Boots)
	}
}

// TestAMachineMadeBurstableStartsAgainInTheHostPool: a running Standard
// container made burstable, its memory as it was, starts again once in the
// host pool, where it can be squeezed to its reservation, so a Standard one
// placed by that reservation is let in.
func TestAMachineMadeBurstableStartsAgainInTheHostPool(t *testing.T) {
	t.Parallel()
	w := hostPoolWorld(t, "8Gi")
	for _, name := range []string{"b1", "b2"} {
		c := cpuContainer(name, "1", "4Gi")
		c.Spec.Resources.CpuBaseline = 20
		w.apply(c)
	}
	j := cpuContainer("j", "1", "2Gi")
	w.apply(j)
	for _, name := range []string{"b1", "b2", "j"} {
		w.waitReason(name, "Running")
	}
	uid := w.machine("j").GetMetadata().GetUid()
	first := w.host.Snapshot().VMs[uid]
	if first.Spec.MemoryPool != nil {
		t.Fatalf("j, Standard, started in %+v", first.Spec.MemoryPool)
	}

	j.Spec.Resources.CpuBaseline = 20
	w.apply(j)
	testutil.Eventually(t, "j's machine in the host pool", func() (bool, string) {
		p := w.machine("j").GetSpec().GetMemoryPool()
		return p.GetHost(), fmt.Sprint(p)
	})
	w.apply(cpuContainer("d", "1", "3Gi"))
	w.waitReason("d", "Running")
	again := w.host.Snapshot().VMs[uid]
	if again.Started.Equal(first.Started) || again.Spec.MemoryPool == nil || again.Spec.MemoryPool.Name != driver.HostPool || again.Spec.ReservedMiB != 1024 {
		t.Errorf("j: started %v (first %v), pool %+v, reserved %d; want started again in the host pool, 1024 reserved",
			again.Started, first.Started, again.Spec.MemoryPool, again.Spec.ReservedMiB)
	}
	if had, ok := w.host.GuestsHadAtStart(w.machine("d").GetMetadata().GetUid()); !ok || had > 8192-3072 {
		t.Errorf("d started with the others' guests at %d MiB (%t), want %d or less", had, ok, 8192-3072)
	}
	w.apply(j)
	w.waitSettled()
	if vm := w.host.Snapshot().VMs[uid]; !vm.Started.Equal(again.Started) {
		t.Errorf("j applied again: started %v, want it run on from %v", vm.Started, again.Started)
	}
}
