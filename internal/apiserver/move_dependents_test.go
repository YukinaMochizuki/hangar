package apiserver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/object"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
)

// The custom hostname endpoint db-web serves at, under custom domain
// example.
const dependentHost = "www.example.com"

// vmMove is what moving the VM db names.
var vmMove = []string{"VirtualMachine/db", "Disk/db-root", "Disk/data"}

func dependentsReq(validateOnly bool) *tenancyv1alpha1.MoveRequest {
	r := moveReq(validateOnly, vmMove...)
	r.RecreateDependents = true
	return r
}

// vmAddress is an Address of project web bound to vm's eth0.
func vmAddress(name, vm string) *networkv1alpha1.Address {
	return &networkv1alpha1.Address{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: name},
		Spec: &networkv1alpha1.AddressSpec{Target: &networkv1alpha1.AddressTarget{
			Object: &networkv1alpha1.AddressTarget_VirtualMachine{VirtualMachine: vm}, Interface: "eth0",
		}},
	}
}

// vmForward is a PortForward of project web to vm's port 22.
func vmForward(name, vm string) *networkv1alpha1.PortForward {
	pf := forward(name, "", "eth0", networkv1alpha1.Protocol_PROTOCOL_TCP, 22)
	pf.Spec.Target.Object = &networkv1alpha1.PortForwardTarget_VirtualMachine{VirtualMachine: vm}
	return pf
}

// vmEndpoint is a PublicEndpoint of project web to vm's port 8080.
func vmEndpoint(name, vm string, access networkv1alpha1.PublicEndpointAccess) *networkv1alpha1.PublicEndpoint {
	ep := endpoint(name, "", 8080, access)
	ep.Spec.Target.Object = &networkv1alpha1.PublicEndpointTarget_VirtualMachine{VirtualMachine: vm}
	return ep
}

func applyAs(t *testing.T, s *Server, ctx context.Context, r registry.Resource, obj proto.Message) {
	t.Helper()
	if _, err := s.backend(r).Apply(ctx, obj); err != nil {
		t.Fatal(err)
	}
}

func setStatus(t *testing.T, s *Server, system context.Context, r registry.Resource, project, name string, status proto.Message) {
	t.Helper()
	if _, err := s.backend(r).UpdateStatus(system, resource.Key{Project: project, Name: name}, status, nil); err != nil {
		t.Fatal(err)
	}
}

// withDependents gives the stopped VM db (stoppedTPMVM) what points at it,
// each as its controller reports it: the Address db-ip, bound to its eth0
// at movedIPv6; the PortForward db-ssh, to its port 22; the PUBLIC endpoint
// db-web, also at dependentHost under custom domain example, which lets
// projects web and ops use it; and the PRIVATE endpoint db-admin. It
// answers db-ssh's public port.
func withDependents(t *testing.T, s *Server, system, user context.Context) int32 {
	t.Helper()
	applyAs(t, s, user, registry.Address, vmAddress("db-ip", "db"))
	setStatus(t, s, system, registry.Address, "web", "db-ip", &networkv1alpha1.AddressStatus{Ipv6: movedIPv6, Machine: vmMachineName("db")})
	pf := applyForward(t, s, user, vmForward("db-ssh", "db"))
	port := pf.GetStatus().GetPort()
	setStatus(t, s, system, registry.PortForward, "web", "db-ssh", &networkv1alpha1.PortForwardStatus{Port: port, Machine: vmMachineName("db"), Node: "n1"})
	applyAs(t, s, user, registry.CustomDomain, customDomain("example", "acme", "example.com", "web", "ops"))
	web := vmEndpoint("db-web", "db", public)
	web.Spec.Hostnames = []string{dependentHost}
	applyAs(t, s, user, registry.PublicEndpoint, web)
	applyAs(t, s, user, registry.PublicEndpoint, vmEndpoint("db-admin", "db", private))
	for _, name := range []string{"db-web", "db-admin"} {
		setStatus(t, s, system, registry.PublicEndpoint, "web", name, &networkv1alpha1.PublicEndpointStatus{
			Hostname: name + "-web.hangarlab.dev", Url: "https://" + name + "-web.hangarlab.dev", Machine: vmMachineName("db"), Node: "n1",
		})
	}
	return port
}

// TestAVMMovesWithItsDependents: asked to, a move takes what points at the
// VM with it, in its one write, each keeping its uid: its Address keeps
// its IPv6 address, which the machine's interface keeps too; its
// PortForward keeps its public port; its endpoints take new hostnames in
// the target and leave the old ones claimed, and one keeps its custom
// hostname. The preview says so, and is what the move does.
func TestAVMMovesWithItsDependents(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	port := withDependents(t, s, system, user)
	type key struct {
		r    registry.Resource
		name string
	}
	deps := []key{{registry.Address, "db-ip"}, {registry.PortForward, "db-ssh"}, {registry.PublicEndpoint, "db-web"}, {registry.PublicEndpoint, "db-admin"}}
	uids := map[string]string{} // by kind and name
	for _, k := range deps {
		obj, err := s.get(system, k.r, resource.Key{Project: "web", Name: k.name})
		if err != nil || obj == nil {
			t.Fatalf("%s %s: %v", k.r.Kind, k.name, err)
		}
		uids[k.r.Kind+"/"+k.name] = objectUID(obj)
	}

	preview, err := callMove(s, user, dependentsReq(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.GetRefusals()) > 0 || preview.GetPreview() == "" {
		t.Fatalf("preview refused: %v", preview.GetRefusals())
	}
	if c := changeFor(preview, "Address", "db-ip", "IPv6 address"); c.GetOldValue() != movedIPv6 || c.GetNewValue() != movedIPv6 {
		t.Errorf("address change %v, want its IPv6 address kept", c)
	}
	if c := changeFor(preview, "Address", "db-ip", "project"); c.GetNote() != "It points at virtual machine db." {
		t.Errorf("address change %v, want it moving as it points at db", c)
	}
	tcp := fmt.Sprintf("TCP/%d", port)
	if c := changeFor(preview, "PortForward", "db-ssh", "public port"); c.GetOldValue() != tcp || c.GetNewValue() != tcp {
		t.Errorf("port forward change %v, want %s kept", c, tcp)
	}
	for _, name := range []string{"db-web", "db-admin"} {
		c := changeFor(preview, "PublicEndpoint", name, "URL")
		if c.GetOldValue() != "https://"+name+"-web.hangarlab.dev" || c.GetNewValue() != "https://"+name+"-ops.hangarlab.dev" ||
			!strings.Contains(c.GetNote(), "The old URL stops working for good, and its hostname is never given to anyone else") {
			t.Errorf("endpoint %s's change %v", name, c)
		}
		if signIn := strings.Contains(c.GetNote(), "sign in again"); signIn != (name == "db-admin") {
			t.Errorf("endpoint %s's note %q: says its users sign in again %v, want only for the PRIVATE one", name, c.GetNote(), signIn)
		}
	}
	if c := changeFor(preview, "PublicEndpoint", "db-web", "hostname "+dependentHost); c.GetOldValue() != dependentHost || c.GetNewValue() != dependentHost ||
		!strings.Contains(c.GetNote(), "Custom domain example lets project ops use it") {
		t.Errorf("custom hostname change %v, want kept", c)
	}
	// Each dependent under the VM, after its machine; the user acts on the
	// VM's IPv4 address, set in its guest, and on each endpoint's URL.
	wantOutline(t, preview,
		"VirtualMachine/db MOVES_WITH project",
		"VirtualMachine/db CHANGED DNS name",
		"VirtualMachine/db CHANGED DNS name (alias on eth0)",
		"VirtualMachine/db CHANGED network of eth0",
		"VirtualMachine/db CHANGED security groups of eth0",
		"VirtualMachine/db CHANGED IPv4 address of eth0",
		"VirtualMachine/db KEPT IPv6 address of eth0",
		"VirtualMachine/db CHANGED TPM key",
		"Machine/vm-db (VirtualMachine/db) MOVES_WITH project",
		"PublicEndpoint/db-admin (VirtualMachine/db) MOVES_WITH project",
		"PublicEndpoint/db-admin (VirtualMachine/db) CHANGED URL !",
		"PublicEndpoint/db-web (VirtualMachine/db) MOVES_WITH project",
		"PublicEndpoint/db-web (VirtualMachine/db) CHANGED URL !",
		"PublicEndpoint/db-web (VirtualMachine/db) KEPT hostname "+dependentHost,
		"Address/db-ip (VirtualMachine/db) MOVES_WITH project",
		"Address/db-ip (VirtualMachine/db) KEPT IPv6 address",
		"PortForward/db-ssh (VirtualMachine/db) MOVES_WITH project",
		"PortForward/db-ssh (VirtualMachine/db) KEPT public port",
		"Disk/db-root MOVES_WITH project",
		"Disk/data MOVES_WITH project",
	)
	if getIn[*networkv1alpha1.Address](t, s, system, registry.Address, "ops", "db-ip") != nil {
		t.Fatal("a preview moved the address")
	}

	req := dependentsReq(false)
	req.Preview = preview.GetPreview()
	moved, err := callMove(s, user, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(moved.GetChanges()) != len(preview.GetChanges()) {
		t.Fatalf("the move made %d changes, its preview said %d", len(moved.GetChanges()), len(preview.GetChanges()))
	}
	for i, c := range moved.GetChanges() {
		if !proto.Equal(c, preview.GetChanges()[i]) {
			t.Errorf("change %d: moved %v, preview said %v", i, c, preview.GetChanges()[i])
		}
	}
	for _, k := range deps {
		obj, err := s.get(system, k.r, resource.Key{Project: "ops", Name: k.name})
		if err != nil || obj == nil {
			t.Fatalf("%s %s not in ops after the move: %v", k.r.Kind, k.name, err)
		}
		if got, was := objectUID(obj), uids[k.r.Kind+"/"+k.name]; got != was {
			t.Errorf("%s %s: uid %s, was %s", k.r.Kind, k.name, got, was)
		}
		if left, _ := s.get(system, k.r, resource.Key{Project: "web", Name: k.name}); left != nil {
			t.Errorf("%s %s still in web", k.r.Kind, k.name)
		}
	}
	a := getIn[*networkv1alpha1.Address](t, s, system, registry.Address, "ops", "db-ip")
	nic := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", vmMachineName("db")).GetSpec().GetInterfaces()[0]
	if a.GetStatus().GetIpv6() != movedIPv6 || nic.GetIpv6() != a.GetStatus().GetIpv6() {
		t.Errorf("moved address at %q, the moved machine's interface at %q; want both %s", a.GetStatus().GetIpv6(), nic.GetIpv6(), movedIPv6)
	}
	if pf := getIn[*networkv1alpha1.PortForward](t, s, system, registry.PortForward, "ops", "db-ssh"); pf.GetStatus().GetPort() != port {
		t.Errorf("moved port forward's port %d, was %d", pf.GetStatus().GetPort(), port)
	}
	ep := getIn[*networkv1alpha1.PublicEndpoint](t, s, system, registry.PublicEndpoint, "ops", "db-web")
	if st := ep.GetStatus(); st.GetHostname() != "" || st.GetUrl() != "" || st.GetMachine() != "" || st.GetNode() != "" {
		t.Errorf("the moved endpoint's status still says where it was served: %v", st)
	}
	if !slices.Equal(ep.GetSpec().GetHostnames(), []string{dependentHost}) {
		t.Errorf("the moved endpoint's hostnames %v", ep.GetSpec().GetHostnames())
	}
	for _, project := range []string{"web", "ops"} {
		claim := endpointClaim(resource.Key{Project: project, Name: "db-web"})
		held, err := s.store.Get(system, claim.key)
		if err != nil || string(held.Data) != project+"/db-web" {
			t.Errorf("the %s in project %s: held by %q (%v), want this endpoint's name there", claim.what, project, held.Data, err)
		}
	}
	// The moved dependents are applied as any other.
	a.Metadata.Labels = map[string]string{"moved": "yes"}
	if _, err := s.backend(registry.Address).Apply(user, a); err != nil {
		t.Errorf("applying the moved address: %v", err)
	}
	ep.Metadata.Labels = map[string]string{"moved": "yes"}
	if _, err := s.backend(registry.PublicEndpoint).Apply(user, ep); err != nil {
		t.Errorf("applying the moved endpoint: %v", err)
	}
}

// TestADependentMoveIsRefusedSayingWhy: what keeps a VM's dependents from
// moving with it is answered by a preview as a refusal naming it, and
// refuses the move, which then writes nothing; without recreate_dependents
// each dependent's refusal says what it would do.
func TestADependentMoveIsRefusedSayingWhy(t *testing.T) {
	t.Parallel()
	deleting := func(r registry.Resource, name string) func(t *testing.T, s *Server, system, user context.Context) {
		return func(t *testing.T, s *Server, system, user context.Context) {
			obj, err := s.get(system, r, resource.Key{Project: "web", Name: name})
			if err != nil {
				t.Fatal(err)
			}
			held := proto.Clone(obj)
			object.Meta(held).Finalizers = append(object.Meta(held).Finalizers, "test.hangar.dev/hold")
			applyAs(t, s, system, r, held)
			if _, err := s.backend(r).Delete(user, resource.Key{Project: "web", Name: name}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	setProjects := func(projects ...string) func(t *testing.T, s *Server, system, user context.Context) {
		return func(t *testing.T, s *Server, system, user context.Context) {
			applyAs(t, s, user, registry.CustomDomain, customDomain("example", "acme", "example.com", projects...))
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *Server, system, user context.Context)
		// without moves without recreate_dependents.
		without bool
		target  string
		want    string
	}{
		{name: "an address, without the flag", without: true,
			want: "address db-ip points at virtual machine db: ask to move the machine's dependents with it, and it moves too, keeping its IPv6 address; or delete it first"},
		{name: "a port forward, without the flag", without: true,
			want: "port forward db-ssh points at virtual machine db: ask to move the machine's dependents with it, and it moves too, keeping its public port; or delete it first"},
		{name: "a public endpoint, without the flag", without: true,
			want: "public endpoint db-web points at virtual machine db: ask to move the machine's dependents with it, and it moves too, " +
				"with a new hostname in project ops: its old URL then stops working for good; or delete it first"},
		{name: "an endpoint service, without the flag", without: true, setup: withService,
			want: "endpoint service db-svc points at virtual machine db: an endpoint service never moves, not even with the machine's dependents"},
		{name: "an endpoint service", setup: withService,
			want: "endpoint service db-svc points at virtual machine db: an endpoint service never moves, not even with the machine's dependents"},
		{name: "an address being deleted", setup: deleting(registry.Address, "db-ip"),
			want: "address db-ip is being deleted: wait until it is gone, then move"},
		{name: "a port forward being deleted", setup: deleting(registry.PortForward, "db-ssh"),
			want: "port forward db-ssh is being deleted: wait until it is gone, then move"},
		{name: "a public endpoint being deleted", setup: deleting(registry.PublicEndpoint, "db-web"),
			want: "public endpoint db-web is being deleted: wait until it is gone, then move"},
		{name: "an address that stays, still bound to the moved machine", setup: func(t *testing.T, s *Server, system, user context.Context) {
			applyAs(t, s, user, registry.Address, vmAddress("other-ip", "other"))
			setStatus(t, s, system, registry.Address, "web", "other-ip", &networkv1alpha1.AddressStatus{Ipv6: "2001:db8:0:1::7/128", Machine: vmMachineName("db")})
		}, want: "address other-ip is being rebound: machine vm-db, which moves, still serves it"},
		{name: "an address that stays, still bound to the moved machine, without the flag", without: true, setup: func(t *testing.T, s *Server, system, user context.Context) {
			applyAs(t, s, user, registry.Address, vmAddress("other-ip", "other"))
			setStatus(t, s, system, registry.Address, "web", "other-ip", &networkv1alpha1.AddressStatus{Ipv6: "2001:db8:0:1::7/128", Machine: vmMachineName("db")})
		}, want: "address other-ip is being rebound: machine vm-db, which moves, still serves it"},
		{name: "an address that stays, whose IPv6 address the moved machine holds", setup: func(t *testing.T, s *Server, system, user context.Context) {
			// db-ip lets go of db, which other-ip, retargeted, is to bind.
			applyAs(t, s, user, registry.Address, vmAddress("db-ip", "other"))
			setStatus(t, s, system, registry.Address, "web", "db-ip", &networkv1alpha1.AddressStatus{Ipv6: movedIPv6})
		}, want: "address db-ip is being rebound: machine vm-db, which moves, still serves it"},
		{name: "a moved address still bound to a machine that stays", setup: func(t *testing.T, s *Server, system, user context.Context) {
			setStatus(t, s, system, registry.Address, "web", "db-ip", &networkv1alpha1.AddressStatus{Ipv6: movedIPv6, Machine: "vm-other"})
		}, want: "address db-ip is being rebound: it moves with what it points at, but machine vm-other, which does not move, still serves it"},
		{name: "a moved address whose IPv6 address a machine that stays holds", setup: func(t *testing.T, s *Server, system, user context.Context) {
			held := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", "held")
			held.Spec.Interfaces[0].Ipv6 = "2001:db8:0:1::9/128"
			applyAs(t, s, system, registry.Machine, held)
			setStatus(t, s, system, registry.Address, "web", "db-ip", &networkv1alpha1.AddressStatus{Ipv6: "2001:db8:0:1::9/128"})
		}, want: "address db-ip is being rebound: it moves with what it points at, but machine held, which does not move, still serves it"},
		{name: "a port forward that stays, still leading to the moved machine", setup: func(t *testing.T, s *Server, system, user context.Context) {
			pf := applyForward(t, s, user, vmForward("other-ssh", "other"))
			setStatus(t, s, system, registry.PortForward, "web", "other-ssh", &networkv1alpha1.PortForwardStatus{Port: pf.GetStatus().GetPort(), Machine: vmMachineName("db")})
		}, want: "port forward other-ssh is being rebound: machine vm-db, which moves, still serves it"},
		{name: "a moved port forward still leading to a machine that stays", setup: func(t *testing.T, s *Server, system, user context.Context) {
			pf := getIn[*networkv1alpha1.PortForward](t, s, system, registry.PortForward, "web", "db-ssh")
			setStatus(t, s, system, registry.PortForward, "web", "db-ssh", &networkv1alpha1.PortForwardStatus{Port: pf.GetStatus().GetPort(), Machine: "vm-other"})
		}, want: "port forward db-ssh is being rebound: it moves with what it points at, but machine vm-other, which does not move, still serves it"},
		{name: "a public endpoint that stays, still served by the moved machine", setup: func(t *testing.T, s *Server, system, user context.Context) {
			applyAs(t, s, user, registry.PublicEndpoint, vmEndpoint("other-web", "other", private))
			setStatus(t, s, system, registry.PublicEndpoint, "web", "other-web", &networkv1alpha1.PublicEndpointStatus{Machine: vmMachineName("db")})
		}, want: "public endpoint other-web is being rebound: machine vm-db, which moves, still serves it"},
		{name: "an endpoint service that stays, still carrying traffic to the moved machine", setup: func(t *testing.T, s *Server, system, user context.Context) {
			svc := service("other-svc", "", networkv1alpha1.Protocol_PROTOCOL_TCP, 5432, "")
			svc.Spec.Target.Object = &networkv1alpha1.EndpointServiceTarget_VirtualMachine{VirtualMachine: "other"}
			applyAs(t, s, user, registry.EndpointService, svc)
			got := getIn[*networkv1alpha1.EndpointService](t, s, system, registry.EndpointService, "web", "other-svc")
			status := proto.Clone(got.GetStatus()).(*networkv1alpha1.EndpointServiceStatus)
			status.Machine = vmMachineName("db")
			setStatus(t, s, system, registry.EndpointService, "web", "other-svc", status)
		}, want: "endpoint service other-svc is being rebound: machine vm-db, which moves, still serves it"},
		{name: "the target has an address of the name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			a := vmAddress("db-ip", "elsewhere")
			a.Metadata.Project = "ops"
			applyAs(t, s, user, registry.Address, a)
		}, want: "project ops already has an address named db-ip"},
		{name: "the target has a port forward of the name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			pf := vmForward("db-ssh", "elsewhere")
			pf.Metadata.Project = "ops"
			applyForward(t, s, user, pf)
		}, want: "project ops already has a port forward named db-ssh"},
		{name: "the target has a public endpoint of the name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			applyAs(t, s, user, registry.PublicEndpoint, endpointIn("ops", "db-admin", "elsewhere", 8080, private))
		}, want: "project ops already has a public endpoint named db-admin"},
		{name: "an address in the target names the VM", setup: func(t *testing.T, s *Server, system, user context.Context) {
			a := vmAddress("there", "db")
			a.Metadata.Project = "ops"
			applyAs(t, s, user, registry.Address, a)
		}, want: "address there in project ops names virtual machine db"},
		{name: "another endpoint holds the hostname in the target", setup: func(t *testing.T, s *Server, system, user context.Context) {
			// Endpoint db of project web-ops has the label db-web-ops,
			// db-web's in ops.
			project(t, s, user, "web-ops")
			applyAs(t, s, user, registry.PublicEndpoint, endpointIn("web-ops", "db", "x", 8080, private))
		}, want: `public endpoint db-web: its hostname label "db-web-ops" in project ops is held by another public endpoint`},
		{name: "the custom domain does not let the target use it", setup: setProjects("web"),
			want: "public endpoint db-web: its hostname " + dependentHost + " is under custom domain example, which does not let project ops use it: " +
				"add project ops to the projects of custom domain example, or take " + dependentHost + " off the endpoint, first"},
		{name: "the custom domain is being deleted", setup: func(t *testing.T, s *Server, system, user context.Context) {
			// Deleting a domain an endpoint serves under is refused, so it is
			// marked deleted in the store, as one deleted with an endpoint's
			// hostname under it before that was refused would be.
			d := getIn[*networkv1alpha1.CustomDomain](t, s, system, registry.CustomDomain, "", "example")
			d.Metadata.DeleteTime = timestamppb.Now()
			d.Metadata.Finalizers = []string{"test.hangar.dev/hold"}
			data, err := encode(d)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.store.Update(system, s.backend(registry.CustomDomain).storeKey(resource.Key{Name: "example"}), data, d.GetMetadata().GetResourceVersion()); err != nil {
				t.Fatal(err)
			}
		}, want: `public endpoint db-web: spec.hostnames: custom domain "example" is being deleted in project ops`},
		{name: "the target's own address limit", setup: func(t *testing.T, s *Server, system, user context.Context) {
			obj, err := s.get(system, registry.Project, resource.Key{Name: "ops"})
			if err != nil {
				t.Fatal(err)
			}
			p := obj.(*tenancyv1alpha1.Project)
			p.Spec.Limits = &tenancyv1alpha1.Limits{Addresses: proto.Int32(0)}
			applyAs(t, s, user, registry.Project, p)
		}, want: `quota exceeded: project "ops"'s addresses limit is 0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, system, user := moving(t)
			stoppedTPMVM(t, s, system, user)
			withDependents(t, s, system, user)
			if tc.setup != nil {
				tc.setup(t, s, system, user)
			}
			req := dependentsReq(true)
			req.RecreateDependents = !tc.without
			preview, err := callMove(s, user, req)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(preview.GetRefusals(), func(r string) bool { return strings.Contains(r, tc.want) }) {
				t.Errorf("refusals %q, want one saying %q", preview.GetRefusals(), tc.want)
			}
			// One pointing at the VM is refused once, as such, not as being
			// rebound too.
			if rebound := slices.ContainsFunc(preview.GetRefusals(), func(r string) bool { return strings.Contains(r, "being rebound") }); rebound && !strings.Contains(tc.want, "being rebound") {
				t.Errorf("refusals %q say something is being rebound", preview.GetRefusals())
			}
			if preview.GetPreview() != "" || len(preview.GetChanges()) > 0 {
				t.Error("a refused preview answers changes or a preview to hold a move to")
			}
			req.ValidateOnly = false
			_, err = callMove(s, user, req)
			wantCodeOf(t, err, connect.CodeFailedPrecondition, "the move")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the move's error %v does not say %q", err, tc.want)
			}
			if getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "web", "db") == nil ||
				getIn[*networkv1alpha1.Address](t, s, system, registry.Address, "web", "db-ip") == nil {
				t.Error("a refused move moved something")
			}
		})
	}
}

// withService adds the EndpointService db-svc, to the VM db, carrying
// traffic to its machine as its controller reports it.
func withService(t *testing.T, s *Server, system, user context.Context) {
	t.Helper()
	svc := service("db-svc", "", networkv1alpha1.Protocol_PROTOCOL_TCP, 5432, "")
	svc.Spec.Target.Object = &networkv1alpha1.EndpointServiceTarget_VirtualMachine{VirtualMachine: "db"}
	applyAs(t, s, user, registry.EndpointService, svc)
	got := getIn[*networkv1alpha1.EndpointService](t, s, system, registry.EndpointService, "web", "db-svc")
	status := proto.Clone(got.GetStatus()).(*networkv1alpha1.EndpointServiceStatus)
	status.Machine = vmMachineName("db")
	setStatus(t, s, system, registry.EndpointService, "web", "db-svc", status)
}

// TestADependentMoveHeldToAStalePreviewIsRefused: a change to the custom
// domain a moved endpoint's hostname is under, after the preview, refuses a
// move naming it, though the change alone would not refuse the move.
func TestADependentMoveHeldToAStalePreviewIsRefused(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	withDependents(t, s, system, user)
	preview, err := callMove(s, user, dependentsReq(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.GetRefusals()) > 0 {
		t.Fatalf("preview refused: %v", preview.GetRefusals())
	}
	project(t, s, user, "staging")
	applyAs(t, s, user, registry.CustomDomain, customDomain("example", "acme", "example.com", "web", "ops", "staging"))
	req := dependentsReq(false)
	req.Preview = preview.GetPreview()
	_, err = callMove(s, user, req)
	wantCodeOf(t, err, connect.CodeAborted, "a move held to a preview older than a change to the endpoint's custom domain")
	if getIn[*networkv1alpha1.PublicEndpoint](t, s, system, registry.PublicEndpoint, "web", "db-web") == nil {
		t.Fatal("a refused move moved the endpoint")
	}
}

// TestADependentMoveNeedsGrantsOnEachDependent: the caller needs delete in
// the source and apply in the target on each dependent, of its own kind.
func TestADependentMoveNeedsGrantsOnEachDependent(t *testing.T) {
	t.Parallel()
	perms := func(rs ...registry.Resource) []string {
		var out []string
		for _, r := range rs {
			out = append(out, authz.Permission(r, authz.Get), authz.Permission(r, authz.Delete), authz.Permission(r, authz.Apply))
		}
		return out
	}
	vm := []registry.Resource{registry.VirtualMachine, registry.Disk}
	s, system, user := movingWith(t, withSecrets(keyring(t, secrets.NewKEK("k1")), nil), func(c *Config) {
		c.ExtraRoles = map[string]authz.Role{
			"test.mover":            authz.NewRole(authz.TenantLevel, perms(append(slices.Clone(vm), registry.Address, registry.PortForward, registry.PublicEndpoint)...)...),
			"test.mover-no-address": authz.NewRole(authz.TenantLevel, perms(append(slices.Clone(vm), registry.PortForward, registry.PublicEndpoint)...)...),
			"test.mover-no-forward": authz.NewRole(authz.TenantLevel, perms(append(slices.Clone(vm), registry.Address, registry.PublicEndpoint)...)...),
			"test.mover-no-eps":     authz.NewRole(authz.TenantLevel, perms(append(slices.Clone(vm), registry.Address, registry.PortForward)...)...),
		}
	})
	stoppedTPMVM(t, s, system, user)
	withDependents(t, s, system, user)
	tenant := &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Tenant{Tenant: "acme"}}
	as := func(email, role string) context.Context {
		addMember(t, s, email)
		if _, err := s.backend(registry.RoleBinding).Apply(system, binding(usernameOf(email), email, role, tenant)); err != nil {
			t.Fatal(err)
		}
		return auth.WithPrincipal(user, auth.Principal{Type: auth.User, ID: email})
	}
	for role, says := range map[string]string{
		"test.mover-no-address": "address db-ip",
		"test.mover-no-forward": "portforward db-ssh",
		"test.mover-no-eps":     "publicendpoint db-",
	} {
		_, err := callMove(s, as(strings.TrimPrefix(role, "test.")+"@example.com", role), dependentsReq(true))
		wantCodeOf(t, err, connect.CodePermissionDenied, "a move by someone with "+role)
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: the refusal %v does not say %q", role, err, says)
		}
	}
	// Without recreate_dependents no grant on them is asked: the move is
	// refused for what points at the VM.
	res, err := callMove(s, as("noaddr2@example.com", "test.mover-no-address"), moveReq(true, vmMove...))
	if err != nil || len(res.GetRefusals()) == 0 {
		t.Errorf("a move without recreate_dependents, by someone who may not move the address: %v, refusals %v", err, res.GetRefusals())
	}
	res, err = callMove(s, as("mover@example.com", "test.mover"), dependentsReq(true))
	if err != nil {
		t.Fatalf("a move by someone who may move each dependent: %v", err)
	}
	if len(res.GetRefusals()) > 0 {
		t.Errorf("refused: %v", res.GetRefusals())
	}
}

// TestAContainerMovesWithItsDependents: a container's own endpoints move
// with it once, and what the user made pointing at it moves too.
func TestAContainerMovesWithItsDependents(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedContainer(t, s, system, user)
	pf := applyForward(t, s, user, forward("api-ssh", "api", "eth0", networkv1alpha1.Protocol_PROTOCOL_TCP, 22))
	applyAs(t, s, user, registry.PublicEndpoint, endpoint("api-site", "api", 8080, private))
	req := moveReq(false, containerMove...)
	req.RecreateDependents = true
	res, err := callMove(s, user, req)
	if err != nil {
		t.Fatal(err)
	}
	var endpoints []string
	for _, o := range res.GetObjects() {
		if o.GetKind() == registry.PublicEndpoint.Kind {
			endpoints = append(endpoints, o.GetName())
		}
	}
	slices.Sort(endpoints)
	if !slices.Equal(endpoints, []string{"api-http", "api-site"}) {
		t.Errorf("moved endpoints %v, want api-http and api-site, each once", endpoints)
	}
	if got := getIn[*networkv1alpha1.PortForward](t, s, system, registry.PortForward, "ops", "api-ssh"); got.GetStatus().GetPort() != pf.GetStatus().GetPort() {
		t.Errorf("moved port forward %v, want at port %d", got, pf.GetStatus().GetPort())
	}
}

// TestAMoveHoldsTheDependentsLocks: a move holds the locks every write of
// an Address, a PortForward and an endpoint with hostnames holds, so none
// is made pointing at a machine between the move's check and its write.
func TestAMoveHoldsTheDependentsLocks(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	withDependents(t, s, system, user)
	for name, mu := range map[string]*sync.Mutex{
		"addressBinding": &s.addressBinding, "portForwardPorts": &s.portForwardPorts, "customDomains": &s.customDomains,
	} {
		mu.Lock()
		done := make(chan error, 1)
		go func() {
			_, err := callMove(s, user, dependentsReq(true))
			done <- err
		}()
		select {
		case err := <-done:
			mu.Unlock()
			t.Errorf("a move ran while %s was held: %v", name, err)
			continue
		case <-time.After(100 * time.Millisecond):
		}
		mu.Unlock()
		if err := <-done; err != nil {
			t.Errorf("the move once %s was let go: %v", name, err)
		}
	}
}
