package apiserver

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1/nodev1connect"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
)

// used is minute n of the tests' hour.
func used(n int) time.Time { return usageAt.Add(time.Duration(n) * time.Minute) }

// nodeTotal is a node's total of counted machines, leaving out missing;
// unset if value is negative.
func nodeTotal(value float64, counted, missing int32) *nodev1.UsageTotal {
	t := &nodev1.UsageTotal{Counted: counted, MachinesMissing: missing}
	if value >= 0 {
		t.Value = &value
	}
	return t
}

// nodePoint is a node's point of one machine using cpus CPUs, its IO
// pressure the same, every other value zero.
func nodePoint(at time.Time, cpus float64) *nodev1.ProjectUsagePoint {
	z := nodeTotal(0, 1, 0)
	return &nodev1.ProjectUsagePoint{
		Time: timestamppb.New(at), Machines: 1, Cpus: nodeTotal(cpus, 1, 0), Vcpus: nodeTotal(2, 1, 0),
		GuestMemory: z, GuestMemoryLimit: z, HostMemory: z, HostMemoryLimit: z,
		DiskReadBytes: z, DiskWriteBytes: z, DiskReadOps: z, DiskWriteOps: z, NetworkReceiveBytes: z, NetworkTransmitBytes: z,
		FilesystemUsed: z, FilesystemSize: z, StorageUsed: z, StorageSize: z,
		CpuPressure: z, MemoryPressure: z, IoPressure: nodeTotal(cpus, 1, 0),
	}
}

// idlePoint is a node's point of a project it ran nothing of.
func idlePoint(at time.Time) *nodev1.ProjectUsagePoint {
	p := nodePoint(at, 0)
	p.Machines = 0
	z := nodeTotal(0, 0, 0)
	p.Cpus, p.Vcpus, p.IoPressure = z, z, z
	return p
}

// sampledMachine is a machine's usage at a node, of a point for each of
// minutes and a last sample in the minute after the last, at cpu.
func sampledMachine(uid string, cpu float64, minutes ...int) *nodev1.ProjectMachineUsage {
	m := &nodev1.ProjectMachineUsage{MachineUid: uid, Vcpus: 2, MemoryLimit: 1 << 30, MemorySource: nodev1.MemorySource_MEMORY_SOURCE_GUEST_USED}
	for _, n := range minutes {
		m.Points = append(m.Points, &nodev1.MachineUsagePoint{Time: timestamppb.New(used(n)), Cpu: &cpu})
	}
	m.Latest = &nodev1.MachineUsagePoint{Time: timestamppb.New(used(minutes[len(minutes)-1] + 1)), Cpu: &cpu}
	return m
}

// wantUsed checks a total: its value, unset if negative, and the machines
// and nodes it leaves out.
func wantUsed(t *testing.T, what string, got *tenancyv1alpha1.ProjectUsageTotal, value float64, machines, nodes int32) {
	t.Helper()
	d := got.GetValue() - value
	if (got.Value == nil) != (value < 0) || value >= 0 && (d > 1e-9 || d < -1e-9) || got.GetMachinesMissing() != machines || got.GetNodesMissing() != nodes {
		t.Errorf("%s: %v, want %v leaving out %d machines and %d nodes (below zero is unset)", what, got, value, machines, nodes)
	}
}

func everyKind(string) bool { return true }

func pointTimes(pts []*tenancyv1alpha1.ProjectUsagePoint) string {
	var out []string
	for _, p := range pts {
		out = append(out, p.GetTime().AsTime().Format("15:04"))
	}
	return strings.Join(out, " ")
}

// TestProjectUsageAddsUpItsNodes: totals are summed over the nodes, what a
// deleted machine used on a node with nothing of the project's now
// included, and a pressure is the highest; the latest is as old as the
// oldest node's.
func TestProjectUsageAddsUpItsNodes(t *testing.T) {
	t.Parallel()
	v := &projectUsageView{
		machines: map[string]usedMachine{"a": {kind: "Container", name: "a", running: true}, "b": {kind: "Container", name: "b", running: true}},
		holders:  map[string]bool{"n1": true, "n2": true},
		nodes: map[string]*nodev1.ProjectUsageResponse{
			"n1": {Gathering: timestamppb.New(used(2)), Points: []*nodev1.ProjectUsagePoint{nodePoint(used(0), 0.5), nodePoint(used(1), 0.25)},
				Latest: nodePoint(used(2).Add(20*time.Second), 0.5), Machines: []*nodev1.ProjectMachineUsage{sampledMachine("a", 0.25, 0, 1)}},
			"n2": {Gathering: timestamppb.New(used(2)), Points: []*nodev1.ProjectUsagePoint{nodePoint(used(0), 0.75), nodePoint(used(1), 0.75)},
				Latest: nodePoint(used(2).Add(15*time.Second), 0.75), Machines: []*nodev1.ProjectMachineUsage{sampledMachine("b", 0.375, 0, 1)}},
			"n3": {Gathering: timestamppb.New(used(2)), Points: []*nodev1.ProjectUsagePoint{nodePoint(used(0), 1), idlePoint(used(1))},
				Latest: idlePoint(used(2).Add(25 * time.Second))},
		},
	}
	res := v.answer(everyKind)
	if got := pointTimes(res.GetPoints()); got != "12:00 12:01" {
		t.Fatalf("points of %s, want 12:00 12:01", got)
	}
	wantUsed(t, "CPUs of 12:00", res.GetPoints()[0].GetCpus(), 2.25, 0, 0)
	wantUsed(t, "IO pressure of 12:00", res.GetPoints()[0].GetIoPressure(), 1, 0, 0)
	wantUsed(t, "CPUs of 12:01", res.GetPoints()[1].GetCpus(), 1, 0, 0)
	wantUsed(t, "the latest CPUs", res.GetLatest().GetCpus(), 1.25, 0, 0)
	wantUsed(t, "the latest IO pressure", res.GetLatest().GetIoPressure(), 0.75, 0, 0)
	if l := res.GetLatest(); l.GetMachines() != 2 || !l.GetTime().AsTime().Equal(used(2).Add(15*time.Second)) || res.GetPoints()[0].GetMachines() != 3 || res.GetNodesUnread() != 0 || res.GetOther() != nil {
		t.Errorf("latest %v, %d machines at 12:00, %d nodes unread, other %v", l, res.GetPoints()[0].GetMachines(), res.GetNodesUnread(), res.GetOther())
	}
	if len(res.GetMachines()) != 2 || res.GetMachines()[0].GetName() != "a" || len(res.GetMachines()[0].GetPoints()) != 2 {
		t.Errorf("machines %v, want a and b with two points each", res.GetMachines())
	}
}

// TestProjectUsageOfUnfinishedMinutes: a minute a node still samples in is
// answered neither for the project nor for a machine, so a caller that asks
// for what is newer than its last point never keeps part of one; a node
// that no longer samples holds none up.
func TestProjectUsageOfUnfinishedMinutes(t *testing.T) {
	t.Parallel()
	ahead := &nodev1.ProjectUsageResponse{Gathering: timestamppb.New(used(2)), Points: []*nodev1.ProjectUsagePoint{nodePoint(used(0), 1), nodePoint(used(1), 1)},
		Latest: nodePoint(used(2), 1), Machines: []*nodev1.ProjectMachineUsage{sampledMachine("a", 0.5, 0, 1)}}
	behind := &nodev1.ProjectUsageResponse{Gathering: timestamppb.New(used(1)), Points: []*nodev1.ProjectUsagePoint{nodePoint(used(0), 1)}, Latest: nodePoint(used(1), 1)}
	v := &projectUsageView{machines: map[string]usedMachine{"a": {kind: "Container", name: "a", running: true}}, holders: map[string]bool{"n1": true, "n2": true},
		nodes: map[string]*nodev1.ProjectUsageResponse{"n1": ahead, "n2": behind}}
	res := v.answer(everyKind)
	if got := pointTimes(res.GetPoints()); got != "12:00" || len(res.GetMachines()[0].GetPoints()) != 1 {
		t.Errorf("points of %s and %d of the machine's, want 12:00 alone", got, len(res.GetMachines()[0].GetPoints()))
	}
	behind.Latest = nil
	res = v.answer(everyKind)
	if got := pointTimes(res.GetPoints()); got != "12:00 12:01" || res.GetNodesUnread() != 1 {
		t.Fatalf("points of %s with %d nodes unread, want 12:01 too and one", got, res.GetNodesUnread())
	}
	wantUsed(t, "the CPUs of a minute one node has none of", res.GetPoints()[1].GetCpus(), 1, 0, 1)
	wantUsed(t, "the latest CPUs with one node's old", res.GetLatest().GetCpus(), 1, 0, 1)
}

// TestProjectUsageUnknownIsNotZero: a value nothing measured is unset when
// machines or nodes are left out of it, though other nodes, with none of
// the project's, say zero; a zero that was measured stays.
func TestProjectUsageUnknownIsNotZero(t *testing.T) {
	t.Parallel()
	guest := nodePoint(used(1), 0)
	guest.Cpus, guest.GuestMemory, guest.StorageUsed = nodeTotal(0, 1, 0), nodeTotal(-1, 0, 1), nodeTotal(-1, 0, 0)
	v := &projectUsageView{machines: map[string]usedMachine{
		"gone": {kind: "Container", name: "gone", running: true, vcpus: 4}, "stopped": {kind: "Container", name: "stopped", vcpus: 8}},
		holders: map[string]bool{"n1": true},
		nodes: map[string]*nodev1.ProjectUsageResponse{
			"n1": {Gathering: timestamppb.New(used(1)), Latest: guest},
			"n2": {Gathering: timestamppb.New(used(1)), Latest: idlePoint(used(1))},
		}}
	idle := v.nodes["n2"].Latest
	idle.GuestMemory, idle.StorageUsed = nodeTotal(0, 0, 0), nodeTotal(0, 0, 0)
	res := v.answer(everyKind)
	l := res.GetLatest()
	wantUsed(t, "CPUs measured zero", l.GetCpus(), 0, 1, 0)
	wantUsed(t, "vCPUs of a machine not sampled", l.GetVcpus(), 6, 0, 0)
	wantUsed(t, "memory no guest says", l.GetGuestUsedMemory(), -1, 2, 0)
	wantUsed(t, "storage the node cannot tell", l.GetStorageUsed(), -1, 0, 1)
	if ms := res.GetMachines(); len(ms) != 1 || ms[0].GetLatest() != nil || ms[0].GetVcpus() != 4 {
		t.Errorf("machines %v, want the one running with no sample, saying none", ms)
	}
	v.nodes = nil
	if res := v.answer(everyKind); res.GetLatest() != nil || len(res.GetPoints()) != 0 || res.GetNodesUnread() != 1 || len(res.GetMachines()) != 1 {
		t.Errorf("with no node read: %v, want the machine named and nothing measured", res)
	}
}

// TestProjectUsageWithoutAPastNode: a node that had a machine of the
// project's lately and has nothing of its now, and does not say, is counted
// as missing from the minutes and as unread, and not from the latest.
func TestProjectUsageWithoutAPastNode(t *testing.T) {
	t.Parallel()
	n1 := &nodev1.ProjectUsageResponse{Gathering: timestamppb.New(used(2)), Points: []*nodev1.ProjectUsagePoint{nodePoint(used(0), 1), nodePoint(used(1), 1)}, Latest: nodePoint(used(2), 1)}
	v := &projectUsageView{holders: map[string]bool{"n1": true}, lately: map[string]bool{"n1": true, "n2": true}, nodes: map[string]*nodev1.ProjectUsageResponse{"n1": n1}}
	check := func(what string, unread, first, second int32) {
		t.Helper()
		res := v.answer(everyKind)
		if res.GetNodesUnread() != unread {
			t.Errorf("%s: %d nodes unread, want %d", what, res.GetNodesUnread(), unread)
		}
		wantUsed(t, what+": the first minute", res.GetPoints()[0].GetCpus(), 1, 0, first)
		wantUsed(t, what+": the second", res.GetPoints()[1].GetCpus(), 1, 0, second)
		wantUsed(t, what+": the latest", res.GetLatest().GetCpus(), 1, 0, 0)
	}
	check("not read", 1, 1, 1)
	v.nodes["n2"] = &nodev1.ProjectUsageResponse{Gathering: timestamppb.New(used(2)), Points: []*nodev1.ProjectUsagePoint{idlePoint(used(1))}, Latest: idlePoint(used(2))}
	check("restarted in the first minute", 0, 1, 0)
}

// usageProjectNode is a node that keeps web's usage as given, and records
// what it was asked; wait, if set, answers only once the call is given up.
type usageProjectNode struct {
	nodev1connect.UnimplementedNodeServiceHandler
	web   *nodev1.ProjectUsageResponse
	wait  bool
	since atomic.Pointer[timestamppb.Timestamp]
	fast  atomic.Bool
	asks  atomic.Int32
	// mu guards web and wait once the node is connected.
	mu sync.Mutex
}

// change has the node answer otherwise from now on.
func (n *usageProjectNode) change(f func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f()
}

func (n *usageProjectNode) ProjectUsage(ctx context.Context, req *connect.Request[nodev1.ProjectUsageRequest]) (*connect.Response[nodev1.ProjectUsageResponse], error) {
	n.since.Store(req.Msg.GetSince())
	n.fast.Store(req.Msg.GetFast())
	n.asks.Add(1)
	n.mu.Lock()
	web, wait := n.web, n.wait
	n.mu.Unlock()
	if wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if req.Msg.GetProject() != "web" {
		return connect.NewResponse(&nodev1.ProjectUsageResponse{Gathering: web.GetGathering(), Latest: idlePoint(web.GetLatest().GetTime().AsTime())}), nil
	}
	res := proto.CloneOf(web)
	res.Points = slices.DeleteFunc(res.Points, func(p *nodev1.ProjectUsagePoint) bool {
		return req.Msg.GetSince() != nil && !p.GetTime().AsTime().After(req.Msg.GetSince().AsTime())
	})
	return connect.NewResponse(res), nil
}

// newProjectUsageWorld is a usage world on n1 to n3 whose project web runs
// container api and a FileShare's server on n1 and VM vm1, with Disk data,
// on n2; and those nodes' agents, sampling api at 0.5 CPUs and vm1 at 0.25,
// n2 a deleted container beside it, not connected yet.
func newProjectUsageWorld(t *testing.T, configure ...func(*Config)) (w *memoryPoolWorld, n1, n2 *usageProjectNode) {
	t.Helper()
	w = &memoryPoolWorld{execWorld: newUsageWorld(t, append(configure, func(c *Config) { c.Nodes = append(c.Nodes, "n2", "n3") })...), uids: map[string]string{}}
	system := auth.WithPrincipal(context.Background(), auth.SystemPrincipal)
	if _, err := w.s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
	applied, err := w.s.backend(registry.Disk).Apply(system, &storagev1alpha1.Disk{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: "data"}, Spec: &storagev1alpha1.DiskSpec{Size: "1Gi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	disk := applied.Object.(*storagev1alpha1.Disk).GetMetadata().GetUid()
	w.put(t, "vm1", poolMachineOf("web", w.owner(t, registry.VirtualMachine, vmFromImage("vm1", "noble")), "n2", "4Gi", "", nil), computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING)
	w.put(t, "share", poolMachineOf("web", w.owner(t, registry.FileShare, &storagev1alpha1.FileShare{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: "files"}, Spec: &storagev1alpha1.FileShareSpec{Size: "10Gi"},
	}), "n1", "1Gi", "", nil), computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING)

	api := sampledMachine(w.uid, 0.25, 0)
	api.Latest.MemoryBytes, api.Latest.Pressure = proto.Uint64(300<<20), &nodev1.MachinePressure{Io: 0.5}
	api.Latest.Disk, api.Latest.Network = &nodev1.DiskThroughput{ReadBytes: 1, WriteBytes: 2, ReadOps: 3, WriteOps: 4}, &nodev1.NetworkThroughput{ReceiveBytes: 5, TransmitBytes: 6}
	api.Latest.Disks = []*nodev1.MachineDiskSpace{{Source: nodev1.DiskSpaceSource_DISK_SPACE_SOURCE_FILESYSTEM, Used: 7, Size: 8}}
	vm := sampledMachine(w.uids["vm1"], 0.25, 0)
	vm.Vcpus, vm.MemoryLimit, vm.MemorySource = 1, 4<<30, nodev1.MemorySource_MEMORY_SOURCE_HOST_HELD
	vm.Latest.MemoryBytes, vm.Latest.Network = proto.Uint64(2<<30), &nodev1.NetworkThroughput{ReceiveBytes: 50, TransmitBytes: 60}
	vm.Latest.StorageMissing = true
	vm.Latest.Disks = []*nodev1.MachineDiskSpace{{DiskUid: disk, Source: nodev1.DiskSpaceSource_DISK_SPACE_SOURCE_STORAGE, Used: 70, Size: 80}, {DiskUid: "deleted", Used: 1, Size: 1}}
	n1 = &usageProjectNode{web: &nodev1.ProjectUsageResponse{Gathering: timestamppb.New(used(1)), Points: []*nodev1.ProjectUsagePoint{nodePoint(used(0), 0.5)},
		Latest: nodePoint(used(1), 0.5), Machines: []*nodev1.ProjectMachineUsage{api}}}
	deleted := sampledMachine("just-deleted", 0.25, 0)
	deleted.Latest.FilesystemsMissing = true
	both := nodePoint(used(1), 0.75)
	both.Machines = 2
	n2 = &usageProjectNode{web: &nodev1.ProjectUsageResponse{Gathering: timestamppb.New(used(1)), Points: []*nodev1.ProjectUsagePoint{nodePoint(used(0), 0.25)},
		Latest: both, Machines: []*nodev1.ProjectMachineUsage{vm, deleted}}}
	return w, n1, n2
}

func (w *execWorld) projectUsage(t *testing.T, user, project string, since *timestamppb.Timestamp) (*tenancyv1alpha1.ProjectUsageResponse, error) {
	t.Helper()
	req := connect.NewRequest(&tenancyv1alpha1.ProjectUsageRequest{Project: project, Since: since})
	req.Header().Set(auth.DevUserHeader, user)
	res, err := tenancyv1alpha1connect.NewProjectCapabilityServiceClient(http.DefaultClient, w.url).ProjectUsage(t.Context(), req)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func usedNames(res *tenancyv1alpha1.ProjectUsageResponse) []string {
	var out []string
	for _, m := range res.GetMachines() {
		out = append(out, m.GetKind()+"/"+m.GetName())
	}
	return out
}

// TestProjectUsageNamesWhatTheCallerMayGet: one who may get both kinds has
// each machine by name, with its own values and its Disks' names; one who
// may get containers alone has the same totals and the rest unnamed; and
// one who may get neither has nothing, not whether the project exists.
func TestProjectUsageNamesWhatTheCallerMayGet(t *testing.T) {
	t.Parallel()
	w, n1, n2 := newProjectUsageWorld(t)
	w.connectNodeAs(t, "n1", n1)
	w.connectNodeAs(t, "n2", n2)
	since := timestamppb.New(used(0).Add(-time.Hour))
	res, err := w.projectUsage(t, "alice@example.com", "web", since)
	if err != nil {
		t.Fatal(err)
	}
	if got := usedNames(res); !slices.Equal(got, []string{"Container/api", "VirtualMachine/vm1"}) {
		t.Fatalf("machines %v, want api and vm1, no share's server", got)
	}
	for _, n := range []*usageProjectNode{n1, n2} {
		if got := n.since.Load(); !proto.Equal(got, since) {
			t.Errorf("a node was asked for what is newer than %v, want %v", got, since)
		}
	}
	api, vm := res.GetMachines()[0], res.GetMachines()[1]
	if l := api.GetLatest(); api.GetVcpus() != 2 || api.GetMemoryLimitBytes() != 1<<30 || api.GetMemoryKind() != computev1alpha1.MachineMemoryKind_MACHINE_MEMORY_KIND_GUEST_USED ||
		l.GetCpu() != 0.25 || l.GetMemoryBytes() != 300<<20 || l.GetPressure().GetIo() != 0.5 ||
		l.GetDisk().GetReadBytes() != 1 || l.GetDisk().GetWriteBytes() != 2 || l.GetDisk().GetReadOps() != 3 || l.GetDisk().GetWriteOps() != 4 ||
		l.GetNetwork().GetReceiveBytes() != 5 || l.GetNetwork().GetTransmitBytes() != 6 ||
		len(l.GetDisks()) != 1 || l.GetDisks()[0].GetDisk() != "" || l.GetDisks()[0].GetKind() != tenancyv1alpha1.ProjectDiskSpaceKind_PROJECT_DISK_SPACE_KIND_FILESYSTEM {
		t.Errorf("api is %v, want what its node says", api)
	}
	if l := vm.GetLatest(); vm.GetMemoryKind() != computev1alpha1.MachineMemoryKind_MACHINE_MEMORY_KIND_HOST_HELD || l.GetPressure() != nil || l.GetDisk() != nil ||
		len(l.GetDisks()) != 1 || l.GetDisks()[0].GetDisk() != "data" || l.GetDisks()[0].GetUsedBytes() != 70 || l.GetDisks()[0].GetSizeBytes() != 80 ||
		l.GetDisks()[0].GetKind() != tenancyv1alpha1.ProjectDiskSpaceKind_PROJECT_DISK_SPACE_KIND_STORAGE {
		t.Errorf("vm1 is %v, want its Disk by name and no pressure", vm)
	}
	wantUsed(t, "the total", res.GetLatest().GetCpus(), 1.25, 0, 0)
	if o := res.GetOther(); o.GetMachines() != 1 {
		t.Errorf("other is %v, want the machine deleted since its sample", o)
	}

	res, err = w.projectUsage(t, "dave@example.com", "web", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := usedNames(res); !slices.Equal(got, []string{"Container/api"}) {
		t.Errorf("one who may get containers alone has %v named", got)
	}
	wantUsed(t, "their total", res.GetLatest().GetCpus(), 1.25, 0, 0)
	o := res.GetOther()
	if o.GetMachines() != 2 {
		t.Errorf("other has %d machines, want the VM and the deleted one", o.GetMachines())
	}
	wantUsed(t, "the others' CPUs", o.GetCpus(), 0.75, 0, 0)
	wantUsed(t, "the VM's memory", o.GetHostHeldMemory(), 2<<30, 0, 0)
	wantUsed(t, "the VM's memory limit", o.GetHostHeldMemoryLimit(), 4<<30, 0, 0)
	wantUsed(t, "what the others received", o.GetNetworkReceiveBytes(), 50, 1, 0)
	wantUsed(t, "what the others' pressure was", o.GetIoPressure(), -1, 2, 0)
	wantUsed(t, "the others' filesystems", o.GetFilesystemUsed(), 1, 1, 0)
	wantUsed(t, "the others' storage, one of the VM's disks not known", o.GetStorageUsed(), 70, 1, 0)
	wantUsed(t, "its size", o.GetStorageSize(), 80, 1, 0)
	if strings.Contains(res.String(), "vm1") || strings.Contains(res.String(), `"data"`) {
		t.Errorf("one who may not get VMs is told of one: %v", res)
	}

	for _, user := range []string{"erin@example.com", "bob@example.com"} {
		for _, project := range []string{"web", "absent"} {
			_, err := w.projectUsage(t, user, project, nil)
			wantCodeOf(t, err, connect.CodePermissionDenied, user+" reading the usage of project "+project)
		}
	}
	_, err = w.projectUsage(t, "alice@example.com", "", nil)
	wantCodeOf(t, err, connect.CodeInvalidArgument, "the usage of no project")
	_, err = w.projectUsage(t, "alice@example.com", "web", &timestamppb.Timestamp{Nanos: -1})
	wantCodeOf(t, err, connect.CodeInvalidArgument, "the usage since no time")
	system := auth.WithPrincipal(context.Background(), auth.SystemPrincipal)
	_, err = projectCapabilities{w.s}.ProjectUsage(system, connect.NewRequest(&tenancyv1alpha1.ProjectUsageRequest{Project: "absent"}))
	wantCodeOf(t, err, connect.CodeNotFound, "one over every project, of one that is not there")
}

// TestProjectUsageWithoutANode: a node that hangs, or is not connected, is
// left out and said so, its machines named with nothing measured; the rest
// is answered.
func TestProjectUsageWithoutANode(t *testing.T) {
	t.Parallel()
	w, n1, _ := newProjectUsageWorld(t)
	w.s.projectUsageTimeout = 200 * time.Millisecond
	w.connectNodeAs(t, "n1", n1)
	check := func(what string) {
		t.Helper()
		start := time.Now()
		res, err := w.projectUsage(t, "alice@example.com", "web", nil)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s: answered after %v", what, took)
		}
		wantUsed(t, what+": the latest CPUs", res.GetLatest().GetCpus(), 0.5, 1, 1)
		wantUsed(t, what+": the minute's CPUs", res.GetPoints()[0].GetCpus(), 0.5, 0, 1)
		if ms := res.GetMachines(); res.GetNodesUnread() != 1 || len(ms) != 2 || ms[1].GetName() != "vm1" || ms[1].GetLatest() != nil || ms[0].GetLatest() == nil {
			t.Errorf("%s: %d nodes unread, machines %v; want one, and vm1 with nothing measured", what, res.GetNodesUnread(), ms)
		}
	}
	check("n2 not connected")
	w.connectNodeAs(t, "n2", &usageProjectNode{wait: true})
	check("n2 hanging")
	w.connectNodeAs(t, "n2", nodev1connect.UnimplementedNodeServiceHandler{})
	check("n2 from before the call")
}

// TestProjectUsageOfNodesHeldLately: a node not connected is counted as
// unread for an hour after it last reported on a machine of the project's,
// gone since, and for as long as it holds a Disk of its; one that never had
// anything of the project's is not.
func TestProjectUsageOfNodesHeldLately(t *testing.T) {
	t.Parallel()
	w, n1, n2 := newProjectUsageWorld(t)
	w.connectNodeAs(t, "n1", n1)
	w.connectNodeAs(t, "n2", n2)
	system := auth.WithPrincipal(context.Background(), auth.SystemPrincipal)
	check := func(what string, want int32) {
		t.Helper()
		res, err := w.projectUsage(t, "alice@example.com", "web", nil)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if missing := res.GetPoints()[0].GetCpus().GetNodesMissing(); res.GetNodesUnread() != want || missing != want {
			t.Errorf("%s: %d nodes unread, and %d missing from the minute; want %d", what, res.GetNodesUnread(), missing, want)
		}
	}
	check("n3 with nothing ever", 0)
	m := poolMachineOf("web", w.owner(t, registry.VirtualMachine, vmFromImage("vm2", "noble")), "n3", "4Gi", "", nil)
	w.put(t, "vm2", m, computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING)
	key := w.s.backend(registry.Machine).storeKey(resource.Key{Project: "web", Name: m.GetMetadata().GetName()})
	if _, _, err := w.s.store.Delete(context.Background(), key, 0); err != nil {
		t.Fatal(err)
	}
	check("n3 after its machine is gone", 1)
	w.s.projectNodes.record("web", "n3", w.s.clock.Now().Add(-62*time.Minute))
	check("n3 over an hour later", 0)
	bindDisk(t, w.s, system, "data", "n3", "1Gi")
	check("n3 holding a Disk", 1)
	user := auth.WithPrincipal(system, auth.Principal{Type: auth.User, ID: "alice@example.com"})
	project(t, w.s, user, "ops")
	if _, err := callMove(w.s, user, moveReq(false, "Disk/data")); err != nil {
		t.Fatal(err)
	}
	check("n3 after its Disk moved to another project", 1)
}

// TestProjectUsageWithinTheTenantsCalls: a plan that lets the tenant hold
// one call open is enough to read three nodes; one whose calls are all
// taken is refused, not answered in part.
func TestProjectUsageWithinTheTenantsCalls(t *testing.T) {
	t.Parallel()
	w, n1, n2 := newProjectUsageWorld(t)
	w.connectNodeAs(t, "n1", n1)
	w.connectNodeAs(t, "n2", n2)
	w.connectNodeAs(t, "n3", &usageProjectNode{web: &nodev1.ProjectUsageResponse{Gathering: timestamppb.New(used(1)), Latest: idlePoint(used(1))}})
	setDefaultPlan(t, w.s, &tenancyv1alpha1.Limits{MachineCalls: proto.Int32(1)})
	if res, err := w.projectUsage(t, "alice@example.com", "web", nil); err != nil || res.GetNodesUnread() != 0 {
		t.Fatalf("with one call allowed: %v, %v", res, err)
	}
	// With another of its two held, the asks refuse each other, not the call.
	setDefaultPlan(t, w.s, &tenancyv1alpha1.Limits{MachineCalls: proto.Int32(2)})
	release, err := w.s.nodeCalls.take(auth.Principal{Type: auth.User, ID: "carol@example.com"}, "acme", 2, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if res, err := w.projectUsage(t, "alice@example.com", "web", nil); err != nil || res.GetNodesUnread() != 0 {
		t.Errorf("with one call left of two: %v, %v", res, err)
	}
	release()
	setDefaultPlan(t, w.s, &tenancyv1alpha1.Limits{MachineCalls: proto.Int32(1)})
	release, err = w.s.nodeCalls.take(auth.Principal{Type: auth.User, ID: "carol@example.com"}, "acme", 1, "n1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = w.projectUsage(t, "alice@example.com", "web", nil)
	wantCodeOf(t, err, connect.CodeResourceExhausted, "with the tenant's one call taken")
}

// TestProjectUsageWithANodeFull: a node that takes no more calls, others'
// all of them, is left out as one not read, and the call is answered; so is
// one that had something of the project's lately, and hangs.
func TestProjectUsageWithANodeFull(t *testing.T) {
	t.Parallel()
	w, n1, n2 := newProjectUsageWorld(t)
	w.connectNodeAs(t, "n1", n1)
	w.connectNodeAs(t, "n2", n2)
	w.s.projectUsageTimeout = 200 * time.Millisecond
	w.s.nodeCalls.maxPerNode = 1
	release, err := w.s.nodeCalls.take(auth.Principal{Type: auth.User, ID: "mallory@example.com"}, "others", 1, "n2")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	res, err := w.projectUsage(t, "alice@example.com", "web", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetNodesUnread() != 1 {
		t.Errorf("%d nodes unread, want n2", res.GetNodesUnread())
	}
	wantUsed(t, "the latest CPUs", res.GetLatest().GetCpus(), 0.5, 1, 1)

	w.s.projectNodes.record("web", "n3", w.s.clock.Now())
	w.connectNodeAs(t, "n3", &usageProjectNode{wait: true})
	if res, err = w.projectUsage(t, "alice@example.com", "web", nil); err != nil {
		t.Fatal(err)
	}
	if res.GetNodesUnread() != 2 {
		t.Errorf("%d nodes unread, want n2 and n3, which hangs", res.GetNodesUnread())
	}
	wantUsed(t, "the minute's CPUs", res.GetPoints()[0].GetCpus(), 0.5, 0, 2)
	wantUsed(t, "the latest CPUs without n3", res.GetLatest().GetCpus(), 0.5, 1, 1)
}

// TestProjectUsageOfManyMachines: a node's answer for the hour of 300
// machines, past what other calls to nodes may be, is read.
func TestProjectUsageOfManyMachines(t *testing.T) {
	t.Parallel()
	w, n1, _ := newProjectUsageWorld(t)
	minutes := make([]int, 60)
	for i := range minutes {
		minutes[i] = i
	}
	for i := range 300 {
		n1.web.Machines = append(n1.web.Machines, sampledMachine(fmt.Sprintf("%036d", i), 0.123, minutes...))
	}
	for _, m := range n1.web.Machines {
		for _, p := range m.Points {
			p.Network, p.Disk = &nodev1.NetworkThroughput{ReceiveBytes: 1.1, TransmitBytes: 1.1}, &nodev1.DiskThroughput{ReadBytes: 1.1, WriteBytes: 1.1, ReadOps: 1.1, WriteOps: 1.1}
		}
	}
	if n := proto.Size(n1.web); n <= maxNodeMessage {
		t.Fatalf("the answer is %d bytes, no test of one past %d", n, maxNodeMessage)
	}
	w.connectNodeAs(t, "n1", n1)
	res, err := w.projectUsage(t, "alice@example.com", "web", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetLatest() == nil || res.GetOther().GetMachines() != 300 {
		t.Errorf("latest %v, other of %d machines", res.GetLatest(), res.GetOther().GetMachines())
	}
}
