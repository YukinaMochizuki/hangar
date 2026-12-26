//go:build testbed

package flow

import (
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/test/testbed/internal/diskimgtest"
)

// loadScript works for half of each second or so, writes 4 MiB to a disk
// and fetches 2 MiB from the container sink, over and over: a load whose
// size the guest's own counters say. sync is dd's flag that has it reach
// the disk, and dir where it writes.
func loadScript(sync, dir, fetch string) string {
	return fmt.Sprintf(`while :; do
  timeout 0.5 sh -c 'while :; do :; done'
  dd if=/dev/zero of=%s/load bs=1M count=4 %s 2>/dev/null
  %s
  sleep 0.3
done`, dir, sync, fetch)
}

// countersScript prints what a guest's kernel counts, for countersOf.
const countersScript = "cat /proc/uptime; grep '^cpu ' /proc/stat; grep -E ' vd[a-z]+ ' /proc/diskstats; grep -E '^ *(eth|en)' /proc/net/dev; cat /proc/pressure/io 2>/dev/null; true"

// counters are a guest's own, in seconds and bytes, since it booted.
type counters struct {
	uptime, cpu, read, written, received, sent, ioWait float64
}

var (
	ioTotal = regexp.MustCompile(`^some .*total=(\d+)`)
	netLine = regexp.MustCompile(`^\s*\w+:\s*(.*)`)
)

func countersOf(t *testing.T, out string) counters {
	t.Helper()
	var c counters
	num := func(s string) float64 {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatalf("a guest's counters: %v in %q", err, out)
		}
		return v
	}
	for i, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		switch {
		case i == 0:
			c.uptime = num(f[0])
		case f[0] == "cpu": // user, nice, system, then idle, iowait, irq, softirq
			for _, n := range []int{1, 2, 3, 6, 7} {
				c.cpu += num(f[n]) / 100
			}
		case ioTotal.MatchString(line):
			c.ioWait = num(ioTotal.FindStringSubmatch(line)[1]) / 1e6
		case netLine.MatchString(line):
			f = strings.Fields(netLine.FindStringSubmatch(line)[1])
			c.received, c.sent = c.received+num(f[0]), c.sent+num(f[8])
		case len(f) > 9 && strings.HasPrefix(f[2], "vd"):
			c.read, c.written = c.read+num(f[5])*512, c.written+num(f[9])*512
		}
	}
	return c
}

// projectUsage is what hangar project usage answers.
func (c *cluster) projectUsage() *tenancyv1alpha1.ProjectUsageResponse {
	c.t.Helper()
	res := &tenancyv1alpha1.ProjectUsageResponse{}
	if err := protojson.Unmarshal([]byte(c.cli("project", "usage", project, "-o", "json")), res); err != nil {
		c.t.Fatal(err)
	}
	return res
}

func usedMachineNamed(res *tenancyv1alpha1.ProjectUsageResponse, name string) *tenancyv1alpha1.ProjectMachine {
	for _, m := range res.GetMachines() {
		if m.GetName() == name {
			return m
		}
	}
	return nil
}

// TestProjectUsageAgreesWithItsGuests: under a steady load in a container
// and in an Ubuntu VM, what the project's usage says of each over two
// minutes is what the guest's own kernel counted over them, and so is its
// disk space; the totals are the machines' sum. A guest that is frozen is
// left out, the rest answered in time; and once the busy container is
// deleted, the hour keeps what it used.
func TestProjectUsageAgreesWithItsGuests(t *testing.T) {
	if installed {
		t.Skip("the installed agent trusts no test server's certificate")
	}
	srv := diskimgtest.New(t)
	url, _ := srv.Serve(t, diskimgtest.UbuntuName, diskimgtest.Ubuntu(t))
	fw, certs := diskimgtest.Firmware(t), srv.CertFile(t)
	c := startClusterWith(t, func(c *cluster) {
		key := filepath.Join(apiDir, "ssh-ca")
		writeCAKey(t, key)
		c.apiArgs = []string{"--ssh-ca-key", key}
		c.nodeArgs = []string{"--vm-firmware", fw}
		c.nodeEnv = []string{"SSL_CERT_FILE=" + certs}
	})
	c.applyYAML(fmt.Sprintf(`apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Image
metadata: {name: noble}
spec: {url: %q, sha256: %s, os: ubuntu, version: "24.04", defaultUser: ubuntu}
---
apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Disk
metadata: {name: busydata}
spec: {size: 1Gi}
---
apiVersion: compute.hangarlab.cloud/v1alpha1
kind: VirtualMachine
metadata: {name: busyvm}
spec:
  rootDisk: {fromImage: {image: {name: noble}}}
  resources: {cpu: 1, memory: 1Gi}
`, url, diskimgtest.UbuntuSHA256))
	c.applyYAML(ctYAML("sink", "mkdir /www && dd if=/dev/urandom of=/www/f bs=1M count=2 && exec httpd -f -h /www", ""))
	c.applyYAML(ctYAML("busy", loadScript("conv=fsync", "/data", "wget -q -O /dev/null http://sink/f"), "", "{type: volume, source: busydata, target: /data}"))
	c.waitReady("sink", 3*time.Minute)
	c.waitReady("busy", 3*time.Minute)
	busy := c.machine("busy").GetMetadata().GetUid()
	inVM := func(script string) (string, error) {
		return c.tryCLI(nil, "ssh", "vm", "busyvm", "--", script)
	}
	eventually(t, 12*time.Minute, "hangar ssh logging in to busyvm", func() (bool, string) {
		out, err := inVM("cloud-init status --wait >/dev/null; echo in")
		return err == nil && out == "in\n", fmt.Sprintf("%q %v", out, err)
	})
	load := loadScript("oflag=direct", "/home/ubuntu", "curl -s -o /dev/null http://sink/f")
	if out, err := inVM("cat > load.sh <<'EOF'\n" + load + "\nEOF\nnohup sh load.sh >/dev/null 2>&1 </dev/null &"); err != nil {
		t.Fatalf("starting busyvm's load: %q %v", out, err)
	}

	read := func() (ct, vm counters) {
		t.Helper()
		ct = countersOf(t, mustExec(t, busy, countersScript))
		out, err := inVM(countersScript)
		if err != nil {
			t.Fatal(err)
		}
		return ct, countersOf(t, out)
	}
	// Both guests are read as a minute begins and as the one after it ends,
	// after the loads have run for a while.
	first := time.Now().Add(20 * time.Second).Truncate(time.Minute).Add(time.Minute)
	time.Sleep(time.Until(first))
	ct0, vm0 := read()
	time.Sleep(time.Until(first.Add(2 * time.Minute)))
	ct1, vm1 := read()
	var res *tenancyv1alpha1.ProjectUsageResponse
	eventually(t, 90*time.Second, "the two minutes finished", func() (bool, string) {
		res = c.projectUsage()
		pts := res.GetPoints()
		return len(pts) > 0 && !pts[len(pts)-1].GetTime().AsTime().Before(first.Add(time.Minute)), fmt.Sprintf("%d points", len(pts))
	})

	near := func(what string, api, guest, within float64) {
		t.Helper()
		t.Logf("%s: the usage says %.4g, the guest %.4g (%+.1f%%)", what, api, guest, 100*(api/guest-1))
		if guest == 0 || math.Abs(api/guest-1) > within {
			t.Errorf("%s: the usage says %v, the guest counted %v; want them within %v", what, api, guest, within)
		}
	}
	for name, g := range map[string][2]counters{"busy": {ct0, ct1}, "busyvm": {vm0, vm1}} {
		m := usedMachineNamed(res, name)
		var cpu, read, written, received, sent, ioWait, n float64
		for _, p := range m.GetPoints() {
			if at := p.GetTime().AsTime(); at.Before(first) || !at.Before(first.Add(2*time.Minute)) {
				continue
			}
			cpu += p.GetCpu() * float64(m.GetVcpus())
			read, written = read+p.GetDisk().GetReadBytes(), written+p.GetDisk().GetWriteBytes()
			received, sent = received+p.GetNetwork().GetReceiveBytes(), sent+p.GetNetwork().GetTransmitBytes()
			ioWait += p.GetPressure().GetIo()
			n++
		}
		if n != 2 {
			t.Fatalf("%s has %v of the two minutes: %v", name, n, m)
		}
		a, b := g[0], g[1]
		took := b.uptime - a.uptime
		// Its VMM's work on the host is in it, beside what the guest counts.
		t.Logf("%s's CPU: the usage says %.3f, the guest %.3f", name, cpu/n, (b.cpu-a.cpu)/took)
		if used := (b.cpu - a.cpu) / took; cpu/n < 0.9*used || cpu/n > used+0.35 {
			t.Errorf("%s's CPU: the usage says %.3f, the guest counted %.3f", name, cpu/n, used)
		}
		near(name+"'s disk writes", written/n, (b.written-a.written)/took, 0.1)
		if r := (b.read - a.read) / took; math.Abs(read/n-r) > 100<<10 {
			t.Errorf("%s's disk reads: the usage says %v, the guest counted %v", name, read/n, r)
		}
		near(name+"'s network received", received/n, (b.received-a.received)/took, 0.1)
		near(name+"'s network sent", sent/n, (b.sent-a.sent)/took, 0.1)
		if name == "busy" {
			w := (b.ioWait - a.ioWait) / took
			t.Logf("busy's IO pressure: the usage says %.4f, the guest %.4f", ioWait/n, w)
			if math.Abs(ioWait/n-w) > 0.02 {
				t.Errorf("busy's IO pressure: the usage says %v, the guest counted %v", ioWait/n, w)
			}
		} else if m.GetLatest().GetPressure() != nil {
			t.Errorf("a VM has pressure %v", m.GetLatest().GetPressure())
		}
	}

	// Disk space: a container's by its guest, a VM's by the storage.
	ctNow, vmNow := usedMachineNamed(res, "busy").GetLatest(), usedMachineNamed(res, "busyvm").GetLatest()
	if len(ctNow.GetDisks()) != 2 || len(vmNow.GetDisks()) != 1 {
		t.Fatalf("busy's disks %v and busyvm's %v, want two and one", ctNow.GetDisks(), vmNow.GetDisks())
	}
	for _, d := range ctNow.GetDisks() {
		dir := map[string]string{"": "/", "busydata": "/data"}[d.GetDisk()]
		f := strings.Fields(mustExec(t, busy, "df -k "+dir+" | tail -n 1"))
		used, _ := strconv.ParseFloat(f[2], 64)
		if d.GetKind() != tenancyv1alpha1.ProjectDiskSpaceKind_PROJECT_DISK_SPACE_KIND_FILESYSTEM || dir == "" || math.Abs(float64(d.GetUsedBytes())-used*1024) > 8<<20 {
			t.Errorf("busy's disk %v, and df says %v KiB of %s", d, used, dir)
		}
	}
	d, _ := get(c, "disk", vmNow.GetDisks()[0].GetDisk(), &storagev1alpha1.Disk{})
	held, _ := strconv.ParseFloat(strings.TrimSpace(mustRun(t, "zfs", "get", "-H", "-p", "-o", "value", "logicalreferenced", dataset+"/disks/"+d.GetMetadata().GetUid())), 64)
	if s := vmNow.GetDisks()[0]; s.GetKind() != tenancyv1alpha1.ProjectDiskSpaceKind_PROJECT_DISK_SPACE_KIND_STORAGE || math.Abs(float64(s.GetUsedBytes())-held) > 64<<20 {
		t.Errorf("busyvm's disk %v, and its volume holds %v bytes", s, held)
	}

	// The totals are the machines' sum.
	var cpus, memory float64
	for _, m := range res.GetMachines() {
		cpus += m.GetLatest().GetCpu() * float64(m.GetVcpus())
		if m.GetName() != "busyvm" {
			memory += float64(m.GetLatest().GetMemoryBytes())
		}
	}
	l := res.GetLatest()
	if l.GetMachines() != 3 || math.Abs(l.GetCpus().GetValue()-cpus) > 1e-6 || l.GetGuestUsedMemory().GetValue() != memory ||
		l.GetHostHeldMemory().GetValue() != float64(vmNow.GetMemoryBytes()) || l.GetCpus().GetMachinesMissing() != 0 {
		t.Errorf("the totals %v are not their machines' sum: %v CPUs, %v bytes in containers", l, cpus, memory)
	}

	// A frozen guest, its VMM with it, answers nothing: it is left out, and
	// holds up neither the sampler nor the answer.
	sink := chPID(t, c.machine("sink").GetMetadata().GetUid())
	if err := syscall.Kill(sink, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	thaw := func() { _ = syscall.Kill(sink, syscall.SIGCONT) }
	defer thaw()
	frozen := time.Now()
	eventually(t, 45*time.Second, "sink left out", func() (bool, string) {
		start := time.Now()
		res := c.projectUsage()
		took := time.Since(start)
		l := res.GetLatest()
		return took < 5*time.Second && l.GetTime().AsTime().After(frozen.Add(5*time.Second)) &&
			l.GetGuestUsedMemory().GetMachinesMissing() == 1 && l.GetGuestUsedMemory().GetValue() > 0 &&
			usedMachineNamed(res, "busy").GetLatest().GetMemoryBytes() > 0, fmt.Sprintf("in %v: %v", took, l)
	})
	thaw()

	// Deleted, it is gone from the machines, and the hour keeps what it used.
	c.cli("delete", "container", "busy")
	c.cli("wait", "container", "busy", "--for=delete", "--timeout=2m")
	c.cli("delete", "disk", "busydata")
	eventually(t, 2*time.Minute, "busy gone from the project's machines", func() (bool, string) {
		after := c.projectUsage()
		if usedMachineNamed(after, "busy") != nil || after.GetLatest().GetMachines() != 2 {
			return false, fmt.Sprint(after.GetLatest())
		}
		kept := map[int64]*tenancyv1alpha1.ProjectUsagePoint{}
		for _, p := range after.GetPoints() {
			kept[p.GetTime().GetSeconds()] = p
		}
		for _, p := range res.GetPoints() {
			if !proto.Equal(kept[p.GetTime().GetSeconds()], p) {
				t.Errorf("the point of %v changed as busy was deleted: %v, was %v", p.GetTime().AsTime(), kept[p.GetTime().GetSeconds()], p)
			}
		}
		return true, ""
	})
	t.Logf("the table:\n%s", c.cli("project", "usage"))
	c.cli("delete", "vm", "busyvm")
	c.cli("delete", "container", "sink")
	c.cli("wait", "vm", "busyvm", "--for=delete", "--timeout=3m")
}
