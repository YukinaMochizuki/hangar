package node

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/jonboulle/clockwork"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// askFast asks for project's usage, sampled fast.
func (u *usageHost) askFast(t *testing.T, project string) *nodev1.ProjectUsageResponse {
	t.Helper()
	res, err := nodeService{a: u.a, agent: t.Context()}.ProjectUsage(t.Context(), connect.NewRequest(&nodev1.ProjectUsageRequest{Project: project, Fast: true}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

// fastPass samples the projects asked for fast, a fast poll after the last.
func (u *usageHost) fastPass(t *testing.T) bool {
	t.Helper()
	u.clock.Advance(fastUsagePoll)
	return u.a.sampleFastUsage(t.Context())
}

// TestFastUsage: a project asked for fast has the latest of the fast
// passes, over two seconds each, once there are two, of its own machines
// alone and with what the storage said last. Its minutes, and a machine's
// own usage, are the ten-second passes' as if there were no other; so is
// everything asked for without it.
func TestFastUsage(t *testing.T) {
	u := newUsageHost(t)
	u.addContainer(t, "other", "q/other", false)
	u.host.UseGuestMemory("ct", 300<<20)
	u.host.HoldSpace("d-vm", 500<<20)
	u.pass(t) // 12:00:15
	u.runCPU(t, "ct", 10*time.Second)
	u.pass(t) // 12:00:25, ct at half of its 2 vCPUs

	slow := func(what string, l *nodev1.ProjectUsagePoint) {
		t.Helper()
		if !l.GetTime().AsTime().Equal(at(0, 25)) || !near(l.GetCpus().GetValue(), 1) {
			t.Errorf("%s: the latest is %v, want the pass's at 12:00:25", what, l)
		}
	}
	slow("at the first ask", u.askFast(t, "p").GetLatest())
	if !u.fastPass(t) { // 12:00:27
		t.Fatal("a project asked for is not sampled")
	}
	slow("after one fast pass", u.askFast(t, "p").GetLatest())
	u.runCPU(t, "ct", time.Second)
	u.runCPU(t, "other", time.Second)
	u.fastPass(t) // 12:00:29

	res := u.askFast(t, "p")
	l := res.GetLatest()
	if !l.GetTime().AsTime().Equal(at(0, 29)) || l.GetMachines() != 2 || len(res.GetMachines()) != 2 {
		t.Fatalf("the latest is %v of machines %v, want p's two at 12:00:29", l, res.GetMachines())
	}
	wantTotal(t, "CPUs over two seconds", l.GetCpus(), 0.5, 0)
	wantTotal(t, "storage", l.GetStorageUsed(), 500<<20, 0)
	for _, m := range res.GetMachines() {
		if want := map[string]float64{"ct": 0.25, "vm": 0}[m.GetMachineUid()]; !near(m.GetLatest().GetCpu(), want) || !m.GetLatest().GetTime().AsTime().Equal(at(0, 29)) {
			t.Errorf("machine %s's latest is %v, want %v of its CPUs at 12:00:29", m.GetMachineUid(), m.GetLatest(), want)
		}
	}
	if m := u.a.fast.usages.machines; len(m) != 2 || m["other"] != nil {
		t.Errorf("%d machines are sampled fast, want p's two and not q's", len(m))
	}
	slow("asked for without fast", u.project(t, "p", time.Time{}).GetLatest())
	if got := mustUsage(t, u, "ct").GetLatest(); !near(got.GetCpu(), 0.5) || !got.GetTime().AsTime().Equal(at(0, 25)) {
		t.Errorf("the machine's own usage is %v, want the ten-second pass's", got)
	}
	// Another project joins, whose first pass measures nothing yet, and a
	// machine starts and another stops between two of the slow passes.
	if l := u.askFast(t, "q").GetLatest(); !l.GetTime().AsTime().Equal(at(0, 25)) {
		t.Errorf("a project just asked for has a latest of %v", l)
	}
	u.addContainer(t, "new", "p/new", false)
	if err := u.host.Hypervisor().Stop(t.Context(), "ct"); err != nil {
		t.Fatal(err)
	}
	u.fastPass(t) // 12:00:31
	res = u.askFast(t, "p")
	latest := map[string]bool{}
	for _, m := range res.GetMachines() {
		latest[m.GetMachineUid()] = m.GetLatest() != nil
	}
	if len(latest) != 3 || !latest["new"] || !latest["vm"] || latest["ct"] {
		t.Errorf("machines with a latest %v, want the new one and not the stopped", latest)
	}

	// The minute is the ten-second passes': ct's 10 s of CPU, and none after.
	for range 4 {
		u.pass(t) // 12:00:41, 12:00:51, 12:01:01, 12:01:11
	}
	pts := u.askFast(t, "p").GetPoints()
	if len(pts) != 1 || !near(pts[0].GetCpus().GetValue(), 10.0/36) {
		t.Errorf("the minute is %v, want 10 s of CPU over the 36 it was measured for", pts)
	}
}

// TestFastUsageEndsWithItsAsks: a project is sampled fast for ten seconds
// after it was last asked for, and then all that was kept for it is gone.
func TestFastUsageEndsWithItsAsks(t *testing.T) {
	u := newUsageHost(t)
	u.pass(t)
	u.askFast(t, "p")
	for range 4 {
		if !u.fastPass(t) {
			t.Fatal("the sampling ended within ten seconds of the ask")
		}
	}
	if u.fastPass(t) {
		t.Error("the project is sampled ten seconds after it was last asked for")
	}
	if n := len(u.a.fast.usages.machines); n != 0 {
		t.Errorf("%d machines are kept with none asked for", n)
	}
	u.askFast(t, "p")
	u.fastPass(t)
	if l := u.askFast(t, "p").GetLatest(); !l.GetTime().AsTime().Equal(at(0, 15)) {
		t.Errorf("asked for again, its first pass is answered: %v", l)
	}
}

// passes counts the hypervisor's VMs calls, one for each pass.
type passes struct {
	driver.Hypervisor
	n atomic.Int32
}

func (p *passes) VMs(ctx context.Context) ([]driver.VM, error) {
	p.n.Add(1)
	return p.Hypervisor.VMs(ctx)
}

// TestFastUsageLoop: the fast sampler makes a pass every two seconds while
// a project is asked for, however many ask and for how many projects, and
// none before or after.
func TestFastUsageLoop(t *testing.T) {
	// Outside the bubble: the VM's console keeps a goroutine for good.
	u := newUsageHost(t)
	counted := &passes{Hypervisor: u.a.cfg.Drivers.Hypervisor}
	u.a.cfg.Drivers.Hypervisor = counted
	synctest.Test(t, func(t *testing.T) {
		after := func(d time.Duration) {
			time.Sleep(d) //nolint:forbidigo // the bubble's time, which stands still until all have run
		}
		u.a.cfg.Clock = clockwork.NewRealClock()
		u.a.fast = newFastUsage()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			u.a.fastUsageLoop(ctx)
		}()
		after(time.Minute)
		if n := counted.n.Load(); n != 0 {
			t.Errorf("%d passes with nothing asked for", n)
		}
		for range 5 {
			u.askFast(t, "p")
			u.askFast(t, "p")
			u.askFast(t, "q")
			after(fastUsagePoll)
		}
		after(time.Second)
		// At 0, 2, 4, 6, 8 and 10 s.
		if n := counted.n.Load(); n != 6 {
			t.Errorf("%d passes in 11 s of asking, want 6", n)
		}
		after(time.Minute)
		// The last ask, at 8 s, holds until 18 s.
		if n := counted.n.Load(); n != 9 {
			t.Errorf("%d passes a minute after the last ask, want 9", n)
		}
		u.askFast(t, "p")
		synctest.Wait()
		if n := counted.n.Load(); n != 10 {
			t.Errorf("%d passes once asked for again, want 10", n)
		}
		cancel()
		<-done
	})
}

// oneFrozenVMM is a hypervisor whose VMM of machine uid lets every ask run
// out its time.
type oneFrozenVMM struct {
	driver.Hypervisor
	uid string
}

func (f oneFrozenVMM) Throughput(ctx context.Context, uid string) (driver.VMThroughput, error) {
	if uid != f.uid {
		return f.Hypervisor.Throughput(ctx, uid)
	}
	<-ctx.Done()
	return driver.VMThroughput{}, ctx.Err()
}

// TestFastUsageWithAFrozenMachine: a machine frozen whole, asked again every
// minute, never leaves the others without a sample of the last passes.
func TestFastUsageWithAFrozenMachine(t *testing.T) {
	// Outside the bubble: the VM's console keeps a goroutine for good.
	u := newUsageHost(t)
	u.addContainer(t, "frozen", "p/frozen", false)
	u.host.HangGuest("frozen")
	u.a.cfg.Drivers.Hypervisor = oneFrozenVMM{Hypervisor: u.a.cfg.Drivers.Hypervisor, uid: "frozen"}
	synctest.Test(t, func(t *testing.T) {
		after := func(d time.Duration) {
			time.Sleep(d) //nolint:forbidigo // the bubble's time, which stands still until all have run
		}
		u.a.cfg.Clock = clockwork.NewRealClock()
		u.a.fast = newFastUsage()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			u.a.fastUsageLoop(ctx)
		}()
		start := time.Now()
		u.askFast(t, "p")
		after(time.Second) // between two passes, from here on
		for range 70 {
			after(fastUsagePoll)
			var ct *nodev1.MachineUsagePoint
			for _, m := range u.askFast(t, "p").GetMachines() {
				if m.GetMachineUid() == "ct" {
					ct = m.GetLatest()
				}
			}
			if age := time.Since(ct.GetTime().AsTime()); ct == nil || ct.Cpu == nil || ct.GetDisk() == nil || age >= 2*fastUsagePoll {
				t.Errorf("at %v ct's latest is %v, %v old; want its CPU and what it moved in the last two passes", time.Since(start), ct, age)
			}
		}
		cancel()
		<-done
	})
}
