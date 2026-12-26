package node

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/fake"
)

// pass asks the storage and samples the machines, a poll after the last.
func (u *usageHost) pass(t *testing.T) {
	t.Helper()
	u.clock.Advance(DefaultUsagePoll)
	u.a.sampleSpace(t.Context())
	u.a.sampleUsage(t.Context())
}

func (u *usageHost) project(t *testing.T, project string, since time.Time) *nodev1.ProjectUsageResponse {
	t.Helper()
	req := &nodev1.ProjectUsageRequest{Project: project}
	if !since.IsZero() {
		req.Since = timestamppb.New(since)
	}
	res, err := nodeService{a: u.a, agent: t.Context()}.ProjectUsage(t.Context(), connect.NewRequest(req))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func (u *usageHost) machine(t *testing.T, uid string) *nodev1.ProjectMachineUsage {
	t.Helper()
	for _, m := range u.project(t, "p", time.Time{}).GetMachines() {
		if m.GetMachineUid() == uid {
			return m
		}
	}
	t.Fatalf("machine %s is not in its project's usage", uid)
	return nil
}

func (u *usageHost) runCPU(t *testing.T, uid string, d time.Duration) {
	t.Helper()
	if err := u.host.RunCPU(uid, d); err != nil {
		t.Fatal(err)
	}
}

func (u *usageHost) move(t *testing.T, uid string, m driver.VMThroughput) {
	t.Helper()
	if err := u.host.MoveData(uid, m); err != nil {
		t.Fatal(err)
	}
}

// wantTotal checks a total: its value, or that it has none if value is negative,
// and the machines it leaves out.
func wantTotal(t *testing.T, what string, got *nodev1.UsageTotal, value float64, missing int32) {
	t.Helper()
	if got.GetMachinesMissing() != missing || (got.Value == nil) != (value < 0) || value >= 0 && !near(got.GetValue(), value) {
		t.Errorf("%s: %v, want %v leaving out %d (below zero is unset)", what, got, value, missing)
	}
}

func at(minute, second int) time.Time {
	return time.Date(2026, 11, 9, 12, minute, second, 0, time.UTC)
}

// addContainer runs another container on the host, with the given Disks,
// by uid, mounted read-write, or read-only if readOnly.
func (u *usageHost) addContainer(t *testing.T, uid, machine string, readOnly bool, disks ...string) {
	t.Helper()
	ctx := t.Context()
	root, err := u.host.Storage().EnsureRoot(ctx, uid, "sha256:a", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	spec := driver.VMSpec{MachineUID: uid, Machine: machine, VCPUs: 2, MemoryMiB: 1024, Root: root}
	for n, d := range disks {
		vol, err := u.host.Storage().EnsureVolume(ctx, d, 2<<30, "")
		if err != nil {
			t.Fatal(err)
		}
		spec.Disks = append(spec.Disks, vol)
		spec.Mounts = append(spec.Mounts, driver.Mount{Disk: n, Name: d, Target: "/" + d, ReadOnly: readOnly})
	}
	if err := u.host.Hypervisor().Start(ctx, spec); err != nil {
		t.Fatal(err)
	}
}

// TestProjectUsageAddsUpItsMachines: a pass's totals are the sums of the
// project's machines' values, each value apart by what it counts, and each
// machine has its own; a container's pressure is the project's, a VM
// having none.
func TestProjectUsageAddsUpItsMachines(t *testing.T) {
	u := newUsageHost(t)
	u.addContainer(t, "other", "q/other", false)
	u.host.UseGuestMemory("ct", 300<<20)
	u.host.HoldMemory("vm", 400<<20)
	u.host.FillRoot("ct", 100<<20)
	u.host.HoldSpace("ct", 700<<20)
	u.host.HoldSpace("d-vm", 500<<20)
	u.pass(t) // 12:00:15
	u.runCPU(t, "ct", 5*time.Second)
	u.runCPU(t, "vm", 2*time.Second)
	u.runCPU(t, "other", 9*time.Second)
	u.move(t, "ct", driver.VMThroughput{DiskRead: 1000, DiskWritten: 2000, DiskReads: 10, DiskWrites: 20, NetReceived: 3000, NetTransmitted: 4000})
	u.move(t, "vm", driver.VMThroughput{DiskRead: 100, DiskWritten: 200, DiskReads: 30, DiskWrites: 40, NetReceived: 300, NetTransmitted: 400})
	u.host.PressGuest("ct", driver.GuestPressure{CPU: time.Second, Memory: 2 * time.Second, IO: 20 * time.Second})
	u.pass(t) // 12:00:25

	res := u.project(t, "p", time.Time{})
	l := res.GetLatest()
	if !l.GetTime().AsTime().Equal(at(0, 25)) || l.GetMachines() != 2 || !res.GetGathering().AsTime().Equal(at(0, 0)) || len(res.GetPoints()) != 0 {
		t.Errorf("the project's latest is %v, gathering %v, points %v; want two machines at 12:00:25", l, res.GetGathering(), res.GetPoints())
	}
	wantTotal(t, "CPUs", l.GetCpus(), 0.7, 0)
	wantTotal(t, "vCPUs", l.GetVcpus(), 3, 0)
	wantTotal(t, "guest memory", l.GetGuestMemory(), 300<<20, 0)
	wantTotal(t, "guest memory limit", l.GetGuestMemoryLimit(), 1<<30, 0)
	wantTotal(t, "host memory", l.GetHostMemory(), 400<<20, 0)
	wantTotal(t, "host memory limit", l.GetHostMemoryLimit(), 512<<20, 0)
	wantTotal(t, "disk read", l.GetDiskReadBytes(), 110, 0)
	wantTotal(t, "disk written", l.GetDiskWriteBytes(), 220, 0)
	wantTotal(t, "disk reads", l.GetDiskReadOps(), 4, 0)
	wantTotal(t, "disk writes", l.GetDiskWriteOps(), 6, 0)
	wantTotal(t, "network received", l.GetNetworkReceiveBytes(), 330, 0)
	wantTotal(t, "network transmitted", l.GetNetworkTransmitBytes(), 440, 0)
	wantTotal(t, "filesystems", l.GetFilesystemUsed(), 100<<20, 0)
	wantTotal(t, "filesystems' size", l.GetFilesystemSize(), 1<<30, 0)
	wantTotal(t, "storage", l.GetStorageUsed(), 500<<20, 0)
	wantTotal(t, "storage size", l.GetStorageSize(), 1<<30, 0)
	wantTotal(t, "CPU pressure", l.GetCpuPressure(), 0.1, 1)
	wantTotal(t, "memory pressure", l.GetMemoryPressure(), 0.2, 1)
	wantTotal(t, "IO pressure", l.GetIoPressure(), 1, 1)

	if len(res.GetMachines()) != 2 {
		t.Fatalf("the project's machines are %v, want its two alone", res.GetMachines())
	}
	ct, vm := u.machine(t, "ct"), u.machine(t, "vm")
	if ct.GetVcpus() != 2 || ct.GetMemoryLimit() != 1<<30 || ct.GetMemorySource() != nodev1.MemorySource_MEMORY_SOURCE_GUEST_USED ||
		vm.GetVcpus() != 1 || vm.GetMemoryLimit() != 512<<20 || vm.GetMemorySource() != nodev1.MemorySource_MEMORY_SOURCE_HOST_HELD {
		t.Errorf("the machines are %v and %v", ct, vm)
	}
	c, v := ct.GetLatest(), vm.GetLatest()
	if !near(c.GetCpu(), 0.25) || c.GetMemoryBytes() != 300<<20 || !near(c.GetDisk().GetWriteBytes(), 200) || !near(c.GetNetwork().GetReceiveBytes(), 300) ||
		!near(c.GetPressure().GetMemory(), 0.2) || !c.GetTime().AsTime().Equal(at(0, 25)) {
		t.Errorf("the container's latest is %v", c)
	}
	if d := c.GetDisks(); len(d) != 1 || d[0].GetDiskUid() != "" || d[0].GetSource() != nodev1.DiskSpaceSource_DISK_SPACE_SOURCE_FILESYSTEM ||
		d[0].GetUsed() != 100<<20 || d[0].GetSize() != 1<<30 {
		t.Errorf("the container's disks are %v, want its root's filesystem", d)
	}
	if !near(v.GetCpu(), 0.2) || v.GetPressure() != nil || !near(v.GetDisk().GetReadOps(), 3) || !near(v.GetNetwork().GetTransmitBytes(), 40) {
		t.Errorf("the VM's latest is %v, want no pressure", v)
	}
	if d := v.GetDisks(); len(d) != 1 || d[0].GetDiskUid() != "d-vm" || d[0].GetSource() != nodev1.DiskSpaceSource_DISK_SPACE_SOURCE_STORAGE || d[0].GetUsed() != 500<<20 {
		t.Errorf("the VM's disks are %v, want what its Disk holds on the storage", d)
	}
}

// TestProjectUsageKeepsWhatAGoneMachineUsed: the project's minutes keep
// what a machine used before it stopped and was deleted, as a mean over
// all of the minute, while the machine itself is no longer listed; its last
// minute, and those after, count it no more than it ran.
func TestProjectUsageKeepsWhatAGoneMachineUsed(t *testing.T) {
	u := newUsageHost(t)
	u.pass(t)      // 12:00:15
	for range 14 { // to 12:02:35
		u.runCPU(t, "ct", 10*time.Second)
		u.move(t, "ct", driver.VMThroughput{NetTransmitted: 600})
		u.pass(t)
	}
	ctx := t.Context()
	if err := u.host.Hypervisor().Stop(ctx, "ct"); err != nil {
		t.Fatal(err)
	}
	if err := u.host.Storage().DeleteRoot(ctx, "ct"); err != nil {
		t.Fatal(err)
	}
	if err := u.host.Exit("vm", 0); err != nil {
		t.Fatal(err)
	}
	for range 9 { // to 12:04:05
		u.pass(t)
	}
	res := u.project(t, "p", time.Time{})
	if len(res.GetMachines()) != 0 || res.GetLatest().GetMachines() != 0 {
		t.Errorf("stopped machines are listed: %v, latest %v", res.GetMachines(), res.GetLatest())
	}
	wantTotal(t, "the latest CPUs", res.GetLatest().GetCpus(), 0, 0)
	pts := res.GetPoints()
	if len(pts) != 4 {
		t.Fatalf("points %v, want 12:00 to 12:03", pts)
	}
	for i, want := range []struct {
		cpus, sent float64
		machines   int32
	}{{1, 60, 2}, {1, 60, 2}, {4.0 / 6, 40, 2}, {0, 0, 0}} {
		p := pts[i]
		if !p.GetTime().AsTime().Equal(at(i, 0)) || p.GetMachines() != want.machines {
			t.Errorf("point %d is of %v with %d machines, want %d", i, p.GetTime().AsTime(), p.GetMachines(), want.machines)
		}
		missing := int32(0)
		if i == 0 {
			missing = 2 // before either's second sample
		}
		wantTotal(t, fmt.Sprintf("the CPUs of 12:0%d", i), p.GetCpus(), want.cpus, missing)
		wantTotal(t, fmt.Sprintf("what 12:0%d sent", i), p.GetNetworkTransmitBytes(), want.sent, missing)
	}
	// Deleted Disks and all, an hour later nothing of it is kept.
	if err := u.host.Hypervisor().Stop(ctx, "vm"); err != nil {
		t.Fatal(err)
	}
	if err := u.host.Storage().DeleteVolume(ctx, "d-vm"); err != nil {
		t.Fatal(err)
	}
	for range 80 * 6 {
		u.pass(t)
	}
	if n := len(u.a.usages.projects) + len(u.a.usages.owners); n != 0 {
		t.Errorf("an hour after the project's last, %d projects and owners are kept", n)
	}
	if pts := u.project(t, "p", time.Time{}).GetPoints(); len(pts) != usagePoints || pts[0].GetCpus().Value == nil {
		t.Errorf("an idle project has %d points, the first %v; want %d of zero", len(pts), pts[0], usagePoints)
	}
}

// TestProjectUsageOfAProjectWithNothingLeft: a project whose last machine
// and disk are deleted keeps its minutes for the hour, and is then forgotten.
func TestProjectUsageOfAProjectWithNothingLeft(t *testing.T) {
	u := newUsageHost(t)
	ctx := t.Context()
	u.addContainer(t, "brief", "q/brief", false)
	for range 7 { // to 12:01:15
		u.pass(t)
		u.runCPU(t, "brief", 10*time.Second)
	}
	if err := u.host.Hypervisor().Stop(ctx, "brief"); err != nil {
		t.Fatal(err)
	}
	if err := u.host.Storage().DeleteRoot(ctx, "brief"); err != nil {
		t.Fatal(err)
	}
	for range 58 * 6 { // to 12:59:15
		u.pass(t)
	}
	pts := u.project(t, "q", time.Time{}).GetPoints()
	if len(pts) != 59 {
		t.Fatalf("%d points, want 12:00 to 12:58", len(pts))
	}
	wantTotal(t, "the CPUs of 12:00", pts[0].GetCpus(), 1, 1)
	for range 5 * 6 {
		u.pass(t)
	}
	if _, ok := u.a.usages.projects["q"]; ok {
		t.Error("a project with nothing in the last hour is kept")
	}
}

// TestProjectUsageOfANewProject: a project whose first machine starts late
// in a minute has that minute's mean over all of it, and the minutes
// before it known, and idle.
func TestProjectUsageOfANewProject(t *testing.T) {
	u := newUsageHost(t)
	for range 10 { // to 12:01:45
		u.pass(t)
	}
	u.addContainer(t, "late", "q/late", false)
	u.pass(t) // 12:01:55
	u.runCPU(t, "late", 12*time.Second)
	u.pass(t) // 12:02:05
	pts := u.project(t, "q", time.Time{}).GetPoints()
	if len(pts) != 2 || pts[0].GetMachines() != 0 || pts[1].GetMachines() != 1 {
		t.Fatalf("the new project's points are %v, want an idle minute and one with its machine", pts)
	}
	wantTotal(t, "the CPUs of the minute before", pts[0].GetCpus(), 0, 0)
	wantTotal(t, "the vCPUs of its first minute, there for a sixth of it", pts[1].GetVcpus(), 2.0/6, 0)
	// Zero while it had no machine, and not known since.
	wantTotal(t, "the CPUs of its first minute", pts[1].GetCpus(), -1, 1)
	if n, m := pts[0].GetVcpus().GetCounted(), pts[1].GetVcpus().GetCounted(); n != 0 || m != 1 {
		t.Errorf("the vCPUs count %d and %d machines, want none and one", n, m)
	}
	if pts := u.project(t, "never", time.Time{}).GetPoints(); len(pts) != 2 || pts[1].GetMachines() != 0 {
		t.Errorf("a project with nothing on the node has %v, want idle minutes", pts)
	}
}

// TestProjectUsageSaysWhatItLeavesOut: a value a machine does not say is
// unset for it and leaves it out of the project's total, the rest of the
// machine's and the others' values staying; a total nothing says is unset,
// not zero.
func TestProjectUsageSaysWhatItLeavesOut(t *testing.T) {
	tests := map[string]struct {
		broke func(u *usageHost)
		// said is the container's values that stay.
		memory, stats, moved bool
	}{
		"a guest from before Stats":    {func(u *usageHost) { u.host.OldStatsGuest("ct", true) }, true, false, true},
		"a guest that says nothing":    {func(u *usageHost) { u.host.Silence("ct", true) }, false, false, true},
		"a VMM that serves no API":     {func(u *usageHost) { u.host.NoVMMAPI("ct", true) }, true, true, false},
		"a guest from before memory":   {func(u *usageHost) { u.host.OldMemoryGuest("ct", true) }, false, false, true},
		"a guest the agent finds slow": {func(u *usageHost) { u.a.guests.slow["ct"] = &slowGuest{} }, false, false, true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			u := newUsageHost(t)
			tt.broke(u)
			for range 6 { // to 12:01:05
				u.runCPU(t, "ct", 5*time.Second)
				u.pass(t)
			}
			c := u.machine(t, "ct").GetLatest()
			if c.GetFilesystemsMissing() == tt.stats || c.GetStorageMissing() {
				t.Errorf("the container's latest is %v; want its filesystems missing %t, and no other disk", c, !tt.stats)
			}
			if !near(c.GetCpu(), 0.25) || (c.MemoryBytes != nil) != tt.memory || (c.GetPressure() != nil) != tt.stats ||
				(len(c.GetDisks()) > 0) != tt.stats || (c.GetDisk() != nil) != tt.moved || (c.GetNetwork() != nil) != tt.moved {
				t.Errorf("the container's latest is %v; want its CPU, memory %t, pressure and disks %t, what it moved %t", c, tt.memory, tt.stats, tt.moved)
			}
			res := u.project(t, "p", time.Time{})
			// value is a total's when its only container, or the first of two
			// machines, says it.
			value := func(said bool, v float64) (float64, int32) {
				if said {
					return v, 0
				}
				return -1, 1
			}
			for what, p := range map[string]*nodev1.ProjectUsagePoint{"latest": res.GetLatest(), "minute": res.GetPoints()[0]} {
				v, missing := value(tt.memory, 256<<20)
				wantTotal(t, what+" guest memory", p.GetGuestMemory(), v, missing)
				wantTotal(t, what+" guest memory limit", p.GetGuestMemoryLimit(), 1<<30, 0)
				v, missing = value(tt.stats, 0)
				wantTotal(t, what+" filesystems", p.GetFilesystemUsed(), v, missing)
				// The VM never says its pressure, and always what it moved.
				if what == "latest" {
					v, missing = value(tt.stats, 0)
					wantTotal(t, "latest IO pressure", p.GetIoPressure(), v, missing+1)
					_, missing = value(tt.moved, 0)
					wantTotal(t, "latest disk read", p.GetDiskReadBytes(), 0, missing)
				}
			}
		})
	}
}

// TestProjectUsageAfterAGapOrABoot: a counter's first read of a boot, one
// after a gap, and one gone back measure nothing, so no value counts what
// was moved outside what was sampled.
func TestProjectUsageAfterAGapOrABoot(t *testing.T) {
	u := newUsageHost(t)
	gb := driver.VMThroughput{NetTransmitted: 1 << 30}
	unknown := func(what string) {
		t.Helper()
		if l := u.machine(t, "ct").GetLatest(); l.GetNetwork() != nil || l.GetPressure() != nil || l.Cpu != nil {
			t.Errorf("%s: %v, want nothing measured over time", what, l)
		}
	}
	known := func(what string, sent float64) {
		t.Helper()
		if l := u.machine(t, "ct").GetLatest(); !near(l.GetNetwork().GetTransmitBytes(), sent) || l.GetPressure() == nil {
			t.Errorf("%s: %v, want %v bytes a second sent", what, l, sent)
		}
	}
	u.move(t, "ct", gb)
	u.pass(t)
	unknown("the first sample")
	u.move(t, "ct", driver.VMThroughput{NetTransmitted: 100})
	u.pass(t)
	known("the second", 10)
	if err := u.host.Exit("ct", 1); err != nil {
		t.Fatal(err)
	}
	u.move(t, "ct", driver.VMThroughput{NetTransmitted: 4 << 30}) // past the last boot's
	u.runCPU(t, "ct", time.Hour)
	u.pass(t)
	unknown("the first of a new boot")
	u.pass(t)
	known("the second of it", 0)
	u.move(t, "ct", gb)
	u.clock.Advance(2 * DefaultUsagePoll)
	u.pass(t)
	unknown("after a gap")
	u.pass(t)
	known("the one after that", 0)
}

// TestProjectUsageCountsEachDiskOnce: a Disk a running container mounts
// read-write counts by its filesystem alone, one it mounts read-only, one
// no machine has and a stopped container's root by what they hold on the
// storage; and all of them stay once the machine stops.
func TestProjectUsageCountsEachDiskOnce(t *testing.T) {
	u := newUsageHost(t)
	ctx := t.Context()
	u.addContainer(t, "rw", "q/rw", false, "d-rw")
	u.addContainer(t, "ro", "q/ro", true, "d-ro")
	if _, err := u.host.Storage().EnsureVolume(ctx, "d-free", 4<<30, ""); err != nil {
		t.Fatal(err)
	}
	u.a.usages.own("d-free", "q", u.clock.Now())
	for uid, held := range map[string]int64{"rw": 1000, "d-rw": 100, "ro": 2000, "d-ro": 20, "d-free": 3} {
		u.host.HoldSpace(uid, held)
	}
	u.host.FillRoot("rw", 5000)
	u.host.FillVolume("d-rw", 500)
	u.host.FillRoot("ro", 6000)
	u.pass(t)
	l := u.project(t, "q", time.Time{}).GetLatest()
	wantTotal(t, "filesystems", l.GetFilesystemUsed(), 11500, 0)
	wantTotal(t, "filesystems' size", l.GetFilesystemSize(), 4<<30, 0)
	wantTotal(t, "storage", l.GetStorageUsed(), 23, 0)
	wantTotal(t, "storage size", l.GetStorageSize(), 6<<30, 0)
	for _, uid := range []string{"rw", "ro"} {
		if err := u.host.Hypervisor().Stop(ctx, uid); err != nil {
			t.Fatal(err)
		}
	}
	u.pass(t)
	l = u.project(t, "q", time.Time{}).GetLatest()
	wantTotal(t, "filesystems with none running", l.GetFilesystemUsed(), 0, 0)
	wantTotal(t, "storage with none running", l.GetStorageUsed(), 3123, 0)
}

// TestProjectUsageWithoutTheStorage: what disks hold is unset, not zero,
// while the storage has not said it, and once what it last said is old.
func TestProjectUsageWithoutTheStorage(t *testing.T) {
	u := newUsageHost(t)
	u.host.HoldSpace("d-vm", 1000)
	u.a.usages.own("d-free", "q", u.clock.Now())
	u.host.FailListing(errors.New("the pool is suspended"), fake.ListSpace)
	u.pass(t)
	wantTotal(t, "never said", u.project(t, "p", time.Time{}).GetLatest().GetStorageUsed(), -1, 1)
	if l := u.machine(t, "vm").GetLatest(); !l.GetStorageMissing() || l.GetFilesystemsMissing() {
		t.Errorf("the VM's latest is %v, want its storage alone missing", l)
	}
	wantTotal(t, "never said, of a project running nothing", u.project(t, "q", time.Time{}).GetLatest().GetStorageUsed(), -1, 0)
	u.host.FailListing(nil, fake.ListSpace)
	for range 6 {
		u.pass(t)
	}
	wantTotal(t, "said", u.project(t, "p", time.Time{}).GetLatest().GetStorageUsed(), 1000, 0)
	u.host.FailListing(errors.New("the pool is suspended"), fake.ListSpace)
	for range 18 {
		u.pass(t)
	}
	wantTotal(t, "three minutes old", u.project(t, "p", time.Time{}).GetLatest().GetStorageUsed(), 1000, 0)
	u.pass(t)
	wantTotal(t, "older", u.project(t, "p", time.Time{}).GetLatest().GetStorageUsed(), -1, 1)
}

// TestProjectUsageSince: a point is answered once its minute has ended, for
// the project and its machines alike, though one's reads failed; since
// leaves out the minutes at or before it, so a caller that asks for what is
// newer than its last point has each once.
func TestProjectUsageSince(t *testing.T) {
	u := newUsageHost(t)
	if res := u.project(t, "p", time.Time{}); res.Gathering != nil || res.GetLatest() != nil {
		t.Errorf("before any pass: %v, want nothing", res)
	}
	u.pass(t)
	var last time.Time
	got := map[string][]time.Time{}
	for i := range 40 { // to 12:06:55
		u.runCPU(t, "ct", time.Second)
		if i == 4 {
			u.host.Silence("ct", true)
			u.host.NoVMMAPI("ct", true)
		}
		u.pass(t)
		res := u.project(t, "p", last)
		for _, m := range res.GetMachines() {
			for _, p := range m.GetPoints() {
				got[m.GetMachineUid()] = append(got[m.GetMachineUid()], p.GetTime().AsTime())
			}
		}
		for _, p := range res.GetPoints() {
			last = p.GetTime().AsTime()
			got["project"] = append(got["project"], last)
			if !last.Before(res.GetGathering().AsTime()) {
				t.Errorf("a point of %v while gathering %v", last, res.GetGathering().AsTime())
			}
		}
	}
	for _, what := range []string{"project", "ct", "vm"} {
		if len(got[what]) != 6 {
			t.Errorf("%s's points, asked for as they came, were %v; want one a minute, 12:00 to 12:05", what, got[what])
		}
		for i, tm := range got[what] {
			if !tm.Equal(at(i, 0)) {
				t.Errorf("%s's points were %v; want one a minute, 12:00 to 12:05", what, got[what])
				break
			}
		}
	}
	u.clock.Advance(3*DefaultUsagePoll + time.Second)
	res := u.project(t, "p", time.Time{})
	if res.GetLatest() != nil || res.GetMachines()[0].GetLatest() != nil || len(res.GetPoints()) != 6 {
		t.Errorf("with the last pass more than three polls old: %v", res)
	}
	if _, err := (nodeService{a: u.a, agent: t.Context()}).ProjectUsage(t.Context(), connect.NewRequest(&nodev1.ProjectUsageRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("of no project: %v, want InvalidArgument", err)
	}
}

// TestHungGuestsHoldUpNobody: guests that hang are waited for together, not
// one after the other, and the others are sampled in the same pass.
func TestHungGuestsHoldUpNobody(t *testing.T) {
	// Outside the bubble: the VM's console keeps a goroutine for good.
	u := newUsageHost(t)
	for i := range 8 {
		uid := fmt.Sprintf("hung-%d", i)
		u.addContainer(t, uid, "p/"+uid, false)
		u.host.HangGuest(uid)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		u.pass(t)
		if took := time.Since(start); took != guestTimeout {
			t.Errorf("a pass with 8 hung guests took %v, want the %v of one", took, guestTimeout)
		}
	})
	l := u.project(t, "p", time.Time{}).GetLatest()
	wantTotal(t, "guest memory", l.GetGuestMemory(), 256<<20, 8)
}

// frozenVMMs is a hypervisor whose VMMs let every ask run out its time, and
// counts them: all, and the most at once.
type frozenVMMs struct {
	driver.Hypervisor
	asks, open, most atomic.Int32
}

func (f *frozenVMMs) Throughput(ctx context.Context, _ string) (driver.VMThroughput, error) {
	f.asks.Add(1)
	n := f.open.Add(1)
	for most := f.most.Load(); n > most && !f.most.CompareAndSwap(most, n); most = f.most.Load() {
	}
	defer f.open.Add(-1)
	<-ctx.Done()
	return driver.VMThroughput{}, ctx.Err()
}

// TestFrozenMachines: a machine whose VMM and guest both hang takes the time
// of one ask, at most usageAsks machines are read at once, and neither is
// asked again for a minute.
func TestFrozenMachines(t *testing.T) {
	// Outside the bubble: the VM's console keeps a goroutine for good.
	u := newUsageHost(t)
	for i := range 2 * usageAsks { // beside ct and vm
		uid := fmt.Sprintf("frozen-%d", i)
		u.addContainer(t, uid, "p/"+uid, false)
		u.host.HangGuest(uid)
	}
	const all = 2*usageAsks + 2
	frozen := &frozenVMMs{Hypervisor: u.a.cfg.Drivers.Hypervisor}
	u.a.cfg.Drivers.Hypervisor = frozen
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		u.pass(t)
		if took := time.Since(start); took != 3*guestTimeout {
			t.Errorf("a pass over %d frozen machines took %v, want the %v of three asks", all, took, 3*guestTimeout)
		}
		if n := frozen.most.Load(); n != usageAsks {
			t.Errorf("%d machines were read at once, want %d", n, usageAsks)
		}
		for range 5 {
			u.pass(t)
		}
		if n := frozen.asks.Load(); n != all {
			t.Errorf("the VMMs were asked %d times within a minute, want once each", n)
		}
		u.pass(t)
		if n := frozen.asks.Load(); n != 2*all {
			t.Errorf("the VMMs were asked %d times a minute on, want twice each", n)
		}
	})
}
