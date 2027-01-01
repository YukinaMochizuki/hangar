package node

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/conditions"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// Drivers are the host as the agent sees it.
type Drivers struct {
	Images     driver.Images
	DiskImages driver.DiskImages
	Storage    driver.Storage
	// Converter converts files uploaded for CustomImages; nil takes none.
	Converter  driver.Converter
	Network    driver.Network
	Hypervisor driver.Hypervisor
	Guest      driver.Guest
	// Devices finds the host's PCI devices VMs may be given; nil offers
	// none.
	Devices driver.HostDevices
}

// stuck is a step the machine cannot get past yet, said the way its owner
// shows it. The reconcile is retried.
type stuck struct {
	reason string
	err    error
}

func (s *stuck) Error() string { return s.reason + ": " + s.err.Error() }
func (s *stuck) Unwrap() error { return s.err }

func blocked(reason string, err error) error { return &stuck{reason, err} }

// reconcileMachine brings the host in line with one machine placed on this
// node. Anything left on the host by machines that are gone is the sweep's.
func (a *Agent) reconcileMachine(ctx context.Context, k controller.Key) (err error) {
	a.host.Lock()
	defer a.host.Unlock()
	m, err := a.getMachine(ctx, k)
	if err != nil {
		return err
	}
	if m == nil || m.GetSpec().GetNode() != a.cfg.Name {
		for uid, s := range a.memoryShares {
			if s.key == k {
				a.trackMemory(uid, nil)
			}
		}
		return a.forgetCredits(ctx, k)
	}
	// Before anything starts its VM, which starts held to its baseline
	// while its credits say so.
	a.credits.track(m, a.cfg.Clock.Now())
	uid := m.GetMetadata().GetUid()
	if m.GetSpec().GetFileShareServer() != nil {
		// Moved, it is in its new project's networks before anything is
		// cut, as on its release.
		a.revoking.follow(uid, serverNets(m))
	}
	share := wantedShare(m)
	was, tracked := a.memoryShares[uid]
	cpuPooled := (tracked && was.cpuPool != nil) || (share != nil && share.cpuPool != nil)
	a.trackMemory(uid, share)
	if a.stops.running[uid] {
		// Its stop's success, or its own retry, checks it again.
		return stopping(uid)
	}
	defer delete(a.stops.ended, uid)
	defer func() {
		if err == nil {
			// What it needed is done: a later stop is no retry.
			delete(a.stops.failed, uid)
		}
	}()
	if m.GetMetadata().GetDeleteTime() != nil {
		return a.release(ctx, m)
	}
	if m.GetSpec().GetContainer() != nil {
		a.usages.own(uid, k.Project, a.cfg.Clock.Now()) // its root disk
	}
	vm, err := a.vmOf(ctx, m.GetMetadata().GetUid())
	if err != nil {
		return err
	}
	applied := m.GetStatus().GetObservedGeneration() == m.GetMetadata().GetGeneration()
	epoch := a.netEpoch.Load()
	var report *observation
	letGo := a.letGoOfIPv6(ctx, m)
	switch {
	case m.GetSpec().GetRunState() == computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED:
		// Stopping needs no image; of the network, it only gives up the
		// interfaces on networks the machine left. That and letting go of
		// an address are tried again, the machine stopped all the same.
		report, err = a.stop(ctx, uid, vm)
		if err == nil {
			err = a.leaveOldNetworks(ctx, m)
		}
		err = cmp.Or(err, letGo)
		delete(a.growWatches, uid)
		delete(a.tailnets, uid)
		delete(a.secretGuests, uid)
	case letGo != nil:
		// Stuck, as a step of converging is.
		err = blocked(computeapi.ReasonNetworkFailed, letGo)
	default:
		// Converging makes every interface the machine has.
		delete(a.rejoining, uid)
		report, err = a.converge(ctx, m, vm, epoch)
		if err == nil && share != nil && report != nil && report.phase == computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING {
			a.applyMemoryShare(ctx, uid, *share)
		}
		if report != nil && report.phase == computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING && !creditTermsOf(m).burstable() {
			// Whatever its unit was left held to, as by a baseline raised
			// to 100 while the agent was down, which leaves it no ledger.
			a.liftCPULimit(ctx, uid)
		}
		if cpuPooled && err == nil {
			// A changed CPU pool holds at once, not at the squeeze's next look.
			a.applyCPUPools(ctx)
		}
	}
	var s *stuck
	if errors.As(err, &s) {
		// The VM as the failed step left it.
		if vm, err2 := a.vmOf(ctx, m.GetMetadata().GetUid()); err2 == nil {
			// The host runs the current spec; a step the agent could not
			// check again does not change that, so the status stands,
			// unless the networking failing to be checked has changed
			// since it was last found whole.
			netSuspect := (s.reason == computeapi.ReasonNetworkFailed || s.reason == computeapi.ReasonNetworkNotReady) &&
				a.netChecked[m.GetMetadata().GetUid()] != epoch
			if applied && vm != nil && vm.State == driver.VMRunning && !netSuspect {
				return err
			}
			report = notReady(phaseOf(vm), s.reason, s.err.Error())
		}
	}
	if report != nil {
		if c := a.tailnetCondition(m, report); c != nil {
			report.conds = append(report.conds, c)
		}
		report.conds = append(report.conds, a.memoryConditions(uid, vm)...)
		report.secrets = a.secretsStatus(m, report)
		if werr := a.writeStatus(ctx, m, report); werr != nil {
			return werr
		}
	}
	return err
}

// observation is what the node reports about a machine.
type observation struct {
	phase computev1alpha1.MachinePhase
	// conds are the node's conditions, each replacing its type's.
	conds []*metav1.Condition
	// image and digest are the reference the root disk was built from and
	// what it resolved to.
	image, digest string
	started       *timestamppb.Timestamp
	// applied says the host runs the machine's current generation, as far
	// as it ever will: running, stopped or exited.
	applied bool
	// diskNeeded is the status.disk_needed it asks; empty for none.
	diskNeeded string
	// secrets is the status.secrets it says: what a running container's
	// guest holds of its Secrets.
	secrets []*computev1alpha1.ContainerSecretStatus
}

func notReady(phase computev1alpha1.MachinePhase, reason, msg string) *observation {
	return &observation{phase: phase, conds: []*metav1.Condition{{
		Type: computeapi.MachineReady, Status: metav1.ConditionStatus_CONDITION_STATUS_FALSE, Reason: reason, Message: msg,
	}}}
}

// phaseOf is the phase of a machine whose VM is vm, nil if it has none.
func phaseOf(vm *driver.VM) computev1alpha1.MachinePhase {
	switch {
	case vm == nil:
		return computev1alpha1.MachinePhase_MACHINE_PHASE_CREATING
	case vm.State == driver.VMRunning:
		return computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING
	case vm.ExitCode == 0:
		return computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED
	}
	return computev1alpha1.MachinePhase_MACHINE_PHASE_FAILED
}

// exited reports a VM its restart policy keeps down.
func exited(vm *driver.VM) *observation {
	obs := notReady(phaseOf(vm), computeapi.ReasonExited, fmt.Sprintf("the container exited with code %d", vm.ExitCode))
	if vm.OOMKilled {
		obs = notReady(phaseOf(vm), computeapi.ReasonOutOfMemory, outOfMemory(vm))
	}
	obs.applied = true
	return obs
}

// outOfMemory is the message of a machine whose VM, vm, the host killed
// whole, its memory pool out of memory.
func outOfMemory(vm *driver.VM) string {
	return "the machine was killed: " + poolSharers(vm) + " on the node ran out of the memory they share"
}

// poolSharers names who shares the memory pool vm started in.
func poolSharers(vm *driver.VM) string {
	if vm != nil && vm.Pool == driver.HostPool {
		return "the burstable machines"
	}
	return "its tenant's machines"
}

func (a *Agent) vmOf(ctx context.Context, uid string) (*driver.VM, error) {
	vms, err := a.cfg.Drivers.Hypervisor.VMs(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing VMs: %w", err)
	}
	if i := slices.IndexFunc(vms, func(v driver.VM) bool { return v.MachineUID == uid }); i >= 0 {
		return &vms[i], nil
	}
	return nil, nil
}

// stop stops the machine's VM, keeping its disk and interfaces.
func (a *Agent) stop(ctx context.Context, uid string, vm *driver.VM) (*observation, error) {
	if vm != nil {
		if err := a.stopVM(ctx, vm.MachineUID); err != nil {
			return nil, err
		}
	}
	// The stop removed its TPM key, unless the agent died between the two,
	// as it may have before this reconcile.
	if err := a.cfg.Drivers.Hypervisor.RemoveTPMKey(ctx, uid); err != nil {
		return nil, err
	}
	obs := notReady(computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, computeapi.ReasonStopped, "the machine is stopped")
	obs.applied = true
	return obs, nil
}

// leaveOldNetworks removes stopped machine m's interfaces that are on a
// network its spec no longer puts them on, and keeps the others
// (docs/decisions/project-move.md).
func (a *Agent) leaveOldNetworks(ctx context.Context, m *computev1alpha1.Machine) error {
	uid := m.GetMetadata().GetUid()
	d := a.cfg.Drivers
	all, err := d.Network.Interfaces(ctx)
	if err != nil {
		return err
	}
	var have []driver.Interface
	for _, i := range all {
		if i.MachineUID == uid {
			have = append(have, i)
		}
	}
	pending := a.rejoining[uid]
	if len(have) == 0 && len(pending) == 0 {
		return nil
	}
	// The network uid each interface of the spec is on.
	on := map[string]string{}
	for _, nic := range m.GetSpec().GetInterfaces() {
		n, err := a.getNetwork(ctx, m.GetMetadata().GetProject(), nic.GetNetwork())
		var s *stuck
		if errors.As(err, &s) {
			// It does not exist: no interface is on it.
			continue
		}
		if err != nil {
			return err
		}
		on[nic.GetName()] = n.GetMetadata().GetUid()
	}
	stays := func(i driver.Interface) bool { return on[i.Name] == i.NetworkUID }
	left := slices.ContainsFunc(have, func(i driver.Interface) bool { return !stays(i) })
	if !left && len(pending) == 0 {
		return nil
	}
	// What it keeps, as the host held it: what it has, and what an earlier
	// reconcile removed with the rest and could not make again.
	var keep []driver.Interface
	for _, i := range append(slices.Clone(have), pending...) {
		if stays(i) && !slices.ContainsFunc(keep, func(k driver.Interface) bool { return k.Name == i.Name }) {
			keep = append(keep, i)
		}
	}
	a.rejoining[uid] = keep
	if left {
		// The driver removes a machine's interfaces only all at once.
		if err := d.Network.DeleteInterfaces(ctx, uid); err != nil {
			return err
		}
	}
	for _, k := range keep {
		if _, err := d.Network.EnsureInterface(ctx, k); err != nil {
			return err
		}
	}
	delete(a.rejoining, uid)
	return nil
}

// converge makes the host run m as specified and says what it then runs.
// epoch is the network driver's change count when the reconcile began.
func (a *Agent) converge(ctx context.Context, m *computev1alpha1.Machine, vm *driver.VM, epoch int64) (*observation, error) {
	vcpus, memoryMiB, err := vmSize(m.GetSpec().GetResources())
	if err != nil {
		return nil, a.refuse(ctx, vm, err)
	}
	if m.GetSpec().GetFirmware() != nil {
		return a.convergeFirmware(ctx, m, vm, epoch, vcpus, memoryMiB)
	}
	if m.GetSpec().GetFileShareServer() != nil {
		return a.convergeShareServer(ctx, m, vm, epoch, vcpus, memoryMiB)
	}
	uid := m.GetMetadata().GetUid()
	d := a.cfg.Drivers
	boot := m.GetSpec().GetContainer()
	if boot == nil {
		return notReady(computev1alpha1.MachinePhase_MACHINE_PHASE_FAILED, computeapi.ReasonBootFailed,
			"the machine has no boot source this node knows"), nil
	}
	// A spec the node cannot boot as it stands, such as one mounting a
	// file share whose server has no address yet, is refused before
	// anything is prepared for it: it never boots without its volumes.
	mnts, err := a.mounts(ctx, m)
	var no *unbootable
	switch {
	case errors.As(err, &no):
		return nil, a.refuse(ctx, vm, no.err)
	case err != nil:
		return nil, err // the API could not be read: what runs keeps running
	}

	// A reference is resolved once, so a tag moving upstream never rebuilds
	// a container's disk; only naming another image does. The image is
	// prepared off the host lock, so it never holds up other machines.
	pinned := ""
	if m.GetStatus().GetImage() == boot.GetImage() {
		pinned = m.GetStatus().GetImageDigest()
	}
	creds, own := driver.Credentials(driver.Anonymous), false
	if len(boot.GetImagePullSecrets()) > 0 {
		creds, own = a.pullCredentials(m), true
	}
	digest, image, ready, err := a.puller.get(uid, boot.GetImage(), pinned, creds, own)
	if err != nil {
		return nil, err // stuck, saying on which step
	}
	if !ready {
		waiting := fmt.Errorf("%w: machine %s's image %s", controller.ErrWaiting, uid, boot.GetImage())
		if vm != nil && m.GetStatus().GetObservedGeneration() == m.GetMetadata().GetGeneration() {
			// The VM is of the current spec, as after the agent restarts:
			// the image is only being checked again.
			return nil, waiting
		}
		return notReady(phaseOf(vm), computeapi.ReasonPulling, "pulling "+boot.GetImage()), waiting
	}
	bases, err := d.Storage.Bases(ctx)
	if err != nil {
		return nil, blocked(computeapi.ReasonDiskFailed, err)
	}
	if !slices.ContainsFunc(bases, func(b driver.Base) bool { return b.Digest == digest }) {
		// Gone since it was made: make it again.
		a.puller.forget(digest)
		return notReady(phaseOf(vm), computeapi.ReasonPulling, "pulling "+boot.GetImage()),
			fmt.Errorf("%w: machine %s's image %s, made again", controller.ErrWaiting, uid, boot.GetImage())
	}

	// A root disk of another image is rebuilt: the container's disk lives
	// with it, but only as long as its image.
	roots, err := d.Storage.Roots(ctx)
	if err != nil {
		return nil, blocked(computeapi.ReasonDiskFailed, err)
	}
	if i := slices.IndexFunc(roots, func(r driver.Disk) bool { return r.MachineUID == uid }); i >= 0 && roots[i].Digest != digest {
		if vm != nil {
			if err := a.stopVM(ctx, uid); err != nil {
				return nil, err
			}
		}
		vm = nil
		if err := d.Storage.DeleteRoot(ctx, uid); err != nil {
			return nil, blocked(computeapi.ReasonDiskFailed, err)
		}
	}
	size, err := diskSize(m.GetSpec().GetResources())
	if err != nil {
		return nil, blocked(computeapi.ReasonDiskFailed, err)
	}
	root, err := d.Storage.EnsureRoot(ctx, uid, digest, size)
	var small *driver.DiskTooSmallError
	switch {
	case errors.As(err, &small):
		need, ok := neededDisk(m.GetSpec().GetResources(), small.Need)
		if !ok {
			return nil, blocked(computeapi.ReasonDiskTooSmall, err)
		}
		// Its owner grants the size, within quota, into the machine's
		// resources.disk, whose change brings the machine back here.
		obs := notReady(phaseOf(vm), computeapi.ReasonDiskGrowing,
			fmt.Sprintf("the root disk waits to be granted %s, which its image needs", need))
		obs.diskNeeded = need
		return obs, fmt.Errorf("%w: machine %s's root disk, to be granted %s", controller.ErrWaiting, uid, need)
	case errors.Is(err, driver.ErrDiskTooSmall):
		return nil, blocked(computeapi.ReasonDiskTooSmall, err)
	case err != nil:
		return nil, blocked(computeapi.ReasonDiskFailed, err)
	}

	vols, disks, err := a.volumes(ctx, m)
	if err != nil {
		return nil, err
	}
	want, err := a.interfaces(ctx, m)
	if err != nil {
		return nil, err
	}
	ifaces, vm, pending, err := a.ensureInterfaces(ctx, uid, want, vm, true)
	if err != nil {
		return nil, err
	}
	a.netChecked[uid] = epoch

	nameservers, search := guestDNS(m.GetMetadata().GetProject(), ifaces)
	spec := driver.VMSpec{
		MachineUID:  uid,
		Machine:     m.GetMetadata().GetProject() + "/" + m.GetMetadata().GetName(),
		VCPUs:       vcpus,
		MemoryMiB:   memoryMiB,
		Root:        root,
		Disks:       vols,
		Interfaces:  ifaces,
		Nameservers: nameservers,
		Search:      search,
		Run:         runSpec(boot, image),
		Mounts:      mnts,
		Restart:     restartPolicy(m.GetSpec().GetRestartPolicy()),
		Tailscale:   tailscaleSpec(m),
		SecretFiles: secretFiles(boot),
		SecretEnv:   secretEnv(boot),
	}
	if spec, err = withMemoryShare(spec, m); err != nil {
		return nil, err
	}
	spec.CPULimit = a.credits.startLimit(uid, a.cfg.UsagePoll)
	// Its one mount of each share fails the boot if the share's server does
	// not serve it yet: a boot the node starts waits, its VM of an earlier
	// spec running on. A boot of the VM's own restart policy is not gated:
	// its mount may fail, and the policy tries it again.
	if vm == nil || !spec.Runs(*vm) {
		why, err := a.sharesServe(ctx, m, mnts)
		switch {
		case err != nil:
			return nil, err
		case why != "":
			a.waitForShares(controller.Key{Project: m.GetMetadata().GetProject(), Name: m.GetMetadata().GetName()})
			return notReady(phaseOf(vm), computeapi.ReasonFileShareNotReady, why),
				fmt.Errorf("%w: machine %s: %s", controller.ErrWaiting, spec.Machine, why)
		}
	}
	obs, err := a.ensureVM(ctx, spec, vm)
	if spec.NamesSecrets() && obs != nil && obs.phase == computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING && obs.started != nil &&
		conditions.IsTrue(obs.conds, computeapi.MachineReady) {
		obs, err = a.ensureGuestSecrets(ctx, m, spec, obs, err)
	}
	if obs != nil {
		obs.image, obs.digest = boot.GetImage(), digest
		if obs.phase == computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING && obs.started != nil {
			obs.conds = append(obs.conds, a.growthConditions(m, obs.started.AsTime())...)
		}
	}
	a.watchGrowth(m, spec, disks, obs)
	a.watchTailnet(m, spec, obs)
	return obs, cmp.Or(err, pending)
}

// refuse reports a spec the node will not boot as it stands, such as a
// container's mounting a file share whose server has no address yet, once
// vm, the VM of an earlier spec if any, is stopped. A spec that may still
// boot, once an image is pulled or a disk made, keeps the VM it replaces
// running meanwhile.
func (a *Agent) refuse(ctx context.Context, vm *driver.VM, why error) error {
	if vm != nil {
		if err := a.stopVM(ctx, vm.MachineUID); err != nil {
			return err
		}
	}
	return blocked(computeapi.ReasonBootFailed, why)
}

// interfaces works out the host side of each of m's interfaces, making
// their networks on the way.
func (a *Agent) interfaces(ctx context.Context, m *computev1alpha1.Machine) ([]driver.Interface, error) {
	var out []driver.Interface
	for _, nic := range m.GetSpec().GetInterfaces() {
		n, err := a.getNetwork(ctx, m.GetMetadata().GetProject(), nic.GetNetwork())
		if err != nil {
			return nil, err
		}
		cidr, err1 := netip.ParsePrefix(n.GetSpec().GetIpv4Cidr())
		transit, err2 := netip.ParsePrefix(n.GetStatus().GetTransitIpv4())
		addr, err3 := netip.ParsePrefix(nic.GetIpv4())
		if n.GetMetadata().GetUid() == "" || err1 != nil || err2 != nil || err3 != nil {
			return nil, blocked(computeapi.ReasonNetworkNotReady, fmt.Errorf(
				"network %s or interface %s has no address yet", nic.GetNetwork(), nic.GetName()))
		}
		spec := driver.NetworkSpec{UID: n.GetMetadata().GetUid(), CIDR: cidr, Transit: transit,
			Routed: n.GetSpec().GetRouting() == networkv1alpha1.NetworkRouting_NETWORK_ROUTING_ROUTED}
		if err := a.cfg.Drivers.Network.EnsureNetwork(ctx, spec); err != nil {
			return nil, blocked(computeapi.ReasonNetworkFailed, err)
		}
		i := driver.Interface{
			MachineUID: m.GetMetadata().GetUid(),
			Name:       nic.GetName(),
			NetworkUID: spec.UID,
			MAC:        mac(m.GetMetadata().GetUid(), nic.GetName()),
			Address:    addr,
			Gateway:    cidr.Addr().Next(),
		}
		// One of another prefix, assigned before the host's changed, waits
		// for the apiserver to follow.
		if v6, ok := ipv6Of(nic); ok && a.cfg.IPv6Prefix.Contains(v6) {
			i.IPv6 = v6
		}
		out = append(out, i)
	}
	return out, nil
}

// letGoOfIPv6 changes in place each of a machine's interfaces on the host
// that holds an IPv6 address its spec no longer gives it, as when an Address
// moved away, before anything its reconcile may wait on, such as its image:
// the interface the address moves to takes it only once this one has let go
// (ensureInterfaces). One whose new address another still holds has none
// meanwhile.
func (a *Agent) letGoOfIPv6(ctx context.Context, m *computev1alpha1.Machine) error {
	uid := m.GetMetadata().GetUid()
	d := a.cfg.Drivers
	all, err := d.Network.Interfaces(ctx)
	if err != nil {
		return err
	}
	held := map[netip.Addr]bool{}
	for _, i := range all {
		if i.MachineUID != uid && i.IPv6.IsValid() {
			held[i.IPv6] = true
		}
	}
	for _, h := range all {
		if h.MachineUID != uid || !h.IPv6.IsValid() {
			continue
		}
		var want netip.Addr
		for _, nic := range m.GetSpec().GetInterfaces() {
			if v6, ok := ipv6Of(nic); ok && nic.GetName() == h.Name && a.cfg.IPv6Prefix.Contains(v6) && !held[v6] {
				want = v6
			}
		}
		if want == h.IPv6 {
			continue
		}
		h.IPv6 = want
		if _, err := d.Network.EnsureInterface(ctx, h); err != nil {
			return err
		}
	}
	return nil
}

// ensureInterfaces makes the host hold exactly want for the machine and
// returns them as made, with the VM as left. A running VM holds its taps, so
// it is stopped first when one is changed, taken away or gone from the host.
//
// With liveIPv6, as for a guest that learns its IPv6 address by DHCPv6, an
// interface whose IPv6 address alone changed is changed in place, its tap
// and the VM holding it kept.
//
// An IPv6 address another machine's interface on the host still holds, as
// one an Address moves from it before that machine has let go, is left out
// of the interface made: pending says what is waited on, and the rest
// goes on.
func (a *Agent) ensureInterfaces(ctx context.Context, uid string, want []driver.Interface, vm *driver.VM, liveIPv6 bool) (made []driver.Interface, _ *driver.VM, pending, err error) {
	d := a.cfg.Drivers
	all, err := d.Network.Interfaces(ctx)
	if err != nil {
		return nil, vm, nil, blocked(computeapi.ReasonNetworkFailed, err)
	}
	var have []driver.Interface
	held := map[netip.Addr]driver.Interface{}
	for _, i := range all {
		if i.MachineUID == uid {
			have = append(have, i)
		} else if i.IPv6.IsValid() {
			held[i.IPv6] = i
		}
	}
	want = slices.Clone(want)
	for n, w := range want {
		if o, ok := held[w.IPv6]; ok && w.IPv6.IsValid() {
			pending = errors.Join(pending, fmt.Errorf("%w: machine %s's %s: %s is still machine %s's %s's",
				controller.ErrWaiting, uid, w.Name, w.IPv6, o.MachineUID, o.Name))
			want[n].IPv6 = netip.Addr{}
		}
	}
	same := sameInterface
	if liveIPv6 {
		same = func(a, b driver.Interface) bool {
			a.IPv6, b.IPv6 = netip.Addr{}, netip.Addr{}
			return sameInterface(a, b)
		}
	}
	stale := slices.ContainsFunc(have, func(h driver.Interface) bool {
		return !slices.ContainsFunc(want, func(w driver.Interface) bool { return same(h, w) })
	})
	missing := slices.ContainsFunc(want, func(w driver.Interface) bool {
		return !slices.ContainsFunc(have, func(h driver.Interface) bool { return same(h, w) })
	})
	if vm != nil && vm.State == driver.VMRunning && (stale || missing) {
		if err := a.stopVM(ctx, uid); err != nil {
			return nil, vm, nil, err
		}
		vm = nil
	}
	if stale {
		if err := d.Network.DeleteInterfaces(ctx, uid); err != nil {
			return nil, vm, nil, blocked(computeapi.ReasonNetworkFailed, err)
		}
	}
	made = make([]driver.Interface, 0, len(want))
	for _, w := range want {
		i, err := d.Network.EnsureInterface(ctx, w)
		if err != nil {
			return nil, vm, nil, blocked(computeapi.ReasonNetworkFailed, err)
		}
		made = append(made, i)
	}
	return made, vm, pending, nil
}

// sameInterface compares interfaces by what the agent asks for; the device
// is the driver's choice.
func sameInterface(a, b driver.Interface) bool {
	a.Device, b.Device = "", ""
	return a == b
}

// guestTimeout bounds asking a guest agent whether it answers, which happens
// under the host lock until the guest once does not answer in time.
const guestTimeout = 2 * time.Second

// ensureVM runs the VM as specified, starting it again if it runs anything
// else, and says how it runs.
func (a *Agent) ensureVM(ctx context.Context, spec driver.VMSpec, vm *driver.VM) (*observation, error) {
	d := a.cfg.Drivers
	// One an older node started has the hash it gave (driver.VMSpec.Runs):
	// an upgrade restarts nothing.
	vm, obs, err := a.gateStart(ctx, &spec, vm)
	if err != nil {
		return obs, err
	}
	if vm == nil {
		err := d.Hypervisor.Start(ctx, spec)
		a.gate.started(spec.MachineUID)
		if err != nil {
			return nil, blocked(computeapi.ReasonBootFailed, err)
		}
		a.forgetGuest(spec.MachineUID)
		if srv := spec.FileShareServer; srv != nil {
			// Started with a boot disk holding its export.
			a.bootExported[spec.MachineUID] = srv.Export
		}
		return notReady(computev1alpha1.MachinePhase_MACHINE_PHASE_CREATING, computeapi.ReasonBooting, "the VM is starting"),
			fmt.Errorf("%w: machine %s booting", controller.ErrWaiting, spec.Machine)
	}
	// A server's boot disk follows its export before anything waits on its
	// guest: it matters most while the server is down.
	var bootErr error
	if spec.FileShareServer != nil {
		bootErr = a.ensureBootExport(ctx, spec)
	}
	if vm.State == driver.VMExited {
		return exited(vm), bootErr
	}
	if err := a.guestReady(ctx, spec.MachineUID); err != nil {
		return notReady(computev1alpha1.MachinePhase_MACHINE_PHASE_CREATING, computeapi.ReasonBooting, err.Error()),
			errors.Join(fmt.Errorf("%w: machine %s's guest agent: %w", controller.ErrWaiting, spec.Machine, err), bootErr)
	}
	running := &observation{
		phase: computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING,
		conds: []*metav1.Condition{{
			Type: computeapi.MachineReady, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: computeapi.ReasonRunning,
		}},
		started: timestamppb.New(vm.Started),
		applied: true,
	}
	if spec.FileShareServer != nil {
		obs, err := a.ensureExport(ctx, spec, vm, running)
		if err == nil && bootErr != nil {
			obs = notReady(computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, computeapi.ReasonExportFailed,
				"the server serves its export, but its boot disk did not take it, so a restart would serve an older one: "+bootErr.Error())
			obs.started = running.started
		}
		return obs, errors.Join(err, bootErr)
	}
	restarted, err := a.ensureGuestIPv6(ctx, spec, vm)
	if !restarted {
		err = errors.Join(err, a.ensureDiskSizes(ctx, spec, vm), a.ensureGuestTailnet(ctx, spec, vm))
	}
	switch {
	case restarted:
		return notReady(computev1alpha1.MachinePhase_MACHINE_PHASE_CREATING, computeapi.ReasonBooting, "the VM is starting again with its IPv6 address"),
			errors.Join(fmt.Errorf("%w: machine %s booting", controller.ErrWaiting, spec.Machine), err)
	case err != nil:
		// It runs all the same; telling it is tried again.
		return running, fmt.Errorf("%w: machine %s: %w", controller.ErrWaiting, spec.Machine, err)
	}
	return running, nil
}

// toldIPv6 is what a container's guest was told of its public IPv6 in one
// boot.
type toldIPv6 struct {
	boot   time.Time
	ifaces []driver.GuestIPv6
}

// ensureGuestIPv6 tells a running container's guest its interfaces' public
// IPv6: on the agent's first sight of each boot, since what the guest holds
// then is the agent's to know only by telling it, and when spec's change,
// as when an Address moved to or from it. A guest that cannot be told,
// started before it could, is left as it is if its boot disk gave it
// spec's, and otherwise stopped, to start again from a boot disk with them;
// restarted says so.
func (a *Agent) ensureGuestIPv6(ctx context.Context, spec driver.VMSpec, vm *driver.VM) (restarted bool, err error) {
	uid := spec.MachineUID
	want := driver.GuestIPv6Of(spec.Interfaces)
	if told, ok := a.told[uid]; ok && told.boot.Equal(vm.Started) && slices.Equal(told.ifaces, want) {
		return false, nil
	}
	gctx, cancel := context.WithTimeout(ctx, guestTimeout)
	err = a.cfg.Drivers.Guest.SetIPv6(gctx, uid, want)
	cancel()
	if errors.Is(err, driver.ErrGuestCannot) {
		if slices.Equal(driver.GuestIPv6Of(vm.Interfaces), want) {
			a.told[uid] = toldIPv6{boot: vm.Started, ifaces: want}
			return false, nil
		}
		a.cfg.Log.Warn("the machine's guest cannot change its IPv6 address while it runs, as one started before it could; starting it again with the address",
			"machine", spec.Machine, "machine_uid", uid)
		delete(a.told, uid)
		// The reconcile's context: the stop outlives the guest's timeout.
		return true, a.stopVM(ctx, uid)
	}
	if err != nil {
		delete(a.told, uid)
		return false, fmt.Errorf("telling the guest its IPv6 address: %w", err)
	}
	a.told[uid] = toldIPv6{boot: vm.Started, ifaces: want}
	return false, nil
}

// release takes a deleted machine off the host and says so, only once
// nothing of it is left.
func (a *Agent) release(ctx context.Context, m *computev1alpha1.Machine) error {
	if conditions.IsTrue(m.GetStatus().GetConditions(), computeapi.MachineReleased) {
		return nil
	}
	uid := m.GetMetadata().GetUid()
	d := a.cfg.Drivers
	delete(a.rejoining, uid)
	vm, err := a.vmOf(ctx, uid)
	if err != nil {
		return err
	}
	// A VM not listed has nothing to stop; DeleteLogs removes what is left
	// of it.
	if vm != nil {
		if err := a.stopVM(ctx, uid); err != nil {
			return err
		}
	}
	if err := d.Hypervisor.DeleteLogs(ctx, uid); err != nil {
		return err
	}
	if err := d.Hypervisor.RemoveTPMKey(ctx, uid); err != nil {
		return err
	}
	if err := d.Network.DeleteInterfaces(ctx, uid); err != nil {
		return err
	}
	if err := d.Storage.DeleteRoot(ctx, uid); err != nil {
		return err
	}
	a.puller.drop(uid)
	delete(a.netChecked, uid)
	delete(a.told, uid)
	a.forgetGrowth(uid)
	delete(a.tailnets, uid)
	delete(a.toldTailnets, uid)
	delete(a.secretGuests, uid)
	delete(a.exported, uid)
	delete(a.bootExported, uid)
	a.requeueNetworksOf(a.revoking.forget(uid))
	a.forgetGuest(uid)
	obs := notReady(computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, computeapi.ReasonStopped, "the machine was deleted")
	obs.conds = append(obs.conds, &metav1.Condition{
		Type: computeapi.MachineReleased, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: "Cleaned",
		Message: "the VM, its log, its disk and its interfaces are gone from the host",
	})
	return a.writeStatus(ctx, m, obs)
}

// writeStatus records obs on m as read, keeping what others own (the
// scheduler's condition), and writes nothing if nothing changed. The write
// is conditional on m's resource version.
func (a *Agent) writeStatus(ctx context.Context, m *computev1alpha1.Machine, obs *observation) error {
	gen := m.GetMetadata().GetGeneration()
	status := &computev1alpha1.MachineStatus{}
	if m.GetStatus() != nil {
		status = proto.Clone(m.GetStatus()).(*computev1alpha1.MachineStatus)
	}
	status.Phase = obs.phase
	if obs.digest != "" {
		status.Image, status.ImageDigest = obs.image, obs.digest
	}
	if obs.started != nil {
		status.BootTime = obs.started
	}
	if obs.applied {
		status.ObservedGeneration = gen
	}
	status.DiskNeeded = obs.diskNeeded
	status.Secrets = obs.secrets
	if obs.diskNeeded != "" {
		// What the poll asked was of a root disk now gone: the one to be
		// made asks nothing until it is polled.
		status.DiskWanted = ""
	}
	for _, c := range obs.conds {
		c = proto.Clone(c).(*metav1.Condition)
		c.ObservedGeneration = gen
		status.Conditions = conditions.Set(status.GetConditions(), c, a.cfg.Clock.Now())
	}
	if tailscaleSpec(m) == nil {
		status.Conditions = slices.DeleteFunc(status.Conditions, func(c *metav1.Condition) bool { return c.GetType() == computeapi.TailnetJoined })
	}
	if !slices.ContainsFunc(obs.conds, func(c *metav1.Condition) bool { return c.GetType() == computeapi.MachineBalloonResponsive }) {
		status.Conditions = slices.DeleteFunc(status.Conditions, func(c *metav1.Condition) bool { return c.GetType() == computeapi.MachineBalloonResponsive })
	}
	if proto.Equal(status, m.GetStatus()) {
		return nil
	}
	rv := m.GetMetadata().GetResourceVersion()
	_, err := a.machines.UpdateMachineStatus(ctx, connect.NewRequest(&computev1alpha1.UpdateMachineStatusRequest{
		Project: m.GetMetadata().GetProject(), Name: m.GetMetadata().GetName(), Status: status, ExpectedResourceVersion: &rv,
	}))
	return a.metrics.statusWritten(err)
}

func (a *Agent) getMachine(ctx context.Context, k controller.Key) (*computev1alpha1.Machine, error) {
	res, err := a.machines.GetMachine(ctx, connect.NewRequest(&computev1alpha1.GetMachineRequest{Project: k.Project, Name: k.Name}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return res.Msg.GetMachine(), nil
}

func (a *Agent) getNetwork(ctx context.Context, project, name string) (*networkv1alpha1.Network, error) {
	res, err := a.networks.GetNetwork(ctx, connect.NewRequest(&networkv1alpha1.GetNetworkRequest{Project: project, Name: name}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, blocked(computeapi.ReasonNetworkNotReady, fmt.Errorf("network %s does not exist", name))
	}
	if err != nil {
		return nil, err
	}
	return res.Msg.GetNetwork(), nil
}

// runSpec is what the guest runs: the container's command and arguments
// where given, the image's otherwise. As in Kubernetes, a command given
// without arguments drops the image's arguments too.
func runSpec(boot *computev1alpha1.ContainerBoot, image driver.ImageConfig) driver.RunSpec {
	command, args := image.Entrypoint, image.Cmd
	if len(boot.GetCommand()) > 0 {
		command, args = boot.GetCommand(), nil
	}
	if len(boot.GetArgs()) > 0 {
		args = boot.GetArgs()
	}
	env := slices.Clone(image.Env)
	for _, e := range boot.GetEnv() {
		if e.GetValueFrom() != nil {
			// Its value is the guest's to set, from a Secret: never here,
			// which the boot disk holds, and not the image's either.
			env = withoutEnv(env, e.GetName())
			continue
		}
		env = withEnv(env, e.GetName(), e.GetValue())
	}
	return driver.RunSpec{
		Command:    append(slices.Clone(command), args...),
		Env:        env,
		WorkingDir: image.WorkingDir,
		User:       image.User,
	}
}

// unbootable is why the node will not boot a spec as it stands, as mounts
// finds it, for refuse.
type unbootable struct{ err error }

func (u *unbootable) Error() string { return u.err.Error() }
func (u *unbootable) Unwrap() error { return u.err }

// mounts are the volumes a container machine's guest mounts: a disk by its
// index in the machine's disks, in the order volumes ensures them, and a
// file share by its server's address (shareMount). A volume of a disk the
// machine does not list, or a share it cannot mount yet, holds it up: it
// would run without it.
func (a *Agent) mounts(ctx context.Context, m *computev1alpha1.Machine) ([]driver.Mount, error) {
	spec := m.GetSpec()
	disks := computeapi.MachineDisks(spec)
	var out []driver.Mount
	for _, v := range spec.GetContainer().GetVolumes() {
		if v.GetFileShare() != "" {
			mnt, err := a.shareMount(ctx, m, v)
			if err != nil {
				return nil, err // unbootable, or the API not read
			}
			out = append(out, mnt)
			continue
		}
		i := slices.Index(disks, v.GetDisk())
		if i < 0 {
			return nil, &unbootable{fmt.Errorf("volume %s at %s is not one of the machine's disks", v.GetDisk(), v.GetTarget())}
		}
		out = append(out, driver.Mount{
			Disk: i, Name: v.GetDisk(), Target: v.GetTarget(),
			ReadOnly: v.GetReadOnly(), Nocopy: v.GetNocopy(), Subpath: v.GetSubpath(),
		})
	}
	return out, nil
}

// withEnv returns a copy of env, KEY=VALUE pairs, with name set to value.
func withEnv(env []string, name, value string) []string {
	return append(withoutEnv(env, name), name+"="+value)
}

// withoutEnv returns a copy of env, KEY=VALUE pairs, without name.
func withoutEnv(env []string, name string) []string {
	prefix := name + "="
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, prefix) })
}

func restartPolicy(p computev1alpha1.RestartPolicy) driver.RestartPolicy {
	switch p {
	case computev1alpha1.RestartPolicy_RESTART_POLICY_ON_FAILURE:
		return driver.RestartOnFailure
	case computev1alpha1.RestartPolicy_RESTART_POLICY_NEVER:
		return driver.RestartNever
	}
	return driver.RestartAlways
}

// mac derives a stable, locally administered unicast MAC for an interface.
func mac(machineUID, name string) string {
	sum := sha256.Sum256([]byte(machineUID + "/" + name))
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4])
}
