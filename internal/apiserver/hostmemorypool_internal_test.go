package apiserver

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/quantity"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
)

// hostPool is the memory pool a machine of its node's host pool carries.
var hostPool = &computev1alpha1.MemoryPool{Host: true}

// hostPooled is billed with Config.HostMemoryPool on, acme paying as it
// goes on price list "std", and node n1 of memMiB.
func hostPooled(t *testing.T, memMiB int64) (s *Server, system, root, alice context.Context) {
	t.Helper()
	s, system, root, alice = billedAt(t, true, billingEpoch, func(c *Config) { c.HostMemoryPool = true })
	nodeWithRoom(t, s, system, "n1", memMiB)
	mustApply(t, s, root, registry.PriceList, priceList("std", "TWD"))
	mustApply(t, s, root, registry.BillingAccount, payg("acme", "std", 1, minuteNow(s)))
	return s, system, root, alice
}

// burstableOf is a container of memory, with one vCPU, at baseline
// percent; 0 for none.
func burstableOf(name, memory string, baseline int32) *computev1alpha1.Container {
	c := ctr(name)
	c.Spec.Resources = &computev1alpha1.Resources{Cpu: "1", Memory: memory, CpuBaseline: baseline}
	return c
}

// nodeMemory is the memory node n1 holds, as the scheduler counts it.
func nodeMemory(t *testing.T, s *Server, system context.Context) uint64 {
	t.Helper()
	_, used, err := s.nodeUsage(system, resource.Key{})
	if err != nil {
		t.Fatal(err)
	}
	return used["n1"].memory()
}

// TestWhoAmISaysWhatBurstableMachinesAreReserved: WhoAmI tells every caller,
// a stranger too, the percent of its memory a burstable machine is reserved
// with the host pool on, and 0 with it off.
func TestWhoAmISaysWhatBurstableMachinesAreReserved(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		s, _, alice := runningWith(t, func(c *Config) { c.HostMemoryPool = on })
		want := int32(0)
		if on {
			want = hostReservedPercent
		}
		for who, ctx := range map[string]context.Context{"alice": alice, "a stranger": asUser("stranger@example.com")} {
			me, err := (account{s}).WhoAmI(ctx, connect.NewRequest(&iamv1alpha1.WhoAmIRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			if got := me.Msg.GetBurstableMemoryReservedPercent(); got != want {
				t.Errorf("pool on %v, %s's WhoAmI: burstable_memory_reserved_percent %d, want %d", on, who, got, want)
			}
		}
	}
}

func TestAHostPoolMachineIsReservedHalfItsMemory(t *testing.T) {
	t.Parallel()
	mi := func(n uint64) uint64 { return n * quantity.MiB }
	for _, tt := range []struct {
		memory, want uint64
	}{
		{mi(1024), mi(512)},
		{mi(2048), mi(1024)},
		{mi(4096), mi(2048)},
		// Rounded up to a whole number of 256Mi.
		{mi(768), mi(512)},
		{mi(1280), mi(768)},
		// Never above its memory, which the least VM and container are
		// at or below a step.
		{minVMMemory, minVMMemory},
		{minMemory, minMemory},
	} {
		if got := hostReservation(tt.memory); got != tt.want {
			t.Errorf("hostReservation(%s) = %s, want %s", quantity.FormatMemory(tt.memory), quantity.FormatMemory(got), quantity.FormatMemory(tt.want))
		}
	}
	// Rounding up to a step is what keeps it at least its kind's least
	// memory.
	if shapeMemoryStep < minMemory || shapeMemoryStep < minVMMemory {
		t.Errorf("a step of %s is below a kind's least memory, %s or %s", quantity.FormatMemory(shapeMemoryStep),
			quantity.FormatMemory(minMemory), quantity.FormatMemory(minVMMemory))
	}
}

// TestANodeHoldsTheHostPoolsReservations: a machine of the host pool holds
// its reservation, whatever the other machines on its node are; with none,
// a node holds what it held before the host pool.
func TestANodeHoldsTheHostPoolsReservations(t *testing.T) {
	t.Parallel()
	gi := func(n uint64) uint64 { return n * quantity.GiB }
	dedicated := held{memory: gi(4)}
	pooled := held{memory: gi(4), reserved: gi(1), pool: "acme", poolSize: gi(2)}
	shared := held{memory: gi(2), reserved: gi(1), host: true}

	var before nodeHeld
	before.take(dedicated)
	before.take(pooled)
	if before.memory() != gi(6) || before.host != 0 {
		t.Fatalf("a dedicated 4Gi and a pool of 2Gi hold %d, host %d, want 6Gi and none", before.memory(), before.host)
	}
	u := before
	for i := range 2 {
		if need := u.memoryFor(shared); need != gi(1) {
			t.Errorf("host pool machine %d of 2Gi reserved 1Gi needs %d, want its reservation, 1Gi", i+1, need)
		}
		u.take(shared)
	}
	if u.memory() != gi(8) {
		t.Errorf("two host pool machines of 2Gi reserved 1Gi beside 6Gi hold %d, want 8Gi", u.memory())
	}
	if u.alone != before.alone || u.pools["acme"] != before.pools["acme"] {
		t.Errorf("host pool machines changed what the others hold: %+v, then %+v", before, u)
	}
	stopped := shared
	stopped.memory = 0
	if need := u.memoryFor(stopped); need != 0 {
		t.Errorf("a stopped host pool machine needs %d", need)
	}
	if u.take(stopped); u.memory() != gi(8) {
		t.Errorf("a stopped host pool machine raised the node's hold to %d", u.memory())
	}
}

// TestBurstableMachinesShareTheHostPool: the burstable machines of two
// tenants paying as they go are in their node's host pool, each reserved
// half its memory, which is what their node holds and what the meter
// bills; the quota counts all their memory, and a dedicated machine fits
// in the half of theirs that is not reserved.
func TestBurstableMachinesShareTheHostPool(t *testing.T) {
	t.Parallel()
	s, system, root, alice := hostPooled(t, 8192)
	bob := otherTenant(t, s)
	mustApply(t, s, root, registry.BillingAccount, payg("other", "std", 1, minuteNow(s)))

	applyCtr(t, s, alice, burstableOf("big", "4Gi", 0))
	big := placedOn(t, s, system, "big", "n1")
	if big.GetSpec().GetMemoryPool() != nil || big.GetSpec().GetResources().GetMemoryReserved() != "" {
		t.Errorf("a dedicated machine is in pool %v, reserved %q", big.GetSpec().GetMemoryPool(), big.GetSpec().GetResources().GetMemoryReserved())
	}
	// With no burstable machine, a node holds what it held before.
	if got := nodeMemory(t, s, system); got != 4*quantity.GiB {
		t.Errorf("n1 holds %s with a dedicated 4Gi alone, want 4Gi", quantity.FormatMemory(got))
	}

	applyCtr(t, s, alice, burstableOf("b1", "2Gi", 20))
	b2 := burstableOf("b2", "2Gi", 40)
	b2.Metadata.Project = "shop"
	applyCtr(t, s, bob, b2)
	inHostPool := func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "n1" && proto.Equal(m.GetSpec().GetMemoryPool(), hostPool) &&
			m.GetSpec().GetResources().GetMemoryReserved() == "1024Mi"
	}
	b1 := waitMachine(t, s, system, "ct-b1", "in the host pool, reserved 1Gi", inHostPool)
	waitMachineIn(t, s, system, "shop", "ct-b2", "in the host pool, reserved 1Gi", inHostPool)
	if got := nodeMemory(t, s, system); got != 6*quantity.GiB {
		t.Errorf("n1 holds %s, want 4Gi dedicated and two 1Gi reservations, 6Gi", quantity.FormatMemory(got))
	}

	// Only the burstable machines' unreserved half is free; their node
	// makes room for a dedicated machine there.
	applyCtr(t, s, alice, burstableOf("d2", "2Gi", 0))
	placedOn(t, s, system, "d2", "n1")
	if got := nodeMemory(t, s, system); got != 8*quantity.GiB {
		t.Errorf("n1 holds %s, want all its 8Gi", quantity.FormatMemory(got))
	}

	waitUsage(t, s, alice, "acme counting all its burstable machine's memory", func(ts *tenancyv1alpha1.TenantStatus, _ *tenancyv1alpha1.ProjectStatus) bool {
		return ts.GetUsage().GetMemory() == "8Gi"
	})
	reportMachine(t, s, system, big, computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, big.GetMetadata().GetGeneration())
	reportMachine(t, s, system, b1, computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, b1.GetMetadata().GetGeneration())
	now := minuteNow(s)
	if err := s.meterOnce(system, now); err != nil {
		t.Fatal(err)
	}
	held, err := s.meterHeld(system, "acme", now, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if held["memory"] != 4096+1024 {
		t.Errorf("a minute of a dedicated 4Gi and a burstable 2Gi bills %d MiB of memory, want 5120, the burstable's reservation", held["memory"])
	}

	// A VM is reserved half its memory as a container is.
	if _, err := s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
	vm := vmFromImage("vm", "noble")
	vm.Spec.Resources = &computev1alpha1.VirtualMachineResources{Cpu: "1", Memory: "3Gi", CpuBaseline: 20}
	mustApply(t, s, alice, registry.VirtualMachine, vm)
	waitMachine(t, s, system, vmMachineName("vm"), "in the host pool, reserved 1536Mi", func(m *computev1alpha1.Machine) bool {
		return proto.Equal(m.GetSpec().GetMemoryPool(), hostPool) && m.GetSpec().GetResources().GetMemoryReserved() == "1536Mi"
	})
}

// TestMovingIntoOrOutOfTheHostPoolIsAResize: a running machine made
// dedicated must fit what it then holds, all its memory, or keeps the host
// pool and says ResizeDoesNotFit; made burstable again, it always fits.
func TestMovingIntoOrOutOfTheHostPoolIsAResize(t *testing.T) {
	t.Parallel()
	s, system, _, alice := hostPooled(t, 8192)
	applyCtr(t, s, alice, burstableOf("big", "6Gi", 0))
	placedOn(t, s, system, "big", "n1")
	for _, name := range []string{"b", "c"} {
		applyCtr(t, s, alice, burstableOf(name, "2Gi", 20))
		waitMachine(t, s, system, machineName(name), "placed in the host pool", func(m *computev1alpha1.Machine) bool {
			return m.GetSpec().GetNode() == "n1" && m.GetSpec().GetMemoryPool().GetHost()
		})
	}

	applyCtr(t, s, alice, burstableOf("b", "2Gi", 0))
	waitContainer(t, s, system, "b", "kept in the host pool, as the node has no room", func(c *computev1alpha1.Container) bool {
		return containerReady(c).GetReason() == "ResizeDoesNotFit"
	})
	if m := getMachine(t, s, system, resource.Key{Project: "web", Name: "ct-b"}); !proto.Equal(m.GetSpec().GetMemoryPool(), hostPool) ||
		m.GetSpec().GetResources().GetMemoryReserved() != "1024Mi" || m.GetSpec().GetResources().GetCpuBaseline() != 20 {
		t.Errorf("a machine made dedicated with no room left the host pool: %v", m.GetSpec())
	}
	if got := nodeMemory(t, s, system); got != 8*quantity.GiB {
		t.Errorf("n1 holds %s, want 8Gi", quantity.FormatMemory(got))
	}

	stopCtr(t, s, system, alice, burstableOf("c", "2Gi", 20))
	applyCtr(t, s, alice, burstableOf("b", "2Gi", 0))
	waitMachine(t, s, system, "ct-b", "dedicated, now that there is room", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetMemoryPool() == nil && m.GetSpec().GetResources().GetMemoryReserved() == ""
	})
	if got := nodeMemory(t, s, system); got != 8*quantity.GiB {
		t.Errorf("n1 holds %s, want 6Gi and all of the dedicated 2Gi, 8Gi", quantity.FormatMemory(got))
	}

	// The node is full, but going back into the host pool holds less.
	applyCtr(t, s, alice, burstableOf("b", "2Gi", 40))
	waitMachine(t, s, system, "ct-b", "back in the host pool", func(m *computev1alpha1.Machine) bool {
		return proto.Equal(m.GetSpec().GetMemoryPool(), hostPool) && m.GetSpec().GetResources().GetMemoryReserved() == "1024Mi"
	})
	if got := nodeMemory(t, s, system); got != 7*quantity.GiB {
		t.Errorf("n1 holds %s, want 6Gi and a 1Gi reservation, 7Gi", quantity.FormatMemory(got))
	}
}

// TestNoMachineIsInATenantsPoolAndTheHostPool: a tenant with a pool does
// not pay as it goes, so a burstable machine its account leaves behind in
// it, its baseline kept, is in the tenant's pool alone, reserved as the
// tenant's machines are; back on PAY_AS_YOU_GO, it is in the host pool.
func TestNoMachineIsInATenantsPoolAndTheHostPool(t *testing.T) {
	t.Parallel()
	s, system, root, alice := hostPooled(t, 64*1024)
	plan := pricedPlan("pooled", "300")
	plan.Spec.Limits = pooledLimits("8Gi", 200)
	mustApply(t, s, root, registry.Plan, plan)
	onPlan(t, s, root, "acme", "pooled")
	applyCtr(t, s, alice, burstableOf("b", "2Gi", 20))
	waitMachine(t, s, system, "ct-b", "in the host pool paying as it goes", func(m *computev1alpha1.Machine) bool {
		return proto.Equal(m.GetSpec().GetMemoryPool(), hostPool) && m.GetSpec().GetResources().GetMemoryReserved() == "1024Mi"
	})

	account := fixed("acme", minuteNow(s))
	account.Spec.PriceList = "std"
	mustApply(t, s, root, registry.BillingAccount, account)
	tenantPool := &computev1alpha1.MemoryPool{Name: "acme", Size: "8192Mi"}
	m := waitMachine(t, s, system, "ct-b", "in acme's pool on a FIXED account", func(m *computev1alpha1.Machine) bool {
		return proto.Equal(m.GetSpec().GetMemoryPool(), tenantPool)
	})
	if r := m.GetSpec().GetResources(); r.GetCpuBaseline() != 20 || r.GetMemoryReserved() != "" {
		t.Errorf("the burstable machine in its tenant's pool has baseline %d, reserved %q; want 20, and all its memory reserved, as the container asks",
			r.GetCpuBaseline(), r.GetMemoryReserved())
	}

	mustApply(t, s, root, registry.BillingAccount, payg("acme", "std", 1, minuteNow(s)))
	waitMachine(t, s, system, "ct-b", "back in the host pool", func(m *computev1alpha1.Machine) bool {
		return proto.Equal(m.GetSpec().GetMemoryPool(), hostPool) && m.GetSpec().GetResources().GetMemoryReserved() == "1024Mi"
	})
}

// TestWithoutTheFlagBurstableMachinesHoldAllTheirMemory: with
// Config.HostMemoryPool off, as for nodes that do not know the host pool, a
// burstable machine is in no pool and holds and is billed all its memory.
func TestWithoutTheFlagBurstableMachinesHoldAllTheirMemory(t *testing.T) {
	t.Parallel()
	s, system, root, alice := billed(t)
	mustApply(t, s, root, registry.PriceList, priceList("std", "TWD"))
	mustApply(t, s, root, registry.BillingAccount, payg("acme", "std", 1, minuteNow(s)))
	applyCtr(t, s, alice, burstableOf("b", "2Gi", 20))
	waitMachine(t, s, system, "ct-b", "placed with its baseline", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "n1" && m.GetSpec().GetResources().GetCpuBaseline() == 20
	})
	waitSettled(t, s)
	m := getMachine(t, s, system, resource.Key{Project: "web", Name: "ct-b"})
	if m.GetSpec().GetMemoryPool() != nil || m.GetSpec().GetResources().GetMemoryReserved() != "" {
		t.Errorf("without the host pool, a burstable machine is in pool %v, reserved %q", m.GetSpec().GetMemoryPool(), m.GetSpec().GetResources().GetMemoryReserved())
	}
	if got := nodeMemory(t, s, system); got != 2*quantity.GiB {
		t.Errorf("n1 holds %s, want all of the burstable machine's 2Gi", quantity.FormatMemory(got))
	}
	reportMachine(t, s, system, m, computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, m.GetMetadata().GetGeneration())
	now := minuteNow(s)
	if err := s.meterOnce(system, now); err != nil {
		t.Fatal(err)
	}
	held, err := s.meterHeld(system, "acme", now, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if held["memory"] != 2048 {
		t.Errorf("a minute of a burstable 2Gi bills %d MiB of memory, want all its 2048", held["memory"])
	}
}

// TestTheHostPoolsReservationIsThePlatforms: no one writes a burstable
// machine's memory_reserved, not even all its memory; a write leaving one
// stored as it was passes.
func TestTheHostPoolsReservationIsThePlatforms(t *testing.T) {
	t.Parallel()
	s, system, root, alice := billedWith(t, false)
	mustApply(t, s, root, registry.PriceList, priceList("std", "TWD"))
	mustApply(t, s, root, registry.BillingAccount, payg("acme", "std", 1, minuteNow(s)))
	const platform = "whose reservation the platform sets"
	for _, g := range []string{"1Gi", "1024Mi", "512Mi"} {
		c := burstableOf("b", "1Gi", 20)
		c.Spec.Resources.MemoryReserved = g
		_, err := s.backend(registry.Container).Apply(alice, c)
		wantInvalid(t, err, platform, "a burstable container reserved "+g)
		_, err = s.backend(registry.Container).Apply(root, c)
		wantInvalid(t, err, platform, "root's burstable container reserved "+g)
	}
	if _, err := s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
	vm := vmFromImage("vm", "noble")
	vm.Spec.Resources = &computev1alpha1.VirtualMachineResources{Cpu: "2", Memory: "2Gi", MemoryReserved: "2Gi", CpuBaseline: 40}
	_, err := s.backend(registry.VirtualMachine).Apply(alice, vm)
	wantInvalid(t, err, platform, "a burstable VM reserved all its memory")

	// Dedicated, all its memory may be named reserved, as before.
	c := burstableOf("d", "1Gi", 0)
	c.Spec.Resources.MemoryReserved = "1Gi"
	if _, err := s.backend(registry.Container).Apply(alice, c); err != nil {
		t.Errorf("a dedicated container reserved all its memory: %v", err)
	}
	c.Spec.Resources.CpuBaseline = 20
	_, err = s.backend(registry.Container).Apply(alice, c)
	wantInvalid(t, err, platform, "making a container reserved all its memory burstable")

	w, b := "1Gi", int32(20)
	if err := checkHostReserved("1Gi", 20, &w, &b); err != nil {
		t.Errorf("a stored burstable reservation left as it was: %v", err)
	}
	if err := checkHostReserved("1Gi", 40, &w, &b); err == nil {
		t.Error("a stored burstable reservation with its baseline changed passed")
	}
}

// TestAMachineOfTheHostPoolIsBurstable: a Machine's host pool has no name
// or size, and only a burstable machine in no CPU pool is in it.
func TestAMachineOfTheHostPoolIsBurstable(t *testing.T) {
	t.Parallel()
	s, system, _ := running(t)
	mb := s.backend(registry.Machine)
	machine := func(pool *computev1alpha1.MemoryPool, baseline int32, cpu *computev1alpha1.CPUPool) *computev1alpha1.Machine {
		return &computev1alpha1.Machine{
			Metadata: &metav1.ObjectMeta{Project: "web", Name: "m"},
			Spec: &computev1alpha1.MachineSpec{
				Resources:     &computev1alpha1.Resources{Cpu: "1", Memory: "2048Mi", Disk: "10Gi", MemoryReserved: "1024Mi", CpuBaseline: baseline},
				Boot:          &computev1alpha1.MachineSpec_Container{Container: &computev1alpha1.ContainerBoot{Image: "nginx"}},
				RunState:      computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED,
				RestartPolicy: computev1alpha1.RestartPolicy_RESTART_POLICY_ALWAYS,
				MemoryPool:    pool, CpuPool: cpu,
			},
		}
	}
	for what, tt := range map[string]struct {
		m    *computev1alpha1.Machine
		want string
	}{
		"a named host pool":               {machine(&computev1alpha1.MemoryPool{Host: true, Name: "acme"}, 20, nil), "the host pool has no name or size"},
		"a sized host pool":               {machine(&computev1alpha1.MemoryPool{Host: true, Size: "8Gi"}, 20, nil), "the host pool has no name or size"},
		"a dedicated machine":             {machine(hostPool, 0, nil), "only a burstable machine"},
		"a machine in a CPU pool as well": {machine(hostPool, 20, &computev1alpha1.CPUPool{Name: "acme", Cpu: "4"}), "is in no CPU pool"},
	} {
		_, err := mb.Apply(system, tt.m)
		wantInvalid(t, err, tt.want, what)
	}
	if _, err := mb.Apply(system, machine(hostPool, 20, nil)); err != nil {
		t.Errorf("a burstable machine of the host pool: %v", err)
	}
}
