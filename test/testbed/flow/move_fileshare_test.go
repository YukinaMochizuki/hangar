//go:build testbed

package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/test/testbed/internal/diskimgtest"
)

// What TestAFileShareMovesToAnotherProject makes.
const (
	shareFrom  = "share-a"
	shareTo    = "share-b"
	movedShare = "files"
	shareCt    = "fsct"
	shareVM    = "fsvm"
)

// shareClientUserData installs the NFS client and gives the guest its
// NFSv4 identity, its instance id, as the console's commands do; the share
// is mounted by hand.
const shareClientUserData = `#cloud-config
package_update: true
packages: [nfs-common]
runcmd:
- [sh, -c, 'modprobe nfs && cat /run/cloud-init/.instance-id > /sys/module/nfs/parameters/nfs4_unique_id']
`

// TestAFileShareMovesToAnotherProject: a share with a file on it, a
// container mounting it and an Ubuntu VM mounting it by hand, all three
// stopped where they stop, move with MoveService to another project of the
// tenant, whose default network already has a machine at the address the
// share's server held. The preview gives the server's new address, and
// says the VM's fstab has to be changed by hand to it; the share's zvol
// stays over two and a half minutes of the agent's sweeps; the share is
// served again in its new project at that address, where the container,
// started, reads the file through its volume, and the VM, started, reads
// it mounting the new address, while the old one, now the other
// machine's, mounts nothing (minutes, as the cloud image tests).
func TestAFileShareMovesToAnotherProject(t *testing.T) {
	if installed {
		t.Skip("the installed agent trusts no test server's certificate")
	}
	srv := diskimgtest.New(t)
	url, _ := srv.Serve(t, diskimgtest.UbuntuName, diskimgtest.Ubuntu(t))
	fw, certs := diskimgtest.Firmware(t), srv.CertFile(t)
	c := startClusterWith(t, func(c *cluster) {
		ca := filepath.Join(apiDir, "ssh-ca")
		writeCAKey(t, ca)
		c.apiArgs = append(c.apiArgs, "--ssh-ca-key", ca)
		c.nodeArgs = append(c.nodeArgs, "--vm-firmware", fw)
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
`, shareFrom, tenant, shareTo, tenant))
	for _, p := range []string{shareFrom, shareTo} {
		eventually(t, time.Minute, "project "+p+"'s default network", func() (bool, string) {
			_, err := c.tryCLI(nil, "-p", p, "get", "network", "default")
			return err == nil, fmt.Sprint(err)
		})
	}
	// A machine of the target at the first address of its default network,
	// the one the share's server takes in its own: the move has to give it
	// another, and the old one then is that machine's.
	c.applyYAML(idlerIn("b-holder", shareTo))
	if _, err := c.tryCLI(nil, "-p", shareTo, "wait", "container", "b-holder", "--for=condition=Ready", "--timeout=3m"); err != nil {
		t.Fatalf("container b-holder never Ready: %v", err)
	}
	c.applyYAML(fmt.Sprintf(`apiVersion: storage.hangarlab.cloud/v1alpha1
kind: FileShare
metadata: {name: %s, project: %s}
spec: {size: 1Gi, networks: [default]}
`, movedShare, shareFrom))
	addrIn := func(p string) string {
		t.Helper()
		var at string
		eventually(t, 3*time.Minute, "file share "+movedShare+"'s address in "+p, func() (bool, string) {
			fs, _ := getIn(c, p, "fileshare", movedShare, &storagev1alpha1.FileShare{})
			at = ""
			for _, a := range fs.GetStatus().GetAddresses() {
				if a.GetNetwork() == "default" {
					at = a.GetAddress()
				}
			}
			return at != "", fs.GetStatus().String()
		})
		return at
	}
	before := addrIn(shareFrom)
	holder, _ := getIn(c, shareTo, "machine", "ct-b-holder", &computev1alpha1.Machine{})
	if got := holder.GetSpec().GetInterfaces()[0].GetIpv4(); got != before+"/24" {
		t.Fatalf("b-holder holds %s, not %s, the server's address in %s: the move would not have to change it", got, before, shareFrom)
	}

	ud, _ := json.Marshal(shareClientUserData)
	c.applyYAML(fmt.Sprintf(`apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Image
metadata: {name: noble}
spec: {url: %q, sha256: %s, os: ubuntu, version: "24.04", defaultUser: ubuntu}
---
apiVersion: compute.hangarlab.cloud/v1alpha1
kind: Container
metadata: {name: %s, project: %s}
spec:
  image: %s
  command: ["/bin/sh", "-c", %q]
  resources: {cpu: 1, memory: 256Mi, disk: 1Gi}
  volumes:
  - {source: %s, sourceKind: FileShare, target: /data}
---
apiVersion: compute.hangarlab.cloud/v1alpha1
kind: VirtualMachine
metadata: {name: %s, project: %s}
spec:
  rootDisk: {fromImage: {image: {name: noble}}}
  resources: {cpu: 2, memory: 1Gi}
  fileShares: [{name: %s}]
  userData: %s
`, url, diskimgtest.UbuntuSHA256, shareCt, shareFrom, busyboxRef, idleScript, movedShare, shareVM, shareFrom, movedShare, ud))
	defer func() {
		for _, p := range []string{shareFrom, shareTo} {
			_, _ = c.tryCLI(nil, "-p", p, "delete", "vm", shareVM)
			_, _ = c.tryCLI(nil, "-p", p, "delete", "container", shareCt)
		}
	}()

	ctRun := func(p, script string) (string, int) {
		t.Helper()
		out, errOut, code := execCLI(t, nil, "ct", shareCt, "-p", p, "--", "sh", "-c", script)
		return strings.TrimSpace(out + errOut), code
	}
	ssh := func(p, cmd string) (string, error) { return c.tryCLI(nil, "-p", p, "ssh", "vm", shareVM, "--", cmd) }
	vmReady := func(p string) {
		t.Helper()
		if _, err := c.tryCLI(nil, "-p", p, "wait", "vm", shareVM, "--for=condition=Ready", "--timeout=15m"); err != nil {
			out, _ := c.tryCLI(nil, "-p", p, "get", "vm", shareVM, "-o", "yaml")
			t.Fatalf("VM %s never Ready in %s: %v\n%s", shareVM, p, err, out)
		}
		eventually(t, 15*time.Minute, "hangar ssh into "+shareVM+" in "+p, func() (bool, string) {
			out, err := ssh(p, "id -un")
			return err == nil && out == "ubuntu\n", fmt.Sprintf("%q %v", out, err)
		})
		if out, err := ssh(p, "cloud-init status --wait"); err != nil {
			t.Fatalf("cloud-init in %s: %v: %s", p, err, out)
		}
		t.Logf("%s Ready in %s and logged in, %s after the start", shareVM, p, since())
	}
	// mount mounts the share at addr in the VM, reads the file and unmounts
	// it; a mount that does not answer in 30 s fails.
	mount := func(p, addr string) (string, error) {
		return ssh(p, fmt.Sprintf("sudo mkdir -p /mnt/s && sudo timeout 30 mount -t nfs4 -o nosuid,nodev,timeo=50,retrans=1 %s:/ /mnt/s && "+
			"cat /mnt/s/marker; s=$?; sudo umount /mnt/s; exit $s", addr))
	}

	// Before: the file on the share, written by the container, which the VM
	// reads mounting the server's address.
	c.cli("-p", shareFrom, "wait", "container", shareCt, "--for=condition=Ready", "--timeout=5m")
	marker := fmt.Sprintf("shared %d", time.Now().UnixNano())
	if out, code := ctRun(shareFrom, fmt.Sprintf("echo %q > /data/marker && sync", marker)); code != 0 {
		t.Fatalf("writing the marker: exit %d: %s", code, out)
	}
	vmReady(shareFrom)
	if out, err := mount(shareFrom, before); err != nil || strings.TrimSpace(out) != marker {
		t.Fatalf("the VM reading the share at %s in %s: %v: %q", before, shareFrom, err, out)
	}
	fs, _ := getIn(c, shareFrom, "fileshare", movedShare, &storagev1alpha1.FileShare{})
	server, _ := getIn(c, shareFrom, "machine", "fs-"+movedShare, &computev1alpha1.Machine{})
	zvol := []string{dataset + "/shares/" + fs.GetMetadata().GetUid()}
	if missing := zvolsMissing(zvol); missing != "" {
		t.Fatalf("the share has no %s", missing)
	}
	t.Logf("before the move: share %s on %s at %s, server %s, %s after the start",
		fs.GetMetadata().GetUid(), fs.GetStatus().GetNode(), before, server.GetMetadata().GetUid(), since())

	// Its clients stopped; the share has no stop.
	c.cli("-p", shareFrom, "stop", "ct", shareCt, "--wait", "--timeout=3m")
	c.cli("-p", shareFrom, "stop", "vm", shareVM, "--wait", "--timeout=5m")

	// The server runs on a tap in the source network's namespace.
	nsOf := func(p string) string {
		t.Helper()
		n, ok := getIn(c, p, "network", "default", &networkv1alpha1.Network{})
		if !ok {
			t.Fatalf("%s has no default network", p)
		}
		return "hn-" + n.GetMetadata().GetUid()
	}
	nsFrom, nsTo := nsOf(shareFrom), nsOf(shareTo)
	serverTaps := func() (from, to []tap) {
		for _, tp := range tapsOf(t, server.GetMetadata().GetUid()) {
			switch tp.netns {
			case nsFrom:
				from = append(from, tp)
			case nsTo:
				to = append(to, tp)
			}
		}
		return from, to
	}
	if from, _ := serverTaps(); len(from) != 1 {
		t.Fatalf("the server's taps in %s's namespace %s: %v; want one", shareFrom, nsFrom, from)
	}

	// The preview, then the move held to it.
	mover := tenancyv1alpha1connect.NewMoveServiceClient(http.DefaultClient, "http://"+c.apiAddr(), connect.WithInterceptors(asDevUser(admin)))
	req := &tenancyv1alpha1.MoveRequest{
		SourceProject: shareFrom,
		TargetProject: shareTo,
		Objects: []*tenancyv1alpha1.MoveObject{
			{Kind: "FileShare", Name: movedShare},
			{Kind: "Container", Name: shareCt},
			{Kind: "VirtualMachine", Name: shareVM},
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
	after := previewChanges(t, preview.Msg, "FileShare", movedShare)("server address on network default", before).GetNewValue()
	if after == "" || after == before {
		t.Fatalf("the preview's new server address %q; want one other than %s", after, before)
	}
	vmMount := previewChanges(t, preview.Msg, "VirtualMachine", shareVM)("mount of file share "+movedShare, before+":/")
	if vmMount.GetNewValue() != after+":/" || !strings.Contains(vmMount.GetNote(), "fstab") {
		t.Errorf("the preview's mount of the VM: %q (%s); want %s:/, saying its fstab is to be changed by hand", vmMount.GetNewValue(), vmMount.GetNote(), after)
	}
	ctMount := previewChanges(t, preview.Msg, "Container", shareCt)("mount of file share "+movedShare, before+":/")
	if ctMount.GetNewValue() != after+":/" || !strings.Contains(ctMount.GetNote(), "next start") {
		t.Errorf("the preview's mount of the container: %q (%s); want %s:/ at its next start", ctMount.GetNewValue(), ctMount.GetNote(), after)
	}
	req.ValidateOnly, req.Preview = false, preview.Msg.GetPreview()
	moved, err := mover.Move(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("the move: %v", err)
	}
	// How long the server still runs on the source's network, at the
	// address the move has freed there, and until it runs on the target's:
	// the node takes the move from its watch, stops the server and boots it
	// again on its new taps.
	movedAt := time.Now()
	var fromGone, toUp time.Duration
	for fromGone == 0 || toUp == 0 {
		from, to := serverTaps()
		if fromGone == 0 && len(from) == 0 {
			fromGone = time.Since(movedAt)
		}
		if toUp == 0 && len(to) > 0 {
			toUp = time.Since(movedAt)
		}
		if time.Since(movedAt) > 3*time.Minute {
			t.Fatalf("3 minutes after the move, the server's taps: %v in %s, %v in %s", from, shareFrom, to, shareTo)
		}
		time.Sleep(100 * time.Millisecond)
	}
	var runningAt time.Duration
	eventually(t, 3*time.Minute, "the node reporting the server running at the moved generation", func() (bool, string) {
		m, ok := getIn(c, shareTo, "machine", "fs-"+movedShare, &computev1alpha1.Machine{})
		running := ok && m.GetStatus().GetPhase() == computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING &&
			m.GetStatus().GetObservedGeneration() == m.GetMetadata().GetGeneration() &&
			m.GetMetadata().GetGeneration() > server.GetMetadata().GetGeneration()
		runningAt = time.Since(movedAt)
		return running, fmt.Sprintf("generation %d: %v", m.GetMetadata().GetGeneration(), m.GetStatus())
	})
	t.Logf("after the move: the server's tap gone from %s's namespace in %v, its tap in %s's in %v, reported running at its new generation in %v (polled every 100 ms; the report through hangar get)",
		shareFrom, fromGone.Round(10*time.Millisecond), shareTo, toUp.Round(10*time.Millisecond), runningAt.Round(10*time.Millisecond))
	var objs []string
	for _, o := range moved.Msg.GetObjects() {
		objs = append(objs, o.GetKind()+"/"+o.GetName())
	}
	t.Logf("moved %v, %s after the start", objs, since())
	for _, want := range []string{"FileShare/" + movedShare, "Machine/fs-" + movedShare, "Container/" + shareCt, "VirtualMachine/" + shareVM} {
		if !strings.Contains(" "+strings.Join(objs, " ")+" ", " "+want+" ") {
			t.Errorf("the move moved %v, not %s", objs, want)
		}
	}
	if _, ok := getIn(c, shareFrom, "fileshare", movedShare, &storagev1alpha1.FileShare{}); ok {
		t.Errorf("file share %s still in %s after the move", movedShare, shareFrom)
	}

	// More than two of the agent's minute-long sweeps: the share's zvol
	// stays.
	keptOverSweeps(t, "file share", func() string { return zvolsMissing(zvol) })
	t.Logf("after the sweeps: %v kept, %s after the start", zvol, since())

	// Run by the node in its new project, on a tap of the target's network
	// at the address the preview said, and on none of the source's; the same
	// share and server on the same node.
	if from, to := serverTaps(); len(from) != 0 || len(to) != 1 || strings.TrimSuffix(to[0].ipv4, "/24") != after {
		t.Errorf("the server's taps: %v in %s, %v in %s; want one in %s alone, at %s", from, shareFrom, to, shareTo, shareTo, after)
	}
	if got := addrIn(shareTo); got != after {
		t.Errorf("the share's address in %s is %s, not %s as the preview said", shareTo, got, after)
	}
	fsB, _ := getIn(c, shareTo, "fileshare", movedShare, &storagev1alpha1.FileShare{})
	serverB, _ := getIn(c, shareTo, "machine", "fs-"+movedShare, &computev1alpha1.Machine{})
	if fsB.GetMetadata().GetUid() != fs.GetMetadata().GetUid() || fsB.GetStatus().GetNode() != fs.GetStatus().GetNode() ||
		serverB.GetMetadata().GetUid() != server.GetMetadata().GetUid() {
		t.Errorf("in %s: share %s on %s, server %s; want share %s on %s, server %s, as they were", shareTo,
			fsB.GetMetadata().GetUid(), fsB.GetStatus().GetNode(), serverB.GetMetadata().GetUid(),
			fs.GetMetadata().GetUid(), fs.GetStatus().GetNode(), server.GetMetadata().GetUid())
	}

	// The container, started, mounts the new address and reads the file.
	c.cli("-p", shareTo, "start", "ct", shareCt, "--wait", "--timeout=5m")
	c.cli("-p", shareTo, "wait", "container", shareCt, "--for=condition=Ready", "--timeout=5m")
	if out, code := ctRun(shareTo, "cat /data/marker"); code != 0 || out != marker {
		t.Errorf("the container reading the share in %s: exit %d: %q, want %q", shareTo, code, out, marker)
	}
	if out, _ := ctRun(shareTo, "grep ' /data ' /proc/mounts"); !strings.HasPrefix(out, after+":") {
		t.Errorf("the container mounts %q in %s, not %s", out, shareTo, after)
	}
	t.Logf("the container read the file in %s, %s after the start", shareTo, since())

	// The VM, started, reads it mounting the new address the preview gave;
	// the old one, the holder's now, mounts nothing.
	c.cli("-p", shareTo, "start", "vm", shareVM, "--wait", "--timeout=15m")
	vmReady(shareTo)
	if out, err := mount(shareTo, after); err != nil || strings.TrimSpace(out) != marker {
		t.Errorf("the VM reading the share at %s in %s: %v: %q", after, shareTo, err, out)
	}
	if out, err := mount(shareTo, before); err == nil {
		t.Errorf("the VM mounted the old address %s in %s: %q", before, shareTo, out)
	} else {
		t.Logf("mounting the old address %s fails: %v: %s", before, err, strings.TrimSpace(out))
	}

	c.cli("-p", shareTo, "delete", "vm", shareVM)
	c.cli("-p", shareTo, "delete", "container", shareCt)
	c.cli("-p", shareTo, "wait", "vm", shareVM, "--for=delete", "--timeout=3m")
	c.cli("-p", shareTo, "wait", "container", shareCt, "--for=delete", "--timeout=3m")
	c.cli("-p", shareTo, "delete", "fileshare", movedShare)
	eventually(t, 3*time.Minute, "the share's zvol gone with it", func() (bool, string) {
		return zvolsMissing(zvol) != "", "still there"
	})
	t.Logf("done %s after the start", since())
}
