//go:build testbed

package flow

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1/computev1alpha1connect"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
	"github.com/YukinaMochizuki/hangar/test/testbed/internal/diskimgtest"
	"github.com/YukinaMochizuki/hangar/test/testbed/internal/vmtest"
)

// What TestAStoppedVMMovesToAnotherProject makes.
const (
	moveFrom   = "move-a"
	moveTo     = "move-b"
	moveVM     = "mover"
	moveData   = moveVM + "-data"
	moveAlias  = "mvalias"
	moveMarker = "/var/lib/hangar-moved"
	// moveDataSize tells the data disk apart from the others in the guest.
	moveDataSize = 2 << 30
)

// TestAStoppedVMMovesToAnotherProject: an Ubuntu VM with a TPM, a second
// Disk and an alias, stopped, is moved with MoveService from one project of
// a tenant to another whose default network already has a machine at the
// address the VM held. The preview says what changes; a wait for the VM's
// deletion in the old project ends saying where it went; the agent's
// sweeps leave its volumes and TPM state alone while it is stopped; started
// in the new project it boots with both disks' data and its TPM's, at a new
// IPv4 address and the same IPv6, under its new name and no longer its old
// one, and takes hangar ssh and hangar exec. The old project's network
// namespace goes once nothing uses it (minutes, as the cloud image tests).
func TestAStoppedVMMovesToAnotherProject(t *testing.T) {
	bundle := vmtest.Artifacts().Swtpm
	if _, err := os.Stat(filepath.Join(bundle, "bin/swtpm")); err != nil {
		t.Fatalf("the swtpm bundle: %v (make e2e-host-flow builds it)", err)
	}
	probe, err := os.ReadFile("../vms/tpmprobe.py")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(flowTPMKeys)
	t.Cleanup(func() { _ = os.RemoveAll(flowTPMKeys) })
	srv := diskimgtest.New(t)
	url, _ := srv.Serve(t, diskimgtest.UbuntuName, diskimgtest.Ubuntu(t))
	fw, certs := diskimgtest.Firmware(t), srv.CertFile(t)
	// With an IPv6 prefix, so the VM has an IPv6 address the move keeps.
	c := startIPv6Cluster(t, func(c *cluster) {
		ca := filepath.Join(apiDir, "ssh-ca")
		writeCAKey(t, ca)
		c.apiArgs = append(c.apiArgs, "--secrets-kek", writeKEK(t), "--ssh-ca-key", ca)
		c.nodeArgs = append(c.nodeArgs, "--vm-firmware", fw, "--vm-swtpm", bundle, "--vm-tpm-keys", flowTPMKeys)
		c.nodeEnv = []string{"SSL_CERT_FILE=" + certs}
	})
	start := time.Now()
	since := func() string { return time.Since(start).Round(time.Second).String() }

	c.applyYAML(fmt.Sprintf(`apiVersion: tenancy.hangarlab.cloud/v1alpha1
kind: Project
metadata: {name: %s}
spec: {tenant: %s}
---
apiVersion: tenancy.hangarlab.cloud/v1alpha1
kind: Project
metadata: {name: %s}
spec: {tenant: %s}
`, moveFrom, tenant, moveTo, tenant))
	for _, p := range []string{moveFrom, moveTo} {
		eventually(t, time.Minute, "project "+p+"'s default network", func() (bool, string) {
			_, err := c.tryCLI(nil, "-p", p, "get", "network", "default")
			return err == nil, fmt.Sprint(err)
		})
	}
	c.applyYAML(fmt.Sprintf(`apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Image
metadata: {name: noble}
spec: {url: %q, sha256: %s, os: ubuntu, version: "24.04", defaultUser: ubuntu}
---
apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Disk
metadata: {name: %s, project: %s}
spec: {size: 2Gi}
---
apiVersion: compute.hangarlab.cloud/v1alpha1
kind: VirtualMachine
metadata: {name: %s, project: %s}
spec:
  rootDisk: {fromImage: {image: {name: noble}}}
  resources: {cpu: 2, memory: 1Gi}
  tpm: {enabled: true}
  disks: [{disk: %s}]
  interfaces: [{network: default, aliases: [%s]}]
  userData: |
    #cloud-config
    write_files:
    - path: /usr/local/bin/tpmprobe
      permissions: "0755"
      encoding: b64
      content: %s
`, url, diskimgtest.UbuntuSHA256, moveData, moveFrom, moveVM, moveFrom, moveData, moveAlias,
		base64.StdEncoding.EncodeToString(probe)))
	// A machine of the target at the first address of its default network,
	// the one the VM holds in its own: the move has to give it another.
	c.applyYAML(idlerIn("b-peer", moveTo))
	defer func() {
		for _, p := range []string{moveFrom, moveTo} {
			_, _ = c.tryCLI(nil, "-p", p, "delete", "vm", moveVM)
		}
	}()

	ssh := func(p, cmd string) (string, error) { return c.tryCLI(nil, "-p", p, "ssh", "vm", moveVM, "--", cmd) }
	run := func(p, cmd string) string {
		t.Helper()
		out, err := ssh(p, cmd)
		if err != nil {
			t.Fatalf("%s on %s in %s: %v: %q", cmd, moveVM, p, err, out)
		}
		return strings.TrimSpace(out)
	}
	ready := func(p string) {
		t.Helper()
		if _, err := c.tryCLI(nil, "-p", p, "wait", "vm", moveVM, "--for=condition=Ready", "--timeout=15m"); err != nil {
			out, _ := c.tryCLI(nil, "-p", p, "get", "vm", moveVM, "-o", "yaml")
			t.Fatalf("VM %s never Ready in %s: %v\n%s", moveVM, p, err, out)
		}
		eventually(t, 15*time.Minute, "hangar ssh into "+moveVM+" in "+p, func() (bool, string) {
			out, err := ssh(p, "id -un")
			return err == nil && out == "ubuntu\n", fmt.Sprintf("%q %v", out, err)
		})
		run(p, "cloud-init status --wait")
		t.Logf("%s Ready in %s and logged in, %s after the start", moveVM, p, since())
	}
	dataDev := func(p string) string {
		t.Helper()
		dev := run(p, fmt.Sprintf("lsblk -dnbo NAME,SIZE | awk '$2==%d {print $1}'", moveDataSize))
		if dev == "" || strings.ContainsAny(dev, " \n") {
			t.Fatalf("the data disk in the guest: %q; lsblk:\n%s", dev, run(p, "lsblk"))
		}
		return "/dev/" + dev
	}
	// globalAddrs is what addresses of scope global the guest holds.
	globalAddrs := func(p string) string { out, _ := ssh(p, "ip -o addr show scope global"); return out }

	// Before: data on both disks and in the TPM, its addresses and names.
	ready(moveFrom)
	vm, _ := getIn(c, moveFrom, "vm", moveVM, &computev1alpha1.VirtualMachine{})
	m, ok := getIn(c, moveFrom, "machine", "vm-"+moveVM, &computev1alpha1.Machine{})
	if !ok || len(m.GetSpec().GetInterfaces()) != 1 || !m.GetSpec().GetFirmware().GetTpm() {
		t.Fatalf("the VM's machine: %v", m)
	}
	uid := m.GetMetadata().GetUid()
	nic := m.GetSpec().GetInterfaces()[0]
	ipv4Before, ipv6Before := nic.GetIpv4(), nic.GetIpv6()
	if ipv4Before == "" || ipv6Before == "" {
		t.Fatalf("the VM's interface has IPv4 %q and IPv6 %q; want both", ipv4Before, ipv6Before)
	}
	t.Logf("before the move: machine %s, IPv4 %s, IPv6 %s", uid, ipv4Before, ipv6Before)
	eventually(t, 5*time.Minute, "the guest holding its IPv4 and IPv6", func() (bool, string) {
		out := globalAddrs(moveFrom)
		return strings.Contains(out, ipv4Before) && strings.Contains(out, ipv6Before), out
	})

	marker := fmt.Sprintf("moved %d", time.Now().UnixNano())
	run(moveFrom, fmt.Sprintf("echo %q | sudo tee %s >/dev/null && sync", marker, moveMarker))
	dev := dataDev(moveFrom)
	run(moveFrom, fmt.Sprintf("sudo mkfs.ext4 -q -F %s && sudo mkdir -p /mnt/data && sudo mount %s /mnt/data && "+
		"echo %q | sudo tee /mnt/data/marker >/dev/null && sync && sudo umount /mnt/data", dev, dev, marker+" data"))
	first := run(moveFrom, "sudo /usr/local/bin/tpmprobe before")
	t.Logf("TPM before: %s", first)
	if !strings.Contains(first, "nv-write=0x0") || !strings.Contains(first, "evict=0x0") {
		t.Fatalf("the probe could not make its index and key: %s", first)
	}
	wantTPM := tpmIdentity(t, first)
	keyFile := filepath.Join(flowTPMKeys, uid)
	key, err := os.ReadFile(keyFile)
	if err != nil || len(key) != 32 {
		t.Fatalf("the TPM key file holds %d bytes: %v", len(key), err)
	}

	// A machine of the old project resolves the VM's names there.
	c.applyYAML(idlerIn("a-peer", moveFrom))
	for _, p := range []string{moveFrom, moveTo} {
		peer := map[string]string{moveFrom: "a-peer", moveTo: "b-peer"}[p]
		if _, err := c.tryCLI(nil, "-p", p, "wait", "container", peer, "--for=condition=Ready", "--timeout=3m"); err != nil {
			t.Fatalf("container %s never Ready: %v", peer, err)
		}
	}
	addr4 := func(cidr string) string { a, _, _ := strings.Cut(cidr, "/"); return a }
	for _, name := range []string{moveVM, moveAlias} {
		fqdn := name + "." + moveFrom + ".hangar.internal"
		eventually(t, 30*time.Second, "a-peer resolving "+fqdn, func() (bool, string) {
			got := resolveIn(t, moveFrom, "a-peer", fqdn)
			return got == addr4(ipv4Before), got
		})
	}
	bPeer, _ := getIn(c, moveTo, "machine", "ct-b-peer", &computev1alpha1.Machine{})
	if got := bPeer.GetSpec().GetInterfaces()[0].GetIpv4(); got != ipv4Before {
		t.Fatalf("b-peer holds %s, not %s, the VM's address in %s: the move would not have to change it", got, ipv4Before, moveFrom)
	}

	// Stopped, its volumes and TPM state on the host.
	c.cli("-p", moveFrom, "stop", "vm", moveVM, "--wait", "--timeout=5m")
	root, okRoot := getIn(c, moveFrom, "disk", moveVM+"-root", &storagev1alpha1.Disk{})
	data, okData := getIn(c, moveFrom, "disk", moveData, &storagev1alpha1.Disk{})
	if !okRoot || !okData {
		t.Fatalf("the VM's disks in %s: root %t, data %t", moveFrom, okRoot, okData)
	}
	volumes := []string{dataset + "/disks/" + root.GetMetadata().GetUid(), dataset + "/disks/" + data.GetMetadata().GetUid()}
	tpmState := filepath.Join(vmDir, uid, "tpm", "tpm2-00.permall")
	onHost := func() string {
		missing := zvolsMissing(volumes)
		if !exists(tpmState) {
			missing = strings.TrimPrefix(missing+", "+tpmState, ", ")
		}
		return missing
	}
	if missing := onHost(); missing != "" {
		t.Fatalf("the stopped VM has no %s", missing)
	}
	// A stopped VM keeps its tap on its own network: what the move must
	// take away.
	netA, _ := getIn(c, moveFrom, "network", "default", &networkv1alpha1.Network{})
	ns := "hn-" + netA.GetMetadata().GetUid()
	stale := func() []tap {
		var out []tap
		for _, tp := range tapsOf(t, uid) {
			if tp.netns == ns {
				out = append(out, tp)
			}
		}
		return out
	}
	if len(stale()) == 0 {
		t.Fatalf("the stopped VM has no tap in %s's namespace %s; its taps: %v", moveFrom, ns, tapsOf(t, uid))
	}
	t.Logf("stopped: volumes %v, TPM state %s, taps %v", volumes, tpmState, tapsOf(t, uid))

	// A wait for the VM's deletion in the old project, started before the
	// move. Its Get answered before the move, it watches from the revision
	// read, so it sees the move whenever its watch opens; the access line of
	// that Get, written once it is answered, is the evidence.
	gets := func() int {
		b, _ := os.ReadFile(filepath.Join(workDir, "apiserver.log"))
		n := 0
		for _, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, "procedure="+computev1alpha1connect.VirtualMachineServiceGetVirtualMachineProcedure+" code=ok") &&
				strings.Contains(line, " project="+moveFrom+" ") {
				n++
			}
		}
		return n
	}
	getsBefore := gets()
	var waitErr bytes.Buffer
	waiter := exec.Command(vmtest.Artifacts().CLI, "-p", moveFrom, "wait", "vm", moveVM, "--for=delete", "--timeout=10m")
	waiter.Env = append(os.Environ(), "HANGAR_CONFIG="+filepath.Join(workDir, "cli.yaml"))
	waiter.Stderr = &waitErr
	if err := waiter.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = waiter.Process.Kill() })
	waited := make(chan error, 1)
	go func() { waited <- waiter.Wait() }()
	eventually(t, 30*time.Second, "hangar wait's Get of the VM in "+moveFrom+" answered", func() (bool, string) {
		return gets() > getsBefore, fmt.Sprintf("%d Gets, %d before", gets(), getsBefore)
	})
	select {
	case err := <-waited:
		t.Fatalf("hangar wait --for=delete ended before the move: %v: %s", err, waitErr.String())
	default:
	}

	// The preview, then the move held to it.
	mover := tenancyv1alpha1connect.NewMoveServiceClient(http.DefaultClient, "http://"+c.apiAddr(), connect.WithInterceptors(asDevUser(admin)))
	req := &tenancyv1alpha1.MoveRequest{
		SourceProject: moveFrom,
		TargetProject: moveTo,
		Objects: []*tenancyv1alpha1.MoveObject{
			{Kind: "VirtualMachine", Name: moveVM},
			{Kind: "Disk", Name: moveData},
		},
		ValidateOnly: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	preview, err := mover.Move(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("the move's preview: %v", err)
	}
	if r := preview.Msg.GetRefusals(); len(r) > 0 || preview.Msg.GetPreview() == "" {
		t.Fatalf("the move's preview refuses it: %q (preview %q)", r, preview.Msg.GetPreview())
	}
	logPreview(t, preview.Msg)
	change := previewChanges(t, preview.Msg, "VirtualMachine", moveVM)
	ipv4After := change("IPv4 address of eth0", ipv4Before).GetNewValue()
	if ipv4After == "" || ipv4After == ipv4Before {
		t.Errorf("the preview's new IPv4 %q; want one other than %s", ipv4After, ipv4Before)
	}
	if ch := change("IPv6 address of eth0", ipv6Before); ch.GetNewValue() != ipv6Before {
		t.Errorf("the preview's new IPv6 %q; want %s kept", ch.GetNewValue(), ipv6Before)
	}
	for what, name := range map[string]string{"DNS name": moveVM, "DNS name (alias on eth0)": moveAlias} {
		if ch := change(what, name+"."+moveFrom+".hangar.internal"); ch.GetNewValue() != name+"."+moveTo+".hangar.internal" {
			t.Errorf("the preview's new %s %q", what, ch.GetNewValue())
		}
	}
	if ch := change("TPM key", ""); !strings.Contains(ch.GetOldValue(), moveFrom) || !strings.Contains(ch.GetNewValue(), moveTo) {
		t.Errorf("the preview's TPM key: %q -> %q; want it sealed again for %s", ch.GetOldValue(), ch.GetNewValue(), moveTo)
	}
	req.ValidateOnly, req.Preview = false, preview.Msg.GetPreview()
	moved, err := mover.Move(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("the move: %v", err)
	}
	var objs []string
	for _, o := range moved.Msg.GetObjects() {
		objs = append(objs, o.GetKind()+"/"+o.GetName())
	}
	t.Logf("moved %v, %s after the start", objs, since())
	for _, want := range []string{"VirtualMachine/" + moveVM, "Machine/vm-" + moveVM, "Disk/" + moveVM + "-root", "Disk/" + moveData} {
		if !strings.Contains(" "+strings.Join(objs, " ")+" ", " "+want+" ") {
			t.Errorf("the move moved %v, not %s", objs, want)
		}
	}

	select {
	case err := <-waited:
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 6 || !strings.Contains(waitErr.String(), "moved to project "+moveTo) {
			t.Errorf("hangar wait --for=delete in %s: %v: %q; want exit 6 saying it moved to project %s", moveFrom, err, waitErr.String(), moveTo)
		} else {
			t.Logf("hangar wait --for=delete: exit 6: %s", strings.TrimSpace(waitErr.String()))
		}
	case <-time.After(time.Minute):
		_ = waiter.Process.Kill()
		t.Errorf("hangar wait --for=delete in %s still waits a minute after the move", moveFrom)
	}
	if _, ok := getIn(c, moveFrom, "vm", moveVM, &computev1alpha1.VirtualMachine{}); ok {
		t.Errorf("VM %s still in %s after the move", moveVM, moveFrom)
	}
	vmB, ok := getIn(c, moveTo, "vm", moveVM, &computev1alpha1.VirtualMachine{})
	if !ok || vmB.GetMetadata().GetUid() != vm.GetMetadata().GetUid() {
		t.Fatalf("VM %s in %s: %v, uid %s; want the one moved, %s", moveVM, moveTo, ok, vmB.GetMetadata().GetUid(), vm.GetMetadata().GetUid())
	}

	// More than two of the agent's minute-long sweeps with the VM stopped:
	// nothing of it goes.
	keptOverSweeps(t, "VM", onHost)
	t.Logf("after the sweeps: volumes and TPM state kept; taps %v", tapsOf(t, uid))

	// The moved VM, still stopped, holds nothing on its old project's
	// network: a new machine there takes the address it left, is resolved to
	// it and reaches a neighbour, and is reached.
	within(t, time.Minute, "the moved VM's tap gone from "+moveFrom+"'s network while it is stopped", func() (bool, string) {
		st := stale()
		return len(st) == 0, fmt.Sprint(st)
	})
	c.applyYAML(idlerIn("a-new", moveFrom))
	if _, err := c.tryCLI(nil, "-p", moveFrom, "wait", "container", "a-new", "--for=condition=Ready", "--timeout=3m"); err != nil {
		t.Fatalf("container a-new never Ready: %v", err)
	}
	aNew, _ := getIn(c, moveFrom, "machine", "ct-a-new", &computev1alpha1.Machine{})
	aPeer, _ := getIn(c, moveFrom, "machine", "ct-a-peer", &computev1alpha1.Machine{})
	newAddr, peerAddr := aNew.GetSpec().GetInterfaces()[0].GetIpv4(), addr4(aPeer.GetSpec().GetInterfaces()[0].GetIpv4())
	t.Logf("a-new in %s at %s, a-peer at %s; the moved VM's taps in %s: %v", moveFrom, newAddr, peerAddr, ns, stale())
	if newAddr != ipv4Before {
		t.Fatalf("a-new holds %s, not %s, the address the VM left", newAddr, ipv4Before)
	}
	within(t, time.Minute, "a-new reaching a-peer", func() (bool, string) { return pings(t, moveFrom, "a-new", peerAddr) })
	within(t, time.Minute, "a-peer reaching a-new", func() (bool, string) { return pings(t, moveFrom, "a-peer", addr4(newAddr)) })
	within(t, 30*time.Second, "a-peer resolving a-new."+moveFrom+".hangar.internal", func() (bool, string) {
		got := resolveIn(t, moveFrom, "a-peer", "a-new."+moveFrom+".hangar.internal")
		return got == addr4(newAddr), got
	})
	c.cli("-p", moveFrom, "delete", "container", "a-new")
	c.cli("-p", moveFrom, "wait", "container", "a-new", "--for=delete", "--timeout=3m")

	// Started in its new project.
	c.cli("-p", moveTo, "start", "vm", moveVM, "--wait", "--timeout=15m")
	ready(moveTo)
	if got := run(moveTo, "sudo cat "+moveMarker); got != marker {
		t.Errorf("the root disk holds %q after the move, not %q", got, marker)
	}
	dev = dataDev(moveTo)
	if got := run(moveTo, fmt.Sprintf("sudo mount %s /mnt/data && sudo cat /mnt/data/marker && sudo umount /mnt/data", dev)); got != marker+" data" {
		t.Errorf("the data disk holds %q after the move, not %q", got, marker+" data")
	}
	again := run(moveTo, "sudo /usr/local/bin/tpmprobe after")
	t.Logf("TPM after: %s", again)
	if strings.Contains(again, "nv-define") || strings.Contains(again, "create-primary") {
		t.Errorf("the TPM had lost its index or key: the probe made them again: %s", again)
	}
	if got := tpmIdentity(t, again); got != wantTPM {
		t.Errorf("after the move the TPM holds %s, not %s", got, wantTPM)
	}
	if got, err := os.ReadFile(keyFile); err != nil || !bytes.Equal(got, key) {
		t.Errorf("the TPM key the agent got after the move: %v, the same: %v", err, bytes.Equal(got, key))
	}

	mB, _ := getIn(c, moveTo, "machine", "vm-"+moveVM, &computev1alpha1.Machine{})
	nicB := mB.GetSpec().GetInterfaces()[0]
	t.Logf("after the move: machine %s, IPv4 %s, IPv6 %s", mB.GetMetadata().GetUid(), nicB.GetIpv4(), nicB.GetIpv6())
	if mB.GetMetadata().GetUid() != uid || nicB.GetIpv4() != ipv4After || nicB.GetIpv6() != ipv6Before {
		t.Errorf("the machine in %s: uid %s, IPv4 %s, IPv6 %s; want %s, %s as the preview said, %s kept",
			moveTo, mB.GetMetadata().GetUid(), nicB.GetIpv4(), nicB.GetIpv6(), uid, ipv4After, ipv6Before)
	}
	eventually(t, 5*time.Minute, "the guest holding its new IPv4 and its IPv6", func() (bool, string) {
		out := globalAddrs(moveTo)
		return strings.Contains(out, ipv4After+" ") && strings.Contains(out, ipv6Before) && !strings.Contains(out, ipv4Before+" "), out
	})
	for _, name := range []string{moveVM, moveAlias} {
		fqdn := name + "." + moveTo + ".hangar.internal"
		eventually(t, 30*time.Second, "b-peer resolving "+fqdn, func() (bool, string) {
			got := resolveIn(t, moveTo, "b-peer", fqdn)
			return got == addr4(ipv4After), got
		})
		old := name + "." + moveFrom + ".hangar.internal"
		eventually(t, 30*time.Second, "a-peer no longer resolving "+old, func() (bool, string) {
			out, _, _ := execCLI(t, nil, "ct", "a-peer", "-p", moveFrom, "--", "nslookup", old)
			return strings.Contains(out, "NXDOMAIN"), out
		})
	}
	out, errOut, code := execCLI(t, nil, "vm", moveVM, "-p", moveTo, "--", "sh", "-c", "cat "+moveMarker+"; exit 3")
	if strings.TrimSpace(out) != marker || errOut != "" || code != 3 {
		t.Errorf("hangar exec: stdout %q, stderr %q, exit %d", out, errOut, code)
	}

	// The old project's network, with its last machine gone, leaves the
	// host.
	if !exists("/run/netns/" + ns) {
		t.Errorf("%s's network has no namespace %s while a-peer runs on it", moveFrom, ns)
	}
	c.cli("-p", moveFrom, "delete", "container", "a-peer")
	c.cli("-p", moveFrom, "wait", "container", "a-peer", "--for=delete", "--timeout=3m")
	eventually(t, 3*time.Minute, moveFrom+"'s network namespace gone with its last machine", func() (bool, string) {
		return !exists("/run/netns/" + ns), fmt.Sprint(namespaces(t))
	})
	t.Logf("done %s after the start", since())
}

// writeKEK writes a key-encryption key for the apiserver, which runs as
// nobody, and is its file.
func writeKEK(t *testing.T) string {
	t.Helper()
	kek := filepath.Join(apiDir, "secrets-kek")
	if err := os.WriteFile(kek, []byte(secrets.NewKEK("flow").String()), 0o600); err != nil {
		t.Fatal(err)
	}
	nobody := lookupUID(t, "nobody")
	if err := os.Chown(kek, nobody, nobody); err != nil {
		t.Fatal(err)
	}
	return kek
}

// logPreview logs a move preview's changes.
func logPreview(t *testing.T, preview *tenancyv1alpha1.MoveResponse) {
	t.Helper()
	for _, ch := range preview.GetChanges() {
		t.Logf("preview: %s %s: %s: %q -> %q (%s)", ch.GetObject().GetKind(), ch.GetObject().GetName(), ch.GetWhat(), ch.GetOldValue(), ch.GetNewValue(), ch.GetNote())
	}
}

// previewChanges is how to look up a move preview's changes of object
// kind/name by what changes: it fails the test if the preview says nothing
// of it, and fails it later if it says it was other than old, when old is
// given.
func previewChanges(t *testing.T, preview *tenancyv1alpha1.MoveResponse, kind, name string) func(what, old string) *tenancyv1alpha1.MoveChange {
	t.Helper()
	changes := map[string]*tenancyv1alpha1.MoveChange{}
	for _, ch := range preview.GetChanges() {
		if ch.GetObject().GetKind() == kind && ch.GetObject().GetName() == name {
			changes[ch.GetWhat()] = ch
		}
	}
	return func(what, old string) *tenancyv1alpha1.MoveChange {
		t.Helper()
		ch := changes[what]
		if ch == nil {
			t.Fatalf("the preview says nothing of the %s of %s %s", what, kind, name)
		}
		if old != "" && ch.GetOldValue() != old {
			t.Errorf("the preview's %s of %s %s was %q, not %q", what, kind, name, ch.GetOldValue(), old)
		}
		return ch
	}
}

// keptOverSweeps watches, over more than two of the agent's minute-long
// sweeps, that nothing of a moved machine of kind goes while it is
// stopped: missing says what is gone, "" for nothing.
func keptOverSweeps(t *testing.T, kind string, missing func() string) {
	t.Helper()
	for deadline := time.Now().Add(150 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		if gone := missing(); gone != "" {
			t.Fatalf("the agent removed %s of the moved %s while it was stopped", gone, kind)
		}
	}
}

// zvolsMissing is those of vols zfs does not list, comma-separated.
func zvolsMissing(vols []string) string {
	var missing []string
	for _, v := range vols {
		if exec.Command("zfs", "list", "-H", "-o", "name", v).Run() != nil {
			missing = append(missing, v)
		}
	}
	return strings.Join(missing, ", ")
}

// within is eventually failing the test at the end rather than at once,
// so what follows is checked too.
func within(t *testing.T, timeout time.Duration, what string, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ok, last := cond()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("never happened in %s: %s; last: %s", timeout, what, last)
			return
		}
		time.Sleep(time.Second)
	}
}

// idlerIn is an idling busybox container named name in project p.
func idlerIn(name, p string) string {
	return strings.Replace(idlerYAML(name), "metadata: {name: "+name+"}", "metadata: {name: "+name+", project: "+p+"}", 1)
}

// resolveIn is the address container ct of project p resolves name to, by
// the first line of a ping, which it prints whether or not one is answered.
func resolveIn(t *testing.T, p, ct, name string) string {
	t.Helper()
	out, errOut, _ := execCLI(t, nil, "ct", ct, "-p", p, "--", "sh", "-c", "ping -c 1 -W 2 "+name+" 2>&1 | head -1")
	if m := regexp.MustCompile(`\(([0-9.]+)\)`).FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return out + errOut
}

// getIn reads one object of project p with hangar get -o json; ok is false
// if it is not there.
func getIn[T proto.Message](c *cluster, p, kind, name string, obj T) (T, bool) {
	c.t.Helper()
	out, err := c.tryCLI(nil, "-p", p, "get", kind, name, "-o", "json")
	if err != nil {
		if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "not_found") {
			return obj, false
		}
		c.t.Fatalf("hangar get %s %s in %s: %v", kind, name, p, err)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(out), obj); err != nil {
		c.t.Fatalf("hangar get %s %s in %s: %v: %s", kind, name, p, err, out)
	}
	return obj, true
}

// asDevUser calls as user, as dev auth reads it.
func asDevUser(user string) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set(auth.DevUserHeader, user)
			return next(ctx, req)
		}
	})
}
