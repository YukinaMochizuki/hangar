package node

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
)

// spaceEvery is how often the storage is asked how much each disk holds,
// spaceTimeout how long it has to answer, and spaceStale how old its last
// answer may be and still count.
const (
	spaceEvery   = time.Minute
	spaceTimeout = 10 * time.Second
	spaceStale   = 3 * spaceEvery
)

// ownerKept is how long the project of a disk the storage does not list is
// kept, as one of a disk not made yet.
const ownerKept = 10 * time.Minute

// diskOwner is the project a disk belongs to, and when it was last said.
type diskOwner struct {
	project string
	at      time.Time
}

// A project's totals, as projectPoint indexes them: first those whose
// minute is its passes' mean by time, the rates from totalRates on among
// them; then the disk space, whose minute is the last known in it; then the
// pressures from totalPressure on, each the highest of any machine's.
const (
	totalCPUs = iota
	totalVCPUs
	totalGuestMemory
	totalGuestMemoryLimit
	totalHostMemory
	totalHostMemoryLimit
	totalRates
)

const (
	totalFilesystemUsed = totalRates + numRates + iota
	totalFilesystemSize
	totalStorageUsed
	totalStorageSize
	totalPressure
	numTotals = totalPressure + numWaits
)

// usageTotal is one total: the sum, or the highest, of what counted
// machines or disks said, leaving out the missing machines; unknown says it
// is not known for a reason of the node's.
type usageTotal struct {
	value            float64
	counted, missing int
	unknown          bool
}

// known says the total has a value: something said its own, or there is
// nothing it leaves out, and it is zero.
func (t usageTotal) known() bool { return !t.unknown && (t.counted > 0 || t.missing == 0) }

// add counts v in the sum, if ok; if not, a machine is left out.
func (t *usageTotal) add(v float64, ok bool) {
	if !ok {
		t.missing++
		return
	}
	t.value += v
	t.counted++
}

// projectPoint is a project's totals at one time, or over one minute. One
// of a project with nothing on this node has all of them known, and zero.
type projectPoint struct {
	at       time.Time
	machines int
	totals   [numTotals]usageTotal
}

// addMachine counts the last sample of a running machine.
func (p *projectPoint) addMachine(m *machineUsage) {
	p.machines++
	s, t := m.last, &p.totals
	t[totalCPUs].add(s.cpu*float64(max(m.vcpus, 1)), s.hasCPU)
	t[totalVCPUs].add(float64(m.vcpus), true)
	used, limit := totalGuestMemory, totalGuestMemoryLimit
	if m.hostMemory {
		used, limit = totalHostMemory, totalHostMemoryLimit
	}
	t[used].add(float64(s.memory), s.hasMemory)
	t[limit].add(float64(m.memoryLimit), true)
	for i, r := range s.rates {
		t[totalRates+i].add(r, s.hasRates)
	}
	for _, d := range s.disks {
		if !d.onStorage { // the others are counted with the project's
			t[totalFilesystemUsed].add(float64(d.used), true)
			t[totalFilesystemSize].add(float64(d.size), true)
		}
	}
	if s.fsMissing {
		t[totalFilesystemUsed].missing++
		t[totalFilesystemSize].missing++
	}
	if s.storageMissing {
		t[totalStorageUsed].missing++
		t[totalStorageSize].missing++
	}
	for i, share := range s.pressure {
		sum := &t[totalPressure+i]
		if !s.hasPressure {
			sum.missing++
			continue
		}
		sum.value = max(sum.value, share)
		sum.counted++
	}
}

// nothing says the project had no machine and no disk then.
func (p projectPoint) nothing() bool {
	size := p.totals[totalStorageSize]
	return p.machines == 0 && size.known() && size.value == 0
}

// projectUsage is what the node keeps of a project's machines and disks
// together, which outlives each of them (docs/decisions/project-usage.md).
type projectUsage struct {
	// minute is what the minute being gathered comes to so far.
	minute projectMinute
	// points are the minutes gathered, oldest first, and latest the last
	// pass.
	points []projectPoint
	latest projectPoint
}

// projectMinute gathers a minute of a project's passes.
type projectMinute struct {
	machines int
	totals   [numTotals]gatheredTotal
	// waited is, by machine uid, how long its tasks waited.
	waited map[string]*machineWait
	// busy says a pass of it had something.
	busy bool
}

// gatheredTotal is a total's passes: its value over the time it was known
// for, and the most it counted and machines it left out.
type gatheredTotal struct {
	sum     float64
	span    time.Duration
	last    float64
	counted int
	missing int
}

type machineWait struct {
	shares [numWaits]float64 // times span
	span   time.Duration
}

// record takes the totals of a pass, which stands for span in its minute,
// and the machines' samples it was made of, by uid.
func (p *projectUsage) record(pass projectPoint, samples map[string]usageSample, span time.Duration) {
	p.latest = pass
	g := &p.minute
	g.busy = g.busy || !pass.nothing()
	g.machines = max(g.machines, pass.machines)
	for i, t := range pass.totals {
		sum := &g.totals[i]
		sum.counted, sum.missing = max(sum.counted, t.counted), max(sum.missing, t.missing)
		if t.known() {
			sum.sum += t.value * float64(span)
			sum.span += span
			sum.last = t.value
		}
	}
	for uid, s := range samples {
		if !s.hasPressure {
			continue
		}
		if g.waited == nil {
			g.waited = map[string]*machineWait{}
		}
		w := g.waited[uid]
		if w == nil {
			w = &machineWait{}
			g.waited[uid] = w
		}
		w.span += span
		for i, share := range s.pressure {
			w.shares[i] += share * float64(span)
		}
	}
}

// endMinute keeps the minute gathered as a point, and drops the points from
// before since.
func (p *projectUsage) endMinute(minute, since time.Time) {
	g := p.minute
	p.minute = projectMinute{}
	pt := projectPoint{at: minute, machines: g.machines}
	for i, sum := range g.totals {
		t := usageTotal{counted: sum.counted, missing: sum.missing, unknown: sum.span == 0}
		switch {
		case t.unknown:
		case i >= totalPressure:
			for _, w := range g.waited {
				t.value = max(t.value, w.shares[i-totalPressure]/float64(w.span))
			}
		case i >= totalFilesystemUsed:
			t.value = sum.last
		default:
			t.value = sum.sum / float64(sum.span)
		}
		pt.totals[i] = t
	}
	p.points = append(p.points, pt)
	p.points = slices.DeleteFunc(p.points, func(pt projectPoint) bool { return pt.at.Before(since) })
}

// empty says the project had nothing on this node in all that is kept, as
// one the node never heard of.
func (p *projectUsage) empty() bool {
	return p.latest.nothing() && !p.minute.busy && !slices.ContainsFunc(p.points, func(pt projectPoint) bool { return !pt.nothing() })
}

// own records that the disk of uid, a Disk's or a container machine's root
// disk, belongs to project.
func (u *usages) own(uid, project string, at time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.owners[uid] = diskOwner{project: project, at: at}
}

// spaceLoop asks the storage how much each disk holds, every spaceEvery. It
// is apart from usageLoop, so a storage that hangs holds up no sample.
func (a *Agent) spaceLoop(ctx context.Context) {
	ticker := a.cfg.Clock.NewTicker(spaceEvery)
	defer ticker.Stop()
	for {
		a.sampleSpace(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.Chan():
		}
	}
}

// sampleSpace asks the storage how much each disk holds, and forgets the
// projects of the disks it no longer has.
func (a *Agent) sampleSpace(ctx context.Context) {
	at := a.cfg.Clock.Now()
	u := a.usages
	sctx, cancel := context.WithTimeout(ctx, spaceTimeout)
	defer cancel()
	space, err := a.cfg.Drivers.Storage.Space(sctx)
	if err != nil {
		a.cfg.Log.Debug("asking the storage how much each disk holds", "error", err)
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.space, u.spaceAt = space, at
	maps.DeleteFunc(u.owners, func(uid string, o diskOwner) bool {
		_, listed := space.Of(uid)
		return !listed && at.Sub(o.at) > ownerKept
	})
}

// recordProjects takes each machine's sample from the readings of the pass
// at, and each project's totals of them and of its disks. The caller holds
// mu.
func (u *usages) recordProjects(at time.Time, readings []machineReading, span, maxSpan time.Duration) {
	passes := map[string]*projectPoint{}
	samples := map[string]map[string]usageSample{}
	pass := func(project string) *projectPoint {
		p := passes[project]
		if p == nil {
			p = &projectPoint{at: at}
			passes[project], samples[project] = p, map[string]usageSample{}
		}
		return p
	}
	// The disks a running container's guest answers for, if it can.
	inGuest := map[string]bool{}
	for _, r := range readings {
		m := u.machines[r.vm.MachineUID]
		disks, allFS, allStorage := u.disksOf(r, inGuest)
		m.record(at, r, disks, maxSpan)
		m.last.fsMissing, m.last.storageMissing = !allFS, !allStorage
		pass(m.project).addMachine(m)
		samples[m.project][r.vm.MachineUID] = m.last
		// Whether or not the agent has seen the objects since it started.
		u.owners[r.vm.MachineUID] = diskOwner{project: m.project, at: at}
		for _, uid := range r.vm.DiskUIDs {
			u.owners[uid] = diskOwner{project: m.project, at: at}
		}
	}
	for uid, o := range u.owners {
		p := pass(o.project)
		if s, ok := u.space.Of(uid); ok && !inGuest[uid] {
			p.totals[totalStorageUsed].add(float64(s.Used), true)
			p.totals[totalStorageSize].add(float64(s.Size), true)
		}
	}
	for name := range u.projects {
		pass(name)
	}
	for name, p := range passes {
		if u.spaceAt.IsZero() {
			p.totals[totalStorageUsed].unknown, p.totals[totalStorageSize].unknown = true, true
		}
		have := u.projects[name]
		if have == nil {
			have = &projectUsage{}
			if u.minuteSpan > 0 {
				// It had nothing in the minute's passes so far.
				have.record(projectPoint{at: at}, nil, u.minuteSpan)
			}
			u.projects[name] = have
		}
		have.record(*p, samples[name], span)
		if have.empty() {
			delete(u.projects, name)
		}
	}
	u.minuteSpan += span
}

// disksOf is the space known of the disks of r's machine: what its guest
// says of those it mounts read-write, which go in inGuest, and what the
// storage says of the others. allFS and allStorage say none of either is
// unknown.
func (u *usages) disksOf(r machineReading, inGuest map[string]bool) (disks []diskSpace, allFS, allStorage bool) {
	allFS, allStorage = true, true
	guest := func(uid, disk, device string) {
		inGuest[uid] = true
		fs, ok := r.filesystems[device]
		if !ok {
			allFS = false
			return
		}
		disks = append(disks, diskSpace{uid: disk, used: min(fs.Used, fs.Size), size: fs.Size})
	}
	if !r.vm.Firmware {
		guest(r.vm.MachineUID, "", "")
	}
	for n, uid := range r.vm.DiskUIDs {
		if !r.vm.Firmware {
			if device := rwDevice(r.vm.Mounts, n); device != "" {
				guest(uid, uid, device)
				continue
			}
		}
		s, ok := u.space.Of(uid)
		if !ok {
			allStorage = false
			continue
		}
		disks = append(disks, diskSpace{uid: uid, onStorage: true, used: uint64(max(s.Used, 0)), size: uint64(max(s.Size, 0))})
	}
	return disks, allFS, allStorage
}

func (s nodeService) ProjectUsage(_ context.Context, req *connect.Request[nodev1.ProjectUsageRequest]) (*connect.Response[nodev1.ProjectUsageResponse], error) {
	if s.a.cfg.Drivers == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this node runs no machines"))
	}
	project := req.Msg.GetProject()
	if project == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("project is required"))
	}
	var since time.Time
	if t := req.Msg.GetSince(); t != nil {
		if err := t.CheckValid(); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		since = t.AsTime()
	}
	// As MachineUsage: more than three polls old, a pass is no longer the
	// latest.
	now := s.a.cfg.Clock.Now()
	res := s.a.usages.projectAnswer(project, since, now.Add(-3*s.a.cfg.UsagePoll))
	if req.Msg.GetFast() {
		s.a.fast.ask(project, now)
		if u := s.a.fast.ready(project); u != nil {
			res = sampledFast(res, u.projectAnswer(project, now, now.Add(-3*fastUsagePoll)))
		}
	}
	return connect.NewResponse(res), nil
}

// projectAnswer is what is kept of the project: the minutes that began
// after since, and the last pass if it was made at staleBefore or after.
func (u *usages) projectAnswer(project string, since, staleBefore time.Time) *nodev1.ProjectUsageResponse {
	u.mu.Lock()
	defer u.mu.Unlock()
	res := &nodev1.ProjectUsageResponse{}
	if u.minute.IsZero() {
		return res
	}
	res.Gathering = timestamppb.New(u.minute)
	p := u.projects[project]
	if p == nil {
		p = &projectUsage{latest: projectPoint{at: u.passAt}}
	}
	kept := map[time.Time]projectPoint{}
	for _, pt := range p.points {
		kept[pt.at] = pt
	}
	for _, at := range u.minutes {
		if !at.After(since) {
			continue
		}
		pt, ok := kept[at]
		if !ok {
			pt = projectPoint{at: at} // before the project had anything here
		}
		res.Points = append(res.Points, projectUsagePoint(pt))
	}
	fresh := !u.passAt.Before(staleBefore)
	if fresh {
		res.Latest = projectUsagePoint(p.latest)
	}
	for _, uid := range slices.Sorted(maps.Keys(u.machines)) {
		m := u.machines[uid]
		if m.project != project || m.last.at.IsZero() {
			continue
		}
		out := &nodev1.ProjectMachineUsage{
			MachineUid: uid, Vcpus: m.vcpus, MemoryLimit: m.memoryLimit, MemorySource: nodev1.MemorySource_MEMORY_SOURCE_GUEST_USED,
		}
		if m.hostMemory {
			out.MemorySource = nodev1.MemorySource_MEMORY_SOURCE_HOST_HELD
		}
		for _, s := range m.points {
			if s.at.After(since) {
				out.Points = append(out.Points, machineUsagePoint(s))
			}
		}
		if fresh {
			out.Latest = machineUsagePoint(m.last)
		}
		res.Machines = append(res.Machines, out)
	}
	return res
}

func projectUsagePoint(p projectPoint) *nodev1.ProjectUsagePoint {
	total := func(i int) *nodev1.UsageTotal {
		t := p.totals[i]
		out := &nodev1.UsageTotal{MachinesMissing: int32(t.missing), Counted: int32(t.counted)}
		if t.known() {
			out.Value = &t.value
		}
		return out
	}
	return &nodev1.ProjectUsagePoint{
		Time: timestamppb.New(p.at), Machines: int32(p.machines),
		Cpus: total(totalCPUs), Vcpus: total(totalVCPUs),
		GuestMemory: total(totalGuestMemory), GuestMemoryLimit: total(totalGuestMemoryLimit),
		HostMemory: total(totalHostMemory), HostMemoryLimit: total(totalHostMemoryLimit),
		DiskReadBytes: total(totalRates + diskRead), DiskWriteBytes: total(totalRates + diskWritten),
		DiskReadOps: total(totalRates + diskReads), DiskWriteOps: total(totalRates + diskWrites),
		NetworkReceiveBytes: total(totalRates + netReceived), NetworkTransmitBytes: total(totalRates + netTransmitted),
		FilesystemUsed: total(totalFilesystemUsed), FilesystemSize: total(totalFilesystemSize),
		StorageUsed: total(totalStorageUsed), StorageSize: total(totalStorageSize),
		CpuPressure: total(totalPressure + waitCPU), MemoryPressure: total(totalPressure + waitMemory), IoPressure: total(totalPressure + waitIO),
	}
}

func machineUsagePoint(s usageSample) *nodev1.MachineUsagePoint {
	p := &nodev1.MachineUsagePoint{Time: timestamppb.New(s.at), FilesystemsMissing: s.fsMissing, StorageMissing: s.storageMissing}
	if s.hasCPU {
		p.Cpu = &s.cpu
	}
	if s.hasMemory {
		p.MemoryBytes = &s.memory
	}
	if s.hasRates {
		r := s.rates
		p.Disk = &nodev1.DiskThroughput{ReadBytes: r[diskRead], WriteBytes: r[diskWritten], ReadOps: r[diskReads], WriteOps: r[diskWrites]}
		p.Network = &nodev1.NetworkThroughput{ReceiveBytes: r[netReceived], TransmitBytes: r[netTransmitted]}
	}
	if s.hasPressure {
		p.Pressure = &nodev1.MachinePressure{Cpu: s.pressure[waitCPU], Memory: s.pressure[waitMemory], Io: s.pressure[waitIO]}
	}
	for _, d := range s.disks {
		source := nodev1.DiskSpaceSource_DISK_SPACE_SOURCE_FILESYSTEM
		if d.onStorage {
			source = nodev1.DiskSpaceSource_DISK_SPACE_SOURCE_STORAGE
		}
		p.Disks = append(p.Disks, &nodev1.MachineDiskSpace{DiskUid: d.uid, Source: source, Used: d.used, Size: d.size})
	}
	return p
}
