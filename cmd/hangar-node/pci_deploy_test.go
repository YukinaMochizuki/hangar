package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/node/driver/hostpci/hostpcitest"
)

// The pci step of deploy/host gives the devices this command offers to
// vfio-pci; these tests run that shell code, with bash, on a sysfs of their
// own.

// pciHost is a host's sysfs and /etc for the pci step, with a graphics card
// of two functions.
type pciHost struct {
	t           *testing.T
	sysfs, root string
	// dracut is whether the host's initramfs is dracut's.
	dracut bool
}

func newPCIHost(t *testing.T) *pciHost {
	t.Helper()
	h := &pciHost{t: t, sysfs: t.TempDir(), root: t.TempDir()}
	for _, dir := range []string{"class/net", "class/block"} {
		if err := os.MkdirAll(filepath.Join(h.sysfs, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.put(hostpcitest.GPU, hostpcitest.Audio)
	return h
}

func (h *pciHost) put(functions ...hostpcitest.Function) {
	h.t.Helper()
	hostpcitest.Put(h.t, h.sysfs, functions...)
	for _, f := range functions {
		h.write("bus/pci/devices/"+f.Address+"/modalias", "pci:"+f.Vendor+f.Device)
	}
}

func (h *pciHost) write(path, content string) {
	h.t.Helper()
	path = filepath.Join(h.sysfs, path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// link puts the class entry of a disk or interface at path, which is under
// its PCI device or a virtual one.
func (h *pciHost) link(class, path string) {
	h.t.Helper()
	if err := os.Symlink(filepath.Join(h.sysfs, path), filepath.Join(h.sysfs, "class", class, filepath.Base(path))); err != nil {
		h.t.Fatal(err)
	}
}

// run runs script after the step is sourced, with devices offered and held
// the disks in use, empty to ask the disks themselves, and returns what it
// printed and whether it succeeded.
func (h *pciHost) run(devices, held, script string) (stdout, stderr string, ok bool) {
	h.t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		h.t.Skip("no bash")
	}
	host, err := filepath.Abs("../../deploy/host")
	if err != nil {
		h.t.Fatal(err)
	}
	// The test reads what bash does, so go test's cache knows it changed.
	for _, f := range []string{"lib.sh", "steps/55-pci.sh"} {
		if _, err := os.ReadFile(filepath.Join(host, f)); err != nil {
			h.t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", `set -euo pipefail
. "$1/lib.sh"
PCI_SYSFS=$SYSFS
. "$1/steps/55-pci.sh"
for v in PCI_MODPROBE PCI_DRACUT PCI_INITRAMFS_TOOLS; do declare "$v=$ROOT${!v}"; done
need_initramfs() { echo stale; }
pkg_installed() { [ "$1" = dracut ] && [ "$IS_DRACUT" = true ]; }
modprobe() { case $2 in *0x2d04*) printf 'nouveau\nvfio_pci\n' ;; *0x22eb*) echo snd_hda_intel ;; esac }
[ -z "$HELD" ] || pci_disk_free() { case " $HELD " in *" ${1#/dev/} "*) return 1 ;; esac; }
`+script, "bash", host)
	cmd.Env = append(os.Environ(), "SYSFS="+h.sysfs, "ROOT="+h.root, "HANGAR_PCI_DEVICES="+devices, "HELD="+held, fmt.Sprintf("IS_DRACUT=%t", h.dracut))
	var o, e strings.Builder
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err == nil
}

// files are what the step has written, by path.
func (h *pciHost) files() map[string]string {
	h.t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(h.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		out[strings.TrimPrefix(path, h.root)] = string(b)
		return err
	}); err != nil {
		h.t.Fatal(err)
	}
	return out
}

// TestThePCIStepGivesDevicesFromBoot: the step has vfio-pci take every
// function of a device before the host's drivers, in the initramfs too,
// whichever tool makes it; run again it changes nothing, and with no device
// offered any more it takes all of that back.
func TestThePCIStepGivesDevicesFromBoot(t *testing.T) {
	for _, tt := range []struct {
		dracut     bool
		path, says string
	}{
		{true, "/etc/dracut.conf.d/hangar-vfio.conf", `force_drivers+=" vfio-pci "`},
		{false, "/usr/share/initramfs-tools/modules.d/hangar-vfio", "\nvfio-pci\n"},
	} {
		h := newPCIHost(t)
		h.dracut = tt.dracut
		out, errs, ok := h.run("gpu0=0000:01:00.0", "", "pci_apply")
		if !ok || !strings.Contains(out, "stale") {
			t.Fatalf("dracut %t: the step printed %q and %s", tt.dracut, out, errs)
		}
		files := h.files()
		for _, want := range []string{
			"\noptions vfio-pci ids=10de:2d04,10de:22eb disable_idle_d3=1\n", "\nsoftdep nouveau pre: vfio-pci\n", "\nsoftdep snd_hda_intel pre: vfio-pci\n",
		} {
			if got := files["/etc/modprobe.d/hangar-vfio.conf"]; !strings.Contains(got, want) {
				t.Errorf("dracut %t: modprobe's file %q lacks %q", tt.dracut, got, want)
			}
		}
		if len(files) != 2 || !strings.Contains(files[tt.path], tt.says) {
			t.Errorf("dracut %t: wrote %q", tt.dracut, files)
		}
		if out, errs, ok := h.run("gpu0=0000:01:00.0", "", `pci_apply; echo "changes $CHANGES"`); !ok || out != "changes 0\n" {
			t.Errorf("dracut %t: a second run printed %q and %s", tt.dracut, out, errs)
		}
		if out, errs, ok := h.run("", "", "pci_apply"); !ok || !strings.Contains(out, "stale") || len(h.files()) != 0 {
			t.Errorf("dracut %t: with no device, the step printed %q and %s, and left %q", tt.dracut, out, errs, h.files())
		}
	}
}

// TestThePCIStepRefusesWhatTheHostNeeds: a device the host cannot give away
// whole, or has in use, is refused before anything is written, as the next
// boot would be without it.
func TestThePCIStepRefusesWhatTheHostNeeds(t *testing.T) {
	const nvme = "0000:02:00.0"
	disk := hostpcitest.Function{Address: nvme, Group: "14", Class: "0x010802", Vendor: "0x144d", Device: "0xa80a"}
	nic := hostpcitest.Function{Address: nvme, Group: "14", Class: "0x020000", Vendor: "0x8086", Device: "0x1533"}
	onDisk := func(h *pciHost) {
		h.put(disk)
		h.write("bus/pci/devices/"+nvme+"/nvme/nvme0/nvme0n1/size", "1")
		h.write("bus/pci/devices/"+nvme+"/nvme/nvme0/nvme0n1/nvme0n1p1/partition", "1")
		h.link("block", "bus/pci/devices/"+nvme+"/nvme/nvme0/nvme0n1")
		h.link("block", "bus/pci/devices/"+nvme+"/nvme/nvme0/nvme0n1/nvme0n1p1")
	}
	onNIC := func(flags string) func(*pciHost) {
		return func(h *pciHost) {
			h.put(nic)
			h.write("bus/pci/devices/"+nvme+"/net/eth0/flags", flags)
			h.link("net", "bus/pci/devices/"+nvme+"/net/eth0")
		}
	}
	for name, tt := range map[string]struct {
		devices, held string
		change        func(*pciHost)
		says          string // empty for one that is not refused
	}{
		"a disk in use": {"d=" + nvme, "nvme0n1", onDisk, nvme + " is the host's own: it uses nvme0n1 there"},
		"a disk in use of more than one path": {"d=" + nvme, "nvme0n1", func(h *pciHost) {
			h.put(disk)
			h.write("bus/pci/devices/"+nvme+"/nvme/nvme0/address", "x")
			h.write("devices/virtual/nvme-subsystem/nvme-subsys0/nvme0n1/size", "1")
			if err := os.Symlink(filepath.Join(h.sysfs, "bus/pci/devices", nvme, "nvme/nvme0"), filepath.Join(h.sysfs, "devices/virtual/nvme-subsystem/nvme-subsys0/nvme0")); err != nil {
				t.Fatal(err)
			}
			h.link("block", "devices/virtual/nvme-subsystem/nvme-subsys0/nvme0n1")
		}, "it uses nvme0n1 there"},
		"another disk in use": {"d=" + nvme, "sda", onDisk, ""},
		"an interface up":     {"n=" + nvme, "", onNIC("0x1003"), nvme + " is the host's own: it uses eth0 there"},
		"a disk that cannot be asked": {"d=" + nvme, "", func(h *pciHost) {
			h.put(disk)
			h.write("bus/pci/devices/"+nvme+"/nvme/nvme0/hangar-no-such-disk/size", "1")
			h.link("block", "bus/pci/devices/"+nvme+"/nvme/nvme0/hangar-no-such-disk")
		}, "it uses hangar-no-such-disk there"},
		"an interface down": {"n=" + nvme, "", onNIC("0x1002"), ""},
		"a virtual function's interface up": {"n=" + nvme, "", func(h *pciHost) {
			onNIC("0x1002")(h)
			vf := nic
			vf.Address, vf.Group, vf.Device = "0000:02:10.0", "15", "0x1520"
			h.put(vf)
			h.write("bus/pci/devices/"+vf.Address+"/net/eth1/flags", "0x1003")
			h.link("net", "bus/pci/devices/"+vf.Address+"/net/eth1")
			if err := os.Symlink(filepath.Join(h.sysfs, "bus/pci/devices", vf.Address), filepath.Join(h.sysfs, "bus/pci/devices", nvme, "virtfn0")); err != nil {
				t.Fatal(err)
			}
		}, nvme + " is the host's own: it uses eth1 there"},
		"a bridge":             {"b=" + nvme, "", func(h *pciHost) { d := disk; d.Class = "0x060400"; h.put(d) }, nvme + " is a PCI bridge"},
		"none at the address":  {"gpu0=0000:09:00.0", "", nil, "no such PCI device"},
		"no IOMMU":             {"d=" + nvme, "", func(h *pciHost) { d := disk; d.Group = ""; h.put(d) }, "has no IOMMU group"},
		"a neighbour":          {"gpu0=0000:01:00.0", "", func(h *pciHost) { d := disk; d.Group = "13"; h.put(d) }, nvme + " shares an IOMMU group"},
		"a neighbour's bridge": {"gpu0=0000:01:00.0", "", func(h *pciHost) { d := disk; d.Group, d.Class = "13", "0x060400"; h.put(d) }, ""},
		"a twin":               {"gpu0=0000:01:00.0", "", func(h *pciHost) { g := hostpcitest.GPU; g.Address, g.Group = nvme, "14"; h.put(g) }, nvme + " is the same model"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPCIHost(t)
			if tt.change != nil {
				tt.change(h)
			}
			_, errs, ok := h.run(tt.devices, tt.held, "pci_apply")
			if tt.says == "" {
				if !ok || len(h.files()) == 0 {
					t.Errorf("refused: %s", errs)
				}
				return
			}
			if ok || !strings.Contains(errs, tt.says) || len(h.files()) != 0 {
				t.Errorf("ok %t, said %s, wrote %q; want a refusal saying %q", ok, errs, h.files(), tt.says)
			}
		})
	}
}

// TestTheHostEnvFilesPCIDevices: load_env takes the devices hangar-node
// takes, each name and address once.
func TestTheHostEnvFilesPCIDevices(t *testing.T) {
	h := newPCIHost(t)
	example, err := filepath.Abs("../../deploy/host/host.env.example")
	if err != nil {
		t.Fatal(err)
	}
	for devices, want := range map[string]string{
		"gpu0=0000:01:00.0":                       "",
		"gpu0=0000:01:00.0 gpu1=0000:02:00.0":     "",
		"gpu0=0000:01:00.0 gpu0=0000:02:00.0":     "each name and each address once",
		"gpu0=0000:01:00.0 gpu1=0000:01:00.0":     "each name and each address once",
		"gpu0=01:00.0":                            "must be NAME=ADDRESS",
		"gpu0=0000:01:00.0  gpu1=0000:02:00.0":    "must be NAME=ADDRESS",
		"gpu0=0000:01:00.0;gpu1=0000:02:00.0":     "must be NAME=ADDRESS",
		"gpu0=0000:01:00.0\ngpu1=0000:02:00.0":    "must be NAME=ADDRESS",
		"$(touch /tmp/x)=0000:01:00.0":            "must be NAME=ADDRESS",
		"gpu0=0000:01:00.0 --other=0000:02:00.0":  "must be NAME=ADDRESS",
		"gpu0=0000:01:00.0 gpu1=0000:02:00.0/../": "must be NAME=ADDRESS",
	} {
		env := filepath.Join(t.TempDir(), "host.env")
		b, err := os.ReadFile(example)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(env, append(b, "\nHANGAR_PCI_DEVICES='"+devices+"'\n"...), 0o600); err != nil {
			t.Fatal(err)
		}
		// The file is root's on a host, whoever runs the test.
		_, errs, ok := h.run("", "", `stat() { echo "0 0600"; }
load_env `+env)
		if ok != (want == "") || !strings.Contains(errs, want) {
			t.Errorf("%q: ok %t, said %q; want %q", devices, ok, errs, want)
		}
	}
}
