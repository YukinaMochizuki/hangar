//go:build testbed

package flow

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/test/testbed/internal/diskimgtest"
)

// What TestAVMMovesWithItsDependents makes: the VM, its Address, its
// PortForward and its PublicEndpoint, and the port its guest serves on.
const (
	depVM       = "depvm"
	depAddress  = depVM + "-ip"
	depForward  = depVM + "-fwd"
	depEndpoint = depVM + "-web"
	depPort     = 8080
	// depShared is the shared IPv4 address the agent forwards ports at, on
	// the IPv6 upstream's link beside the host's own, 198.51.100.2; the
	// upstream takes upstreamAddr4 on it.
	depShared = "198.51.100.3"
)

// TestAVMMovesWithItsDependents: an Ubuntu VM serving HTTP, with an
// Address, a PortForward and a PUBLIC endpoint, stopped, is moved with
// MoveService, recreate_dependents set and held to its preview, to another
// project of the tenant. Each dependent keeps its uid; started in the new
// project, the VM is reached from the upstream at the Address's IPv6
// address and at the shared IPv4 address on the same forwarded port, and
// through the testbed's plain-HTTP edge on loopback at the endpoint's new
// hostname, while its old hostname is served no more (minutes, as the
// cloud image tests).
func TestAVMMovesWithItsDependents(t *testing.T) {
	srv := diskimgtest.New(t)
	url, _ := srv.Serve(t, diskimgtest.UbuntuName, diskimgtest.Ubuntu(t))
	fw, certs := diskimgtest.Firmware(t), srv.CertFile(t)
	nobody := lookupUID(t, "nobody")
	c := startIPv6Cluster(t, func(c *cluster) {
		// The upstream's IPv4, on the link it shares with the host: the
		// shared address is the host's, beside its own.
		mustRun(t, "ip", "addr", "add", depShared+"/32", "dev", upstream6Link, "preferred_lft", "0")
		mustRun(t, "ip", "-n", upstream6NS, "addr", "add", upstreamAddr4+"/24", "dev", "tbfupx")
		c.apiArgs = append(c.apiArgs,
			"--edge-socket", filepath.Join(apiDir, "edge.sock"), "--edge-uid", strconv.Itoa(nobody), "--endpoint-domain", edgeDomain)
		c.nodeArgs = append(c.nodeArgs, "--vm-firmware", fw,
			"--public-ipv4", "198.51.100.2", "--shared-ipv4", depShared,
			"--edge-dial-socket", filepath.Join(apiDir, "edge-dial.sock"), "--edge-user", "nobody")
		c.nodeEnv = []string{"SSL_CERT_FILE=" + certs}
	})
	e := startEdge(t)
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
		// The same group in both, so the VM lands in its own.
		c.applyYAML(fmt.Sprintf(`apiVersion: network.hangarlab.cloud/v1alpha1
kind: SecurityGroup
metadata: {name: web, project: %s}
spec:
  network: default
  ingress:
  - {protocol: SECURITY_GROUP_PROTOCOL_TCP, ports: "%d", from: {cidr: "0.0.0.0/0"}}
  - {protocol: SECURITY_GROUP_PROTOCOL_TCP, ports: "%d", from: {cidr: "::/0"}}
`, p, depPort, depPort))
	}
	marker := fmt.Sprintf("served by the moved VM %d", time.Now().UnixNano())
	c.applyYAML(fmt.Sprintf(`apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Image
metadata: {name: noble}
spec: {url: %q, sha256: %s, os: ubuntu, version: "24.04", defaultUser: ubuntu}
---
apiVersion: compute.hangarlab.cloud/v1alpha1
kind: VirtualMachine
metadata: {name: %[3]s, project: %[4]s}
spec:
  rootDisk: {fromImage: {image: {name: noble}}}
  resources: {cpu: 2, memory: 1Gi}
  interfaces: [{network: default, securityGroups: [web]}]
  userData: |
    #cloud-config
    write_files:
    - path: /srv/www/index.html
      content: "%[5]s\n"
    - path: /etc/systemd/system/web.service
      content: |
        [Unit]
        After=network-online.target
        [Service]
        ExecStart=/usr/bin/python3 -m http.server %[6]d --bind :: --directory /srv/www
        Restart=always
        [Install]
        WantedBy=multi-user.target
    runcmd:
    - [systemctl, daemon-reload]
    - [systemctl, enable, --now, web.service]
---
apiVersion: network.hangarlab.cloud/v1alpha1
kind: Address
metadata: {name: %[7]s, project: %[4]s}
spec: {target: {virtualMachine: %[3]s}}
---
apiVersion: network.hangarlab.cloud/v1alpha1
kind: PortForward
metadata: {name: %[8]s, project: %[4]s}
spec: {target: {virtualMachine: %[3]s}, protocol: PROTOCOL_TCP, targetPort: %[6]d}
---
apiVersion: network.hangarlab.cloud/v1alpha1
kind: PublicEndpoint
metadata: {name: %[9]s, project: %[4]s}
spec: {target: {virtualMachine: %[3]s}, port: %[6]d, access: PUBLIC_ENDPOINT_ACCESS_PUBLIC}
`, url, diskimgtest.UbuntuSHA256, depVM, moveFrom, marker, depPort, depAddress, depForward, depEndpoint))
	defer func() {
		for _, p := range []string{moveFrom, moveTo} {
			_, _ = c.tryCLI(nil, "-p", p, "delete", "vm", depVM)
		}
	}()

	// fromUpstream is what the upstream gets from u, curl's error if none.
	fromUpstream := func(u string) string {
		out, err := exec.Command("ip", "netns", "exec", upstream6NS, "curl", "-gsS", "-m", "3", u).CombinedOutput()
		if err != nil {
			return fmt.Sprintf("%v: %s", err, out)
		}
		return string(out)
	}
	hostname := func(p string) string { return depEndpoint + "-" + p + "." + edgeDomain }
	// reached waits until the VM, in project p, answers at its Address,
	// its forwarded port and its endpoint's hostname there.
	reached := func(p, addr string, port int32) {
		t.Helper()
		if _, err := c.tryCLI(nil, "-p", p, "wait", "vm", depVM, "--for=condition=Ready", "--timeout=15m"); err != nil {
			out, _ := c.tryCLI(nil, "-p", p, "get", "vm", depVM, "-o", "yaml")
			t.Fatalf("VM %s never Ready in %s: %v\n%s", depVM, p, err, out)
		}
		for what, u := range map[string]string{
			"its Address's IPv6 address":       fmt.Sprintf("http://[%s]:%d/", addr, depPort),
			"the shared IPv4's forwarded port": fmt.Sprintf("http://%s:%d/", depShared, port),
		} {
			eventually(t, 15*time.Minute, "the upstream reaching "+depVM+" in "+p+" at "+what, func() (bool, string) {
				got := fromUpstream(u)
				return strings.Contains(got, marker), u + ": " + got
			})
		}
		if body := e.waitStatus(t, hostname(p), "", http.StatusOK); !strings.Contains(body, marker) {
			t.Errorf("%s answered %.200q", hostname(p), body)
		}
		t.Logf("%s in %s reached at [%s]:%d, %s:%d and %s, %s after the start", depVM, p, addr, depPort, depShared, port, hostname(p), since())
	}

	// Before: bound, forwarded and served in the old project.
	var a *networkv1alpha1.Address
	eventually(t, 5*time.Minute, "address "+depAddress+" bound", func() (bool, string) {
		a, _ = getIn(c, moveFrom, "address", depAddress, &networkv1alpha1.Address{})
		return a.GetStatus().GetIpv6() != "" && a.GetStatus().GetMachine() == "vm-"+depVM, a.GetStatus().String()
	})
	var pf *networkv1alpha1.PortForward
	eventually(t, time.Minute, "port forward "+depForward+"'s port", func() (bool, string) {
		pf, _ = getIn(c, moveFrom, "portforward", depForward, &networkv1alpha1.PortForward{})
		return pf.GetStatus().GetPort() != 0, pf.GetStatus().String()
	})
	ep, _ := getIn(c, moveFrom, "publicendpoint", depEndpoint, &networkv1alpha1.PublicEndpoint{})
	addr, _, _ := strings.Cut(a.GetStatus().GetIpv6(), "/")
	port := pf.GetStatus().GetPort()
	reached(moveFrom, addr, port)
	m, _ := getIn(c, moveFrom, "machine", "vm-"+depVM, &computev1alpha1.Machine{})
	if got := m.GetSpec().GetInterfaces()[0].GetIpv6(); got != a.GetStatus().GetIpv6() {
		t.Fatalf("the VM's interface holds %s, not its Address's %s", got, a.GetStatus().GetIpv6())
	}

	c.cli("-p", moveFrom, "stop", "vm", depVM, "--wait", "--timeout=5m")

	// The preview, then the move held to it.
	mover := tenancyv1alpha1connect.NewMoveServiceClient(http.DefaultClient, "http://"+c.apiAddr(), connect.WithInterceptors(asDevUser(admin)))
	req := &tenancyv1alpha1.MoveRequest{
		SourceProject: moveFrom,
		TargetProject: moveTo,
		Objects:       []*tenancyv1alpha1.MoveObject{{Kind: "VirtualMachine", Name: depVM}},
		Interfaces: []*tenancyv1alpha1.MoveInterface{{
			Machine: &tenancyv1alpha1.MoveObject{Kind: "VirtualMachine", Name: depVM}, Interface: "eth0", SecurityGroups: []string{"web"},
		}},
		RecreateDependents: true,
		ValidateOnly:       true,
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
	if ch := previewChanges(t, preview.Msg, "Address", depAddress)("IPv6 address", a.GetStatus().GetIpv6()); ch.GetNewValue() != a.GetStatus().GetIpv6() {
		t.Errorf("the preview's new IPv6 address of %s %q; want %s kept", depAddress, ch.GetNewValue(), a.GetStatus().GetIpv6())
	}
	tcp := fmt.Sprintf("TCP/%d", port)
	if ch := previewChanges(t, preview.Msg, "PortForward", depForward)("public port", tcp); ch.GetNewValue() != tcp {
		t.Errorf("the preview's new public port of %s %q; want %s kept", depForward, ch.GetNewValue(), tcp)
	}
	if ch := previewChanges(t, preview.Msg, "PublicEndpoint", depEndpoint)("URL", "https://"+hostname(moveFrom)); ch.GetNewValue() != "https://"+hostname(moveTo) {
		t.Errorf("the preview's new URL of %s %q; want https://%s", depEndpoint, ch.GetNewValue(), hostname(moveTo))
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
	for _, want := range []string{"VirtualMachine/" + depVM, "Address/" + depAddress, "PortForward/" + depForward, "PublicEndpoint/" + depEndpoint} {
		if !strings.Contains(" "+strings.Join(objs, " ")+" ", " "+want+" ") {
			t.Errorf("the move moved %v, not %s", objs, want)
		}
	}
	if _, ok := getIn(c, moveFrom, "address", depAddress, &networkv1alpha1.Address{}); ok {
		t.Errorf("address %s still in %s after the move", depAddress, moveFrom)
	}
	if _, ok := getIn(c, moveFrom, "portforward", depForward, &networkv1alpha1.PortForward{}); ok {
		t.Errorf("port forward %s still in %s after the move", depForward, moveFrom)
	}
	if _, ok := getIn(c, moveFrom, "publicendpoint", depEndpoint, &networkv1alpha1.PublicEndpoint{}); ok {
		t.Errorf("endpoint %s still in %s after the move", depEndpoint, moveFrom)
	}
	aB, _ := getIn(c, moveTo, "address", depAddress, &networkv1alpha1.Address{})
	pfB, _ := getIn(c, moveTo, "portforward", depForward, &networkv1alpha1.PortForward{})
	epB, _ := getIn(c, moveTo, "publicendpoint", depEndpoint, &networkv1alpha1.PublicEndpoint{})
	if aB.GetMetadata().GetUid() != a.GetMetadata().GetUid() || aB.GetStatus().GetIpv6() != a.GetStatus().GetIpv6() {
		t.Errorf("address %s in %s: uid %s at %s; want %s at %s", depAddress, moveTo, aB.GetMetadata().GetUid(), aB.GetStatus().GetIpv6(), a.GetMetadata().GetUid(), a.GetStatus().GetIpv6())
	}
	if pfB.GetMetadata().GetUid() != pf.GetMetadata().GetUid() || pfB.GetStatus().GetPort() != port {
		t.Errorf("port forward %s in %s: uid %s at port %d; want %s at %d", depForward, moveTo, pfB.GetMetadata().GetUid(), pfB.GetStatus().GetPort(), pf.GetMetadata().GetUid(), port)
	}
	if epB.GetMetadata().GetUid() != ep.GetMetadata().GetUid() {
		t.Errorf("endpoint %s in %s: uid %s; want %s", depEndpoint, moveTo, epB.GetMetadata().GetUid(), ep.GetMetadata().GetUid())
	}
	// The old hostname stays the endpoint's name's in the old project, and
	// serves nothing.
	e.waitStatus(t, hostname(moveFrom), "", http.StatusNotFound)

	// Started in its new project.
	c.cli("-p", moveTo, "start", "vm", depVM, "--wait", "--timeout=15m")
	reached(moveTo, addr, port)
	mB, _ := getIn(c, moveTo, "machine", "vm-"+depVM, &computev1alpha1.Machine{})
	if got := mB.GetSpec().GetInterfaces()[0].GetIpv6(); got != a.GetStatus().GetIpv6() {
		t.Errorf("the moved VM's interface holds %s, not its Address's %s", got, a.GetStatus().GetIpv6())
	}
	if status, body := e.get(t, hostname(moveFrom), ""); status != http.StatusNotFound || strings.Contains(body, marker) {
		t.Errorf("the old hostname %s, the VM running in %s: %d %.200q; want 404", hostname(moveFrom), moveTo, status, body)
	}
	t.Logf("done %s after the start", since())
}
