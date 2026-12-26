package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// DefaultUsagePoll is how often each running machine's usage is sampled by
// default.
const DefaultUsagePoll = 10 * time.Second

// usagePoints is how many minutes of a machine's usage are kept: an hour.
const usagePoints = 60

// usageQuiet is how long a guest, or a VMM, that let the sampler's call run
// out its time is not asked again, so one that hangs does not hold up every
// pass of the sampler.
const usageQuiet = time.Minute

// usageAsks is how many machines the sampler reads at once.
const usageAsks = 16

// What a VM's devices moved, as rates and moved counts index it.
const (
	diskRead = iota
	diskWritten
	diskReads
	diskWrites
	netReceived
	netTransmitted
	numRates
)

// What a guest's tasks waited for, as pressures index it.
const (
	waitCPU = iota
	waitMemory
	waitIO
	numWaits
)

func movedOf(t driver.VMThroughput) [numRates]uint64 {
	return [numRates]uint64{
		diskRead: t.DiskRead, diskWritten: t.DiskWritten, diskReads: t.DiskReads, diskWrites: t.DiskWrites,
		netReceived: t.NetReceived, netTransmitted: t.NetTransmitted,
	}
}

func waitedOf(p driver.GuestPressure) [numWaits]uint64 {
	return [numWaits]uint64{waitCPU: uint64(max(p.CPU, 0)), waitMemory: uint64(max(p.Memory, 0)), waitIO: uint64(max(p.IO, 0))}
}

// usageSample is a machine's usage at one time, or over one minute.
type usageSample struct {
	at time.Time
	// cpu is how busy its vCPUs were, from 0 to 1 of them all, if hasCPU.
	cpu    float64
	hasCPU bool
	// memory is the memory it uses, in bytes, if hasMemory.
	memory    uint64
	hasMemory bool
	// rates is what its devices moved a second, if hasRates.
	rates    [numRates]float64
	hasRates bool
	// pressure is the share of the time its tasks waited, from 0 to 1, if
	// hasPressure.
	pressure    [numWaits]float64
	hasPressure bool
	// disks are its disks whose space is known; in the last pass's sample,
	// fsMissing and storageMissing say some other's is not, one its guest
	// answers for or one the storage does.
	disks                     []diskSpace
	fsMissing, storageMissing bool
}

// diskSpace is what is used of a machine's disk: uid is its Disk's, or
// empty for a container's root disk; onStorage says it is what the disk
// holds on the storage, not what the guest's filesystem says.
type diskSpace struct {
	uid        string
	onStorage  bool
	used, size uint64
}

// counter is counts read of a machine that only grow within its boot, and
// what they grew by in the minute being gathered.
type counter struct {
	at   time.Time
	vals []uint64
	grew []uint64
	span time.Duration
}

// add takes the counts read at, and returns what they grew by since the
// last, and over how long; or false with no last, as for the first read of
// a boot, one read more than maxSpan before, or a count gone back.
func (c *counter) add(at time.Time, vals []uint64, maxSpan time.Duration) (grew []uint64, span time.Duration, ok bool) {
	last, lastAt := c.vals, c.at
	c.vals, c.at = vals, at
	if last == nil || !at.After(lastAt) || at.Sub(lastAt) > maxSpan {
		return nil, 0, false
	}
	grew = make([]uint64, len(vals))
	for i, v := range vals {
		if v < last[i] {
			return nil, 0, false
		}
		grew[i] = v - last[i]
	}
	if c.grew == nil {
		c.grew = make([]uint64, len(vals))
	}
	for i, g := range grew {
		c.grew[i] += g
	}
	span = at.Sub(lastAt)
	c.span += span
	return grew, span, true
}

// minute is what the counts grew by in the minute gathered, and over how
// long, which starts the next one; false if nothing was measured in it.
func (c *counter) minute() (grew []uint64, span time.Duration, ok bool) {
	grew, span = c.grew, c.span
	c.grew, c.span = nil, 0
	return grew, span, span > 0
}

// perSecond is grew over span, a second.
func perSecond(grew []uint64, span time.Duration) [numRates]float64 {
	var out [numRates]float64
	for i, g := range grew {
		out[i] = float64(g) / span.Seconds()
	}
	return out
}

// waitShares is grew, times in nanoseconds, over span, from 0 to 1.
func waitShares(grew []uint64, span time.Duration) [numWaits]float64 {
	var out [numWaits]float64
	for i, g := range grew {
		out[i] = min(float64(g)/float64(span), 1)
	}
	return out
}

// machineUsage is what the node keeps of one running machine's usage
// (docs/decisions/machine-usage.md, docs/decisions/project-usage.md).
type machineUsage struct {
	project string
	vcpus   int32
	// memoryLimit is its memory, in bytes.
	memoryLimit uint64
	// pool is the pool whose slice its VM started in, "" for none.
	pool string
	// hostMemory says its memory is what its unit holds on the host, not
	// what its guest says it uses: a firmware VM's, which has no guest
	// agent.
	hostMemory bool
	// started is its VM's boot. In it, statsCannot says its guest can say
	// its memory at most, and guestCannot not even that, and is not asked
	// again.
	started                  time.Time
	statsCannot, guestCannot bool
	// guestQuietUntil and vmmQuietUntil are when its guest, or its VMM,
	// which let a call run out its time, may be asked again.
	guestQuietUntil, vmmQuietUntil time.Time
	// cpuTime, moved and waited are its counters, in the boot started: the
	// CPU time its unit used, what its devices moved, and how long its
	// guest's tasks waited.
	cpuTime, moved, waited counter
	// memSum and memN are the memory samples' sum and count in the minute
	// being gathered, and disks the last known space of its disks in it.
	memSum, memN uint64
	disks        []diskSpace
	// points are the minutes gathered, oldest first; latest the last
	// sample with a CPU value, and last the last pass's.
	points []usageSample
	latest *usageSample
	last   usageSample
}

// boot starts vm's counters over if it booted since it was last sampled,
// and lets its guest be asked again what the one before could not say.
func (m *machineUsage) boot(vm driver.VM) {
	m.project, m.vcpus, m.memoryLimit, m.hostMemory, m.pool = projectOf(vm), vm.VCPUs, uint64(max(vm.MemoryMiB, 0))<<20, vm.Firmware, vm.Pool
	if m.started.Equal(vm.Started) {
		return
	}
	m.started, m.statsCannot, m.guestCannot = vm.Started, false, false
	for _, c := range []*counter{&m.cpuTime, &m.moved, &m.waited} {
		c.vals = nil
	}
}

// record takes what the pass at at read of the machine, and disks, the
// space of its disks known. A value measured over time is what a counter
// grew by since the read before, in one boot and at most maxSpan before;
// the first read of a boot, or one after a gap, gives none, so a gap shows
// as minutes with no value rather than as all of it in the minute after.
func (m *machineUsage) record(at time.Time, r machineReading, disks []diskSpace, maxSpan time.Duration) {
	s := usageSample{at: at, disks: disks}
	if r.memory != nil {
		s.memory, s.hasMemory = *r.memory, true
		m.memSum += s.memory
		m.memN++
	}
	if r.moved != nil {
		vals := movedOf(*r.moved)
		if grew, span, ok := m.moved.add(r.movedAt, vals[:], maxSpan); ok {
			s.rates, s.hasRates = perSecond(grew, span), true
		}
	}
	if r.pressure != nil {
		vals := waitedOf(*r.pressure)
		if grew, span, ok := m.waited.add(r.pressureAt, vals[:], maxSpan); ok {
			s.pressure, s.hasPressure = waitShares(grew, span), true
		}
	}
	if len(disks) > 0 {
		m.disks = disks
	}
	if r.cpuTime != nil {
		if grew, span, ok := m.cpuTime.add(r.cpuAt, []uint64{uint64(max(*r.cpuTime, 0))}, maxSpan); ok {
			s.cpu, s.hasCPU = cpuShare(time.Duration(grew[0]), span, m.vcpus), true
			l := s
			l.at = r.cpuAt
			m.latest = &l
		}
	}
	m.last = s
}

// endMinute keeps the minute gathered as a point, if anything was known in
// it, and drops the points from before since.
func (m *machineUsage) endMinute(minute, since time.Time) {
	p := usageSample{at: minute, disks: m.disks}
	if grew, span, ok := m.cpuTime.minute(); ok {
		p.cpu, p.hasCPU = cpuShare(time.Duration(grew[0]), span, m.vcpus), true
	}
	if grew, span, ok := m.moved.minute(); ok {
		p.rates, p.hasRates = perSecond(grew, span), true
	}
	if grew, span, ok := m.waited.minute(); ok {
		p.pressure, p.hasPressure = waitShares(grew, span), true
	}
	if m.memN > 0 {
		p.memory, p.hasMemory = m.memSum/m.memN, true
	}
	m.memSum, m.memN, m.disks = 0, 0, nil
	if p.hasCPU || p.hasMemory || p.hasRates || p.hasPressure || len(p.disks) > 0 {
		m.points = append(m.points, p)
	}
	m.points = slices.DeleteFunc(m.points, func(p usageSample) bool { return p.at.Before(since) })
}

// cpuShare is busy CPU time over span on vcpus vCPUs, from 0 to 1.
func cpuShare(busy, span time.Duration, vcpus int32) float64 {
	if span <= 0 {
		return 0
	}
	share := float64(busy) / (float64(span) * float64(max(vcpus, 1)))
	return min(max(share, 0), 1)
}

// usageView is what the node answers of a machine's usage.
type usageView struct {
	points []usageSample
	latest *usageSample
}

// usages is the usage of every running machine the sampler saw, of every
// project's machines and disks, and of every CPU pool's slice.
type usages struct {
	mu       sync.Mutex
	machines map[string]*machineUsage
	projects map[string]*projectUsage
	pools    map[string]*poolUsage
	// minute is the minute being gathered, minutes those before it in the
	// last hour a pass was made in, oldest first, and passAt the last pass.
	minute  time.Time
	minutes []time.Time
	passAt  time.Time
	// minuteSpan is the time the passes of the minute gathered stand for.
	minuteSpan time.Duration
	// owners are the projects of the disks on the host, by a Disk's uid or
	// a container machine's; space what each disk held as last listed, at
	// spaceAt.
	owners  map[string]diskOwner
	space   driver.Space
	spaceAt time.Time
	// guestTimeout bounds asking a guest, or a VMM, what it says:
	// guestTimeout but in tests.
	guestTimeout time.Duration
}

func newUsages() *usages {
	return &usages{
		machines: map[string]*machineUsage{}, projects: map[string]*projectUsage{}, pools: map[string]*poolUsage{},
		owners: map[string]diskOwner{}, guestTimeout: guestTimeout,
	}
}

// view is what is kept of the machine's CPU and memory, and whether
// anything is; its latest sample only if it was taken at staleBefore or
// after.
func (u *usages) view(uid string, staleBefore time.Time) (usageView, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	m, ok := u.machines[uid]
	if !ok {
		return usageView{}, false
	}
	var v usageView
	for _, p := range m.points {
		if p.hasCPU {
			v.points = append(v.points, p)
		}
	}
	if m.latest != nil && !m.latest.at.Before(staleBefore) {
		l := *m.latest
		v.latest = &l
	}
	return v, true
}

// usageLoop samples every running machine's usage, and every CPU pool's
// counters, every UsagePoll.
func (a *Agent) usageLoop(ctx context.Context) {
	ticker := a.cfg.Clock.NewTicker(a.cfg.UsagePoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.Chan():
		}
		a.sampleCPUPools(ctx)
		a.sampleUsage(ctx)
	}
}

// machineReading is what one pass read of a running machine, each counter
// with when it was read; nil is what could not be read.
type machineReading struct {
	vm driver.VM
	// askVMM says its VMM is asked, askStats and askMemory that its guest
	// is, all it uses or its memory alone.
	askVMM, askStats, askMemory bool

	cpuAt      time.Time
	cpuTime    *time.Duration
	memory     *uint64
	movedAt    time.Time
	moved      *driver.VMThroughput
	pressureAt time.Time
	pressure   *driver.GuestPressure
	// filesystems are its guest's, as GuestStats has them.
	filesystems map[string]driver.FSUsage
	// statsCannot, guestCannot, guestQuiet and vmmQuiet are what the asks
	// found, as machineUsage's.
	statsCannot, guestCannot, guestQuiet, vmmQuiet bool
}

// sampleUsage samples each running machine's usage.
func (a *Agent) sampleUsage(ctx context.Context) {
	a.sampleInto(ctx, a.usages, a.cfg.UsagePoll, func(driver.VM) bool { return true })
}

// sampleInto samples into u, every poll, each running machine of
// those in says, off the host lock, a few at once, and has it forget any
// other. A container's guest that let a call run out its time is not asked
// anything until it answers again (guestReady), nor one that let u's own
// sampler's call run out its time, for usageQuiet. It says whether it did.
func (a *Agent) sampleInto(ctx context.Context, u *usages, poll time.Duration, in func(driver.VM) bool) bool {
	vms, err := a.cfg.Drivers.Hypervisor.VMs(ctx)
	if err != nil {
		a.cfg.Log.Debug("listing VMs to sample their usage", "error", err)
		return false
	}
	vms = slices.DeleteFunc(vms, func(vm driver.VM) bool { return vm.State != driver.VMRunning || vm.FileShareServer || !in(vm) })
	a.host.Lock()
	slow := map[string]bool{}
	for uid := range a.guests.slow {
		slow[uid] = true
	}
	a.host.Unlock()
	at := a.cfg.Clock.Now()
	readings := u.begin(at, vms, slow)
	var wg sync.WaitGroup
	asks := make(chan struct{}, usageAsks)
	for i := range readings {
		asks <- struct{}{}
		wg.Go(func() {
			defer func() { <-asks }()
			a.readMachine(ctx, &readings[i], u.guestTimeout)
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return false
	}
	u.record(at, readings, poll)
	return true
}

// begin forgets the machines not in vms, the running ones, and says what
// the pass at asks of each.
func (u *usages) begin(at time.Time, vms []driver.VM, slow map[string]bool) []machineReading {
	u.mu.Lock()
	defer u.mu.Unlock()
	running := map[string]bool{}
	var out []machineReading
	for _, vm := range vms {
		running[vm.MachineUID] = true
		m := u.machines[vm.MachineUID]
		if m == nil {
			m = &machineUsage{}
			u.machines[vm.MachineUID] = m
		}
		m.boot(vm)
		askGuest := !m.hostMemory && !m.guestCannot && !slow[vm.MachineUID] && !at.Before(m.guestQuietUntil)
		out = append(out, machineReading{
			vm: vm, askVMM: !at.Before(m.vmmQuietUntil), askStats: askGuest && !m.statsCannot, askMemory: askGuest && m.statsCannot,
		})
	}
	maps.DeleteFunc(u.machines, func(uid string, _ *machineUsage) bool { return !running[uid] })
	return out
}

// readMachine reads into r what its machine's host, VMM and guest say, the
// latter two at once and given timeout each, so one that is frozen whole
// takes the time of one.
func (a *Agent) readMachine(ctx context.Context, r *machineReading, timeout time.Duration) {
	uid := r.vm.MachineUID
	if used, err := a.cfg.Drivers.Hypervisor.Usage(ctx, uid); err != nil {
		a.cfg.Log.Debug("reading the machine's usage", "machine_uid", uid, "error", err)
	} else {
		r.cpuAt, r.cpuTime = a.cfg.Clock.Now(), &used.CPU
		if r.vm.Firmware {
			r.memory = &used.Memory
		}
	}
	timedOut := func(err error) bool { return errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil }
	var wg sync.WaitGroup
	defer wg.Wait()
	if r.askVMM {
		wg.Go(func() {
			vctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			moved, err := a.cfg.Drivers.Hypervisor.Throughput(vctx, uid)
			if err != nil {
				r.vmmQuiet = timedOut(err)
				a.cfg.Log.Debug("reading what the machine's devices moved", "machine_uid", uid, "error", err)
				return
			}
			r.movedAt, r.moved = a.cfg.Clock.Now(), &moved
		})
	}
	if !r.askStats && !r.askMemory {
		return
	}
	gctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	st, err := driver.GuestStats{}, error(nil)
	if r.askStats {
		st, err = a.cfg.Drivers.Guest.Stats(gctx, uid)
		r.statsCannot = errors.Is(err, driver.ErrGuestCannot)
	}
	if r.askMemory || r.statsCannot {
		st = driver.GuestStats{}
		st.Memory, err = a.cfg.Drivers.Guest.MemoryUsage(gctx, uid)
		r.guestCannot = errors.Is(err, driver.ErrGuestCannot)
	}
	if err != nil {
		r.guestQuiet = timedOut(err)
		a.cfg.Log.Debug("asking the machine's guest what it uses", "machine_uid", uid, "error", err)
		return
	}
	used := st.Memory.Total - min(st.Memory.Available, st.Memory.Total)
	r.memory, r.filesystems = &used, st.Filesystems
	r.pressureAt, r.pressure = a.cfg.Clock.Now(), st.Pressure
}

// record takes the readings of the pass at, one every poll: each machine's
// sample, and each project's totals. A pass in a later minute than the one
// gathered ends that one for them all at once, so what is answered of a
// minute never changes after.
func (u *usages) record(at time.Time, readings []machineReading, poll time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if minute := at.Truncate(time.Minute); minute.After(u.minute) {
		u.endMinute(minute)
	}
	maxSpan := 2 * poll
	// How long the pass stands for in its minute's means.
	span := poll
	if d := at.Sub(u.passAt); d > 0 && d <= maxSpan {
		span = d
	}
	u.passAt = at
	if at.Sub(u.spaceAt) > spaceStale {
		u.space, u.spaceAt = driver.Space{}, time.Time{}
	}
	for _, r := range readings {
		m := u.machines[r.vm.MachineUID]
		m.statsCannot = m.statsCannot || r.statsCannot
		m.guestCannot = m.guestCannot || r.guestCannot
		if r.guestQuiet {
			m.guestQuietUntil = at.Add(usageQuiet)
		}
		if r.vmmQuiet {
			m.vmmQuietUntil = at.Add(usageQuiet)
		}
	}
	u.recordProjects(at, readings, span, maxSpan)
}

// endMinute ends the minute gathered, and starts next.
func (u *usages) endMinute(next time.Time) {
	since := next.Add(-usagePoints * time.Minute)
	for _, m := range u.machines {
		m.endMinute(u.minute, since)
	}
	for _, p := range u.projects {
		p.endMinute(u.minute, since)
	}
	if !u.minute.IsZero() {
		u.minutes = append(u.minutes, u.minute)
	}
	u.minutes = slices.DeleteFunc(u.minutes, func(t time.Time) bool { return t.Before(since) })
	u.minute, u.minuteSpan = next, 0
}

func (s nodeService) MachineUsage(ctx context.Context, req *connect.Request[nodev1.MachineUsageRequest]) (*connect.Response[nodev1.MachineUsageResponse], error) {
	if s.a.cfg.Drivers == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this node runs no machines"))
	}
	uid := req.Msg.GetMachineUid()
	if uid == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("machine_uid is required"))
	}
	vm, err := s.a.vmOf(ctx, uid)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if vm == nil || vm.State != driver.VMRunning || vm.FileShareServer {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("machine %s has no running VM on this node", uid))
	}
	res := &nodev1.MachineUsageResponse{MemorySource: nodev1.MemorySource_MEMORY_SOURCE_GUEST_USED}
	if vm.Firmware {
		res.MemorySource = nodev1.MemorySource_MEMORY_SOURCE_HOST_HELD
	}
	// A machine the sampler has not seen yet has nothing to say, and a
	// latest sample more than three polls old is no longer the latest.
	stale := s.a.cfg.Clock.Now().Add(-3 * s.a.cfg.UsagePoll)
	if v, ok := s.a.usages.view(uid, stale); ok {
		for _, p := range v.points {
			res.Points = append(res.Points, usagePoint(p))
		}
		if v.latest != nil {
			res.Latest = usagePoint(*v.latest)
		}
	}
	// Read as asked: the squeeze changes it every few seconds.
	if b, err := s.a.cfg.Drivers.Hypervisor.Balloon(ctx, uid); err == nil {
		res.BalloonBytes = &b.Actual
	} else {
		s.a.cfg.Log.Debug("reading the machine's balloon", "machine_uid", uid, "error", err)
	}
	if vm.Pool != "" {
		res.CpuPoolSlowed, res.CpuPoolMilliCpu = s.a.cpuPoolAnswer(vm.Pool)
	}
	if c, ok := s.a.credits.view(uid, s.a.cfg.UsagePoll); ok {
		res.CpuBaseline, res.CpuCredits, res.CpuCreditCap, res.CpuHeld = &c.baseline, &c.balance, &c.limit, &c.held
	}
	return connect.NewResponse(res), nil
}

func usagePoint(s usageSample) *nodev1.UsagePoint {
	p := &nodev1.UsagePoint{Time: timestamppb.New(s.at), Cpu: s.cpu}
	if s.hasMemory {
		p.MemoryBytes = &s.memory
	}
	return p
}
