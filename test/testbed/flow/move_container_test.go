//go:build testbed

package flow

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	secretsv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/registry/registrytest"
)

// What TestAStoppedContainerMovesToAnotherProject makes, in the projects
// of TestAStoppedVMMovesToAnotherProject.
const (
	moveCt       = "ctmover"
	moveCtData   = moveCt + "-data"
	moveCtAlias  = "ctalias"
	moveCtPull   = "regcred"
	moveCtPort   = "http"
	moveCtMarker = "/data/marker"
)

// TestAStoppedContainerMovesToAnotherProject: a container of a private
// image, pulled with the registry login of the Secret it names, with a
// Disk volume it writes a marker on, an alias and a public port, is
// stopped and moved with MoveService (through the Go client) to another
// project of the tenant, whose default network already has a machine at
// the container's address. The preview says what changes; the container's
// root zvol and its volume's are kept over two and a half minutes of the
// agent's sweeps while it is stopped; started in the new project it runs
// the same image, pulled with the Secret copied there, which has a uid of
// its own while the old project keeps its own; it finds its marker,
// searches the new project's zone, holds the new IPv4 the preview said and
// the same IPv6, is resolved by its names there by a container of the new
// project and NXDOMAIN in the old one; its port's endpoint is in the new
// project under the new project's hostname.
func TestAStoppedContainerMovesToAnotherProject(t *testing.T) {
	// With an IPv6 prefix, so the container has an IPv6 address the move
	// keeps; a key-encryption key, for Secrets.
	c := startIPv6Cluster(t, func(c *cluster) {
		c.apiArgs = append(c.apiArgs, "--secrets-kek", writeKEK(t), "--endpoint-domain", edgeDomain)
	})
	start := time.Now()
	since := func() string { return time.Since(start).Round(time.Second).String() }

	// busybox, from Docker Hub by its digest, published privately.
	reg := registrytest.New(t)
	img, err := remote.Image(name.MustParseReference(busyboxRef), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
	if err != nil {
		t.Fatalf("fetching busybox: %v", err)
	}
	ref, digest := reg.Push(t, "acme/busybox:1", img)
	reg.Private("acme")
	cfg := filepath.Join(t.TempDir(), "config.json")
	login := base64.StdEncoding.EncodeToString([]byte("user:pass"))
	if err := os.WriteFile(cfg, []byte(`{"auths":{"`+reg.Host+`":{"auth":"`+login+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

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
	c.cli("-p", moveFrom, "create", "secret", "registry", moveCtPull, "--from-docker-config", cfg)
	c.applyYAML(fmt.Sprintf(`apiVersion: storage.hangarlab.cloud/v1alpha1
kind: Disk
metadata: {name: %s, project: %s}
spec: {size: 1Gi}
---
apiVersion: compute.hangarlab.cloud/v1alpha1
kind: Container
metadata: {name: %s, project: %s}
spec:
  image: %s
  imagePullSecrets: [%s]
  command: ["/bin/sh", "-c", %q]
  resources: {cpu: 1, memory: 256Mi, disk: 1Gi}
  volumes:
  - {type: volume, source: %s, target: /data}
  interfaces: [{network: default, aliases: [%s]}]
  ports: [{name: %s, port: 80, public: true}]
`, moveCtData, moveFrom, moveCt, moveFrom, ref, moveCtPull, idleScript, moveCtData, moveCtAlias, moveCtPort))
	// A machine of the target at the first address of its default network,
	// the one the container holds in its own: the move has to give it
	// another.
	c.applyYAML(idlerIn("b-peer", moveTo))
	defer func() {
		for _, p := range []string{moveFrom, moveTo} {
			_, _ = c.tryCLI(nil, "-p", p, "delete", "container", moveCt)
		}
	}()

	ready := func(p string) {
		t.Helper()
		if _, err := c.tryCLI(nil, "-p", p, "wait", "container", moveCt, "--for=condition=Ready", "--timeout=5m"); err != nil {
			out, _ := c.tryCLI(nil, "-p", p, "get", "container", moveCt, "-o", "yaml")
			t.Fatalf("container %s never Ready in %s: %v\n%s", moveCt, p, err, out)
		}
		t.Logf("%s Ready in %s, %s after the start", moveCt, p, since())
	}
	run := func(p, script string) string {
		t.Helper()
		out, errOut, code := execCLI(t, nil, "ct", moveCt, "-p", p, "--", "sh", "-c", script)
		if code != 0 {
			t.Fatalf("%s in %s in %s: exit %d: %q %q", script, moveCt, p, code, out, errOut)
		}
		return strings.TrimSpace(out)
	}
	globalAddrs := func(p string) string {
		out, _, _ := execCLI(t, nil, "ct", moveCt, "-p", p, "--", "ip", "-o", "addr", "show", "scope", "global")
		return out
	}
	addr4 := func(cidr string) string { a, _, _ := strings.Cut(cidr, "/"); return a }
	secretUID := func(p string) string {
		s, ok := getIn(c, p, "secret", moveCtPull, &secretsv1alpha1.Secret{})
		if !ok {
			return ""
		}
		return s.GetMetadata().GetUid()
	}
	endpoint := moveCt + "-" + moveCtPort
	hostname := func(p string) string { return endpoint + "-" + p + "." + edgeDomain }

	// Before: the image pulled with the login, a marker on the volume, its
	// addresses, names and endpoint.
	ready(moveFrom)
	ct, _ := getIn(c, moveFrom, "container", moveCt, &computev1alpha1.Container{})
	m, ok := getIn(c, moveFrom, "machine", "ct-"+moveCt, &computev1alpha1.Machine{})
	if !ok || len(m.GetSpec().GetInterfaces()) != 1 {
		t.Fatalf("the container's machine: %v", m)
	}
	if m.GetStatus().GetImageDigest() != digest {
		t.Fatalf("the container runs %q, not the private image %s", m.GetStatus().GetImageDigest(), digest)
	}
	uid := m.GetMetadata().GetUid()
	nic := m.GetSpec().GetInterfaces()[0]
	ipv4Before, ipv6Before := nic.GetIpv4(), nic.GetIpv6()
	if ipv4Before == "" || ipv6Before == "" {
		t.Fatalf("the container's interface has IPv4 %q and IPv6 %q; want both", ipv4Before, ipv6Before)
	}
	t.Logf("before the move: machine %s, IPv4 %s, IPv6 %s, image %s", uid, ipv4Before, ipv6Before, digest)
	eventually(t, time.Minute, "the guest holding its IPv4 and IPv6", func() (bool, string) {
		out := globalAddrs(moveFrom)
		return strings.Contains(out, ipv4Before) && strings.Contains(out, ipv6Before), out
	})
	if got := run(moveFrom, "cat /etc/resolv.conf"); !strings.Contains(got, "search "+moveFrom+".hangar.internal") {
		t.Fatalf("resolv.conf in %s:\n%s", moveFrom, got)
	}
	marker := fmt.Sprintf("moved %d", time.Now().UnixNano())
	run(moveFrom, fmt.Sprintf("echo %q > %s && sync", marker, moveCtMarker))
	secretA := secretUID(moveFrom)
	if secretA == "" || secretUID(moveTo) != "" {
		t.Fatalf("secret %s: uid %q in %s, %q in %s; want one in %s alone", moveCtPull, secretA, moveFrom, secretUID(moveTo), moveTo, moveFrom)
	}
	eventually(t, time.Minute, "endpoint "+endpoint+" at "+hostname(moveFrom), func() (bool, string) {
		ep, ok := getIn(c, moveFrom, "publicendpoint", endpoint, &networkv1alpha1.PublicEndpoint{})
		return ok && ep.GetStatus().GetHostname() == hostname(moveFrom), fmt.Sprint(ep.GetStatus())
	})

	// A machine of the old project resolves the container's names there.
	c.applyYAML(idlerIn("a-peer", moveFrom))
	for _, p := range []string{moveFrom, moveTo} {
		peer := map[string]string{moveFrom: "a-peer", moveTo: "b-peer"}[p]
		if _, err := c.tryCLI(nil, "-p", p, "wait", "container", peer, "--for=condition=Ready", "--timeout=3m"); err != nil {
			t.Fatalf("container %s never Ready: %v", peer, err)
		}
	}
	for _, n := range []string{moveCt, moveCtAlias} {
		fqdn := n + "." + moveFrom + ".hangar.internal"
		eventually(t, 30*time.Second, "a-peer resolving "+fqdn, func() (bool, string) {
			got := resolveIn(t, moveFrom, "a-peer", fqdn)
			return got == addr4(ipv4Before), got
		})
	}
	bPeer, _ := getIn(c, moveTo, "machine", "ct-b-peer", &computev1alpha1.Machine{})
	if got := bPeer.GetSpec().GetInterfaces()[0].GetIpv4(); got != ipv4Before {
		t.Fatalf("b-peer holds %s, not %s, the container's address in %s: the move would not have to change it", got, ipv4Before, moveFrom)
	}

	// Stopped, its zvols on the host.
	c.cli("-p", moveFrom, "stop", "ct", moveCt, "--wait", "--timeout=3m")
	data, okData := getIn(c, moveFrom, "disk", moveCtData, &storagev1alpha1.Disk{})
	if !okData {
		t.Fatalf("disk %s not in %s", moveCtData, moveFrom)
	}
	volumes := []string{dataset + "/roots/" + uid, dataset + "/disks/" + data.GetMetadata().GetUid()}
	if missing := zvolsMissing(volumes); missing != "" {
		t.Fatalf("the stopped container has no %s", missing)
	}
	t.Logf("stopped: volumes %v, %s after the start", volumes, since())

	// The preview, then the move held to it.
	mover := tenancyv1alpha1connect.NewMoveServiceClient(http.DefaultClient, "http://"+c.apiAddr(), connect.WithInterceptors(asDevUser(admin)))
	req := &tenancyv1alpha1.MoveRequest{
		SourceProject: moveFrom,
		TargetProject: moveTo,
		Objects: []*tenancyv1alpha1.MoveObject{
			{Kind: "Container", Name: moveCt},
			{Kind: "Disk", Name: moveCtData},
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
	if secretUID(moveTo) != "" {
		t.Fatalf("the preview made secret %s in %s", moveCtPull, moveTo)
	}
	logPreview(t, preview.Msg)
	change := previewChanges(t, preview.Msg, "Container", moveCt)
	ipv4After := change("IPv4 address of eth0", ipv4Before).GetNewValue()
	if ipv4After == "" || ipv4After == ipv4Before {
		t.Errorf("the preview's new IPv4 %q; want one other than %s", ipv4After, ipv4Before)
	}
	if ch := change("IPv6 address of eth0", ipv6Before); ch.GetNewValue() != ipv6Before {
		t.Errorf("the preview's new IPv6 %q; want %s kept", ch.GetNewValue(), ipv6Before)
	}
	for what, n := range map[string]string{"DNS name": moveCt, "DNS name (alias on eth0)": moveCtAlias} {
		if ch := change(what, n+"."+moveFrom+".hangar.internal"); ch.GetNewValue() != n+"."+moveTo+".hangar.internal" {
			t.Errorf("the preview's new %s %q", what, ch.GetNewValue())
		}
	}
	if ch := previewChanges(t, preview.Msg, "Secret", moveCtPull)("secret "+moveCtPull, ""); ch.GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_COPIED {
		t.Errorf("the preview says secret %s is %s in %s, not copied", moveCtPull, ch.GetType(), moveTo)
	}
	if ch := previewChanges(t, preview.Msg, "PublicEndpoint", endpoint)("URL", "https://"+hostname(moveFrom)); ch.GetNewValue() != "https://"+hostname(moveTo) {
		t.Errorf("the preview's new URL of %s %q; want https://%s", endpoint, ch.GetNewValue(), hostname(moveTo))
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
	for _, want := range []string{"Container/" + moveCt, "Machine/ct-" + moveCt, "Disk/" + moveCtData, "PublicEndpoint/" + endpoint} {
		if !strings.Contains(" "+strings.Join(objs, " ")+" ", " "+want+" ") {
			t.Errorf("the move moved %v, not %s", objs, want)
		}
	}
	if _, ok := getIn(c, moveFrom, "container", moveCt, &computev1alpha1.Container{}); ok {
		t.Errorf("container %s still in %s after the move", moveCt, moveFrom)
	}
	ctB, ok := getIn(c, moveTo, "container", moveCt, &computev1alpha1.Container{})
	if !ok || ctB.GetMetadata().GetUid() != ct.GetMetadata().GetUid() {
		t.Fatalf("container %s in %s: %v, uid %s; want the one moved, %s", moveCt, moveTo, ok, ctB.GetMetadata().GetUid(), ct.GetMetadata().GetUid())
	}
	secretB := secretUID(moveTo)
	if secretB == "" || secretB == secretA || secretUID(moveFrom) != secretA {
		t.Errorf("secret %s after the move: uid %q in %s, %q in %s; want a new one in %s and %s's kept", moveCtPull, secretB, moveTo, secretUID(moveFrom), moveFrom, moveTo, moveFrom)
	}

	// More than two of the agent's minute-long sweeps with the container
	// stopped: nothing of it goes.
	keptOverSweeps(t, "container", func() string { return zvolsMissing(volumes) })
	t.Logf("after the sweeps: volumes kept, %s after the start", since())

	// Started in its new project.
	c.cli("-p", moveTo, "start", "ct", moveCt, "--wait", "--timeout=5m")
	ready(moveTo)
	mB, _ := getIn(c, moveTo, "machine", "ct-"+moveCt, &computev1alpha1.Machine{})
	nicB := mB.GetSpec().GetInterfaces()[0]
	t.Logf("after the move: machine %s, IPv4 %s, IPv6 %s, image %s", mB.GetMetadata().GetUid(), nicB.GetIpv4(), nicB.GetIpv6(), mB.GetStatus().GetImageDigest())
	if mB.GetMetadata().GetUid() != uid || nicB.GetIpv4() != ipv4After || nicB.GetIpv6() != ipv6Before {
		t.Errorf("the machine in %s: uid %s, IPv4 %s, IPv6 %s; want %s, %s as the preview said, %s kept",
			moveTo, mB.GetMetadata().GetUid(), nicB.GetIpv4(), nicB.GetIpv6(), uid, ipv4After, ipv6Before)
	}
	if mB.GetStatus().GetImageDigest() != digest || mB.GetStatus().GetPhase() != computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING {
		t.Errorf("the machine in %s is %s with %q, want running %s", moveTo, mB.GetStatus().GetPhase(), mB.GetStatus().GetImageDigest(), digest)
	}
	if got := run(moveTo, "cat "+moveCtMarker); got != marker {
		t.Errorf("the volume holds %q after the move, not %q", got, marker)
	}
	resolv := run(moveTo, "cat /etc/resolv.conf")
	if !strings.Contains(resolv, "search "+moveTo+".hangar.internal") || strings.Contains(resolv, moveFrom+".hangar.internal") {
		t.Errorf("resolv.conf in %s searches another zone than %s.hangar.internal:\n%s", moveTo, moveTo, resolv)
	}
	eventually(t, time.Minute, "the guest holding its new IPv4 and its IPv6", func() (bool, string) {
		out := globalAddrs(moveTo)
		return strings.Contains(out, ipv4After+" ") && strings.Contains(out, ipv6Before) && !strings.Contains(out, ipv4Before+" "), out
	})
	for _, n := range []string{moveCt, moveCtAlias} {
		fqdn := n + "." + moveTo + ".hangar.internal"
		eventually(t, 30*time.Second, "b-peer resolving "+fqdn, func() (bool, string) {
			got := resolveIn(t, moveTo, "b-peer", fqdn)
			return got == addr4(ipv4After), got
		})
		old := n + "." + moveFrom + ".hangar.internal"
		eventually(t, 30*time.Second, "a-peer no longer resolving "+old, func() (bool, string) {
			out, _, _ := execCLI(t, nil, "ct", "a-peer", "-p", moveFrom, "--", "nslookup", old)
			return strings.Contains(out, "NXDOMAIN"), out
		})
	}
	eventually(t, time.Minute, "endpoint "+endpoint+" in "+moveTo+" at "+hostname(moveTo), func() (bool, string) {
		ep, ok := getIn(c, moveTo, "publicendpoint", endpoint, &networkv1alpha1.PublicEndpoint{})
		return ok && ep.GetStatus().GetHostname() == hostname(moveTo), fmt.Sprint(ok, ep.GetStatus())
	})
	if _, ok := getIn(c, moveFrom, "publicendpoint", endpoint, &networkv1alpha1.PublicEndpoint{}); ok {
		t.Errorf("endpoint %s still in %s after the move", endpoint, moveFrom)
	}

	c.cli("-p", moveTo, "delete", "container", moveCt)
	c.cli("-p", moveTo, "wait", "container", moveCt, "--for=delete", "--timeout=3m")
	t.Logf("done %s after the start", since())
}
