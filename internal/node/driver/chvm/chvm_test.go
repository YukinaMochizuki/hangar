package chvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sd "github.com/coreos/go-systemd/v22/dbus"
	"google.golang.org/protobuf/proto"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/guest/bootdisk"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// fakeSystemd keeps units as systemd would, without running them.
type fakeSystemd struct {
	mu      sync.Mutex
	units   map[string]*unitState
	props   map[string][]sd.Property
	starts  int
	stopped []string
	listErr error
	// slices are the slices made and not stopped.
	slices map[string]bool
}

func newFakeSystemd() *fakeSystemd {
	return &fakeSystemd{units: map[string]*unitState{}, props: map[string][]sd.Property{}}
}

func (f *fakeSystemd) start(_ context.Context, name string, props []sd.Property) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.units[name]; ok {
		return fmt.Errorf("unit %s exists, %s", name, u.Active)
	}
	f.starts++
	// Microseconds, as systemd keeps them.
	f.units[name] = &unitState{Name: name, Active: "active", Started: time.Now().Truncate(time.Microsecond)}
	f.props[name] = props
	return nil
}

func (f *fakeSystemd) setProps(_ context.Context, name string, props []sd.Property) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.units[name]; !ok {
		return fmt.Errorf("unit %s not loaded", name)
	}
	for _, p := range props {
		i := slices.IndexFunc(f.props[name], func(q sd.Property) bool { return q.Name == p.Name })
		if i < 0 {
			f.props[name] = append(f.props[name], p)
		} else {
			f.props[name][i] = p
		}
	}
	return nil
}

func (f *fakeSystemd) tasksMax(_ context.Context, name string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.units[name]; !ok {
		return 0, fmt.Errorf("unit %s not loaded", name)
	}
	for _, p := range f.props[name] {
		if p.Name == "TasksMax" {
			return p.Value.Value().(uint64), nil
		}
	}
	return math.MaxUint64, nil
}

func (f *fakeSystemd) slice(_ context.Context, name, _ string, props []sd.Property) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A slice loaded already takes the properties given, keeping the rest,
	// as systemd's SetUnitProperties does.
	for _, p := range props {
		i := slices.IndexFunc(f.props[name], func(q sd.Property) bool { return q.Name == p.Name })
		if i < 0 {
			f.props[name] = append(f.props[name], p)
		} else {
			f.props[name][i] = p
		}
	}
	if f.slices == nil {
		f.slices = map[string]bool{}
	}
	f.slices[name] = true
	return nil
}

func (f *fakeSystemd) listSlices(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for s := range f.slices {
		if strings.HasPrefix(s, poolSlicePrefix) || s == hostPoolSlice {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (f *fakeSystemd) stop(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, name)
	delete(f.units, name)
	delete(f.slices, name)
	return nil
}

func (f *fakeSystemd) resetFailed(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.units[name]; ok && u.Active == "failed" {
		delete(f.units, name)
	}
	return nil
}

func (f *fakeSystemd) list(context.Context) ([]unitState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []unitState
	for _, u := range f.units {
		out = append(out, *u)
	}
	return out, nil
}

func (f *fakeSystemd) close() {}

// exit makes a unit's VM exit with code, its restart policy keeping it
// down: the launcher records it, and the unit goes.
func (f *fakeSystemd) exit(t *testing.T, h *Hypervisor, uid string, code int) {
	t.Helper()
	writeExit(t, h, uid, code)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.units, unitName(uid))
}

func (f *fakeSystemd) stops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.stopped)
}

func writeExit(t *testing.T, h *Hypervisor, uid string, code int) {
	t.Helper()
	b, _ := json.Marshal(exitRecord{Code: code, Started: time.Unix(100, 0), Ended: time.Unix(200, 0)})
	if err := os.WriteFile(filepath.Join(h.dir(uid), exitFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeGuest answers Stop as stop says; nil stop answers and does nothing.
type fakeGuest struct {
	mu    sync.Mutex
	stop  func(ctx context.Context, uid string) error
	asked []string
	// stopping says whether the VM was marked as being stopped when the
	// guest was asked.
	stopping []bool
	h        *Hypervisor
}

func (g *fakeGuest) Ready(context.Context, string) error { return nil }

func (g *fakeGuest) Exec(context.Context, string, driver.ExecSpec) (driver.ExecSession, error) {
	return nil, errors.New("the hypervisor driver never execs")
}

func (g *fakeGuest) SetIPv6(context.Context, string, []driver.GuestIPv6) error { return nil }

func (g *fakeGuest) SetExport(context.Context, string, driver.ShareExport) error { return nil }
func (g *fakeGuest) ListDir(context.Context, string, driver.ShareListDir) (driver.ShareDirPage, error) {
	return driver.ShareDirPage{}, nil
}

func (g *fakeGuest) RootUsage(context.Context, string) (driver.FSUsage, error) {
	return driver.FSUsage{}, errors.New("the hypervisor driver never asks a guest's root")
}

func (g *fakeGuest) Stats(context.Context, string) (driver.GuestStats, error) {
	return driver.GuestStats{}, errors.New("the hypervisor driver never asks a guest's stats")
}

func (g *fakeGuest) MemoryUsage(context.Context, string) (driver.GuestMemory, error) {
	return driver.GuestMemory{}, errors.New("the hypervisor driver never asks a guest's memory")
}

func (g *fakeGuest) GrowRoot(context.Context, string) error {
	return errors.New("the hypervisor driver never grows a guest's root")
}

func (g *fakeGuest) VolumeUsage(context.Context, string, string) (driver.FSUsage, error) {
	return driver.FSUsage{}, errors.New("the hypervisor driver never asks a guest's volumes")
}

func (g *fakeGuest) GrowVolume(context.Context, string, string) error {
	return errors.New("the hypervisor driver never grows a guest's volumes")
}

func (g *fakeGuest) SetTailnet(context.Context, string, *driver.TailscaleSpec) error {
	return errors.New("the hypervisor driver never tells a guest its tailnet")
}

func (g *fakeGuest) TailnetStatus(context.Context, string) (driver.TailnetStatus, error) {
	return driver.TailnetStatus{}, errors.New("the hypervisor driver never asks a guest's tailnet")
}

func (g *fakeGuest) JoinTailnet(context.Context, string, string) error {
	return errors.New("the hypervisor driver never joins a guest's tailnet")
}

func (g *fakeGuest) SetSecrets(context.Context, string, []driver.GuestSecret) (driver.GuestSecrets, error) {
	return driver.GuestSecrets{}, errors.New("the hypervisor driver never gives a guest its secrets")
}

func (g *fakeGuest) SecretsStatus(context.Context, string) (driver.GuestSecrets, error) {
	return driver.GuestSecrets{}, errors.New("the hypervisor driver never asks a guest's secrets")
}

func (g *fakeGuest) Stop(ctx context.Context, uid string, grace time.Duration) error {
	g.mu.Lock()
	g.asked = append(g.asked, uid)
	g.stopping = append(g.stopping, exists(filepath.Join(g.h.dir(uid), stopFile)))
	f := g.stop
	g.mu.Unlock()
	if f == nil {
		return nil
	}
	return f(ctx, uid)
}

// shortDir is a temporary directory short enough for a VM's socket.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "chvm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

const (
	testGrace = 300 * time.Millisecond
	testSlack = 200 * time.Millisecond
)

func newDriver(t *testing.T, dir string, s *fakeSystemd, g *fakeGuest) *Hypervisor {
	t.Helper()
	return newDriverWith(t, dir, s, g, func(*Config) {})
}

// newDriverWith is newDriver with its config adjusted by configure.
func newDriverWith(t *testing.T, dir string, s *fakeSystemd, g *fakeGuest, configure func(*Config)) *Hypervisor {
	t.Helper()
	cfg := Config{
		Dir: dir, CloudHypervisor: os.Args[0], Kernel: os.Args[0], Initramfs: os.Args[0], Cmdline: "quiet",
		Launcher:  []string{os.Args[0], "vmm"},
		StopGrace: testGrace, StopSlack: testSlack,
		systemd: s, guest: g, dynamicOK: true, etc: testEtc(t),
		procUsers: func() (map[uint32]bool, error) { return nil, nil },
	}
	configure(&cfg)
	h, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	g.h = h
	return h
}

// testEtc is an /etc whose users and groups have none of the VMs' ids.
func testEtc(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{"passwd": "root:x:0:0::/root:/bin/sh\n", "group": "root:x:0:\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func testSpec(uid string, restart driver.RestartPolicy) driver.VMSpec {
	return driver.VMSpec{
		MachineUID: uid, Machine: "proj/Web_Server.1", VCPUs: 2, MemoryMiB: 512,
		Root: driver.Disk{MachineUID: uid, Digest: "sha256:ab", Path: "/dev/zvol/hangar/roots/" + uid, Size: 1 << 30},
		Interfaces: []driver.Interface{{
			MachineUID: uid, Name: "eth0", NetworkUID: "n1", MAC: "02:00:00:00:00:01",
			Address: netip.MustParsePrefix("10.0.0.2/24"), Gateway: netip.MustParseAddr("10.0.0.1"), Device: "hn123",
		}},
		Nameservers: []string{"10.0.0.1"}, Search: []string{"proj.hangar.internal"},
		Run:     driver.RunSpec{Command: []string{"nginx", "-g", "daemon off;"}, Env: []string{"A=b"}, WorkingDir: "/srv", User: "1000"},
		Restart: restart,
	}
}

func listed(t *testing.T, h *Hypervisor, uid string) (driver.VM, bool) {
	t.Helper()
	vms, err := h.VMs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vms {
		if v.MachineUID == uid {
			return v, true
		}
	}
	return driver.VM{}, false
}

func prop(props []sd.Property, name string) any {
	for _, p := range props {
		if p.Name == name {
			return p.Value.Value()
		}
	}
	return nil
}

func TestStartWritesWhatTheLauncherRuns(t *testing.T) {
	for policy, want := range map[driver.RestartPolicy]string{
		driver.RestartAlways: "always", driver.RestartOnFailure: "on-failure", driver.RestartNever: "no",
	} {
		t.Run(want, func(t *testing.T) {
			s := newFakeSystemd()
			h := newDriver(t, shortDir(t), s, &fakeGuest{})
			spec := testSpec("m1", policy)
			if err := h.Start(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			props := s.props["hangar-vm-m1.service"]
			if got := prop(props, "Restart"); got != want {
				t.Errorf("Restart=%v, want %s", got, want)
			}
			if got := prop(props, "StartLimitIntervalUSec"); got != uint64(0) {
				t.Errorf("StartLimitIntervalUSec=%v: systemd would give up restarting", got)
			}
			if got := prop(props, "CollectMode"); got != "inactive-or-failed" {
				t.Errorf("CollectMode=%v", got)
			}
			if got := prop(props, "RestartMaxDelayUSec"); got != uint64(60_000_000) {
				t.Errorf("RestartMaxDelayUSec=%v", got)
			}
			// systemd stopping the unit, as at host shutdown, waits for the
			// launcher to give the guest its grace.
			if got, want := prop(props, "TimeoutStopUSec"), usec(stopAsk+testGrace+testSlack+killGrace+drainWait); got != want {
				t.Errorf("TimeoutStopUSec=%v, want %d", got, want)
			}
			if got, _ := prop(props, "After").([]string); !slices.Equal(got, []string{"network.target"}) {
				t.Errorf("After=%v: at shutdown the network could go before the VM", got)
			}
			if got, _ := prop(props, "Before").([]string); !slices.Equal(got, []string{"hangar-node.service"}) {
				t.Errorf("Before=%v: at shutdown the agent could see the VM stop and start it again", got)
			}
			exec := fmt.Sprint(prop(props, "ExecStart"))
			if !strings.Contains(exec, os.Args[0]+" vmm --dir "+h.cfg.Dir+" --vm-user 200000 m1") {
				t.Errorf("ExecStart=%s", exec)
			}
			// systemd reads the flag as "-", ignoring the exit status.
			if !strings.HasSuffix(exec, "] false}]") {
				t.Errorf("ExecStart=%s ignores the launcher's exit status", exec)
			}

			ln, err := readLaunch(h.dir("m1"))
			if err != nil {
				t.Fatal(err)
			}
			if ln.Hash != spec.Hash() || ln.Spec.Hash() != spec.Hash() || ln.CloudHypervisor != os.Args[0] || ln.Cmdline != "quiet" ||
				ln.StopGrace != testGrace || ln.StopSlack != testSlack || ln.VMUser != DefaultVMUsers.First {
				t.Errorf("launch %+v", ln)
			}
			f, err := os.Open(filepath.Join(h.dir("m1"), bootFile))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			if fi, _ := f.Stat(); fi.Size()%512 != 0 {
				t.Errorf("the boot disk is %d bytes, not whole sectors", fi.Size())
			}
			cfg, err := bootdisk.Read(f)
			if err != nil {
				t.Fatal(err)
			}
			p := cfg.GetProcess()
			if !slices.Equal(p.GetArgs(), spec.Run.Command) || !slices.Equal(p.GetEnv(), spec.Run.Env) || p.GetWorkingDir() != "/srv" || p.GetUser() != "1000" {
				t.Errorf("process %v", p)
			}
			if cfg.GetHostname() != "web-server-1" || !slices.Equal(cfg.GetNameservers(), []string{"10.0.0.1"}) ||
				!slices.Equal(cfg.GetSearch(), []string{"proj.hangar.internal"}) {
				t.Errorf("hostname %q, nameservers %v, search %v", cfg.GetHostname(), cfg.GetNameservers(), cfg.GetSearch())
			}
			if i := cfg.GetInterfaces(); len(i) != 1 || i[0].GetMac() != "02:00:00:00:00:01" || i[0].GetAddress() != "10.0.0.2/24" || i[0].GetGateway() != "10.0.0.1" {
				t.Errorf("interfaces %v", i)
			}
			if vm, ok := listed(t, h, "m1"); !ok || vm.State != driver.VMRunning || vm.SpecHash != spec.Hash() || vm.Started.IsZero() {
				t.Errorf("listed %+v %t", vm, ok)
			}
		})
	}
}

// TestAVMMayOpenItsVolumes: the unit's device policy lets it open its
// volumes' zvols as it does its root disk's, and nothing else.
func TestAVMMayOpenItsVolumes(t *testing.T) {
	s := newFakeSystemd()
	h := newDriver(t, shortDir(t), s, &fakeGuest{})
	spec := testSpec("m1", driver.RestartAlways)
	spec.Disks = []driver.Volume{{DiskUID: "d1", Path: "/dev/zvol/hangar/disks/d1", Size: 1 << 30}}
	if err := h.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	got := prop(s.props["hangar-vm-m1.service"], "DeviceAllow")
	want := []pathPair{{"/dev/kvm", "rw"}, {"/dev/net/tun", "rw"}, {spec.Root.Path, "rwm"}, {"/dev/zvol/hangar/disks/d1", "rwm"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DeviceAllow=%v, want %v", got, want)
	}
	ln, err := readLaunch(h.dir("m1"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ln.Spec.Disks, spec.Disks) {
		t.Errorf("the launch attaches %+v, want %+v", ln.Spec.Disks, spec.Disks)
	}
}

func TestStartIsIdempotent(t *testing.T) {
	s := newFakeSystemd()
	dir := shortDir(t)
	h := newDriver(t, dir, s, &fakeGuest{})
	spec := testSpec("m1", driver.RestartAlways)
	if err := h.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	first, _ := listed(t, h, "m1")
	other := spec
	other.MemoryMiB = 1024
	// A new instance reads back what the first made.
	fresh := newDriver(t, dir, s, &fakeGuest{})
	for _, d := range []*Hypervisor{h, fresh} {
		if err := d.Start(t.Context(), spec); err != nil {
			t.Error(err)
		}
		if err := d.Start(t.Context(), other); err == nil {
			t.Error("started another spec over a running VM")
		}
		if vm, ok := listed(t, d, "m1"); !ok || !reflect.DeepEqual(vm, first) {
			t.Errorf("listed %+v %t, want %+v", vm, ok, first)
		}
	}
	if s.starts != 1 {
		t.Errorf("%d starts, want 1", s.starts)
	}
}

func TestExitedVMs(t *testing.T) {
	s := newFakeSystemd()
	dir := shortDir(t)
	h := newDriver(t, dir, s, &fakeGuest{})
	spec := testSpec("m1", driver.RestartNever)
	if err := h.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	s.exit(t, h, "m1", 3)
	for _, d := range []*Hypervisor{h, newDriver(t, dir, s, &fakeGuest{})} {
		if vm, ok := listed(t, d, "m1"); !ok || vm.State != driver.VMExited || vm.ExitCode != 3 || vm.SpecHash != spec.Hash() || !vm.Started.Equal(time.Unix(100, 0)) {
			t.Errorf("listed %+v %t", vm, ok)
		}
	}
	other := spec
	other.VCPUs = 4
	if err := h.Start(t.Context(), other); err == nil {
		t.Error("started another spec over an exited VM")
	}
	// The same spec runs again, and its old record goes.
	if err := h.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if vm, ok := listed(t, h, "m1"); !ok || vm.State != driver.VMRunning {
		t.Errorf("started again: %+v %t", vm, ok)
	}
	if exists(filepath.Join(h.dir("m1"), exitFile)) {
		t.Error("the old exit record is left")
	}

}

// TestInterruptedVMs: a VM whose unit went with no record and no stop,
// as at a reboot or with its launcher killed outright, starts again under
// always and on-failure, so it is not listed and the agent starts it; under
// never it has exited, with ExitNoRecord (decision 16).
func TestInterruptedVMs(t *testing.T) {
	for _, tt := range []struct {
		name   string
		policy driver.RestartPolicy
		listed bool
	}{
		{"always", driver.RestartAlways, false},
		{"on-failure", driver.RestartOnFailure, false},
		{"never", driver.RestartNever, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newFakeSystemd()
			dir := shortDir(t)
			h := newDriver(t, dir, s, &fakeGuest{})
			spec := testSpec("m1", tt.policy)
			if err := h.Start(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			delete(s.units, unitName("m1"))
			s.mu.Unlock()
			for _, d := range []*Hypervisor{h, newDriver(t, dir, s, &fakeGuest{})} {
				vm, ok := listed(t, d, "m1")
				if ok != tt.listed || ok && (vm.State != driver.VMExited || vm.ExitCode != ExitNoRecord || vm.SpecHash != spec.Hash()) {
					t.Errorf("listed %+v %t, want listed %t, exited with %d", vm, ok, tt.listed, ExitNoRecord)
				}
			}
			if err := h.Start(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			if vm, ok := listed(t, h, "m1"); !ok || vm.State != driver.VMRunning {
				t.Errorf("started again: %+v %t", vm, ok)
			}
			// A stop cut short after its unit went is a stop, not an
			// interruption.
			if err := os.WriteFile(filepath.Join(h.dir("m1"), stopFile), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			delete(s.units, unitName("m1"))
			s.mu.Unlock()
			if vm, ok := listed(t, h, "m1"); ok {
				t.Errorf("a VM stopped with its stop cut short is listed: %+v", vm)
			}
		})
	}
}

// TestAStaleStopMarkIsCleared: a stop cut short, then the machine wanted
// running again with the same spec, leaves the VM's next exit to its
// restart policy, not waiting for a stop that never comes.
func TestAStaleStopMarkIsCleared(t *testing.T) {
	s := newFakeSystemd()
	h := newDriver(t, shortDir(t), s, &fakeGuest{})
	spec := testSpec("m1", driver.RestartAlways)
	if err := h.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := h.Stop(ctx, "m1"); err == nil {
		t.Fatal("a Stop cut short says it stopped")
	}
	if err := h.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(h.dir("m1"), stopFile)) {
		t.Error("the stop's mark outlived the start")
	}
	// The container exits on its own, and the unit restarts it.
	writeExit(t, h, "m1", 0)
	if vm, ok := listed(t, h, "m1"); !ok || vm.State != driver.VMRunning {
		t.Errorf("listed %+v %t, want running: its policy restarts it", vm, ok)
	}
	if s.starts != 1 {
		t.Errorf("%d starts, want 1", s.starts)
	}
}

// stopped checks what a Stop leaves: no unit, no runtime files, the logs.
func stopped(t *testing.T, h *Hypervisor, s *fakeSystemd, uid string) {
	t.Helper()
	if !slices.Contains(s.stops(), unitName(uid)) {
		t.Error("the unit was not stopped")
	}
	if vm, ok := listed(t, h, uid); ok {
		t.Errorf("a stopped VM is listed: %+v", vm)
	}
	entries, _ := os.ReadDir(h.dir(uid))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{ConsoleLog}) {
		t.Errorf("the VM's directory holds %v, want only its log", names)
	}
	if logs, err := h.Logs(t.Context()); err != nil || !slices.Contains(logs, uid) {
		t.Errorf("logs %v %v", logs, err)
	}
}

func startWithLog(t *testing.T, h *Hypervisor, uid string) {
	t.Helper()
	if err := h.Start(t.Context(), testSpec(uid, driver.RestartAlways)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir(uid), ConsoleLog), []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStopAsksTheGuestFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeSystemd()
		g := &fakeGuest{}
		h := newDriver(t, shortDir(t), s, g)
		startWithLog(t, h, "m1")
		// The guest powers off a little after it is asked.
		g.stop = func(_ context.Context, uid string) error {
			time.AfterFunc(50*time.Millisecond, func() { writeExit(t, h, uid, 143) })
			return nil
		}
		start := time.Now()
		if err := h.Stop(t.Context(), "m1"); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d >= testGrace {
			t.Errorf("took %v, though the guest was off in 50ms", d)
		}
		if !slices.Equal(g.asked, []string{"m1"}) || !g.stopping[0] {
			t.Errorf("the guest was asked %v, marked as stopping %v", g.asked, g.stopping)
		}
		stopped(t, h, s, "m1")
		if err := h.Stop(t.Context(), "m1"); err != nil {
			t.Errorf("stopping again: %v", err)
		}
		if len(g.asked) != 1 {
			t.Error("a stopped VM's guest was asked again")
		}
	})
}

func TestStopKillsAGuestThatStaysUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newFakeSystemd()
		h := newDriver(t, shortDir(t), s, &fakeGuest{})
		startWithLog(t, h, "m1")
		start := time.Now()
		if err := h.Stop(t.Context(), "m1"); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d < testGrace+testSlack || d > testGrace+testSlack+time.Second {
			t.Errorf("killed after %v, want after the grace and the slack, %v", d, testGrace+testSlack)
		}
		stopped(t, h, s, "m1")
	})
}

// TestStopKillsAGuestThatDoesNotAnswer: a guest refusing the stop is
// killed at once, one not answering once the ask times out, in 3s.
func TestStopKillsAGuestThatDoesNotAnswer(t *testing.T) {
	for name, tt := range map[string]struct {
		stop     func(context.Context, string) error
		min, max time.Duration
	}{
		"refusing": {func(context.Context, string) error { return errors.New("connection refused") }, 0, testGrace / 2},
		"hanging": {func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		}, 3 * time.Second, 4 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newFakeSystemd()
				h := newDriver(t, shortDir(t), s, &fakeGuest{stop: tt.stop})
				startWithLog(t, h, "m1")
				start := time.Now()
				if err := h.Stop(t.Context(), "m1"); err != nil {
					t.Fatal(err)
				}
				if d := time.Since(start); d < tt.min || d > tt.max {
					t.Errorf("took %v, want between %v and %v", d, tt.min, tt.max)
				}
				stopped(t, h, s, "m1")
			})
		})
	}
}

// TestAStopCutShort: a Stop whose caller gives up leaves the VM listed,
// and its launcher waiting, for the next Stop to finish.
func TestAStopCutShort(t *testing.T) {
	s := newFakeSystemd()
	h := newDriver(t, shortDir(t), s, &fakeGuest{})
	startWithLog(t, h, "m1")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := h.Stop(ctx, "m1"); err == nil {
		t.Error("a Stop cut short says it stopped")
	}
	// The guest has powered off meanwhile: the launcher waits.
	writeExit(t, h, "m1", 143)
	if vm, ok := listed(t, h, "m1"); !ok || vm.State != driver.VMExited || vm.ExitCode != 143 {
		t.Errorf("listed %+v %t, want exited", vm, ok)
	}
	if err := h.Start(t.Context(), testSpec("m1", driver.RestartAlways)); err == nil {
		t.Error("started a VM whose launcher waits to be stopped")
	}
	if err := h.Stop(t.Context(), "m1"); err != nil {
		t.Fatal(err)
	}
	stopped(t, h, s, "m1")
}

func TestStopOfWhatIsNotThere(t *testing.T) {
	s := newFakeSystemd()
	g := &fakeGuest{}
	h := newDriver(t, shortDir(t), s, g)
	if err := h.Stop(t.Context(), "absent"); err != nil {
		t.Error(err)
	}
	// An exited VM: nothing to ask, its files go.
	startWithLog(t, h, "m1")
	s.exit(t, h, "m1", 0)
	if err := h.Stop(t.Context(), "m1"); err != nil {
		t.Fatal(err)
	}
	if len(g.asked) != 0 || len(s.stops()) != 0 {
		t.Errorf("asked %v, stopped %v", g.asked, s.stops())
	}
	if _, ok := listed(t, h, "m1"); ok {
		t.Error("listed after Stop")
	}
	// A VM never logging leaves no directory.
	if err := h.Start(t.Context(), testSpec("m2", driver.RestartAlways)); err != nil {
		t.Fatal(err)
	}
	if err := h.Stop(t.Context(), "m2"); err != nil {
		t.Fatal(err)
	}
	if exists(h.dir("m2")) {
		t.Error("the directory of a VM with no log is left")
	}
	// A unit left failed, its name taken, is reset by a stop, and by a
	// start.
	for _, uid := range []string{"m3", "m4"} {
		s.units[unitName(uid)] = &unitState{Name: unitName(uid), Active: "failed"}
	}
	if err := h.Stop(t.Context(), "m3"); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(t.Context(), testSpec("m4", driver.RestartAlways)); err != nil {
		t.Fatalf("starting over a failed unit: %v", err)
	}
	if _, ok := s.units[unitName("m3")]; ok {
		t.Error("a failed unit outlived a stop")
	}
}

func TestLogsGoOnlyWithTheVM(t *testing.T) {
	s := newFakeSystemd()
	h := newDriver(t, shortDir(t), s, &fakeGuest{stop: func(context.Context, string) error { return errors.New("no") }})
	startWithLog(t, h, "m1")
	if err := h.DeleteLogs(t.Context(), "m1"); err == nil {
		t.Error("deleted the logs of a running VM")
	}
	s.exit(t, h, "m1", 1)
	if err := h.DeleteLogs(t.Context(), "m1"); err == nil {
		t.Error("deleted the logs of a listed VM")
	}
	if err := h.Stop(t.Context(), "m1"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := h.DeleteLogs(t.Context(), "m1"); err != nil {
			t.Fatal(err)
		}
	}
	if exists(h.dir("m1")) {
		t.Error("the VM's directory is left")
	}
	if logs, err := h.Logs(t.Context()); err != nil || len(logs) != 0 {
		t.Errorf("logs %v %v", logs, err)
	}
}

// TestWhatIsNotTheDrivers: units and files outside its names are never
// listed or touched, and names climbing out are refused.
func TestWhatIsNotTheDrivers(t *testing.T) {
	s := newFakeSystemd()
	base := shortDir(t)
	dir := filepath.Join(base, "vms")
	h := newDriver(t, dir, s, &fakeGuest{})
	for _, name := range []string{"hangar-vmdecoy.service", "decoy.service", "hangar-vm-.service", "hangar-vm-a.b.service", "hangar-vm-x.socket"} {
		s.units[name] = &unitState{Name: name, Active: "active"}
	}
	outside := filepath.Join(base, "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{".hidden", "not a uid"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
		// As a VM's directory, with a spec and an exit record.
		for _, f := range []string{ConsoleLog, specFile, exitFile} {
			if err := os.WriteFile(filepath.Join(dir, d, f), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "stray-file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if vms, err := h.VMs(t.Context()); err != nil || len(vms) != 0 {
		t.Errorf("VMs %+v %v", vms, err)
	}
	if logs, err := h.Logs(t.Context()); err != nil || len(logs) != 0 {
		t.Errorf("logs %v %v", logs, err)
	}
	for _, uid := range []string{"", "..", "../outside", "a/b", "-x", ".hidden", "not a uid", strings.Repeat("x", 65)} {
		if err := h.Stop(t.Context(), uid); err == nil {
			t.Errorf("stopped %q", uid)
		}
		if err := h.DeleteLogs(t.Context(), uid); err == nil {
			t.Errorf("deleted the logs of %q", uid)
		}
		spec := testSpec(uid, driver.RestartAlways)
		if err := h.Start(t.Context(), spec); err == nil {
			t.Errorf("started %q", uid)
		}
	}
	if len(s.stops()) != 0 {
		t.Errorf("stopped %v", s.stops())
	}
	for _, p := range []string{outside, filepath.Join(dir, ".hidden", ConsoleLog), filepath.Join(dir, "not a uid", ConsoleLog), filepath.Join(dir, "stray-file")} {
		if !exists(p) {
			t.Errorf("%s is gone", p)
		}
	}
}

func TestAFailedListIsNoEmptyOne(t *testing.T) {
	s := newFakeSystemd()
	h := newDriver(t, shortDir(t), s, &fakeGuest{})
	s.listErr = errors.New("D-Bus down")
	if _, err := h.VMs(t.Context()); err == nil {
		t.Error("VMs with systemd unreachable")
	}
	if err := h.Start(t.Context(), testSpec("m1", driver.RestartAlways)); err == nil {
		t.Error("started with systemd unreachable")
	}
	if err := h.DeleteLogs(t.Context(), "m1"); err == nil {
		t.Error("deleted logs with systemd unreachable")
	}
}

func TestSpecsNoVMCanRun(t *testing.T) {
	h := newDriver(t, shortDir(t), newFakeSystemd(), &fakeGuest{})
	for name, change := range map[string]func(*driver.VMSpec){
		"no vCPUs":            func(s *driver.VMSpec) { s.VCPUs = 0 },
		"no memory":           func(s *driver.VMSpec) { s.MemoryMiB = 0 },
		"another's root":      func(s *driver.VMSpec) { s.Root.MachineUID = "m2" },
		"another's interface": func(s *driver.VMSpec) { s.Interfaces[0].MachineUID = "m2" },
		"no device":           func(s *driver.VMSpec) { s.Interfaces[0].Device = "" },
		"no policy":           func(s *driver.VMSpec) { s.Restart = 7 },
		"a volume without a path": func(s *driver.VMSpec) {
			s.Disks = []driver.Volume{{DiskUID: "d1"}}
		},
		"a volume twice": func(s *driver.VMSpec) {
			s.Disks = []driver.Volume{{DiskUID: "d1", Path: "/dev/zvol/hangar/disks/d1"}, {DiskUID: "d1", Path: "/dev/zvol/hangar/disks/d1"}}
		},
		"the root as a volume": func(s *driver.VMSpec) {
			s.Disks = []driver.Volume{{DiskUID: "d1", Path: s.Root.Path}}
		},
	} {
		spec := testSpec("m1", driver.RestartAlways)
		spec.Interfaces = slices.Clone(spec.Interfaces)
		change(&spec)
		if err := h.Start(t.Context(), spec); err == nil {
			t.Errorf("%s: started", name)
		}
	}
	if exists(h.dir("m1")) {
		t.Error("a refused spec left a directory")
	}
}

func TestNewRefusesItsDirectory(t *testing.T) {
	for _, dir := range []string{"relative", "/a/../b", "/" + strings.Repeat("d", 40)} {
		_, err := New(t.Context(), Config{Dir: dir, CloudHypervisor: os.Args[0], Kernel: os.Args[0], Initramfs: os.Args[0],
			Launcher: []string{"x"}, systemd: newFakeSystemd(), guest: &fakeGuest{}, etc: testEtc(t)})
		if err == nil {
			t.Errorf("took %q", dir)
		}
	}
}

func TestHostnames(t *testing.T) {
	for machine, want := range map[string]string{
		"proj/web":                        "web",
		"proj/Web_Server.1":               "web-server-1",
		"web":                             "web",
		"proj/" + strings.Repeat("a", 70): strings.Repeat("a", 63),
		"proj/---":                        "m1-uid-abcde",
		"proj/":                           "m1-uid-abcde",
	} {
		if got := hostname(driver.VMSpec{Machine: machine, MachineUID: "M1_uid-abcdefgh"}); got != want {
			t.Errorf("hostname of %q: %q, want %q", machine, got, want)
		}
	}
}

// TestOnlyTheFirstInterfaceRoutesByDefault: a machine on several networks
// has its default route by its first interface alone, as the guest takes
// no more than one.
func TestOnlyTheFirstInterfaceRoutesByDefault(t *testing.T) {
	spec := testSpec("m1", driver.RestartAlways)
	second := spec.Interfaces[0]
	second.Name, second.NetworkUID, second.MAC = "eth1", "n2", "02:00:00:00:00:02"
	second.Address, second.Gateway = netip.MustParsePrefix("10.1.0.2/24"), netip.MustParseAddr("10.1.0.1")
	spec.Interfaces = append(spec.Interfaces, second)
	b, err := (&Hypervisor{}).bootDisk(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := bootdisk.Read(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if i := cfg.GetInterfaces(); len(i) != 2 || i[0].GetGateway() != "10.0.0.1" || i[1].GetGateway() != "" || i[1].GetAddress() != "10.1.0.2/24" {
		t.Errorf("interfaces %v", i)
	}
}

// TestTheBootDiskCarriesVolumes: each mount goes on the boot disk with the
// device its volume is attached as, after the root and boot disks; a mount
// of no volume of the VM's is refused.
func TestTheBootDiskCarriesVolumes(t *testing.T) {
	spec := testSpec("m1", driver.RestartAlways)
	spec.Disks = []driver.Volume{{DiskUID: "d1", Path: "/dev/zvol/a"}, {DiskUID: "d2", Path: "/dev/zvol/b"}}
	spec.Mounts = []driver.Mount{
		{Disk: 1, Name: "pgdata", Target: "/var/lib/postgresql/data"},
		{Disk: 0, Name: "logs", Target: "/var/log", ReadOnly: true, Nocopy: true, Subpath: "pg"},
	}
	b, err := (&Hypervisor{}).bootDisk(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := bootdisk.Read(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	want := []*guestv1.Volume{
		{Device: "/dev/vdd", Name: "pgdata", Target: "/var/lib/postgresql/data"},
		{Device: "/dev/vdc", Name: "logs", Target: "/var/log", ReadOnly: true, Nocopy: true, Subpath: "pg"},
	}
	if v := cfg.GetVolumes(); len(v) != 2 || !proto.Equal(v[0], want[0]) || !proto.Equal(v[1], want[1]) {
		t.Errorf("volumes %v, want %v", v, want)
	}
	for _, m := range []driver.Mount{{Disk: 2, Target: "/x"}, {Disk: -1, Target: "/x"}, {Disk: 0}} {
		bad := spec
		bad.Mounts = []driver.Mount{m}
		if err := checkSpec(bad); err == nil {
			t.Errorf("mount %+v accepted", m)
		}
	}
}

// TestTheBootDiskNamesItsSecrets: a container's boot disk names its
// Secrets, files and env, with the magic an older hangar-init refuses; one
// naming none keeps the first magic.
func TestTheBootDiskNamesItsSecrets(t *testing.T) {
	spec := testSpec("m1", driver.RestartAlways)
	plain, err := (&Hypervisor{}).bootDisk(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(plain, []byte("HANGARBOOT1\n")) {
		t.Errorf("a disk naming no secrets opens %q", plain[:12])
	}
	spec.SecretFiles = []driver.SecretFile{{Source: "db", Target: "db", Key: "password", UID: 1000, GID: 1001, Mode: 0o440}, {Source: "tls", Target: "certs", Mode: 0o400}}
	spec.SecretEnv = []driver.SecretEnv{{Name: "TOKEN", Secret: "api", Key: "token"}}
	b, err := (&Hypervisor{}).bootDisk(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte("HANGARBOOT2\n")) {
		t.Errorf("a disk naming secrets opens %q", b[:12])
	}
	cfg, err := bootdisk.Read(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	want := &guestv1.BootConfig{
		Secrets: []*guestv1.SecretFile{
			{Source: "db", Target: "db", Key: "password", Uid: 1000, Gid: 1001, Mode: 0o440},
			{Source: "tls", Target: "certs", Mode: 0o400},
		},
		SecretEnv: []*guestv1.SecretEnv{{Name: "TOKEN", Secret: "api", Key: "token"}},
	}
	got := &guestv1.BootConfig{Secrets: cfg.GetSecrets(), SecretEnv: cfg.GetSecretEnv()}
	if !proto.Equal(got, want) {
		t.Errorf("the disk's secrets: %v, want %v", got, want)
	}
}

// TestVolumesAreWhereTheirDevicesSay: Cloud Hypervisor gets a container's
// volumes after its root and boot disks, and a firmware VM's from the
// first, as computeapi names their devices in a disk's status and the boot
// disk names them to the guest.
func TestVolumesAreWhereTheirDevicesSay(t *testing.T) {
	disksOf := func(args []string) []string {
		i := slices.Index(args, "--disk")
		var out []string
		for _, a := range args[i+1:] {
			if strings.HasPrefix(a, "--") {
				break
			}
			out = append(out, a)
		}
		return out
	}
	spec := testSpec("m1", driver.RestartAlways)
	spec.Disks = []driver.Volume{{DiskUID: "d1"}, {DiskUID: "d2"}}
	ctr := disksOf(chArgs(launch{Spec: spec}, "/d", 0))
	fw := spec
	fw.Firmware = true
	firm := disksOf(firmwareArgs(launch{Spec: fw}, "/d", 0))
	for n := range spec.Disks {
		node := "/d/" + volumeNode(n) + ","
		if at := computeapi.FirstContainerDisk + n; at >= len(ctr) || !strings.HasPrefix(ctr[at], "path="+node) {
			t.Errorf("a container's volume %d is not disk %d: %v", n, at, ctr)
		}
		if n >= len(firm) || !strings.HasPrefix(firm[n], "path="+node) {
			t.Errorf("a firmware VM's volume %d is not disk %d: %v", n, n, firm)
		}
	}
}

// TestEveryNetHasItsOffloads: each tap of a container, a firmware VM and a
// file share's server is a --net with the checksum, TSO and UFO offloads
// on, which Cloud Hypervisor v54 turned off by default; a firmware VM alone
// gets nested virtualization, and a converter no --net at all.
func TestEveryNetHasItsOffloads(t *testing.T) {
	ctr := testSpec("m1", driver.RestartAlways)
	ctr.Interfaces = append(slices.Clone(ctr.Interfaces), driver.Interface{MachineUID: "m1", Name: "eth1", NetworkUID: "n2", MAC: "02:00:00:00:00:02"})
	fw := ctr
	fw.Firmware = true
	srv := serverSpec("s1")
	conv := converterSpec("/f", "/t")
	for name, c := range map[string]struct {
		args   []string
		nets   []string
		nested bool
	}{
		"container": {chArgs(launch{Spec: ctr}, "/d", 2), []string{
			"fd=3,mac=02:00:00:00:00:01,offload_csum=on,offload_tso=on,offload_ufo=on",
			"fd=4,mac=02:00:00:00:00:02,offload_csum=on,offload_tso=on,offload_ufo=on",
		}, false},
		"firmware VM": {firmwareArgs(launch{Spec: fw}, "/d", 2), []string{
			"fd=3,mac=02:00:00:00:00:01,offload_csum=on,offload_tso=on,offload_ufo=on",
			"fd=4,mac=02:00:00:00:00:02,offload_csum=on,offload_tso=on,offload_ufo=on",
		}, true},
		"file share server": {chArgs(launch{Spec: srv}, "/d", 1), []string{
			"fd=3,mac=02:00:00:00:00:01,offload_csum=on,offload_tso=on,offload_ufo=on",
		}, false},
		"converter": {chArgs(launch{Spec: conv}, "/d", 0), nil, false},
	} {
		var nets []string
		if i := slices.Index(c.args, "--net"); i >= 0 {
			for _, a := range c.args[i+1:] {
				if strings.HasPrefix(a, "--") {
					break
				}
				nets = append(nets, a)
			}
		}
		if !slices.Equal(nets, c.nets) {
			t.Errorf("%s: --net %q, want %q", name, nets, c.nets)
		}
		cpus := c.args[slices.Index(c.args, "--cpus")+1]
		if got := strings.HasSuffix(cpus, ",nested=on"); got != c.nested {
			t.Errorf("%s: --cpus %q, nested=on %v, want %v", name, cpus, got, c.nested)
		}
		if strings.Count(strings.Join(c.args, " "), "nested") > 1 {
			t.Errorf("%s: nested more than once in %q", name, c.args)
		}
	}
}

// TestEveryContainerGetsTheTailscaleDisk: every container VM, joining a
// tailnet or not, gets the host's tailscale disk, read-only, after its
// volumes, so their devices stay where they were, at the device its boot
// disk names; its boot disk says the tailnet it joins as it boots, if any,
// and never a key. A file missing as a VM starts leaves that VM without
// the disk, never unable to start; a firmware VM, a share's server or a
// converter gets none.
func TestEveryContainerGetsTheTailscaleDisk(t *testing.T) {
	ctx := t.Context()
	img := filepath.Join(t.TempDir(), "tailscale.img")
	if err := os.WriteFile(img, []byte("ext4"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newDriverWith(t, shortDir(t), newFakeSystemd(), &fakeGuest{}, func(c *Config) { c.TailscaleDisk = img })
	disksOf := func(uid string) []string {
		t.Helper()
		ln, err := readLaunch(h.dir(uid))
		if err != nil {
			t.Fatal(err)
		}
		args := chArgs(ln, h.dir(uid), 0)
		var out []string
		for _, a := range args[slices.Index(args, "--disk")+1:] {
			if strings.HasPrefix(a, "--") {
				break
			}
			out = append(out, a)
		}
		return out
	}
	bootOf := func(uid string) *guestv1.BootConfig {
		t.Helper()
		f, err := os.Open(filepath.Join(h.dir(uid), bootFile))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		cfg, err := bootdisk.Read(f)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	joining := testSpec("m1", driver.RestartAlways)
	joining.Disks = []driver.Volume{{DiskUID: "d1", Path: "/dev/zvol/a"}}
	joining.Tailscale = &driver.TailscaleSpec{Hostname: "box", AcceptRoutes: true}
	plain := testSpec("m2", driver.RestartAlways)
	for _, s := range []driver.VMSpec{joining, plain} {
		if err := h.Start(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if d := disksOf("m1"); len(d) != 4 || d[3] != "path="+img+",image_type=raw,readonly=on" || !strings.HasPrefix(d[2], "path="+filepath.Join(h.dir("m1"), volumeNode(0))+",") {
		t.Errorf("a joining container's disks: %q; want its volume at vdc, the tailscale disk read-only at vdd", d)
	}
	if cfg := bootOf("m1"); cfg.GetTailscaleDisk() != "/dev/vdd" || !proto.Equal(cfg.GetTailscale(), &guestv1.Tailscale{Hostname: "box", AcceptRoutes: true}) {
		t.Errorf("a joining container's boot disk: disk %q, tailnet %v", cfg.GetTailscaleDisk(), cfg.GetTailscale())
	}
	if d := disksOf("m2"); len(d) != 3 || d[2] != "path="+img+",image_type=raw,readonly=on" {
		t.Errorf("a container joining none: disks %q; want the tailscale disk at vdc", d)
	}
	if cfg := bootOf("m2"); cfg.GetTailscaleDisk() != "/dev/vdc" || cfg.GetTailscale() != nil {
		t.Errorf("a container joining none: disk %q, tailnet %v", cfg.GetTailscaleDisk(), cfg.GetTailscale())
	}

	if err := h.Start(ctx, serverSpec("m3")); err != nil {
		t.Fatal(err)
	}
	if ln, _ := readLaunch(h.dir("m3")); ln.TailscaleDisk != "" {
		t.Error("a share's server got the tailscale disk")
	}

	if err := os.Remove(img); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(ctx, testSpec("m4", driver.RestartAlways)); err != nil {
		t.Fatalf("a container started as the disk is missing: %v", err)
	}
	if d := disksOf("m4"); len(d) != 2 || bootOf("m4").GetTailscaleDisk() != "" {
		t.Errorf("the disk missing: disks %q, boot disk names %q; want neither", d, bootOf("m4").GetTailscaleDisk())
	}

	bad := testSpec("m5", driver.RestartAlways)
	bad.Tailscale = &driver.TailscaleSpec{}
	if err := checkSpec(bad); err == nil {
		t.Error("a tailnet with no hostname accepted")
	}
}

// TestABootDiskFollowsItsTailnet: a container's boot disk rewritten for a
// tailnet joined, changed or left while it runs says it, renamed over the
// old as a server's export is, with its tailscale disk where it was; its
// hash stays. A server's VM has no tailnet to take.
func TestABootDiskFollowsItsTailnet(t *testing.T) {
	ctx := t.Context()
	img := filepath.Join(t.TempDir(), "tailscale.img")
	if err := os.WriteFile(img, []byte("ext4"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newDriverWith(t, shortDir(t), newFakeSystemd(), &fakeGuest{}, func(c *Config) { c.TailscaleDisk = img })
	spec := testSpec("m1", driver.RestartAlways)
	if err := h.Start(ctx, spec); err != nil {
		t.Fatal(err)
	}
	setVMUser(t, h.dir("m1"), os.Getgid())
	boot := func() *guestv1.BootConfig {
		t.Helper()
		f, err := os.Open(filepath.Join(h.dir("m1"), bootFile))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		cfg, err := bootdisk.Read(f)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	for _, ts := range []*driver.TailscaleSpec{{Hostname: "box"}, {Hostname: "dev", AcceptRoutes: true}, nil} {
		if err := h.SetBootTailscale(ctx, "m1", ts); err != nil {
			t.Fatal(err)
		}
		var want *guestv1.Tailscale
		if ts != nil {
			want = &guestv1.Tailscale{Hostname: ts.Hostname, AcceptRoutes: ts.AcceptRoutes}
		}
		if cfg := boot(); !proto.Equal(cfg.GetTailscale(), want) || cfg.GetTailscaleDisk() != "/dev/vdc" {
			t.Errorf("told %+v: the boot disk joins %v, its disk %q", ts, cfg.GetTailscale(), cfg.GetTailscaleDisk())
		}
		ln, err := readLaunch(h.dir("m1"))
		recorded := ln.Spec.Tailscale == nil && ts == nil || ln.Spec.Tailscale != nil && ts != nil && *ln.Spec.Tailscale == *ts
		if err != nil || !recorded {
			t.Errorf("told %+v: the spec file says %+v, %v", ts, ln.Spec.Tailscale, err)
		}
	}
	vms, err := h.VMs(ctx)
	if err != nil || len(vms) != 1 || vms[0].SpecHash != spec.Hash() {
		t.Errorf("VMs %+v, %v; want m1 of its hash", vms, err)
	}
	if err := h.Start(ctx, serverSpec("m2")); err != nil {
		t.Fatal(err)
	}
	if err := h.SetBootTailscale(ctx, "m2", &driver.TailscaleSpec{Hostname: "box"}); err == nil {
		t.Error("a share's server was given a tailnet")
	}
	if err := h.SetBootTailscale(ctx, "m3", nil); err == nil {
		t.Error("a VM never started was given a boot disk")
	}
}

// TestTheBootDiskCarriesIPv6: each interface's /128 goes on the boot disk,
// and the IPv6 default route by the first alone, through the gateway; an
// interface without one has none.
func TestTheBootDiskCarriesIPv6(t *testing.T) {
	spec := testSpec("m1", driver.RestartAlways)
	spec.Interfaces[0].IPv6 = netip.MustParseAddr("2001:db8:0:1:8a3f:12c4:9e01:77b2")
	second := spec.Interfaces[0]
	second.Name, second.NetworkUID, second.MAC = "eth1", "n2", "02:00:00:00:00:02"
	second.IPv6 = netip.MustParseAddr("2001:db8:0:1:1:2:3:4")
	third := second
	third.Name, third.MAC, third.IPv6 = "eth2", "02:00:00:00:00:03", netip.Addr{}
	spec.Interfaces = append(spec.Interfaces, second, third)
	b, err := (&Hypervisor{}).bootDisk(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := bootdisk.Read(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	i := cfg.GetInterfaces()
	if i[0].GetIpv6() != "2001:db8:0:1:8a3f:12c4:9e01:77b2/128" || i[0].GetIpv6Gateway() != "fe80::1" ||
		i[1].GetIpv6() != "2001:db8:0:1:1:2:3:4/128" || i[1].GetIpv6Gateway() != "" ||
		i[2].GetIpv6() != "" || i[2].GetIpv6Gateway() != "" {
		t.Errorf("interfaces %v", i)
	}
}
