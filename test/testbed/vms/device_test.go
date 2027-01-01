//go:build testbed

package vms

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/hostpci"
)

// deviceEnv names the PCI functions TestAVMWithAPCIDevice gives a VM, comma
// separated, an NVMe disk the test writes to first.
const deviceEnv = "HANGAR_TESTBED_PCI_DEVICE"

// hostDevices offers the device deviceEnv names, nil with none.
func hostDevices(t *testing.T) driver.HostDevices {
	t.Helper()
	if os.Getenv(deviceEnv) == "" {
		return nil
	}
	first, _, _ := strings.Cut(os.Getenv(deviceEnv), ",")
	h, err := hostpci.New([]hostpci.Offer{{Name: "disk0", Address: first}}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestAVMWithAPCIDevice: an Ubuntu VM given a host's PCI device, every
// function of it, writes to it and reads it back, and still does after the
// guest reboots, after Cloud Hypervisor is killed, and after the VM is
// stopped and started. Cloud Hypervisor has it as the VM's user, without a
// capability, its memory locked; the VFIO device is root's once the VM is
// stopped; and another VM is refused it meanwhile.
func TestAVMWithAPCIDevice(t *testing.T) {
	if os.Getenv(deviceEnv) == "" {
		t.Skip(deviceEnv + " names no PCI device")
	}
	const uid = "pcivm"
	functions := strings.Split(os.Getenv(deviceEnv), ",")
	device := driver.PCIDevice{Name: "disk0", Addresses: functions}
	group, err := hostpci.Group("/sys", functions[0])
	if err != nil {
		t.Fatal(err)
	}
	vfio := filepath.Join("/dev/vfio", group.Number)

	// Each boot prints what it finds on the disk, then writes its number.
	script := `mkdir -p /var/lib/cloud/scripts/per-boot
cat > /var/lib/cloud/scripts/per-boot/pci.sh <<'EOF'
#!/bin/sh
n=$(cat /var/lib/hangar-boots 2>/dev/null || echo 0); n=$((n+1)); echo $n > /var/lib/hangar-boots
modprobe nvme; for i in $(seq 30); do [ -b /dev/nvme0n1 ] && break; sleep 1; done
was=$(dd if=/dev/nvme0n1 bs=4096 count=1 iflag=direct 2>/dev/null | tr -d '\0')
printf '%-4096s' "boot-$n" | dd of=/dev/nvme0n1 bs=4096 oflag=direct conv=fsync 2>/dev/null; wrote=$?
ids=$(for d in /sys/bus/pci/devices/*; do echo "$(cat $d/vendor):$(cat $d/device)"; done | tr '\n' ,)
sync
echo "hangar-pci:[boot-$n] was=$(echo $was) wrote=$wrote ids=$ids" > /dev/ttyS0
EOF
chmod +x /var/lib/cloud/scripts/per-boot/pci.sh
/var/lib/cloud/scripts/per-boot/pci.sh
systemd-run --on-active=3 systemctl reboot`
	_, hv, spec := bootWithSeedConfig(t, uid, script, nil, nil, func(_ *host, s *driver.VMSpec) {
		s.SystemSerialNumber = uid
		s.Devices = []driver.PCIDevice{device}
	})
	ctx := context.Background()

	check := func(boot int) {
		t.Helper()
		line := pciBoot(t, uid, boot)
		if !strings.Contains(line, "wrote=0") {
			t.Errorf("boot %d could not write to the disk: %s", boot, line)
		}
		if boot > 1 && !strings.Contains(line, fmt.Sprintf("was=boot-%d ", boot-1)) {
			t.Errorf("boot %d does not read what the boot before it wrote: %s", boot, line)
		}
		for _, f := range functions {
			if id := pciIDOf(t, f); !strings.Contains(line, id) {
				t.Errorf("boot %d has no %s, the host's %s: %s", boot, id, f, line)
			}
		}
		// The first boot is about to reboot, and may end as it is looked at.
		if boot > 1 {
			checkDeviceConfined(t, uid, vfio, spec.MemoryMiB)
		}
	}
	check(1)
	check(2)

	other := spec
	other.MachineUID = "pciother"
	if err := hv.Start(ctx, other); err == nil || !strings.Contains(err.Error(), uid) {
		t.Errorf("starting a second VM with the device: %v, want it refused for %s", err, uid)
		_ = hv.Stop(ctx, other.MachineUID)
	}

	if err := syscall.Kill(firmwarePID(t, uid), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	check(3)

	if err := hv.Stop(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if owner := ownerOf(t, vfio); owner != 0 {
		t.Errorf("the VFIO device of a stopped VM is %d's, want root's", owner)
	}
	if err := hv.Start(ctx, spec); err != nil {
		t.Fatal(err)
	}
	check(4)
}

// pciBootTimeout is long for the emulated hosts this runs on: under two
// hypervisors an Ubuntu guest takes up to ten minutes to boot.
const pciBootTimeout = 20 * time.Minute

// pciBoot waits for boot n's line on the serial console.
func pciBoot(t *testing.T, uid string, n int) string {
	t.Helper()
	re := regexp.MustCompile(`hangar-pci:\[boot-` + strconv.Itoa(n) + `\] ([^\r\n]*)`)
	deadline := time.Now().Add(pciBootTimeout)
	for {
		out := serialOf(t, uid)
		if m := re.FindStringSubmatch(out); m != nil {
			t.Logf("boot %d: %s", n, m[1])
			return m[1]
		}
		if time.Now().After(deadline) {
			dump(t, uid)
			t.Fatalf("no boot %d in %s:\n%s", n, pciBootTimeout, tail(out))
		}
		// A second, as tpmBoot waits.
		time.Sleep(time.Second)
	}
}

// firmwarePID is the pid of a firmware VM's Cloud Hypervisor, which has no
// vsock for chPID to know it by.
func firmwarePID(t *testing.T, uid string) int {
	t.Helper()
	out, _ := exec.Command("pgrep", "-f", "api-socket path="+filepath.Join(vmDir, uid, "ch", "api")+" ").Output()
	pid, _ := strconv.Atoi(strings.TrimSpace(strings.Split(string(out), "\n")[0]))
	if pid == 0 {
		t.Fatalf("no Cloud Hypervisor for %s", uid)
	}
	return pid
}

func pciIDOf(t *testing.T, address string) string {
	t.Helper()
	var ids []string
	for _, f := range []string{"vendor", "device"} {
		b, err := os.ReadFile(filepath.Join("/sys/bus/pci/devices", address, f))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, strings.TrimSpace(string(b)))
	}
	return strings.Join(ids, ":")
}

func ownerOf(t *testing.T, path string) uint32 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Uid
}

// checkDeviceConfined checks the VFIO device is the VM's user's, and Cloud
// Hypervisor that user's, with no capability, holding the VM's memory locked.
func checkDeviceConfined(t *testing.T, uid, vfio string, memoryMiB int64) {
	t.Helper()
	user := vmUserOf(t, uid)
	if owner := ownerOf(t, vfio); owner != uint32(user) {
		t.Errorf("%s is %d's, want the VM's user's, %d", vfio, owner, user)
	}
	st := statusOf(t, firmwarePID(t, uid))
	id := strconv.Itoa(user)
	if want := strings.Repeat(id+" ", 3) + id; st["Uid"] != want || st["CapEff"] != "0000000000000000" || st["NoNewPrivs"] != "1" {
		t.Errorf("Cloud Hypervisor runs as %q, CapEff %s, NoNewPrivs %s; want %q, none, 1", st["Uid"], st["CapEff"], st["NoNewPrivs"], want)
	}
	// VFIO accounts what it pins as locked memory.
	locked, _ := strconv.ParseInt(strings.Fields(st["VmLck"] + " 0")[0], 10, 64)
	pinned, _ := strconv.ParseInt(strings.Fields(st["VmPin"] + " 0")[0], 10, 64)
	if max(locked, pinned) < memoryMiB<<10 {
		t.Errorf("Cloud Hypervisor locks %d KiB and pins %d KiB, want the VM's %d MiB", locked, pinned, memoryMiB)
	}
}
