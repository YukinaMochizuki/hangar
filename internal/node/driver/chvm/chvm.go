// Package chvm is the Hypervisor driver for Cloud Hypervisor: each VM runs
// as a transient systemd unit, hangar-vm-<machine uid>.service, whose main
// process is the launcher (hangar-node vmm, Launcher), so the VM outlives
// the node agent and systemd restarts it as its restart policy says. Each
// VM has a directory, Dir/<machine uid>, with what the launcher runs (the
// spec file and the boot disk), its sockets, the record of how its last
// run ended, and its console logs. The driver keeps nothing in memory: it
// reads the units and the directories back. See
// docs/decisions/node-agent.md.
package chvm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	"golang.org/x/sys/unix"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/guest/bootdisk"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/chguest"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/hostpci"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/keylock"
)

// DefaultDir is where the VMs' directories are.
const DefaultDir = "/var/lib/hangar/vms"

// Config configures the driver.
type Config struct {
	// Dir holds a directory per VM. The driver owns it, and only it.
	Dir string
	// CloudHypervisor, Kernel and Initramfs are the paths of Cloud
	// Hypervisor and of the platform's guest kernel and initramfs; Cmdline
	// is the kernel's command line. A VM keeps those it was started with
	// until it is started again.
	CloudHypervisor, Kernel, Initramfs, Cmdline string
	// Launcher is the launcher's command line, to which the driver adds
	// --dir, --vm-user and the machine uid: hangar-node vmm. The launcher
	// and Cloud Hypervisor must be statically linked, at absolute paths:
	// each VM's unit has an empty root, into which only they, the kernel
	// and the initramfs are bound.
	Launcher []string
	// VMUsers are the ids the VMs run as, one each; zero means
	// DefaultVMUsers. No user or group of the host may have one, nor any
	// subordinate range overlap them, but deploy/host's for the VMs.
	VMUsers UserRange
	// StopGrace is how long a guest's process has between SIGTERM and
	// SIGKILL; zero means driver.StopGrace.
	StopGrace time.Duration
	// StopSlack is how much longer than StopGrace a guest has to power off
	// before its VM is killed; zero means DefaultStopSlack. A VM keeps
	// both as it was started with: its launcher gives its guest the same
	// when systemd stops it, as at host shutdown.
	StopSlack time.Duration
	// Firmware is what a VM that boots its own kernel (VMSpec.Firmware)
	// boots through: Cloud Hypervisor's EDK2 build, at an absolute path;
	// empty refuses such VMs. FirmwareStopGrace is how long such a guest
	// has to power off once its power button is pressed; zero means
	// DefaultFirmwareStopGrace.
	Firmware          string
	FirmwareStopGrace time.Duration
	// ConverterInitramfs is the converter initramfs, with hangar-init and
	// qemu-img, which converter VMs boot (Converter); empty takes no
	// uploads. ConverterRuntime bounds how long one converter VM runs, its
	// unit's RuntimeMaxSec, so one the agent lost track of ends; zero means
	// DefaultConverterRuntime.
	ConverterInitramfs string
	ConverterRuntime   time.Duration
	// TailscaleDisk is the platform's tailscale disk (guest/tailscale), an
	// ext4 image holding tailscaled and the CLI, which every container VM
	// gets read-only, after its volumes, so its guest can join a tailnet at
	// any time, and whose unit binds it read-only. Empty, or a file missing
	// as a VM starts, starts it without: its guest says it cannot join.
	TailscaleDisk string
	// Swtpm is the swtpm bundle TPM VMs' TPMs run from (deploy/swtpm), at
	// an absolute path: swtpm and its libraries, and the musl loader,
	// static, that runs it; every TPM VM's unit binds it read-only. Empty
	// refuses TPM VMs. TPMKeys is where each TPM VM's key is, the file
	// named by its machine uid, which its unit loads as a credential; empty
	// means DefaultTPMKeys.
	Swtpm, TPMKeys string
	// MachineCPUs are the CPUs the VMs may use, as MachineCPUs reads them;
	// none means every online CPU. New gives them to the VMs' slice, which a
	// VM running already is in only from its next start.
	MachineCPUs []int

	// systemd, guest and powerButton, if set, replace systemd over D-Bus,
	// the guests' agents and pressPowerButton, for tests.
	systemd     systemd
	guest       driver.Guest
	powerButton func(ctx context.Context, socket string) error
	// resizeDisk and deviceSize, if set, replace resizeDisk and blockSize,
	// for tests.
	resizeDisk func(ctx context.Context, socket, id string, size int64) error
	deviceSize func(path string) (int64, error)
	// logPoll, if set, is how often a followed log is checked for more.
	logPoll time.Duration
	// procUsers, if set, replaces listing the ids processes run as.
	procUsers func() (map[uint32]bool, error)
	// dynamicOK lets the launcher and Cloud Hypervisor be dynamically
	// linked, for tests whose units are fakes.
	dynamicOK bool
	// etc, if set, replaces /etc, where the host's users and groups are.
	etc string
	// sysfs, if set, replaces /sys, where the host's online CPUs and PCI
	// devices are, and vfio /dev/vfio.
	sysfs, vfio string
	// giveNode, if set, replaces giveNode, which a test that is not root
	// cannot do.
	giveNode func(path string, uid int) error
	// removeAll, if set, replaces os.RemoveAll in removeRuntime.
	removeAll func(string) error
	// giveFile, if set, replaces giveFile, which a test that is not root
	// cannot do.
	giveFile func(path string, gid int) error
	// disownTPM, if set, replaces disownTPMDir in removeRuntime, which a
	// test that is not root cannot do.
	disownTPM func(path string) error
	// procSys, if set, replaces /proc/sys, where nr_open is.
	procSys string
	// cgroupRoot, if set, replaces /sys/fs/cgroup, where the VMs' units'
	// cgroups are.
	cgroupRoot string
}

// Hypervisor is the driver. It is safe for concurrent use.
type Hypervisor struct {
	cfg         Config
	sd          systemd
	guest       driver.Guest
	powerButton func(ctx context.Context, socket string) error
	resizeDisk  func(ctx context.Context, socket, id string, size int64) error
	deviceSize  func(path string) (int64, error)
	locks       keylock.Map
	changes     chan struct{}
	// users is held while a Start picks its VM's id and writes it down.
	users sync.Mutex
	// pools is held while a pool's slice is set for its VMs, and while a
	// VM is started into one, so no sweep stops a slice a VM is starting
	// in and no update leaves out a VM starting.
	pools sync.Mutex
	// devices is held while a VM is given its PCI devices, until its unit
	// has started, and while they are taken back, so no two VMs are given
	// one and none loses one given since.
	devices sync.Mutex
	// memEvents is MemoryEvents, signalled through pressure.
	memEvents chan struct{}
	pressure  pressure
	procUsers func() (map[uint32]bool, error)
	removeAll func(string) error
	giveFile  func(path string, gid int) error
	giveNode  func(path string, uid int) error
	disownTPM func(path string) error
	// nrOpen is the host's nr_open, a TPM VM's swtpm's RLIMIT_NOFILE.
	nrOpen uint64
}

var _ driver.Hypervisor = (*Hypervisor)(nil)

// New connects to systemd and makes Dir if need be. Close releases it.
func New(ctx context.Context, cfg Config) (*Hypervisor, error) {
	if cfg.StopGrace == 0 {
		cfg.StopGrace = driver.StopGrace
	}
	if cfg.StopSlack == 0 {
		cfg.StopSlack = DefaultStopSlack
	}
	if cfg.FirmwareStopGrace == 0 {
		cfg.FirmwareStopGrace = DefaultFirmwareStopGrace
	}
	if !filepath.IsAbs(cfg.Dir) || filepath.Clean(cfg.Dir) != cfg.Dir {
		return nil, fmt.Errorf("the VMs' directory %q is not a clean absolute path", cfg.Dir)
	}
	// The vsock socket's path must fit a unix address, 107 bytes.
	if n := len(filepath.Join(cfg.Dir, strings.Repeat("x", maxUID), vsockFile)); n > 107 {
		return nil, fmt.Errorf("the VMs' directory %q is too long for their sockets", cfg.Dir)
	}
	if len(cfg.Launcher) == 0 {
		return nil, errors.New("no launcher")
	}
	if cfg.VMUsers == (UserRange{}) {
		cfg.VMUsers = DefaultVMUsers
	}
	if err := cfg.VMUsers.check(); err != nil {
		return nil, err
	}
	if cfg.etc == "" {
		cfg.etc = "/etc"
	}
	if cfg.cgroupRoot == "" {
		cfg.cgroupRoot = "/sys/fs/cgroup"
	}
	cfg.sysfs = cmp.Or(cfg.sysfs, hostpci.DefaultSysfs)
	cfg.vfio = cmp.Or(cfg.vfio, defaultVFIO)
	if err := cfg.VMUsers.checkFree(cfg.etc); err != nil {
		return nil, err
	}
	paths := []string{cfg.Launcher[0], cfg.CloudHypervisor, cfg.Kernel, cfg.Initramfs}
	if cfg.Firmware != "" {
		paths = append(paths, cfg.Firmware)
	}
	if cfg.ConverterInitramfs != "" {
		paths = append(paths, cfg.ConverterInitramfs)
	}
	// Checked at each Start, not here: a disk missing then leaves that VM
	// without one, never unable to boot.
	if d := cfg.TailscaleDisk; d != "" && (!filepath.IsAbs(d) || filepath.Clean(d) != d || strings.ContainsAny(d, ",=")) {
		return nil, fmt.Errorf("the tailscale disk %q is not a clean absolute path Cloud Hypervisor takes", d)
	}
	if cfg.ConverterRuntime == 0 {
		cfg.ConverterRuntime = DefaultConverterRuntime
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("%q is not an absolute path", p)
		}
		if _, err := os.Stat(p); err != nil {
			return nil, err
		}
	}
	if !cfg.dynamicOK {
		for _, p := range []string{cfg.Launcher[0], cfg.CloudHypervisor} {
			if err := checkStatic(p); err != nil {
				return nil, err
			}
		}
	}
	if cfg.TPMKeys == "" {
		cfg.TPMKeys = DefaultTPMKeys
	}
	var nrOpen uint64
	if cfg.Swtpm != "" {
		if err := checkSwtpm(cfg.Swtpm, cfg.dynamicOK); err != nil {
			return nil, err
		}
		if cfg.procSys == "" {
			cfg.procSys = "/proc/sys"
		}
		var err error
		if nrOpen, err = readNrOpen(cfg.procSys); err != nil {
			return nil, fmt.Errorf("nr_open: %w", err)
		}
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	h := &Hypervisor{cfg: cfg, changes: make(chan struct{}, 1), memEvents: make(chan struct{}, 1), procUsers: cfg.procUsers, nrOpen: nrOpen}
	if h.procUsers == nil {
		h.procUsers = procUsers
	}
	h.removeAll = cfg.removeAll
	if h.removeAll == nil {
		h.removeAll = os.RemoveAll
	}
	h.giveFile = cfg.giveFile
	if h.giveFile == nil {
		h.giveFile = giveFile
	}
	h.giveNode = cfg.giveNode
	if h.giveNode == nil {
		h.giveNode = giveNode
	}
	h.disownTPM = cfg.disownTPM
	if h.disownTPM == nil {
		h.disownTPM = disownTPMDir
	}
	h.guest = cfg.guest
	if h.guest == nil {
		h.guest = chguest.Guest{Socket: h.Socket}
	}
	h.powerButton = cfg.powerButton
	if h.powerButton == nil {
		h.powerButton = pressPowerButton
	}
	h.resizeDisk, h.deviceSize = cfg.resizeDisk, cfg.deviceSize
	if h.resizeDisk == nil {
		h.resizeDisk = resizeDisk
	}
	if h.deviceSize == nil {
		h.deviceSize = blockSize
	}
	h.sd = cfg.systemd
	if h.sd == nil {
		sd, err := dialSystemd(ctx, h.signal)
		if err != nil {
			return nil, fmt.Errorf("systemd: %w", err)
		}
		h.sd = sd
	}
	cpus := cfg.MachineCPUs
	if len(cpus) == 0 {
		var err error
		if cpus, err = onlineCPUs(cfg.sysfs); err != nil {
			h.sd.close()
			return nil, err
		}
	}
	if err := h.sd.slice(ctx, machinesSlice, machinesSliceDescription, sliceProps(cpus)); err != nil {
		h.sd.close()
		return nil, fmt.Errorf("the VMs' slice %s: %w", machinesSlice, err)
	}
	if err := h.clearConverters(ctx); err != nil {
		h.sd.close()
		return nil, fmt.Errorf("clearing what converter VMs left: %w", err)
	}
	if err := h.updateRunning(ctx); err != nil {
		h.sd.close()
		return nil, fmt.Errorf("updating running VMs' limits: %w", err)
	}
	return h, nil
}

// updateRunning gives each running confined VM unit the limits a unit
// started now has: its TasksMax raised to what its launch has now, never
// lowered, no swap, and memory.oom.group, which systemd clears as it sets
// the others on a unit started without OOMPolicy=kill, and that cannot be
// set at runtime (docs/decisions/node-agent.md). A unit gone meanwhile, or
// whose launch cannot be read, is left to VMs.
func (h *Hypervisor) updateRunning(ctx context.Context) error {
	units, err := h.sd.list(ctx)
	if err != nil {
		return err
	}
	for _, u := range units {
		uid, ok := uidOfUnit(u.Name)
		if !ok || !running(u) {
			continue
		}
		ln, err := readLaunch(h.dir(uid))
		// A launcher running Cloud Hypervisor as root has no limits.
		if err != nil || ln.VMUser == 0 {
			continue
		}
		want := unitTasks(ln.Spec, diskCount(ln))
		have, err := h.sd.tasksMax(ctx, u.Name)
		if err == nil {
			props := []sd.Property{noSwap()}
			if have < want {
				props = append(props, tasksProps(want)...)
			}
			err = h.sd.setProps(ctx, u.Name, props)
		}
		if err == nil {
			err = setOOMGroup(h.unitCgroup(ln.Spec, uid))
		}
		if err != nil && !notLoaded(err) {
			return fmt.Errorf("%s: %w", u.Name, err)
		}
	}
	return nil
}

// Close releases the connection to systemd. The VMs run on.
func (h *Hypervisor) Close() error {
	h.sd.close()
	h.closePressure()
	return nil
}

// Guest is the guest driver for the VMs this driver starts.
func (h *Hypervisor) Guest() driver.Guest { return h.guest }

// Socket is the hybrid vsock socket of a machine's VM.
func (h *Hypervisor) Socket(machineUID string) string {
	if legacy := filepath.Join(h.cfg.Dir, machineUID, legacyVsockFile); isSocket(legacy) {
		return legacy
	}
	return filepath.Join(h.cfg.Dir, machineUID, vsockFile)
}

// LogPath is where a machine's console log is.
func (h *Hypervisor) LogPath(machineUID string) string {
	return filepath.Join(h.cfg.Dir, machineUID, ConsoleLog)
}

func (h *Hypervisor) dir(uid string) string { return filepath.Join(h.cfg.Dir, uid) }

func (h *Hypervisor) signal() {
	select {
	case h.changes <- struct{}{}:
	default:
	}
}

func (h *Hypervisor) Changes() <-chan struct{} { return h.changes }

// restartOf is systemd's Restart= for a policy.
func restartOf(p driver.RestartPolicy) (string, error) {
	switch p {
	case driver.RestartAlways:
		return "always", nil
	case driver.RestartOnFailure:
		return "on-failure", nil
	case driver.RestartNever:
		return "no", nil
	}
	return "", fmt.Errorf("no restart policy %d", p)
}

// running reports a unit whose VM runs, or is about to again: a unit
// waiting to restart is activating.
func running(u unitState) bool {
	switch u.Active {
	case "active", "activating", "deactivating", "reloading", "refreshing":
		return true
	}
	return false
}

// vm reads back the machine's VM: its unit, if any, and its directory.
func (h *Hypervisor) vm(uid string, unit *unitState) (driver.VM, bool, error) {
	dir := h.dir(uid)
	ln, err := readLaunch(dir)
	hasSpec := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return driver.VM{}, false, err
	}
	rec, exited, err := readExit(dir)
	if err != nil {
		return driver.VM{}, false, err
	}
	vm := driver.VM{
		LastOOMKill: lastOOMKill(dir),
		MachineUID:  uid, Machine: ln.Spec.Machine, Mounts: ln.Spec.Mounts, SpecHash: ln.Hash, Run: ln.Spec.Run, Interfaces: ln.Spec.Interfaces, RootSize: ln.Spec.Root.Size,
		VCPUs: ln.Spec.VCPUs, MemoryMiB: ln.Spec.MemoryMiB, Firmware: ln.Spec.Firmware, FileShareServer: ln.Spec.FileShareServer != nil, Pool: ln.Spec.Pool(),
		Devices: ln.Spec.Devices,
	}
	for _, v := range ln.Spec.Disks {
		vm.DiskSizes = append(vm.DiskSizes, v.Size)
		vm.DiskUIDs = append(vm.DiskUIDs, v.DiskUID)
	}
	// A guest that powered off while it was being stopped, its launcher
	// waiting for the stop, has exited.
	offInStop := exited && exists(filepath.Join(dir, stopFile))
	switch {
	case unit != nil && running(*unit) && !offInStop:
		vm.State, vm.Started = driver.VMRunning, unit.Started
	case hasSpec && exited:
		vm.State, vm.ExitCode, vm.Started, vm.OOMKilled = driver.VMExited, rec.Code, rec.Started, rec.OOMKilled
	case hasSpec && ln.Spec.Restart == driver.RestartNever && !exists(filepath.Join(dir, stopFile)):
		// Interrupted: its unit gone with no record, as by the host
		// rebooting or its launcher killed outright, and not by a stop.
		// Its policy keeps it down, as if it had crashed.
		vm.State, vm.ExitCode = driver.VMExited, ExitNoRecord
	default:
		// Not started, stopped, or interrupted under a policy that
		// starts it again: the agent starts it again.
		return driver.VM{}, false, nil
	}
	return vm, true, nil
}

func (h *Hypervisor) VMs(ctx context.Context) ([]driver.VM, error) {
	units, err := h.sd.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing units: %w", err)
	}
	byUID := map[string]*unitState{}
	for i := range units {
		if uid, ok := uidOfUnit(units[i].Name); ok {
			byUID[uid] = &units[i]
		}
	}
	entries, err := os.ReadDir(h.cfg.Dir)
	if err != nil {
		return nil, err
	}
	uids := map[string]bool{}
	for uid := range byUID {
		uids[uid] = true
	}
	for _, e := range entries {
		if e.IsDir() && checkUID(e.Name()) == nil {
			uids[e.Name()] = true
		}
	}
	// A converter VM is the driver's own, which no machine accounts for.
	for uid := range uids {
		if isConverter(uid) {
			delete(uids, uid)
		}
	}
	var out []driver.VM
	for _, uid := range slices.Sorted(func(yield func(string) bool) {
		for u := range uids {
			if !yield(u) {
				return
			}
		}
	}) {
		vm, ok, err := h.vm(uid, byUID[uid])
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, vm)
		}
	}
	return out, nil
}

// unit returns the machine's unit, nil if systemd has none.
func (h *Hypervisor) unit(ctx context.Context, uid string) (*unitState, error) {
	units, err := h.sd.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing units: %w", err)
	}
	for _, u := range units {
		if u.Name == unitName(uid) {
			return &u, nil
		}
	}
	return nil, nil
}

func (h *Hypervisor) Start(ctx context.Context, spec driver.VMSpec) error {
	uid := spec.MachineUID
	if err := checkSpec(spec); err != nil {
		return err
	}
	if spec.Firmware && h.cfg.Firmware == "" {
		return fmt.Errorf("machine %s boots through firmware, which this host has none of", uid)
	}
	if spec.Converter != nil && h.cfg.ConverterInitramfs == "" {
		return fmt.Errorf("%s is a converter VM, and this host has no converter initramfs", uid)
	}
	key := filepath.Join(h.cfg.TPMKeys, uid)
	if spec.TPM {
		if h.cfg.Swtpm == "" {
			return fmt.Errorf("machine %s has a TPM, and this host has no swtpm", uid)
		}
		if err := checkTPMKey(key); err != nil {
			return fmt.Errorf("machine %s's TPM has no key: %w", uid, err)
		}
	}
	restart, err := restartOf(spec.Restart)
	if err != nil {
		return err
	}
	unlock := h.locks.Lock(uid)
	defer unlock()
	unit, err := h.unit(ctx, uid)
	if err != nil {
		return err
	}
	vm, listed, err := h.vm(uid, unit)
	if err != nil {
		return err
	}
	hash := spec.Hash()
	if listed && vm.SpecHash != hash {
		return fmt.Errorf("machine %s's VM runs another spec; stop it first", uid)
	}
	if listed && vm.State == driver.VMRunning {
		// A stop cut short may have left its mark on the VM, which is
		// wanted running after all: its next exit is the restart
		// policy's again.
		if err := os.Remove(filepath.Join(h.dir(uid), stopFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if unit != nil && running(*unit) {
		// Its launcher waits to be stopped, or it is not the driver's.
		return fmt.Errorf("machine %s's unit %s is %s; stop it first", uid, unit.Name, unit.Active)
	}
	if unit != nil {
		if err := h.sd.resetFailed(ctx, unit.Name); err != nil {
			return err
		}
	}
	dir := h.dir(uid)
	// What the VM had when it last ran goes back before its spec does.
	last, err := readLaunch(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(spec.Devices) > 0 || len(last.Spec.Devices) > 0 {
		h.devices.Lock()
		defer h.devices.Unlock()
		if err := h.devicesFree(ctx, spec); err != nil {
			return err
		}
		if err := h.takeDevices(last); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, f := range []string{exitFile, stopFile, legacyVsockFile} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, chDir)); err != nil {
		return err
	}
	ln := launch{
		Spec: spec, Hash: hash, CloudHypervisor: h.cfg.CloudHypervisor,
		Kernel: h.cfg.Kernel, Initramfs: h.cfg.Initramfs, Cmdline: h.cfg.Cmdline,
		StopGrace: h.cfg.StopGrace, StopSlack: h.cfg.StopSlack,
		VolumeIDs: true,
	}
	sb := sandbox{Dir: dir, Binds: []string{h.cfg.Launcher[0], h.cfg.CloudHypervisor, h.cfg.Kernel, h.cfg.Initramfs}}
	if spec.Firmware {
		// The guest's own kernel boots: no boot disk, no platform kernel.
		ln.Kernel, ln.Initramfs, ln.Cmdline = "", "", ""
		ln.Firmware, ln.StopGrace = h.cfg.Firmware, h.cfg.FirmwareStopGrace
		sb.Binds = []string{h.cfg.Launcher[0], h.cfg.CloudHypervisor, h.cfg.Firmware}
		if spec.TPM {
			ln.Swtpm, ln.NoFile = h.cfg.Swtpm, h.nrOpen
			sb.Binds = append(sb.Binds, h.cfg.Swtpm)
			sb.TPMKey, sb.NoFile = key, h.nrOpen
		}
	} else {
		if d := h.tailscaleDisk(spec); d != "" {
			ln.TailscaleDisk = d
			sb.Binds = append(sb.Binds, d)
		}
		disk, err := h.bootDisk(spec, ln.TailscaleDisk)
		if err != nil {
			return err
		}
		if err := writeAtomic(filepath.Join(dir, bootFile), disk); err != nil {
			return err
		}
		if blankVDA(spec) {
			if err := writeAtomic(filepath.Join(dir, blankFile), make([]byte, blankSize)); err != nil {
				return err
			}
		}
	}
	if c := spec.Converter; c != nil {
		// Its own initramfs, and the file, bound read-only into the unit.
		ln.Initramfs = h.cfg.ConverterInitramfs
		sb.Binds = []string{h.cfg.Launcher[0], h.cfg.CloudHypervisor, h.cfg.Kernel, h.cfg.ConverterInitramfs, c.File}
	}
	sb.Disks = diskCount(ln)
	user, err := h.writeLaunch(dir, ln)
	if err != nil {
		return err
	}
	if c := spec.Converter; c != nil {
		if err := h.giveFile(c.File, int(user)); err != nil {
			return err
		}
	}
	if len(spec.Devices) > 0 {
		if sb.VFIO, err = h.giveDevices(spec, user); err != nil {
			return err
		}
	}
	argv := append(slices.Clone(h.cfg.Launcher), "--dir", h.cfg.Dir, "--vm-user", fmt.Sprint(user), uid)
	stopPost := append(slices.Clone(h.cfg.Launcher), "--dir", h.cfg.Dir, "--stopped", uid)
	grace, slack := ln.stopTimes()
	props := unitProps(spec, argv, stopPost, restart, stopTimeout(grace, slack, spec), sb)
	if spec.Converter != nil {
		props = append(props, property("RuntimeMaxUSec", usec(h.cfg.ConverterRuntime)))
	}
	if spec.Pool() != "" {
		h.pools.Lock()
		defer h.pools.Unlock()
		if err := h.startPool(ctx, spec); err != nil {
			return err
		}
	}
	if err := h.sd.start(ctx, unitName(uid), props); err != nil {
		return fmt.Errorf("starting %s: %w", unitName(uid), err)
	}
	if spec.MemoryPool != nil {
		// A pool's VM started: the squeeze gives it its allowance now.
		select {
		case h.memEvents <- struct{}{}:
		default:
		}
	}
	return nil
}

// SetBootExport renames a new boot.img, already the VM user's group's to
// read, over the old: the next launch opens it, a launch under way reads
// one whole. The spec file is untouched (docs/decisions/file-shares.md).
func (h *Hypervisor) SetBootExport(ctx context.Context, uid string, export driver.ShareExport) error {
	if err := checkUID(uid); err != nil {
		return err
	}
	unlock := h.locks.Lock(uid)
	defer unlock()
	unit, err := h.unit(ctx, uid)
	if err != nil {
		return err
	}
	if _, listed, err := h.vm(uid, unit); err != nil {
		return err
	} else if !listed {
		return fmt.Errorf("machine %s has no VM whose boot disk to rewrite", uid)
	}
	dir := h.dir(uid)
	ln, err := readLaunch(dir)
	if err != nil {
		return err
	}
	if ln.Spec.FileShareServer == nil || ln.Spec.Firmware {
		return fmt.Errorf("machine %s's VM is no file share's server", uid)
	}
	srv := *ln.Spec.FileShareServer
	srv.Export = export
	ln.Spec.FileShareServer = &srv
	disk, err := h.bootDisk(ln.Spec, ln.TailscaleDisk)
	if err != nil {
		return err
	}
	gid := int(ln.VMUser)
	return writeAtomicAs(filepath.Join(dir, bootFile), disk, func(f *os.File) error { return setGroup(f, gid, readableMode(gid)) })
}

// SetBootTailscale renames a new boot.img over the old, as SetBootExport
// does, joining ts, and records ts in the spec file, whose hash stays: the
// running boot was told it through its guest agent.
func (h *Hypervisor) SetBootTailscale(ctx context.Context, uid string, ts *driver.TailscaleSpec) error {
	if err := checkUID(uid); err != nil {
		return err
	}
	unlock := h.locks.Lock(uid)
	defer unlock()
	unit, err := h.unit(ctx, uid)
	if err != nil {
		return err
	}
	if _, listed, err := h.vm(uid, unit); err != nil {
		return err
	} else if !listed {
		return fmt.Errorf("machine %s has no VM whose boot disk to rewrite", uid)
	}
	dir := h.dir(uid)
	ln, err := readLaunch(dir)
	if err != nil {
		return err
	}
	if ln.Spec.Firmware || blankVDA(ln.Spec) {
		return fmt.Errorf("machine %s's VM is no container's", uid)
	}
	if ts != nil && ts.Hostname == "" {
		return fmt.Errorf("machine %s: a tailnet with no hostname", uid)
	}
	if was := ln.Spec.Tailscale; was == nil && ts == nil || was != nil && ts != nil && *was == *ts {
		// The boot disk says so already, as on an agent's first sight of
		// every VM it did not tell otherwise.
		return nil
	}
	if ts != nil {
		c := *ts
		ts = &c
	}
	ln.Spec.Tailscale = ts
	disk, err := h.bootDisk(ln.Spec, ln.TailscaleDisk)
	if err != nil {
		return err
	}
	gid := int(ln.VMUser)
	if err := writeAtomicAs(filepath.Join(dir, bootFile), disk, func(f *os.File) error { return setGroup(f, gid, readableMode(gid)) }); err != nil {
		return err
	}
	b, err := json.Marshal(ln)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, specFile), b)
}

// writeLaunch writes the spec file, with the VM's id, and returns the id.
func (h *Hypervisor) writeLaunch(dir string, ln launch) (uint32, error) {
	h.users.Lock()
	defer h.users.Unlock()
	// And against another driver on the same directory.
	lock, err := os.Open(h.cfg.Dir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Close() }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return 0, err
	}
	user, err := h.vmUser(ln.Spec.MachineUID)
	if err != nil {
		return 0, err
	}
	ln.VMUser = user
	b, err := json.Marshal(ln)
	if err != nil {
		return 0, err
	}
	return user, writeAtomic(filepath.Join(dir, specFile), b)
}

// checkSpec refuses a spec no VM can be started with.
func checkSpec(s driver.VMSpec) error {
	if err := checkUID(s.MachineUID); err != nil {
		return err
	}
	if s.VCPUs < 1 || s.MemoryMiB < 1 {
		return fmt.Errorf("machine %s: %d vCPUs and %d MiB of memory", s.MachineUID, s.VCPUs, s.MemoryMiB)
	}
	if s.MemoryPool != nil {
		if err := checkPool(*s.MemoryPool); err != nil {
			return fmt.Errorf("machine %s: %w", s.MachineUID, err)
		}
	}
	if s.CPUPool != nil {
		if err := checkCPUPool(*s.CPUPool); err != nil {
			return fmt.Errorf("machine %s: %w", s.MachineUID, err)
		}
		if s.MemoryPool != nil && s.MemoryPool.Name != s.CPUPool.Name {
			return fmt.Errorf("machine %s: memory pool %s and CPU pool %s are not one tenant's", s.MachineUID, s.MemoryPool.Name, s.CPUPool.Name)
		}
	}
	if s.ReservedMiB < 0 || s.ReservedMiB > s.MemoryMiB {
		return fmt.Errorf("machine %s: reserved %d of its %d MiB of memory", s.MachineUID, s.ReservedMiB, s.MemoryMiB)
	}
	switch srv := s.FileShareServer; {
	case s.Converter != nil:
		c := s.Converter
		if srv != nil || s.Firmware || s.Root != (driver.Disk{}) || len(s.Disks) > 0 || len(s.Mounts) > 0 || len(s.Run.Command) > 0 || len(s.Interfaces) > 0 {
			return fmt.Errorf("machine %s: a converter has no root disk, volume, mount, process or interface", s.MachineUID)
		}
		if !isConverter(s.MachineUID) {
			return fmt.Errorf("machine %s: a converter's uid starts %s", s.MachineUID, converterPrefix)
		}
		if !filepath.IsAbs(c.File) || filepath.Clean(c.File) != c.File || strings.ContainsAny(c.File, ",=") {
			return fmt.Errorf("machine %s: the converter's file %q is not a clean absolute path Cloud Hypervisor takes", s.MachineUID, c.File)
		}
		if t := c.Target; t != "" && (!strings.HasPrefix(t, "/dev/zvol/") || filepath.Clean(t) != t) {
			return fmt.Errorf("machine %s: the converter's target %q is not a zvol's link", s.MachineUID, t)
		}
	case srv != nil:
		if s.Firmware || s.Root != (driver.Disk{}) || len(s.Disks) > 0 || len(s.Mounts) > 0 || len(s.Run.Command) > 0 {
			return fmt.Errorf("machine %s: a file share's server has no root disk, volume, mount or process", s.MachineUID)
		}
		if srv.Volume.ShareUID == "" || srv.Volume.Path == "" {
			return fmt.Errorf("machine %s: share volume %+v has no share or path", s.MachineUID, srv.Volume)
		}
	case s.Firmware && (s.Root != driver.Disk{} || len(s.Disks) == 0):
		return fmt.Errorf("machine %s: a firmware VM boots its first volume, not a root disk", s.MachineUID)
	case !s.Firmware && (s.Root.MachineUID != s.MachineUID || s.Root.Path == ""):
		return fmt.Errorf("machine %s: root disk %+v is not its", s.MachineUID, s.Root)
	}
	if s.SystemSerialNumber != "" && !s.Firmware {
		return fmt.Errorf("machine %s: only a firmware VM is given a system serial number", s.MachineUID)
	}
	if err := computeapi.CheckSystemSerialNumber(s.SystemSerialNumber); err != nil {
		return fmt.Errorf("machine %s: system serial number: %w", s.MachineUID, err)
	}
	if err := checkDevices(s); err != nil {
		return err
	}
	if s.TPM && !s.Firmware {
		return fmt.Errorf("machine %s: only a firmware VM has a TPM", s.MachineUID)
	}
	if ts := s.Tailscale; ts != nil && (s.Firmware || s.FileShareServer != nil || s.Converter != nil || ts.Hostname == "") {
		return fmt.Errorf("machine %s: only a container joins a tailnet, under a hostname", s.MachineUID)
	}
	seen := map[string]bool{s.Root.Path: true}
	for _, v := range s.Disks {
		if v.DiskUID == "" || v.Path == "" || seen[v.Path] {
			return fmt.Errorf("machine %s: volume %+v has no disk or path, or is given twice", s.MachineUID, v)
		}
		seen[v.Path] = true
		if v.Serial != "" && !s.Firmware {
			return fmt.Errorf("machine %s: only a firmware VM's volumes have serials", s.MachineUID)
		}
		if err := computeapi.CheckDiskSerial(v.Serial); err != nil {
			return fmt.Errorf("machine %s: volume %s's serial: %w", s.MachineUID, v.Path, err)
		}
	}
	for _, m := range s.Mounts {
		if s.Firmware || (!m.Share.IsValid() && (m.Disk < 0 || m.Disk >= len(s.Disks))) || m.Target == "" {
			return fmt.Errorf("machine %s: mount %+v is of no volume of its, or has no target", s.MachineUID, m)
		}
	}
	for _, i := range s.Interfaces {
		if i.MachineUID != s.MachineUID || i.Device == "" {
			return fmt.Errorf("machine %s: interface %+v is not its, or has no device", s.MachineUID, i)
		}
		// A server's tap is closed to all but its clients, and only a
		// server's: a server never runs on a tap open as any other.
		if i.FileShareServer != (s.FileShareServer != nil) {
			return fmt.Errorf("machine %s: interface %s is a file share's server's only if the machine is", s.MachineUID, i.Name)
		}
	}
	return nil
}

// tailscaleDisk is the tailscale disk a VM of spec is started with: the
// host's, for a container, if the file is there now; else none.
func (h *Hypervisor) tailscaleDisk(spec driver.VMSpec) string {
	d := h.cfg.TailscaleDisk
	if d == "" || spec.Firmware || blankVDA(spec) {
		return ""
	}
	if fi, err := os.Stat(d); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return d
}

// bootDisk is the boot disk of spec: what to run, or the export a file
// share's server starts with, the network, the hostname, the resolvers,
// the machine's uid, the tailnet it joins, the Secrets it reads, and the
// device of tailscaleDisk, the tailscale disk it is attached, if any.
func (h *Hypervisor) bootDisk(spec driver.VMSpec, tailscaleDisk string) ([]byte, error) {
	cfg := &guestv1.BootConfig{
		Process: &guestv1.Process{
			Args: spec.Run.Command, Env: spec.Run.Env, WorkingDir: spec.Run.WorkingDir, User: spec.Run.User,
		},
		Hostname:    hostname(spec),
		Nameservers: spec.Nameservers,
		Search:      spec.Search,
		MachineUid:  spec.MachineUID,
	}
	if balloonArg(spec) != freePageReporting {
		// Its guest boots at its reservation (balloonArg), and waits for it.
		cfg.BootMemoryMib = uint64(spec.Reserved())
	}
	if srv := spec.FileShareServer; srv != nil {
		cfg.Process = nil
		cfg.FileShareServer = &guestv1.FileShareServer{Export: chguest.ExportOf(srv.Export)}
	}
	if c := spec.Converter; c != nil {
		cfg.Process = nil
		cfg.ImageConverter = &guestv1.ImageConverter{FileOffset: c.FileOffset, FileSize: c.FileSize}
	}
	for n, i := range spec.Interfaces {
		// The default route goes by the first interface; the guest takes
		// no more than one.
		gw := ""
		if n == 0 && i.Gateway.IsValid() {
			gw = i.Gateway.String()
		}
		nic := &guestv1.Interface{Mac: i.MAC, Address: i.Address.String(), Gateway: gw}
		if i.IPv6.IsValid() {
			nic.Ipv6 = netip.PrefixFrom(i.IPv6, 128).String()
			if n == 0 {
				nic.Ipv6Gateway = driver.GatewayIPv6.String()
			}
		}
		cfg.Interfaces = append(cfg.Interfaces, nic)
	}
	for _, m := range spec.Mounts {
		if m.Share.IsValid() {
			cfg.Volumes = append(cfg.Volumes, &guestv1.Volume{
				Target: m.Target, ReadOnly: m.ReadOnly, Subpath: m.Subpath, Name: m.Name,
				FileShare: &guestv1.FileShareMount{Address: m.Share.String()},
			})
			continue
		}
		cfg.Volumes = append(cfg.Volumes, &guestv1.Volume{
			Device: "/dev/" + computeapi.VirtioDevice(computeapi.FirstContainerDisk+m.Disk),
			Target: m.Target, ReadOnly: m.ReadOnly, Nocopy: m.Nocopy, Subpath: m.Subpath, Name: m.Name,
		})
	}
	if ts := spec.Tailscale; ts != nil {
		cfg.Tailscale = &guestv1.Tailscale{Hostname: ts.Hostname, AcceptRoutes: ts.AcceptRoutes}
	}
	// Names alone: the guest is given the values over the agent, and the
	// disk's magic keeps a hangar-init from before secrets from booting it.
	for _, f := range spec.SecretFiles {
		cfg.Secrets = append(cfg.Secrets, &guestv1.SecretFile{Source: f.Source, Target: f.Target, Key: f.Key, Uid: f.UID, Gid: f.GID, Mode: f.Mode})
	}
	for _, e := range spec.SecretEnv {
		cfg.SecretEnv = append(cfg.SecretEnv, &guestv1.SecretEnv{Name: e.Name, Secret: e.Secret, Key: e.Key})
	}
	if tailscaleDisk != "" {
		// After its volumes, as chArgs attaches it.
		cfg.TailscaleDisk = "/dev/" + computeapi.VirtioDevice(computeapi.FirstContainerDisk+len(dataDisks(spec)))
	}
	var buf bytes.Buffer
	if err := bootdisk.Write(&buf, cfg); err != nil {
		return nil, err
	}
	// A disk is whole sectors; the reader takes the length from the header.
	if r := buf.Len() % 512; r != 0 {
		buf.Write(make([]byte, 512-r))
	}
	return buf.Bytes(), nil
}

// hostname is the machine's name, as a hostname takes it: the name after
// its project, in lower case, with what a hostname cannot hold made dashes,
// and at most 63 characters; the uid's first 12 if nothing is left.
func hostname(spec driver.VMSpec) string {
	name := spec.Machine
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if h := asHostname(name, 63); h != "" {
		return h
	}
	return asHostname(spec.MachineUID, 12)
}

func asHostname(s string, n int) string {
	b := []byte(strings.ToLower(s))
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			b[i] = '-'
		}
	}
	return strings.Trim(string(b[:min(len(b), n)]), "-")
}

func (h *Hypervisor) Stop(ctx context.Context, uid string) error {
	if err := checkUID(uid); err != nil {
		return err
	}
	unlock := h.locks.Lock(uid)
	defer unlock()
	unit, err := h.unit(ctx, uid)
	if err != nil {
		return err
	}
	dir := h.dir(uid)
	if unit != nil && running(*unit) {
		if exists(dir) {
			// From here on the launcher waits for the unit's stop once the
			// guest is off: it never exits for systemd to restart it.
			if err := os.WriteFile(filepath.Join(dir, stopFile), nil, 0o600); err != nil {
				return err
			}
		}
		h.stopGuest(ctx, uid)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := h.sd.stop(ctx, unit.Name); err != nil {
			return fmt.Errorf("stopping %s: %w", unit.Name, err)
		}
	}
	if unit != nil {
		if err := h.sd.resetFailed(ctx, unit.Name); err != nil {
			return err
		}
	}
	return h.removeRuntime(dir)
}

// stopGuest asks the guest to stop its process, or presses a firmware VM's
// power button, and waits for the guest to power off, for the grace period
// and the slack the VM was started with; it returns at once if the guest
// does not take the stop.
func (h *Hypervisor) stopGuest(ctx context.Context, uid string) {
	grace, slack := h.cfg.StopGrace, h.cfg.StopSlack
	ln, err := readLaunch(h.dir(uid))
	if err == nil {
		grace, slack = ln.stopTimes()
	}
	gctx, cancel := context.WithTimeout(ctx, stopAsk)
	if ln.Spec.Firmware {
		err = h.powerButton(gctx, filepath.Join(h.dir(uid), apiFile))
	} else {
		err = h.guest.Stop(gctx, uid, grace)
	}
	cancel()
	if err != nil {
		return
	}
	deadline := time.NewTimer(grace + slack)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !h.poweredOff(ctx, uid) {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// poweredOff reports a VM whose guest is off: its run is recorded, or its
// unit is gone.
func (h *Hypervisor) poweredOff(ctx context.Context, uid string) bool {
	if exists(filepath.Join(h.dir(uid), exitFile)) {
		return true
	}
	unit, err := h.unit(ctx, uid)
	return err == nil && (unit == nil || !running(*unit))
}

// removeRuntime removes what a VM's directory holds but its logs and its
// TPM's state, made root's, and the directory too if neither is left. The
// spec file goes last: while anything else of the VM's is left, its id is
// not given to another VM.
func (h *Hypervisor) removeRuntime(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// Before the spec file goes, which frees the VM's id.
	if ln, err := readLaunch(dir); err == nil && len(ln.Spec.Devices) != 0 {
		h.devices.Lock()
		err := h.takeDevices(ln)
		h.devices.Unlock()
		if err != nil {
			return err
		}
	}
	kept := 0
	for _, e := range entries {
		if slices.Contains(logFiles, e.Name()) {
			kept++
			continue
		}
		if e.Name() == tpmDir {
			// Before the spec file goes, which frees the VM's id.
			if err := h.disownTPM(filepath.Join(dir, tpmDir)); err != nil {
				return fmt.Errorf("the TPM's state: %w", err)
			}
			kept++
			continue
		}
		if e.Name() == specFile {
			continue
		}
		if err := h.removeAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(dir, specFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if kept == 0 {
		return os.Remove(dir)
	}
	return nil
}

func (h *Hypervisor) Logs(context.Context) ([]string, error) {
	entries, err := os.ReadDir(h.cfg.Dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || checkUID(e.Name()) != nil || isConverter(e.Name()) {
			continue
		}
		// A TPM's state goes with the logs; a VM may have none of them.
		kept := append(slices.Clone(logFiles), tpmDir)
		if slices.ContainsFunc(kept, func(f string) bool { return exists(filepath.Join(h.cfg.Dir, e.Name(), f)) }) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func (h *Hypervisor) DeleteLogs(ctx context.Context, uid string) error {
	if err := checkUID(uid); err != nil {
		return err
	}
	unlock := h.locks.Lock(uid)
	defer unlock()
	unit, err := h.unit(ctx, uid)
	if err != nil {
		return err
	}
	if _, listed, err := h.vm(uid, unit); err != nil || listed {
		if err == nil {
			err = fmt.Errorf("machine %s's VM is listed; stop it first", uid)
		}
		return err
	}
	if unit != nil && running(*unit) {
		return fmt.Errorf("machine %s's unit %s is %s; stop it first", uid, unit.Name, unit.Active)
	}
	return os.RemoveAll(h.dir(uid))
}

// lastOOMKill is when RecordOOMKill last recorded the VM killed whole, zero
// for never.
func lastOOMKill(dir string) time.Time {
	b, err := os.ReadFile(filepath.Join(dir, oomFile))
	if err != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
	if err != nil {
		return time.Time{}
	}
	return t
}
