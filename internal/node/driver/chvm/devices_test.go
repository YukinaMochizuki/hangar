package chvm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/hostpci/hostpcitest"
)

// gpuHost is a driver on a host with a graphics card, its VFIO devices plain
// files, and what giveNode made of them: uids by path.
func gpuHost(t *testing.T) (*Hypervisor, *fakeSystemd, map[string]int) {
	t.Helper()
	sysfs, vfio := t.TempDir(), t.TempDir()
	hostpcitest.Put(t, sysfs, hostpcitest.GPU, hostpcitest.Audio)
	if err := os.WriteFile(filepath.Join(vfio, "13"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	owners := map[string]int{}
	s := newFakeSystemd()
	h := newDriverWith(t, shortDir(t), s, &fakeGuest{}, func(c *Config) {
		c.Firmware, c.MachineCPUs = os.Args[0], []int{0}
		c.sysfs, c.vfio = sysfs, vfio
		c.giveNode = func(path string, uid int) error { owners[path] = uid; return nil }
		c.powerButton = func(context.Context, string) error { return errors.New("no guest") }
	})
	return h, s, owners
}

func gpuSpec(uid string) driver.VMSpec {
	s := testSpec(uid, driver.RestartOnFailure)
	s.Root, s.Run, s.Firmware = driver.Disk{}, driver.RunSpec{}, true
	s.Disks = []driver.Volume{{DiskUID: uid, Path: "/dev/zvol/hangar/disks/" + uid, Size: 1 << 30}}
	s.Devices = []driver.PCIDevice{{Name: "gpu0", Addresses: []string{"0000:01:00.0", "0000:01:00.1"}}}
	return s
}

// TestAVMIsGivenItsDevices: the unit of a VM with a PCI device may open the
// VFIO container and the device's group, alone besides what every VM's may,
// and lock any amount of memory; the group is the VM's user's, and a stop
// leaves it alone once it is another VM's. A VM without one has none of it.
func TestAVMIsGivenItsDevices(t *testing.T) {
	h, s, owners := gpuHost(t)
	group := filepath.Join(h.cfg.vfio, "13")
	if err := h.Start(t.Context(), gpuSpec("m1")); err != nil {
		t.Fatal(err)
	}
	props := s.props["hangar-vm-m1.service"]
	want := []pathPair{{"/dev/kvm", "rw"}, {"/dev/net/tun", "rw"}, {"/dev/zvol/hangar/disks/m1", "rwm"}, {filepath.Join(h.cfg.vfio, "vfio"), "rw"}, {group, "rw"}}
	if got := prop(props, "DeviceAllow"); !reflect.DeepEqual(got, want) {
		t.Errorf("DeviceAllow=%v, want %v", got, want)
	}
	if got := prop(props, "LimitMEMLOCK"); got != uint64(math.MaxUint64) {
		t.Errorf("LimitMEMLOCK=%v, which VFIO cannot lock the guest's memory within", got)
	}
	if got := prop(props, "RestartPreventExitStatus"); !reflect.DeepEqual(got, exitStatusSet{Codes: []int32{ExitDevice}, Signals: []int32{}}) {
		t.Errorf("RestartPreventExitStatus=%v", got)
	}
	if owners[group] != int(DefaultVMUsers.First) {
		t.Errorf("the group is %d's, want the VM's user's", owners[group])
	}

	// Left alone, as another VM's since.
	if err := h.Stop(t.Context(), "m1"); err != nil {
		t.Fatal(err)
	}
	if owners[group] != int(DefaultVMUsers.First) {
		t.Errorf("a stop made %d's a group that was not its VM's", owners[group])
	}

	plain := gpuSpec("m2")
	plain.Devices = nil
	if err := h.Start(t.Context(), plain); err != nil {
		t.Fatal(err)
	}
	props = s.props["hangar-vm-m2.service"]
	for _, name := range []string{"LimitMEMLOCK", "RestartPreventExitStatus"} {
		if got := prop(props, name); got != nil {
			t.Errorf("a VM without a device has %s=%v", name, got)
		}
	}
}

// TestAStoppedVMGivesItsDevicesBack: a group its VM's user owns is root's
// once the VM has stopped.
func TestAStoppedVMGivesItsDevicesBack(t *testing.T) {
	h, _, owners := gpuHost(t)
	group := filepath.Join(h.cfg.vfio, "13")
	if err := h.Start(t.Context(), gpuSpec("m1")); err != nil {
		t.Fatal(err)
	}
	standInUser(t, h, "m1")
	if err := h.Stop(t.Context(), "m1"); err != nil {
		t.Fatal(err)
	}
	if owners[group] != 0 {
		t.Errorf("the group is %d's, want root's", owners[group])
	}
}

// standInUser makes the test's own user, whose the VFIO devices of gpuHost
// are, stand for the one uid's VM was started as.
func standInUser(t *testing.T, h *Hypervisor, uid string) {
	t.Helper()
	ln, err := readLaunch(h.dir(uid))
	if err != nil {
		t.Fatal(err)
	}
	ln.VMUser = uint32(os.Getuid())
	b, err := json.Marshal(ln)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir(uid), specFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAVMsDevicesGoBackBeforeItsNextSpec: a VM that ended by itself and
// starts again without its device gives the device back.
func TestAVMsDevicesGoBackBeforeItsNextSpec(t *testing.T) {
	h, s, owners := gpuHost(t)
	group := filepath.Join(h.cfg.vfio, "13")
	if err := h.Start(t.Context(), gpuSpec("m1")); err != nil {
		t.Fatal(err)
	}
	standInUser(t, h, "m1")
	delete(s.units, "hangar-vm-m1.service")
	plain := gpuSpec("m1")
	plain.Devices = nil
	if err := h.Start(t.Context(), plain); err != nil {
		t.Fatal(err)
	}
	if owners[group] != 0 {
		t.Errorf("the group is %d's, want root's", owners[group])
	}
}

// TestDevicesAreGivenOneVMAtATime: the lock no other start passes is held
// while a VM's devices are given and taken back.
func TestDevicesAreGivenOneVMAtATime(t *testing.T) {
	h, _, _ := gpuHost(t)
	gave := 0
	h.giveNode = func(path string, uid int) error {
		gave++
		if h.devices.TryLock() {
			h.devices.Unlock()
			t.Errorf("%s was made %d's while another VM could be given it", path, uid)
		}
		return nil
	}
	if err := h.Start(t.Context(), gpuSpec("m1")); err != nil {
		t.Fatal(err)
	}
	standInUser(t, h, "m1")
	if err := h.Stop(t.Context(), "m1"); err != nil {
		t.Fatal(err)
	}
	if gave != 2 {
		t.Errorf("the group changed hands %d times, want given and taken back", gave)
	}
}

// TestADeviceThatCannotBeUsedStartsNothing: a start with a device the host
// cannot give, or another VM has, fails before it writes or gives anything.
func TestADeviceThatCannotBeUsedStartsNothing(t *testing.T) {
	h, _, owners := gpuHost(t)
	nothing := func(what string) {
		t.Helper()
		if err := h.Start(t.Context(), gpuSpec("m2")); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("started with %v, want a refusal saying %q", err, what)
		}
		if exists(h.dir("m2")) {
			t.Error("the refused start left a directory")
		}
	}
	gpu := hostpcitest.GPU
	gpu.Driver = "nouveau"
	hostpcitest.Put(t, h.cfg.sysfs, gpu)
	nothing("nouveau")
	if len(owners) != 0 {
		t.Errorf("gave %v", owners)
	}
	hostpcitest.Put(t, h.cfg.sysfs, hostpcitest.GPU)
	if err := h.Start(t.Context(), gpuSpec("m1")); err != nil {
		t.Fatal(err)
	}
	nothing("in use by machine m1")

	container := testSpec("m3", driver.RestartAlways)
	container.Devices = gpuSpec("m3").Devices
	if err := h.Start(t.Context(), container); err == nil || !strings.Contains(err.Error(), "only a firmware VM") {
		t.Errorf("started a container with a PCI device with %v", err)
	}
}

// TestDevicesAreCheckedAgainstTheirVM: only a VM that boots firmware and
// keeps all of its memory has PCI devices, each function once.
func TestDevicesAreCheckedAgainstTheirVM(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*driver.VMSpec)
		says   string
	}{
		"a container":        {func(s *driver.VMSpec) { s.Firmware = false }, "only a firmware VM"},
		"part of its memory": {func(s *driver.VMSpec) { s.MemoryPool, s.ReservedMiB = &driver.MemoryPool{}, s.MemoryMiB-1 }, "not all"},
		"no address":         {func(s *driver.VMSpec) { s.Devices[0].Addresses = nil }, "has no address"},
		"no PCI address":     {func(s *driver.VMSpec) { s.Devices[0].Addresses = []string{"../../etc"} }, "is none"},
		"one function twice": {func(s *driver.VMSpec) { s.Devices = append(s.Devices, s.Devices[0]) }, "given twice"},
	} {
		t.Run(name, func(t *testing.T) {
			s := gpuSpec("m1")
			tt.change(&s)
			if err := checkDevices(s); err == nil || !strings.Contains(err.Error(), tt.says) {
				t.Errorf("checked with %v, want a refusal saying %q", err, tt.says)
			}
		})
	}
	if err := checkDevices(gpuSpec("m1")); err != nil {
		t.Errorf("a VM with a device: %v", err)
	}
}

// TestOnlyADeviceIsGiven: a path that is no character device keeps its owner
// and mode.
func TestOnlyADeviceIsGiven(t *testing.T) {
	path := filepath.Join(t.TempDir(), "13")
	if err := os.WriteFile(path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := giveNode(path, os.Getuid()); err == nil || !strings.Contains(err.Error(), "no character device") {
		t.Errorf("gave a file with %v", err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("the file is %v, %v", fi.Mode(), err)
	}
}

// TestTheLauncherAttachesDevices: Cloud Hypervisor gets every function of
// the VM's devices, and no balloon, which would give back memory that is
// locked.
func TestTheLauncherAttachesDevices(t *testing.T) {
	l, dir := firmwareDir(t, "exit:0", func(s *driver.VMSpec) { s.Devices = gpuSpec("m1").Devices })
	l.Sysfs = t.TempDir()
	hostpcitest.Put(t, l.Sysfs, hostpcitest.GPU, hostpcitest.Audio)
	if got := runFor(t, l, t.Context(), "m1"); got != 0 {
		t.Fatalf("exited %d", got)
	}
	args := chArgsOf(t, dir)
	i := slices.Index(args, "--device")
	want := []string{"path=/sys/bus/pci/devices/0000:01:00.0/", "path=/sys/bus/pci/devices/0000:01:00.1/"}
	if i < 0 || len(args) < i+3 || !slices.Equal(args[i+1:i+3], want) {
		t.Errorf("Cloud Hypervisor's arguments %q, want --device %q", args, want)
	}
	if slices.Contains(args, "--balloon") {
		t.Errorf("Cloud Hypervisor's arguments %q have a balloon", args)
	}
}

// TestTheLauncherLeavesAFailedDevice: a device that stopped working between
// two boots ends the unit for good, recording no exit, so the VM is one to
// start again once the device works.
func TestTheLauncherLeavesAFailedDevice(t *testing.T) {
	l, dir := launcherDir(t, "m1", "exit:0")
	ln, err := readLaunch(dir)
	if err != nil {
		t.Fatal(err)
	}
	ln.Spec.Devices = gpuSpec("m1").Devices
	b, err := json.Marshal(ln)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, specFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	l.Sysfs = t.TempDir()
	gone := hostpcitest.GPU
	gone.Config = []byte{0xff, 0xff, 0xff, 0xff}
	hostpcitest.Put(t, l.Sysfs, gone, hostpcitest.Audio)
	if got := runFor(t, l, t.Context(), "m1"); got != ExitDevice {
		t.Errorf("exited %d, want %d", got, ExitDevice)
	}
	if r, ok := exitOf(t, dir); ok {
		t.Errorf("recorded %+v", r)
	}
	if exists(filepath.Join(dir, chDir, "args.json")) {
		t.Error("Cloud Hypervisor ran")
	}
}
