package drivertest

import (
	"testing"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// memoryPools runs a Shared VM of a memory pool beside one of none and one
// of the host pool: the pools' VMs listed as they were launched, booting
// with their guests at their reservations, the rest in their balloons, which
// follow what they are set to and refuse more than the VM's memory; a
// share and a pool's limit changed while it runs without restarting it,
// the host pool's as a tenant's; the VM of no pool listed in none, its
// balloon empty; each VM listed with the memory it started with. Stopped,
// a pool lists nothing and is swept. The host's OOM kill count and memory
// events are there to read.
func memoryPools(t *testing.T, h Host) {
	ctx := t.Context()
	hv := h.Hypervisor
	pool := driver.MemoryPool{Name: "conform", SizeMiB: 1024}
	pooled := vmSpec(t, h, "m1", driver.RestartAlways)
	pooled.MemoryMiB, pooled.MemoryPool, pooled.ReservedMiB = 512, &pool, 256
	alone := vmSpec(t, h, "m2", driver.RestartAlways)
	burst := vmSpec(t, h, "m3", driver.RestartAlways)
	burst.MemoryMiB, burst.MemoryPool, burst.ReservedMiB = 512, &driver.MemoryPool{Name: driver.HostPool, SizeMiB: 2048}, 256
	t.Cleanup(func() {
		for _, m := range []string{"m1", "m2", "m3"} {
			_ = hv.Stop(ctx, m)
			_ = hv.DeleteLogs(ctx, m)
			_ = h.Network.DeleteInterfaces(ctx, m)
			_ = h.Storage.DeleteRoot(ctx, m)
		}
		_ = hv.SweepMemoryPools(ctx)
	})
	if hv.MemoryEvents() == nil {
		t.Error("no memory events to wait on")
	}
	if _, err := hv.OOMGroupKills(ctx); err != nil {
		t.Errorf("counting OOM group kills: %v", err)
	}
	if err := hv.SetMemoryShare(ctx, "m1", &pool, 256); err == nil {
		t.Error("set the share of a machine with no VM")
	}
	if err := hv.SetMemoryPool(ctx, "Not A Name", 512); err == nil {
		t.Error("set the limit of a pool its name cannot be")
	}
	must(t, hv.Start(ctx, pooled))
	must(t, hv.Start(ctx, alone))
	must(t, hv.Start(ctx, burst))
	for _, m := range []string{"m1", "m2", "m3"} {
		testutil.EventuallyWithin(t, vmWait, m+"'s guest agent answering", func() bool { return h.Guest.Ready(ctx, m) == nil })
	}

	vm, _ := vmOf(t, h, "m1")
	for m, want := range map[string]int64{"m1": 512, "m2": alone.MemoryMiB, "m3": 512} {
		if v, ok := vmOf(t, h, m); !ok || v.MemoryMiB != want {
			t.Errorf("%s is listed with %d MiB (%t), want %d", m, v.MemoryMiB, ok, want)
		}
	}
	in, err := hv.PoolVMs(ctx)
	must(t, err)
	want := driver.PoolVM{MachineUID: "m1", Pool: pool, MemoryMiB: 512, ReservedMiB: 256}
	if len(in) != 2 || in[0].MachineUID != "m1" || in[0].Pool != pool || in[0].MemoryMiB != 512 || in[0].ReservedMiB != 256 ||
		in[0].Started.Sub(vm.Started).Abs() > time.Second {
		t.Errorf("the pools' VMs are %+v, want %+v started at %v", in, want, vm.Started)
	}
	if len(in) == 2 && (in[1].MachineUID != "m3" || in[1].Pool.Name != driver.HostPool || in[1].ReservedMiB != 256) {
		t.Errorf("the pools' VMs are %+v, want m3 in the host pool, reserved 256", in)
	}
	balloonOf := func(m string) driver.Balloon {
		t.Helper()
		b, err := hv.Balloon(ctx, m)
		must(t, err)
		return b
	}
	near := func(b uint64, mib int64) bool { return int64(b>>20) >= mib-16 && int64(b>>20) <= mib+16 }
	testutil.EventuallyWithin(t, vmWait, "the pool's guest booted at its reservation", func() bool { return near(balloonOf("m1").Actual, 256) })
	testutil.EventuallyWithin(t, vmWait, "the host pool's guest booted at its reservation", func() bool { return near(balloonOf("m3").Actual, 256) })
	if b := balloonOf("m2"); b.Actual != 0 {
		t.Errorf("the VM of no pool booted with a balloon of %d", b.Actual)
	}

	must(t, hv.SetBalloon(ctx, "m1", 0))
	testutil.EventuallyWithin(t, vmWait, "the pool's balloon given back", func() bool { return near(balloonOf("m1").Actual, 0) })
	must(t, hv.SetBalloon(ctx, "m1", 128<<20))
	testutil.EventuallyWithin(t, vmWait, "the pool's balloon set again", func() bool { return near(balloonOf("m1").Actual, 128) })
	if err := hv.SetBalloon(ctx, "m1", 513<<20); err == nil {
		t.Error("set a balloon past its VM's memory")
	}

	if b := balloonOf("m1"); !b.HasTarget || !near(b.Target, 128) {
		t.Errorf("the pool's balloon was asked 128 MiB, and says it was asked %d (%t)", b.Target>>20, b.HasTarget)
	}

	// What follows a running VM changes, and it runs on.
	must(t, hv.SetMemoryShare(ctx, "m1", &driver.MemoryPool{Name: "conform", SizeMiB: 2048}, 384))
	must(t, hv.SetMemoryPool(ctx, "conform", 768))
	must(t, hv.SetMemoryPool(ctx, "conform", 0))
	must(t, hv.SetMemoryPool(ctx, driver.HostPool, 1024))
	if again, ok := vmOf(t, h, "m1"); !ok || again.State != driver.VMRunning || !again.Started.Equal(vm.Started) || again.SpecHash != vm.SpecHash {
		t.Errorf("its share and pool changed, the VM is %+v (%t), want it running on as %+v", again, ok, vm)
	}
	if in, err := hv.PoolVMs(ctx); err != nil || len(in) != 2 || in[0].Pool != pool || in[0].ReservedMiB != 256 {
		t.Errorf("its share changed, the pools' VMs are %+v (%v), want it as launched", in, err)
	}

	must(t, hv.Stop(ctx, "m1"))
	must(t, hv.Stop(ctx, "m3"))
	testutil.EventuallyWithin(t, vmWait, "the pools' VMs gone from their pools", func() bool {
		in, err := hv.PoolVMs(ctx)
		return err == nil && len(in) == 0
	})
	must(t, hv.SweepMemoryPools(ctx))
}
