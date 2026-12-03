package apiserver

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/object"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
)

const (
	movedIPv4 = "10.0.0.2/24"
	movedIPv6 = "2001:db8:0:1::5/128"
)

// moving starts a server with a keyring, and a second project of tenant
// acme, "ops", with its default network, where a machine already holds
// 10.0.0.2.
func moving(t *testing.T) (s *Server, system, user context.Context) {
	t.Helper()
	return movingWith(t, withSecrets(keyring(t, secrets.NewKEK("k1")), nil))
}

// movingWith is moving with a config adjusted by each of configure, which
// gives it its keyring.
func movingWith(t *testing.T, configure ...func(*Config)) (s *Server, system, user context.Context) {
	t.Helper()
	s, system, user = runningWith(t, func(c *Config) {
		for _, f := range configure {
			f(c)
		}
	})
	project(t, s, user, "ops")
	if _, err := s.backend(registry.Network).Apply(system, &networkv1alpha1.Network{
		Metadata: &metav1.ObjectMeta{Project: "ops", Name: computeapi.DefaultNetwork},
		Spec:     &networkv1alpha1.NetworkSpec{Ipv4Cidr: DefaultNetworkCIDR},
	}); err != nil {
		t.Fatal(err)
	}
	held := machine("held", "n1")
	held.Metadata.Project = "ops"
	held.Spec.Interfaces[0].Ipv4 = movedIPv4
	if _, err := s.backend(registry.Machine).Apply(system, held); err != nil {
		t.Fatal(err)
	}
	return s, system, user
}

// stoppedTPMVM makes, in web, the VM db with a TPM, booting db-root and
// with the disk data, its interface with the alias postgres, asked to stop,
// and its machine as its controller writes it, which n1 has stopped.
func stoppedTPMVM(t *testing.T, s *Server, system, user context.Context) {
	t.Helper()
	madeDisk(t, s, system, user, "db-root", "n1", "10Gi")
	madeDisk(t, s, system, user, "data", "n1", "10Gi")
	vm := vmOfDisk("db", "db-root")
	vm.Spec.RunState = computev1alpha1.VirtualMachineRunState_VIRTUAL_MACHINE_RUN_STATE_STOPPED
	vm.Spec.Tpm = &computev1alpha1.VirtualMachineTPM{Enabled: true}
	vm.Spec.Disks = []*computev1alpha1.VirtualMachineDisk{{Disk: "data"}}
	vm.Spec.Interfaces = []*computev1alpha1.NetworkInterface{{Network: computeapi.DefaultNetwork, Aliases: []string{"postgres"}}}
	res, err := s.backend(registry.VirtualMachine).Apply(user, vm)
	if err != nil {
		t.Fatal(err)
	}
	m := vmMachine("db", "db-root", "n1", computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED)
	ref := vmRef(res.Object.(*computev1alpha1.VirtualMachine))
	ref.Controller = true
	m.Metadata.OwnerReferences = []*metav1.OwnerReference{ref}
	m.Spec.Disks = []*computev1alpha1.MachineDisk{{Disk: "data"}}
	m.Spec.Interfaces = []*computev1alpha1.MachineInterface{{
		Name: "eth0", Network: computeapi.DefaultNetwork, Ipv4: movedIPv4, Ipv6: movedIPv6,
		SecurityGroups: []string{"default"}, Aliases: []string{"postgres"},
	}}
	mres, err := s.backend(registry.Machine).Apply(system, m)
	if err != nil {
		t.Fatal(err)
	}
	m = mres.Object.(*computev1alpha1.Machine)
	reportMachine(t, s, system, m, computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, m.GetMetadata().GetGeneration())
}

func moveReq(validateOnly bool, objs ...string) *tenancyv1alpha1.MoveRequest {
	r := &tenancyv1alpha1.MoveRequest{SourceProject: "web", TargetProject: "ops", ValidateOnly: validateOnly}
	for _, o := range objs {
		kind, name, _ := strings.Cut(o, "/")
		r.Objects = append(r.Objects, &tenancyv1alpha1.MoveObject{Kind: kind, Name: name})
	}
	return r
}

func callMove(s *Server, ctx context.Context, r *tenancyv1alpha1.MoveRequest) (*tenancyv1alpha1.MoveResponse, error) {
	res, err := moves{s}.Move(ctx, connect.NewRequest(r))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func getIn[T proto.Message](t *testing.T, s *Server, system context.Context, r registry.Resource, project, name string) T {
	t.Helper()
	var zero T
	obj, err := s.get(system, r, resource.Key{Project: project, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if obj == nil {
		return zero
	}
	return obj.(T)
}

// outline is res's changes in order, one line each: the object, the
// object it moves with if any, the change's type, what changes, and "!"
// when the user must act on it.
func outline(res *tenancyv1alpha1.MoveResponse) []string {
	var out []string
	for _, c := range res.GetChanges() {
		line := c.GetObject().GetKind() + "/" + c.GetObject().GetName()
		if o := c.GetOwner(); o != nil {
			line += " (" + o.GetKind() + "/" + o.GetName() + ")"
		}
		line += " " + strings.TrimPrefix(c.GetType().String(), "MOVE_CHANGE_TYPE_") + " " + c.GetWhat()
		if c.GetActionRequired() {
			line += " !"
		}
		out = append(out, line)
	}
	return out
}

// wantOutline fails t unless res's changes are, in order, want (outline).
func wantOutline(t *testing.T, res *tenancyv1alpha1.MoveResponse, want ...string) {
	t.Helper()
	if got := outline(res); !slices.Equal(got, want) {
		t.Errorf("changes:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func changeOf(res *tenancyv1alpha1.MoveResponse, what string) *tenancyv1alpha1.MoveChange {
	i := slices.IndexFunc(res.GetChanges(), func(c *tenancyv1alpha1.MoveChange) bool { return c.GetWhat() == what })
	if i < 0 {
		return nil
	}
	return res.GetChanges()[i]
}

// TestAMoveKeepsUidsAndDataAndChangesAddresses: a stopped VM with a TPM
// and a second disk moves, with its machine, in one write: every object
// keeps its uid; its machine gets an IPv4 address of the target's network
// and keeps its IPv6 one; its TPM key opens for its new key alone. The
// preview says so beforehand, writes nothing, and is what the move does.
func TestAMoveKeepsUidsAndDataAndChangesAddresses(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	before := map[string]string{}
	for _, k := range []struct {
		r    registry.Resource
		name string
	}{{registry.VirtualMachine, "db"}, {registry.Machine, vmMachineName("db")}, {registry.Disk, "db-root"}, {registry.Disk, "data"}} {
		obj, err := s.get(system, k.r, resource.Key{Project: "web", Name: k.name})
		if err != nil || obj == nil {
			t.Fatalf("%s %s: %v", k.r.Kind, k.name, err)
		}
		before[k.r.Kind+"/"+k.name] = objectUID(obj)
	}
	oldVM := storedVM(t, s, system, "db")
	tpmKey := tpmKeyOf(t, s, system, "db")

	preview, err := callMove(s, user, moveReq(true, "VirtualMachine/db", "Disk/db-root", "Disk/data"))
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.GetRefusals()) > 0 || preview.GetPreview() == "" {
		t.Fatalf("preview refused: %v", preview.GetRefusals())
	}
	if getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "ops", "db") != nil {
		t.Fatal("a preview moved the VM")
	}
	ipv4 := changeOf(preview, "IPv4 address of eth0")
	if ipv4.GetOldValue() != movedIPv4 || ipv4.GetNewValue() != "10.0.0.3/24" {
		t.Errorf("IPv4 change %v, want %s to 10.0.0.3/24", ipv4, movedIPv4)
	}
	if c := changeOf(preview, "IPv6 address of eth0"); c.GetOldValue() != movedIPv6 || c.GetNewValue() != movedIPv6 {
		t.Errorf("IPv6 change %v, want kept", c)
	}
	if c := changeOf(preview, "DNS name"); c.GetOldValue() != "db.web.hangar.internal" || c.GetNewValue() != "db.ops.hangar.internal" {
		t.Errorf("DNS change %v", c)
	}
	if c := changeOf(preview, "DNS name (alias on eth0)"); c.GetNewValue() != "postgres.ops.hangar.internal" {
		t.Errorf("alias DNS change %v", c)
	}
	if changeOf(preview, "TPM key") == nil {
		t.Error("the preview does not say the TPM key is sealed again")
	}
	// Grouped by what is named, in the order named; each named Disk says
	// it moves, its volume kept.
	reordered, err := callMove(s, user, moveReq(true, "Disk/data", "VirtualMachine/db", "Disk/db-root"))
	if err != nil {
		t.Fatal(err)
	}
	wantOutline(t, reordered,
		"Disk/data MOVES_WITH project",
		"VirtualMachine/db MOVES_WITH project",
		"VirtualMachine/db CHANGED DNS name",
		"VirtualMachine/db CHANGED DNS name (alias on eth0)",
		"VirtualMachine/db CHANGED network of eth0",
		"VirtualMachine/db CHANGED security groups of eth0",
		"VirtualMachine/db CHANGED IPv4 address of eth0",
		"VirtualMachine/db KEPT IPv6 address of eth0",
		"VirtualMachine/db CHANGED TPM key",
		"Machine/vm-db (VirtualMachine/db) MOVES_WITH project",
		"Disk/db-root MOVES_WITH project",
	)
	if c := reordered.GetChanges()[0]; c.GetOldValue() != "web" || c.GetNewValue() != "ops" || c.GetNote() != volumeKept {
		t.Errorf("disk data's change %v, want it moving from web to ops, its volume kept", c)
	}

	req := moveReq(false, "VirtualMachine/db", "Disk/db-root", "Disk/data")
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
	if moved.GetPreview() != "" {
		t.Error("a move answers a preview")
	}
	kinds := map[string]registry.Resource{
		registry.VirtualMachine.Kind: registry.VirtualMachine, registry.Machine.Kind: registry.Machine, registry.Disk.Kind: registry.Disk,
	}
	for key, uid := range before {
		kind, name, _ := strings.Cut(key, "/")
		r := kinds[kind]
		obj, err := s.get(system, r, resource.Key{Project: "ops", Name: name})
		if err != nil || obj == nil {
			t.Fatalf("%s not in ops after the move: %v", key, err)
		}
		if got := objectUID(obj); got != uid {
			t.Errorf("%s: uid %s, was %s", key, got, uid)
		}
		if left, _ := s.get(system, r, resource.Key{Project: "web", Name: name}); left != nil {
			t.Errorf("%s still in web", key)
		}
	}
	m := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", vmMachineName("db"))
	nic := m.GetSpec().GetInterfaces()[0]
	if nic.GetIpv4() != "10.0.0.3/24" || nic.GetIpv6() != movedIPv6 || nic.GetNetwork() != "default" {
		t.Errorf("moved machine's interface %v", nic)
	}
	if ref := m.GetMetadata().GetOwnerReferences()[0]; ref.GetUid() != oldVM.GetMetadata().GetUid() {
		t.Errorf("moved machine's owner %v", ref)
	}
	newVM := getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "ops", "db")
	key, err := s.openVMTPMKey(newVM)
	if err != nil {
		t.Fatalf("the moved TPM key does not open for its new key: %v", err)
	}
	if !bytes.Equal(key, tpmKey) {
		t.Error("the moved TPM key is another key")
	}
	if _, err := s.cfg.Secrets.Open(vmTPMObject(oldVM), newVM.GetSpec().GetTpm().GetSealedKey()); err == nil {
		t.Error("the moved TPM key still opens for the VM's old key")
	}
	// The moved VM is applied as any other.
	newVM.Spec.Tpm.SealedKey = nil
	newVM.Metadata.Labels = map[string]string{"moved": "yes"}
	if _, err := s.backend(registry.VirtualMachine).Apply(user, newVM); err != nil {
		t.Errorf("applying the moved VM: %v", err)
	}
}

func objectUID(m proto.Message) string { return object.Meta(m).GetUid() }

// TestAMoveHeldToAStalePreviewIsRefused: anything the move reads that
// changes after the preview refuses a move naming it, a delete too.
func TestAMoveHeldToAStalePreviewIsRefused(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	objs := []string{"VirtualMachine/db", "Disk/db-root", "Disk/data"}
	preview, err := callMove(s, user, moveReq(true, objs...))
	if err != nil {
		t.Fatal(err)
	}
	// The address held in the target is free again: a move now would draw
	// another than the preview said.
	if _, err := s.backend(registry.Machine).Delete(system, resource.Key{Project: "ops", Name: "held"}, nil); err != nil {
		t.Fatal(err)
	}
	req := moveReq(false, objs...)
	req.Preview = preview.GetPreview()
	_, err = callMove(s, user, req)
	wantCodeOf(t, err, connect.CodeAborted, "a move held to a preview older than a delete in the target")
	if getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "web", "db") == nil {
		t.Fatal("a refused move moved the VM")
	}
	again, err := callMove(s, user, moveReq(true, objs...))
	if err != nil {
		t.Fatal(err)
	}
	// The address it had is free in ops now: kept, which is nothing for the
	// user to do.
	if c := changeOf(again, "IPv4 address of eth0"); c.GetOldValue() != movedIPv4 || c.GetNewValue() != movedIPv4 ||
		c.GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_KEPT || c.GetActionRequired() {
		t.Errorf("a new preview's IPv4 change %v, want %s kept", c, movedIPv4)
	}
}

// TestAMoveIsRefusedSayingWhy: each case that keeps a set from moving is
// answered by a preview as a refusal naming it, and refuses the move,
// which then writes nothing.
func TestAMoveIsRefusedSayingWhy(t *testing.T) {
	t.Parallel()
	all := []string{"VirtualMachine/db", "Disk/db-root", "Disk/data"}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *Server, system, user context.Context)
		objs  []string
		want  string
	}{
		{"a disk the VM uses is left out", nil, []string{"VirtualMachine/db", "Disk/db-root"},
			"virtual machine db uses disk data, which is not in the move"},
		{"a VM using a disk moved is left out", nil, []string{"Disk/data"},
			"disk data is used by virtual machine db, which is not in the move"},
		{"the VM asks to run", func(t *testing.T, s *Server, system, user context.Context) {
			if _, err := s.backend(registry.VirtualMachine).Apply(user, vmWithRunState(getVM(t, s, system, "db"), vmRunning)); err != nil {
				t.Fatal(err)
			}
		}, all, "virtual machine db is not asked to stop"},
		{"the machine is not reported stopped", func(t *testing.T, s *Server, system, user context.Context) {
			m := getMachine(t, s, system, resource.Key{Project: "web", Name: vmMachineName("db")})
			reportMachine(t, s, system, m, computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, m.GetMetadata().GetGeneration())
		}, all, "virtual machine db has not been reported stopped yet"},
		{"a container mounts a disk moved", func(t *testing.T, s *Server, system, user context.Context) {
			madeDisk(t, s, system, user, "shared", "n1", "10Gi")
			applyCtr(t, s, user, mounting(ctr("api"), "shared"))
		}, append(slices.Clone(all), "Disk/shared"), "disk shared is mounted by container api"},
		{"an address points at the VM", func(t *testing.T, s *Server, system, user context.Context) {
			if _, err := s.backend(registry.Address).Apply(user, &networkv1alpha1.Address{
				Metadata: &metav1.ObjectMeta{Project: "web", Name: "db-ip"},
				Spec: &networkv1alpha1.AddressSpec{Target: &networkv1alpha1.AddressTarget{
					Object: &networkv1alpha1.AddressTarget_VirtualMachine{VirtualMachine: "db"}, Interface: "eth0",
				}},
			}); err != nil {
				t.Fatal(err)
			}
		}, all, "address db-ip points at virtual machine db"},
		{"the target holds a disk of the name", func(t *testing.T, s *Server, system, user context.Context) {
			d := disk("data", "1Gi")
			d.Metadata.Project = "ops"
			if _, err := s.backend(registry.Disk).Apply(user, d); err != nil {
				t.Fatal(err)
			}
		}, all, "project ops already has a disk named data"},
		{"the target holds a VM of the name", func(t *testing.T, s *Server, system, user context.Context) {
			vm := vmOfDisk("db", "elsewhere")
			vm.Metadata.Project = "ops"
			if _, err := s.backend(registry.VirtualMachine).Apply(user, vm); err != nil {
				t.Fatal(err)
			}
		}, all, "project ops already has a virtual machine named db"},
		{"a port forward points at the VM", func(t *testing.T, s *Server, system, user context.Context) {
			pf := forward("db-ssh", "", "eth0", networkv1alpha1.Protocol_PROTOCOL_TCP, 22)
			pf.Spec.Target.Object = &networkv1alpha1.PortForwardTarget_VirtualMachine{VirtualMachine: "db"}
			applyForward(t, s, user, pf)
		}, all, "port forward db-ssh points at virtual machine db"},
		{"a public endpoint points at the VM", func(t *testing.T, s *Server, system, user context.Context) {
			ep := endpoint("db-web", "", 8080, private)
			ep.Spec.Target.Object = &networkv1alpha1.PublicEndpointTarget_VirtualMachine{VirtualMachine: "db"}
			if _, err := s.backend(registry.PublicEndpoint).Apply(user, ep); err != nil {
				t.Fatal(err)
			}
		}, all, "public endpoint db-web points at virtual machine db"},
		{"an endpoint service points at the VM", func(t *testing.T, s *Server, system, user context.Context) {
			svc := service("db-svc", "", networkv1alpha1.Protocol_PROTOCOL_TCP, 5432, "")
			svc.Spec.Target.Object = &networkv1alpha1.EndpointServiceTarget_VirtualMachine{VirtualMachine: "db"}
			if _, err := s.backend(registry.EndpointService).Apply(user, svc); err != nil {
				t.Fatal(err)
			}
		}, all, "endpoint service db-svc points at virtual machine db"},
		{"an address in the target names the VM", func(t *testing.T, s *Server, system, user context.Context) {
			if _, err := s.backend(registry.Address).Apply(user, &networkv1alpha1.Address{
				Metadata: &metav1.ObjectMeta{Project: "ops", Name: "db-ip"},
				Spec: &networkv1alpha1.AddressSpec{Target: &networkv1alpha1.AddressTarget{
					Object: &networkv1alpha1.AddressTarget_VirtualMachine{VirtualMachine: "db"}, Interface: "eth0",
				}},
			}); err != nil {
				t.Fatal(err)
			}
		}, all, "address db-ip in project ops names virtual machine db"},
		{"a machine that does not move lists a disk moved", func(t *testing.T, s *Server, system, user context.Context) {
			// The VM no longer lists x; its controller has yet to take x
			// off its machine.
			madeDisk(t, s, system, user, "x", "n1", "1Gi")
			res, err := s.backend(registry.VirtualMachine).Apply(user, vmOfDisk("other", "elsewhere"))
			if err != nil {
				t.Fatal(err)
			}
			ref := vmRef(res.Object.(*computev1alpha1.VirtualMachine))
			ref.Controller = true
			m := vmMachine("other", "x", "n1", computev1alpha1.MachineRunState_MACHINE_RUN_STATE_RUNNING)
			m.Metadata.OwnerReferences = []*metav1.OwnerReference{ref}
			if _, err := s.backend(registry.Machine).Apply(system, m); err != nil {
				t.Fatal(err)
			}
		}, []string{"Disk/x"}, "disk x is attached to machine vm-other, which does not move"},
		{"the alias is held in the target", func(t *testing.T, s *Server, system, user context.Context) {
			vm := vmOfDisk("postgres", "elsewhere")
			vm.Metadata.Project = "ops"
			if _, err := s.backend(registry.VirtualMachine).Apply(user, vm); err != nil {
				t.Fatal(err)
			}
		}, all, "alias \"postgres\" is the name of"},
		{"the target's own limits", func(t *testing.T, s *Server, system, user context.Context) {
			obj, err := s.get(system, registry.Project, resource.Key{Name: "ops"})
			if err != nil {
				t.Fatal(err)
			}
			p := obj.(*tenancyv1alpha1.Project)
			p.Spec.Limits = &tenancyv1alpha1.Limits{Disk: proto.String("15Gi")}
			if _, err := s.backend(registry.Project).Apply(user, p); err != nil {
				t.Fatal(err)
			}
		}, all, "quota exceeded: project \"ops\"'s disk limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, system, user := moving(t)
			stoppedTPMVM(t, s, system, user)
			if tc.setup != nil {
				tc.setup(t, s, system, user)
			}
			preview, err := callMove(s, user, moveReq(true, tc.objs...))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(preview.GetRefusals(), func(r string) bool { return strings.Contains(r, tc.want) }) {
				t.Errorf("refusals %q, want one saying %q", preview.GetRefusals(), tc.want)
			}
			if preview.GetPreview() != "" || len(preview.GetChanges()) > 0 {
				t.Error("a refused preview answers changes or a preview to hold a move to")
			}
			_, err = callMove(s, user, moveReq(false, tc.objs...))
			wantCodeOf(t, err, connect.CodeFailedPrecondition, "the move")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the move's error %v does not say %q", err, tc.want)
			}
			if getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "web", "db") == nil {
				t.Error("a refused move moved the VM")
			}
		})
	}
}

// TestAMoveNeedsGrantsInBothProjectsOfOneTenant: the caller needs delete
// in the source and apply in the target, and the two are of one tenant.
func TestAMoveNeedsGrantsInBothProjectsOfOneTenant(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	objs := []string{"VirtualMachine/db", "Disk/db-root", "Disk/data"}
	addMember(t, s, "bob@example.com")
	bob := auth.WithPrincipal(user, auth.Principal{Type: auth.User, ID: "bob@example.com"})
	_, err := callMove(s, bob, moveReq(true, objs...))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a move by someone with no grant in either project")

	// An editor of one project alone may not move out of it, nor into it.
	bindIn := func(email, project string) context.Context {
		addMember(t, s, email)
		if _, err := s.backend(registry.RoleBinding).Apply(system, binding(usernameOf(email)+"-"+project, email, "project.editor",
			&iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Project{Project: project}})); err != nil {
			t.Fatal(err)
		}
		return auth.WithPrincipal(user, auth.Principal{Type: auth.User, ID: email})
	}
	_, err = callMove(s, bindIn("source@example.com", "web"), moveReq(true, objs...))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a move by an editor of the source alone")
	_, err = callMove(s, bindIn("target@example.com", "ops"), moveReq(true, objs...))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a move by an editor of the target alone")

	// alice owns another tenant, so may write in both projects; they are
	// still of two tenants.
	if _, err := s.backend(registry.Tenant).Apply(user, &tenancyv1alpha1.Tenant{Metadata: &metav1.ObjectMeta{Name: "acme2"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.backend(registry.Project).Apply(user, &tenancyv1alpha1.Project{
		Metadata: &metav1.ObjectMeta{Name: "other"}, Spec: &tenancyv1alpha1.ProjectSpec{Tenant: "acme2"},
	}); err != nil {
		t.Fatal(err)
	}
	req := moveReq(true, objs...)
	req.TargetProject = "other"
	_, err = callMove(s, user, req)
	wantCodeOf(t, err, connect.CodeFailedPrecondition, "a move to a project of another tenant")
	if err == nil || !strings.Contains(err.Error(), "of different tenants") {
		t.Errorf("the refusal %v does not say the tenants differ", err)
	}

	_, err = callMove(s, user, &tenancyv1alpha1.MoveRequest{SourceProject: "web", TargetProject: "ops",
		Objects: []*tenancyv1alpha1.MoveObject{{Kind: "Network", Name: "back"}}})
	wantCodeOf(t, err, connect.CodeInvalidArgument, "a move of a kind that does not move")
	req = moveReq(true, objs...)
	req.Interfaces = []*tenancyv1alpha1.MoveInterface{{Machine: &tenancyv1alpha1.MoveObject{Kind: "VirtualMachine", Name: "db"}, Interface: "eth3"}}
	_, err = callMove(s, user, req)
	wantCodeOf(t, err, connect.CodeInvalidArgument, "a move mapping an interface the VM does not have")
}

// TestAMovedObjectBelongsToItsNewProject: what moves is owned by the target
// project, not the source, so deleting the source takes nothing that left
// it.
func TestAMovedObjectBelongsToItsNewProject(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	if _, err := callMove(s, user, moveReq(false, "VirtualMachine/db", "Disk/db-root", "Disk/data")); err != nil {
		t.Fatal(err)
	}
	ops, err := s.get(system, registry.Project, resource.Key{Name: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	opsUID := ops.(*tenancyv1alpha1.Project).GetMetadata().GetUid()
	for _, meta := range []*metav1.ObjectMeta{
		getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "ops", "db").GetMetadata(),
		getIn[*storagev1alpha1.Disk](t, s, system, registry.Disk, "ops", "db-root").GetMetadata(),
		getIn[*storagev1alpha1.Disk](t, s, system, registry.Disk, "ops", "data").GetMetadata(),
	} {
		for _, ref := range meta.GetOwnerReferences() {
			if ref.GetKind() == registry.Project.Kind && (ref.GetName() != "ops" || ref.GetUid() != opsUID) {
				t.Errorf("%s is owned by project %s (%s), not ops (%s)", meta.GetName(), ref.GetName(), ref.GetUid(), opsUID)
			}
		}
	}
	if _, err := s.backend(registry.Project).Delete(user, resource.Key{Name: "web"}, nil); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, s)
	if getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "ops", "db") == nil ||
		getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", vmMachineName("db")) == nil ||
		getIn[*storagev1alpha1.Disk](t, s, system, registry.Disk, "ops", "data") == nil {
		t.Error("deleting the source project took what had moved out of it")
	}
}

// TestAMoveLandsInterfacesWhereAsked: an interface lands on the network and
// in the groups the request names, and the preview says what its groups
// were and become.
func TestAMoveLandsInterfacesWhereAsked(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	if _, err := s.backend(registry.Network).Apply(system, &networkv1alpha1.Network{
		Metadata: &metav1.ObjectMeta{Project: "ops", Name: "back"}, Spec: &networkv1alpha1.NetworkSpec{Ipv4Cidr: "10.1.0.0/24"},
	}); err != nil {
		t.Fatal(err)
	}
	dbGroup := group("db")
	dbGroup.Metadata.Project, dbGroup.Spec.Network = "ops", "back"
	if _, err := s.backend(registry.SecurityGroup).Apply(user, dbGroup); err != nil {
		t.Fatal(err)
	}
	req := moveReq(false, "VirtualMachine/db", "Disk/db-root", "Disk/data")
	req.Interfaces = []*tenancyv1alpha1.MoveInterface{{
		Machine: &tenancyv1alpha1.MoveObject{Kind: "VirtualMachine", Name: "db"}, Interface: "eth0", Network: "back", SecurityGroups: []string{"db"},
	}}
	res, err := callMove(s, user, req)
	if err != nil {
		t.Fatal(err)
	}
	if c := changeOf(res, "security groups of eth0"); c.GetOldValue() != "web/default" || c.GetNewValue() != "ops/db" {
		t.Errorf("security groups change %v, want web/default to ops/db", c)
	}
	nic := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", vmMachineName("db")).GetSpec().GetInterfaces()[0]
	if nic.GetNetwork() != "back" || nic.GetIpv4() != "10.1.0.2/24" || !slices.Equal(nic.GetSecurityGroups(), []string{"db"}) {
		t.Errorf("moved interface %v, want on back at 10.1.0.2/24 in db", nic)
	}
	if got := getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "ops", "db").GetSpec().GetInterfaces(); len(got) != 1 || got[0].GetNetwork() != "back" {
		t.Errorf("moved VM's interfaces %v", got)
	}

	// A network the target does not have refuses the move.
	s2, system2, user2 := moving(t)
	stoppedTPMVM(t, s2, system2, user2)
	req = moveReq(true, "VirtualMachine/db", "Disk/db-root", "Disk/data")
	req.Interfaces = []*tenancyv1alpha1.MoveInterface{{Machine: &tenancyv1alpha1.MoveObject{Kind: "VirtualMachine", Name: "db"}, Interface: "eth0", Network: "nope"}}
	res, err = callMove(s2, user2, req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.GetRefusals(), func(r string) bool { return strings.Contains(r, "network nope does not exist") }) {
		t.Errorf("refusals %q, want one saying network nope does not exist", res.GetRefusals())
	}
}

// TestAnImageRootDiskMovesWithItsVM: the root disk made for a VM from an
// image moves with it without being named, and one not made yet is left
// for its controller to make in the target.
func TestAnImageRootDiskMovesWithItsVM(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	if _, err := s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app", "kept", "fresh"} {
		vm := vmFromImage(name, "noble")
		vm.Spec.RunState = vmStopped
		if name == "kept" {
			vm.Spec.RootDisk.GetFromImage().DeletePolicy = computev1alpha1.VirtualMachineDeletePolicy_VIRTUAL_MACHINE_DELETE_POLICY_RETAIN
		}
		res, err := s.backend(registry.VirtualMachine).Apply(user, vm)
		if err != nil {
			t.Fatal(err)
		}
		if name == "fresh" {
			continue
		}
		// As its controller makes it (ensureRootDisk).
		made := res.Object.(*computev1alpha1.VirtualMachine)
		root := imageDisk(made)
		root.Metadata.Annotations = map[string]string{RootDiskOf: made.GetMetadata().GetUid()}
		if !retains(made) {
			root.Metadata.OwnerReferences = []*metav1.OwnerReference{vmRef(made)}
		}
		if _, err := s.backend(registry.Disk).Create(system, root); err != nil {
			t.Fatal(err)
		}
	}
	res, err := callMove(s, user, moveReq(false, "VirtualMachine/app"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.GetObjects(), func(o *tenancyv1alpha1.MoveObject) bool { return o.GetKind() == "Disk" && o.GetName() == "app-root" }) {
		t.Errorf("moved %v, want app-root with app", res.GetObjects())
	}
	// It has no machine yet, so no addresses to change.
	wantOutline(t, res,
		"VirtualMachine/app MOVES_WITH project",
		"VirtualMachine/app CHANGED DNS name",
		"Disk/app-root (VirtualMachine/app) MOVES_WITH project",
	)
	if getIn[*storagev1alpha1.Disk](t, s, system, registry.Disk, "ops", "app-root") == nil {
		t.Error("app-root is not in ops")
	}
	if _, err := callMove(s, user, moveReq(false, "VirtualMachine/kept")); err != nil {
		t.Errorf("moving a VM whose root disk is to outlive it: %v", err)
	}
	if getIn[*storagev1alpha1.Disk](t, s, system, registry.Disk, "ops", "kept-root") == nil {
		t.Error("kept-root is not in ops")
	}
	if _, err := callMove(s, user, moveReq(false, "VirtualMachine/fresh")); err != nil {
		t.Errorf("moving a VM whose root disk is still to be made: %v", err)
	}
}

// TestAPreviewOutlivesItsMachinesReports: what a node reports of a machine
// but its phase, such as its CPU credits every few minutes, leaves a
// preview standing.
func TestAPreviewOutlivesItsMachinesReports(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedTPMVM(t, s, system, user)
	objs := []string{"VirtualMachine/db", "Disk/db-root", "Disk/data"}
	preview, err := callMove(s, user, moveReq(true, objs...))
	if err != nil {
		t.Fatal(err)
	}
	m := getMachine(t, s, system, resource.Key{Project: "web", Name: vmMachineName("db")})
	status := proto.Clone(m.GetStatus()).(*computev1alpha1.MachineStatus)
	status.CpuCredits = &computev1alpha1.MachineCPUCredits{Balance: 12}
	if _, err := s.backend(registry.Machine).UpdateStatus(asNode(system, "n1"), resource.Key{Project: "web", Name: m.GetMetadata().GetName()}, status, nil); err != nil {
		t.Fatal(err)
	}
	req := moveReq(false, objs...)
	req.Preview = preview.GetPreview()
	if _, err := callMove(s, user, req); err != nil {
		t.Errorf("a move held to a preview older than a CPU credits report: %v", err)
	}
}

// TestADiskOfACustomImageMoves: a disk made from a custom image moves, and
// is applied in its new project as any other, naming the image of the
// project it was made in.
func TestADiskOfACustomImageMoves(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedVM(t, s, system, user)
	if _, err := s.backend(registry.CustomImage).Apply(user, customImage("db-img", "db-root")); err != nil {
		t.Fatal(err)
	}
	reportCustomImage(t, s, system, "db-img", "", snapshotted())
	reportCustomImage(t, s, system, "db-img", "3Gi", imageReady())
	d := diskOf("copy", "12Gi", "db-img")
	d.Spec.Source.GetImage().Project = "web"
	if _, err := s.backend(registry.Disk).Apply(user, d); err != nil {
		t.Fatal(err)
	}
	if _, err := callMove(s, user, moveReq(false, "Disk/copy")); err != nil {
		t.Fatal(err)
	}
	moved := getIn[*storagev1alpha1.Disk](t, s, system, registry.Disk, "ops", "copy")
	if moved.GetSpec().GetSource().GetImage().GetProject() != "web" {
		t.Fatalf("moved disk's source %v", moved.GetSpec().GetSource())
	}
	moved.Metadata.Labels = map[string]string{"moved": "yes"}
	if _, err := s.backend(registry.Disk).Apply(user, moved); err != nil {
		t.Errorf("applying the moved disk: %v", err)
	}
	other := diskOf("another", "12Gi", "db-img")
	other.Metadata.Project = "ops"
	other.Spec.Source.GetImage().Project = "web"
	_, err := s.backend(registry.Disk).Apply(user, other)
	wantCodeOf(t, err, connect.CodeInvalidArgument, "making a disk of another project's image")
}
