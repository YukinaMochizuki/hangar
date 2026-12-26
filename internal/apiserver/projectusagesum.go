package apiserver

import (
	"maps"
	"math"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
)

// The values of a project's usage, as projectSum indexes them.
const (
	usedCPUs = iota
	usedVCPUs
	usedGuestMemory
	usedGuestMemoryLimit
	usedHostMemory
	usedHostMemoryLimit
	usedDiskRead
	usedDiskWrite
	usedDiskReadOps
	usedDiskWriteOps
	usedNetworkReceive
	usedNetworkTransmit
	usedFilesystem
	usedFilesystemSize
	usedStorage
	usedStorageSize
	usedCPUPressure // the highest, as the two after it
	usedMemoryPressure
	usedIOPressure
	numUsed
)

// nodeTotals are a node's values, by index.
func nodeTotals(p *nodev1.ProjectUsagePoint) [numUsed]*nodev1.UsageTotal {
	return [numUsed]*nodev1.UsageTotal{
		usedCPUs: p.GetCpus(), usedVCPUs: p.GetVcpus(),
		usedGuestMemory: p.GetGuestMemory(), usedGuestMemoryLimit: p.GetGuestMemoryLimit(),
		usedHostMemory: p.GetHostMemory(), usedHostMemoryLimit: p.GetHostMemoryLimit(),
		usedDiskRead: p.GetDiskReadBytes(), usedDiskWrite: p.GetDiskWriteBytes(),
		usedDiskReadOps: p.GetDiskReadOps(), usedDiskWriteOps: p.GetDiskWriteOps(),
		usedNetworkReceive: p.GetNetworkReceiveBytes(), usedNetworkTransmit: p.GetNetworkTransmitBytes(),
		usedFilesystem: p.GetFilesystemUsed(), usedFilesystemSize: p.GetFilesystemSize(),
		usedStorage: p.GetStorageUsed(), usedStorageSize: p.GetStorageSize(),
		usedCPUPressure: p.GetCpuPressure(), usedMemoryPressure: p.GetMemoryPressure(), usedIOPressure: p.GetIoPressure(),
	}
}

// projectSum adds up a project's usage at one time, or over one minute.
type projectSum struct {
	machines int32
	values   [numUsed]usedValue
}

// usedValue is one value of it: what counted machines and disks add up to,
// leaving out the missing machines, and what the silent nodes have.
type usedValue struct {
	value            float64
	counted, missing int32
	silent           int32
}

func (s *projectSum) count(i int, v float64, counted int32) {
	u := &s.values[i]
	u.counted += counted
	if i >= usedCPUPressure {
		u.value = max(u.value, v)
		return
	}
	u.value += v
}

// union is the nodes in any of sets.
func union(sets ...map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, set := range sets {
		maps.Copy(out, set)
	}
	return out
}

// sumNodes adds up what the nodes said of one time, by node. A node in any
// of had, those that had something of the project's then or may have, that
// is not among them, or one that does not know a value, is silent.
func sumNodes(points map[string]*nodev1.ProjectUsagePoint, had ...map[string]bool) *projectSum {
	s := &projectSum{}
	for _, pt := range points {
		s.machines += pt.GetMachines()
		for i, t := range nodeTotals(pt) {
			s.values[i].missing += t.GetMachinesMissing()
			switch {
			case t != nil && t.Value != nil:
				s.count(i, t.GetValue(), t.GetCounted())
			case t.GetMachinesMissing() == 0:
				s.values[i].silent++
			}
		}
	}
	for node := range union(had...) {
		if points[node] == nil {
			for i := range s.values {
				s.values[i].silent++
			}
		}
	}
	return s
}

// addMachine counts a running machine by its last sample, nil for none.
func (s *projectSum) addMachine(m usedMachine, last *nodev1.MachineUsagePoint) {
	s.machines++
	add := func(i int, v float64, known bool) {
		if !known {
			s.values[i].missing++
			return
		}
		s.count(i, v, 1)
	}
	add(usedCPUs, last.GetCpu()*float64(m.vcpus), last != nil && last.Cpu != nil)
	add(usedVCPUs, float64(m.vcpus), true)
	memory, limit := usedGuestMemory, usedGuestMemoryLimit
	if m.memoryKind == computev1alpha1.MachineMemoryKind_MACHINE_MEMORY_KIND_HOST_HELD {
		memory, limit = usedHostMemory, usedHostMemoryLimit
	}
	add(memory, float64(last.GetMemoryBytes()), last != nil && last.MemoryBytes != nil)
	add(limit, float64(m.memory), true)
	d, n, p := last.GetDisk(), last.GetNetwork(), last.GetPressure()
	add(usedDiskRead, d.GetReadBytes(), d != nil)
	add(usedDiskWrite, d.GetWriteBytes(), d != nil)
	add(usedDiskReadOps, d.GetReadOps(), d != nil)
	add(usedDiskWriteOps, d.GetWriteOps(), d != nil)
	add(usedNetworkReceive, n.GetReceiveBytes(), n != nil)
	add(usedNetworkTransmit, n.GetTransmitBytes(), n != nil)
	add(usedCPUPressure, p.GetCpu(), p != nil)
	add(usedMemoryPressure, p.GetMemory(), p != nil)
	add(usedIOPressure, p.GetIo(), p != nil)
	noFS, noStorage := last.GetFilesystemsMissing(), last.GetStorageMissing()
	if last == nil {
		// A container's are in its guest, but for those it mounts read-only,
		// and a virtual machine's on the storage.
		noStorage = memory == usedHostMemory
		noFS = !noStorage
	}
	if noFS {
		s.values[usedFilesystem].missing++
		s.values[usedFilesystemSize].missing++
	}
	if noStorage {
		s.values[usedStorage].missing++
		s.values[usedStorageSize].missing++
	}
	for _, disk := range last.GetDisks() {
		used, size := usedFilesystem, usedFilesystemSize
		if disk.GetSource() == nodev1.DiskSpaceSource_DISK_SPACE_SOURCE_STORAGE {
			used, size = usedStorage, usedStorageSize
		}
		s.count(used, float64(disk.GetUsed()), 1)
		s.count(size, float64(disk.GetSize()), 1)
	}
}

// point is the sum as it is answered. A value nothing was counted for is
// zero only if it leaves nothing out either.
func (s *projectSum) point(at time.Time) *tenancyv1alpha1.ProjectUsagePoint {
	total := func(i int) *tenancyv1alpha1.ProjectUsageTotal {
		u := s.values[i]
		out := &tenancyv1alpha1.ProjectUsageTotal{MachinesMissing: u.missing, NodesMissing: u.silent}
		if u.counted > 0 || u.missing == 0 && u.silent == 0 {
			out.Value = &u.value
		}
		return out
	}
	return &tenancyv1alpha1.ProjectUsagePoint{
		Time: timestamppb.New(at), Machines: s.machines,
		Cpus: total(usedCPUs), Vcpus: total(usedVCPUs),
		GuestUsedMemory: total(usedGuestMemory), GuestUsedMemoryLimit: total(usedGuestMemoryLimit),
		HostHeldMemory: total(usedHostMemory), HostHeldMemoryLimit: total(usedHostMemoryLimit),
		DiskReadBytes: total(usedDiskRead), DiskWriteBytes: total(usedDiskWrite),
		DiskReadOps: total(usedDiskReadOps), DiskWriteOps: total(usedDiskWriteOps),
		NetworkReceiveBytes: total(usedNetworkReceive), NetworkTransmitBytes: total(usedNetworkTransmit),
		FilesystemUsed: total(usedFilesystem), FilesystemSize: total(usedFilesystemSize),
		StorageUsed: total(usedStorage), StorageSize: total(usedStorageSize),
		CpuPressure: total(usedCPUPressure), MemoryPressure: total(usedMemoryPressure), IoPressure: total(usedIOPressure),
	}
}

// machinePoint is a machine's point as its node gives it, its disks by
// name; nil for none.
func (v *projectUsageView) machinePoint(p *nodev1.MachineUsagePoint) *tenancyv1alpha1.ProjectMachinePoint {
	if p == nil {
		return nil
	}
	out := &tenancyv1alpha1.ProjectMachinePoint{Time: p.GetTime(), Cpu: p.Cpu}
	if p.MemoryBytes != nil {
		out.MemoryBytes = proto.Int64(atMostInt64(p.GetMemoryBytes()))
	}
	if d := p.GetDisk(); d != nil {
		out.Disk = &tenancyv1alpha1.ProjectMachineDiskIO{ReadBytes: d.GetReadBytes(), WriteBytes: d.GetWriteBytes(), ReadOps: d.GetReadOps(), WriteOps: d.GetWriteOps()}
	}
	if n := p.GetNetwork(); n != nil {
		out.Network = &tenancyv1alpha1.ProjectMachineNetworkIO{ReceiveBytes: n.GetReceiveBytes(), TransmitBytes: n.GetTransmitBytes()}
	}
	if w := p.GetPressure(); w != nil {
		out.Pressure = &tenancyv1alpha1.ProjectMachinePressure{Cpu: w.GetCpu(), Memory: w.GetMemory(), Io: w.GetIo()}
	}
	for _, d := range p.GetDisks() {
		name, ok := v.disks[d.GetDiskUid()]
		if !ok && d.GetDiskUid() != "" {
			continue // deleted since; unnamed, it would pass for the root disk
		}
		kind := tenancyv1alpha1.ProjectDiskSpaceKind_PROJECT_DISK_SPACE_KIND_FILESYSTEM
		if d.GetSource() == nodev1.DiskSpaceSource_DISK_SPACE_SOURCE_STORAGE {
			kind = tenancyv1alpha1.ProjectDiskSpaceKind_PROJECT_DISK_SPACE_KIND_STORAGE
		}
		out.Disks = append(out.Disks, &tenancyv1alpha1.ProjectMachineDisk{
			Disk: name, Kind: kind, UsedBytes: atMostInt64(d.GetUsed()), SizeBytes: atMostInt64(d.GetSize()),
		})
	}
	return out
}

func atMostInt64(n uint64) int64 { return int64(min(n, math.MaxInt64)) }
