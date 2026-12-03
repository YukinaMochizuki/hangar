package apiserver

import (
	"context"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
)

// The addresses the share's server has in web.
const (
	serverOnDefault = "10.0.0.10"
	serverOnBack    = "10.1.0.10"
)

// applyNetwork makes network name of project with cidr, as its owner does.
func applyNetwork(t *testing.T, s *Server, system context.Context, project, name, cidr string) {
	t.Helper()
	if _, err := s.backend(registry.Network).Apply(system, &networkv1alpha1.Network{
		Metadata: &metav1.ObjectMeta{Project: project, Name: name}, Spec: &networkv1alpha1.NetworkSpec{Ipv4Cidr: cidr},
	}); err != nil {
		t.Fatal(err)
	}
}

// ownerRef is the controller reference to obj, of r.
func ownerRef(r registry.Resource, obj proto.Message) *metav1.OwnerReference {
	return &metav1.OwnerReference{ApiVersion: r.APIVersion(), Kind: r.Kind, Name: objectName(obj), Uid: objectUID(obj), Controller: true}
}

func objectName(m proto.Message) string { return object.Meta(m).GetName() }

// sharedFiles makes, in web, the network back (10.1.0.0/24); the file share
// files, on default and back, made on n1, with its server, running there
// at serverOnDefault and serverOnBack as its controller writes it; the
// container app, asked to stop, mounting files at /files from default; and
// the VM db, asked to stop, booting the disk db-root, with its one
// interface on back, from which it mounts files. Each machine is as its
// controller writes it, which n1 has stopped. Project ops gets the network
// store (10.2.0.0/24).
func sharedFiles(t *testing.T, s *Server, system, user context.Context) {
	t.Helper()
	applyNetwork(t, s, system, "web", "back", "10.1.0.0/24")
	applyNetwork(t, s, system, "ops", "store", "10.2.0.0/24")
	res, err := s.backend(registry.FileShare).Apply(user, fileShare("files", "10Gi", computeapi.DefaultNetwork, "back"))
	if err != nil {
		t.Fatal(err)
	}
	fs := res.Object.(*storagev1alpha1.FileShare)
	spec := shareServerSpec(fs, nil)
	spec.Node = "n1"
	spec.Interfaces[0].Ipv4, spec.Interfaces[1].Ipv4 = serverOnDefault+"/24", serverOnBack+"/24"
	mres, err := s.backend(registry.Machine).Apply(system, &computev1alpha1.Machine{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: shareServerName("files"), OwnerReferences: []*metav1.OwnerReference{ownerRef(registry.FileShare, fs)}},
		Spec:     spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := mres.Object.(*computev1alpha1.Machine)
	reportMachine(t, s, system, server, computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, server.GetMetadata().GetGeneration())
	if _, err := s.backend(registry.FileShare).UpdateStatus(system, resource.Key{Project: "web", Name: "files"}, &storagev1alpha1.FileShareStatus{
		Node: "n1", Size: "10Gi", Addresses: shareAddresses(fs, server),
	}, nil); err != nil {
		t.Fatal(err)
	}

	c := ctr("app")
	c.Spec.RunState = ctrStopped
	c.Spec.Volumes = []*computev1alpha1.ContainerVolume{shareVol("files", "/files")}
	cres, err := s.backend(registry.Container).Apply(user, c)
	if err != nil {
		t.Fatal(err)
	}
	c = cres.Object.(*computev1alpha1.Container)
	cspec, err := machineSpec("app", c.GetSpec(), nil)
	if err != nil {
		t.Fatal(err)
	}
	cspec.Node = "n1"
	cspec.Interfaces[0].Ipv4 = "10.0.0.20/24"
	madeMachine(t, s, system, &computev1alpha1.Machine{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: machineName("app"), OwnerReferences: []*metav1.OwnerReference{ownerRef(registry.Container, c)}},
		Spec:     cspec,
	})

	madeDisk(t, s, system, user, "db-root", "n1", "10Gi")
	vm := vmOfDisk("db", "db-root")
	vm.Spec.RunState = vmStopped
	vm.Spec.Interfaces = []*computev1alpha1.NetworkInterface{{Network: "back"}}
	vm.Spec.FileShares = []*computev1alpha1.VirtualMachineFileShare{{Name: "files"}}
	vres, err := s.backend(registry.VirtualMachine).Apply(user, vm)
	if err != nil {
		t.Fatal(err)
	}
	m := vmMachine("db", "db-root", "n1", computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED)
	m.Metadata.OwnerReferences = []*metav1.OwnerReference{ownerRef(registry.VirtualMachine, vres.Object)}
	m.Spec.Interfaces = []*computev1alpha1.MachineInterface{{Name: "eth0", Network: "back", Ipv4: "10.1.0.20/24", SecurityGroups: []string{"default"}}}
	madeMachine(t, s, system, declaring(m, "files"))
}

// stored writes obj, of r, to the store as it is, past admission: a state
// only a write in progress, or a controller yet to catch up, leaves.
func stored(t *testing.T, s *Server, system context.Context, r registry.Resource, obj proto.Message) {
	t.Helper()
	meta := object.Meta(obj)
	key := s.backend(r).storeKey(resource.Key{Project: meta.GetProject(), Name: meta.GetName()})
	if meta.GetUid() == "" {
		meta.Uid = "uid-" + meta.GetName()
		data, err := encode(obj)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.Create(system, key, data); err != nil {
			t.Fatal(err)
		}
		return
	}
	data, err := encode(obj)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Update(system, key, data, meta.GetResourceVersion()); err != nil {
		t.Fatal(err)
	}
}

// madeMachine applies m as its controller does, and reports it stopped, as
// its node does.
func madeMachine(t *testing.T, s *Server, system context.Context, m *computev1alpha1.Machine) *computev1alpha1.Machine {
	t.Helper()
	res, err := s.backend(registry.Machine).Apply(system, m)
	if err != nil {
		t.Fatal(err)
	}
	m = res.Object.(*computev1alpha1.Machine)
	reportMachine(t, s, system, m, computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, m.GetMetadata().GetGeneration())
	return m
}

// sharedMove is what moving files, with its clients, names.
var sharedMove = []string{"FileShare/files", "Container/app", "VirtualMachine/db", "Disk/db-root"}

// sharedReq is moving files, with its network back landing on store, as
// db's interface does.
func sharedReq(validateOnly bool, objs ...string) *tenancyv1alpha1.MoveRequest {
	r := moveReq(validateOnly, cmpOr(objs, sharedMove)...)
	r.FileShareNetworks = []*tenancyv1alpha1.MoveFileShareNetwork{{FileShare: "files", Network: "back", TargetNetwork: "store"}}
	r.Interfaces = []*tenancyv1alpha1.MoveInterface{{Machine: &tenancyv1alpha1.MoveObject{Kind: "VirtualMachine", Name: "db"}, Interface: "eth0", Network: "store"}}
	return r
}

func changeFor(res *tenancyv1alpha1.MoveResponse, kind, name, what string) *tenancyv1alpha1.MoveChange {
	i := slices.IndexFunc(res.GetChanges(), func(c *tenancyv1alpha1.MoveChange) bool {
		return c.GetObject().GetKind() == kind && c.GetObject().GetName() == name && c.GetWhat() == what
	})
	if i < 0 {
		return nil
	}
	return res.GetChanges()[i]
}

// TestAFileShareMovesWithItsServerAndClients: a share moves with its
// server, the container and the VM mounting it, in one write, each keeping
// its uid and the share its node. Its server lands on the target's networks
// its own land on, with an address drawn on each, which the share's status
// gives; each client mounts it from the network its interface lands on.
// The preview says, per network, the server's address before and after,
// and for each client the address it mounts: the VM's guest has to be told
// by hand. It writes nothing, and is what the move does.
func TestAFileShareMovesWithItsServerAndClients(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	sharedFiles(t, s, system, user)
	type key struct {
		r    registry.Resource
		name string
	}
	moving := []key{
		{registry.FileShare, "files"}, {registry.Machine, shareServerName("files")}, {registry.Container, "app"},
		{registry.Machine, machineName("app")}, {registry.VirtualMachine, "db"}, {registry.Machine, vmMachineName("db")},
		{registry.Disk, "db-root"},
	}
	uids := map[string]string{}
	for _, k := range moving {
		obj, err := s.get(system, k.r, resource.Key{Project: "web", Name: k.name})
		if err != nil || obj == nil {
			t.Fatalf("%s %s: %v", k.r.Kind, k.name, err)
		}
		uids[k.r.Kind+"/"+k.name] = objectUID(obj)
	}

	preview, err := callMove(s, user, sharedReq(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.GetRefusals()) > 0 || preview.GetPreview() == "" {
		t.Fatalf("preview refused: %v", preview.GetRefusals())
	}
	if getIn[*storagev1alpha1.FileShare](t, s, system, registry.FileShare, "ops", "files") != nil {
		t.Fatal("a preview moved the share")
	}
	// Written in order: the server draws first, then app, then db.
	for _, want := range []struct{ kind, name, what, was, now string }{
		{"FileShare", "files", "network default", "web/default", "ops/default"},
		{"FileShare", "files", "network back", "web/back", "ops/store"},
		{"FileShare", "files", "server address on network default", serverOnDefault, "10.0.0.3"},
		{"FileShare", "files", "server address on network back", serverOnBack, "10.2.0.2"},
		{"Container", "app", "IPv4 address of eth0", "10.0.0.20/24", "10.0.0.4/24"},
		{"Container", "app", "mount of file share files", serverOnDefault + ":/", "10.0.0.3:/"},
		{"VirtualMachine", "db", "IPv4 address of eth0", "10.1.0.20/24", "10.2.0.3/24"},
		{"VirtualMachine", "db", "mount of file share files", serverOnBack + ":/", "10.2.0.2:/"},
	} {
		c := changeFor(preview, want.kind, want.name, want.what)
		if c.GetOldValue() != want.was || c.GetNewValue() != want.now {
			t.Errorf("%s %s, change %q: %v, want %s to %s", want.kind, want.name, want.what, c, want.was, want.now)
		}
	}
	if c := changeFor(preview, "VirtualMachine", "db", "mount of file share files"); !strings.Contains(c.GetNote(), "fstab by hand from 10.1.0.10:/ to 10.2.0.2:/") ||
		!strings.Contains(c.GetNote(), "platform cannot") {
		t.Errorf("the VM's mount change does not say its fstab must be changed by hand: %q", c.GetNote())
	}
	if c := changeFor(preview, "Container", "app", "mount of file share files"); !strings.Contains(c.GetNote(), "at its next start") {
		t.Errorf("the container's mount change does not say it mounts the new address at its next start: %q", c.GetNote())
	}
	// In the order named, each machine after its own changes; only the VM's
	// guest needs the user: its address, and its fstab.
	wantOutline(t, preview,
		"FileShare/files MOVES_WITH project",
		"FileShare/files CHANGED network default",
		"FileShare/files CHANGED server address on network default",
		"FileShare/files CHANGED network back",
		"FileShare/files CHANGED server address on network back",
		"Machine/"+shareServerName("files")+" (FileShare/files) MOVES_WITH project",
		"Container/app MOVES_WITH project",
		"Container/app CHANGED DNS name",
		"Container/app CHANGED network of eth0",
		"Container/app CHANGED security groups of eth0",
		"Container/app CHANGED IPv4 address of eth0",
		"Container/app CHANGED mount of file share files",
		"Machine/"+machineName("app")+" (Container/app) MOVES_WITH project",
		"VirtualMachine/db MOVES_WITH project",
		"VirtualMachine/db CHANGED DNS name",
		"VirtualMachine/db CHANGED network of eth0",
		"VirtualMachine/db CHANGED security groups of eth0",
		"VirtualMachine/db CHANGED IPv4 address of eth0",
		"VirtualMachine/db CHANGED mount of file share files !",
		"Machine/"+vmMachineName("db")+" (VirtualMachine/db) MOVES_WITH project",
		"Disk/db-root MOVES_WITH project",
	)

	req := sharedReq(false)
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
	for _, k := range moving {
		obj, err := s.get(system, k.r, resource.Key{Project: "ops", Name: k.name})
		if err != nil || obj == nil {
			t.Fatalf("%s %s not in ops after the move: %v", k.r.Kind, k.name, err)
		}
		if was := uids[k.r.Kind+"/"+k.name]; objectUID(obj) != was {
			t.Errorf("%s %s: uid %s, was %s", k.r.Kind, k.name, objectUID(obj), was)
		}
		if left, _ := s.get(system, k.r, resource.Key{Project: "web", Name: k.name}); left != nil {
			t.Errorf("%s %s still in web", k.r.Kind, k.name)
		}
	}
	fs := getIn[*storagev1alpha1.FileShare](t, s, system, registry.FileShare, "ops", "files")
	if got := fs.GetSpec().GetNetworks(); !slices.Equal(got, []string{"default", "store"}) {
		t.Errorf("the moved share's networks are %v", got)
	}
	if fs.GetStatus().GetNode() != "n1" || fs.GetStatus().GetSize() != "10Gi" {
		t.Errorf("the moved share's node and size: %v", fs.GetStatus())
	}
	server := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", shareServerName("files"))
	wantNICs := []*computev1alpha1.MachineInterface{{Name: "eth0", Network: "default", Ipv4: "10.0.0.3/24"}, {Name: "eth1", Network: "store", Ipv4: "10.2.0.2/24"}}
	if got := server.GetSpec().GetInterfaces(); len(got) != len(wantNICs) || !proto.Equal(got[0], wantNICs[0]) || !proto.Equal(got[1], wantNICs[1]) {
		t.Errorf("the moved server's interfaces are %v, want %v", got, wantNICs)
	}
	if server.GetSpec().GetNode() != "n1" || !ownedBy(server.GetMetadata(), fs.GetMetadata().GetUid()) {
		t.Errorf("the moved server is on %q, owned by %v", server.GetSpec().GetNode(), server.GetMetadata().GetOwnerReferences())
	}
	// Its controller keeps them in the target.
	again := shareServerSpec(fs, server.GetSpec()).GetInterfaces()
	for i, nic := range again {
		if nic.GetName() != wantNICs[i].GetName() || nic.GetNetwork() != wantNICs[i].GetNetwork() {
			t.Errorf("the share's controller would give its server interface %v, it has %v", nic, wantNICs[i])
		}
	}
	wantAddrs := []*storagev1alpha1.FileShareAddress{{Network: "default", Address: "10.0.0.3"}, {Network: "store", Address: "10.2.0.2"}}
	if got := fs.GetStatus().GetAddresses(); len(got) != 2 || !proto.Equal(got[0], wantAddrs[0]) || !proto.Equal(got[1], wantAddrs[1]) {
		t.Errorf("the moved share's addresses are %v, want %v", got, wantAddrs)
	}
	for name, network := range map[string]string{machineName("app"): "default", vmMachineName("db"): "store"} {
		f := declaredShare(getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", name).GetSpec(), "files")
		if f.GetNetwork() != network {
			t.Errorf("machine %s mounts files from %q, want %s", name, f.GetNetwork(), network)
		}
	}
	// The moved share is applied as any other.
	fs.Metadata.Labels = map[string]string{"moved": "yes"}
	if _, err := s.backend(registry.FileShare).Apply(user, fs); err != nil {
		t.Errorf("applying the moved share: %v", err)
	}
}

// TestAFileShareMoveIsRefusedSayingWhy: each case that keeps a share, or a
// machine mounting one, from moving is answered by a preview as a refusal
// naming it, and refuses the move, which then writes nothing.
func TestAFileShareMoveIsRefusedSayingWhy(t *testing.T) {
	t.Parallel()
	apply := func(t *testing.T, s *Server, ctx context.Context, r registry.Resource, obj proto.Message) {
		t.Helper()
		if _, err := s.backend(r).Apply(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	landing := func(back string) func(*tenancyv1alpha1.MoveRequest) {
		return func(r *tenancyv1alpha1.MoveRequest) { r.FileShareNetworks[0].TargetNetwork = back }
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *Server, system, user context.Context)
		objs  []string
		req   func(*tenancyv1alpha1.MoveRequest)
		want  string
	}{
		{name: "the share is left out", objs: []string{"Container/app", "VirtualMachine/db", "Disk/db-root"},
			req:  func(r *tenancyv1alpha1.MoveRequest) { r.FileShareNetworks = nil },
			want: "container app mounts file share files, which is not in the move: name it too"},
		{name: "the share is left out of a VM's move", objs: []string{"Container/app", "VirtualMachine/db", "Disk/db-root"},
			req:  func(r *tenancyv1alpha1.MoveRequest) { r.FileShareNetworks = nil },
			want: "virtual machine db mounts file share files, which is not in the move: name it too"},
		{name: "a container mounting it is left out", objs: []string{"FileShare/files", "VirtualMachine/db", "Disk/db-root"},
			want: "file share files is mounted by container app, which is not in the move"},
		{name: "a VM mounting it is left out", objs: []string{"FileShare/files", "Container/app"},
			req:  func(r *tenancyv1alpha1.MoveRequest) { r.Interfaces = nil },
			want: "file share files is mounted by virtual machine db, which is not in the move"},
		{name: "a container being deleted mounts it", setup: func(t *testing.T, s *Server, system, user context.Context) {
			c := ctr("gone")
			c.Spec.Volumes = []*computev1alpha1.ContainerVolume{shareVol("files", "/files")}
			c.Metadata.Finalizers = []string{"test.hangar.dev/hold"}
			apply(t, s, system, registry.Container, c)
			if _, err := s.backend(registry.Container).Delete(user, resource.Key{Project: "web", Name: "gone"}, nil); err != nil {
				t.Fatal(err)
			}
		}, want: "file share files is mounted by container gone, which is not in the move"},
		{name: "a machine that does not move declares it", setup: func(t *testing.T, s *Server, system, user context.Context) {
			apply(t, s, system, registry.Machine, declaring(machine("orphan", "n1"), "files"))
		}, want: "file share files is declared by machine orphan, which does not move"},
		{name: "the share is being deleted", setup: func(t *testing.T, s *Server, system, user context.Context) {
			fs := getShare(t, s, system, "files")
			fs.Metadata.DeleteTime = timestamppb.Now()
			stored(t, s, system, registry.FileShare, fs)
		}, want: "file share files is being deleted"},
		{name: "a VM in the target declares the share", setup: func(t *testing.T, s *Server, system, user context.Context) {
			vm := vmOfDisk("waiter", "elsewhere")
			vm.Metadata.Project = "ops"
			vm.Spec.RunState = vmStopped
			vm.Spec.FileShares = []*computev1alpha1.VirtualMachineFileShare{{Name: "files"}}
			apply(t, s, user, registry.VirtualMachine, vm)
		}, want: "virtual machine waiter in project ops declares file share files, and would mount the moved one: take the share off it, or delete it, first"},
		{name: "a machine in the target declares the share", setup: func(t *testing.T, s *Server, system, user context.Context) {
			// As one left by a container being deleted, its share gone before
			// it.
			m := declaring(machine("leftover", "n1"), "files")
			m.Metadata.Project = "ops"
			m.Spec.FileShares[0].Network = "default"
			stored(t, s, system, registry.Machine, m)
		}, want: "machine leftover in project ops declares file share files, and would mount the moved one"},
		{name: "the server is still on a network the share has left", setup: func(t *testing.T, s *Server, system, user context.Context) {
			// Its controller has yet to take the server off it.
			m := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "web", shareServerName("files"))
			m.Spec.Interfaces = append(m.Spec.Interfaces, &computev1alpha1.MachineInterface{Name: "eth2", Network: "gone", Ipv4: "10.9.0.2/24"})
			stored(t, s, system, registry.Machine, m)
		}, want: "file share files: its server is still on network gone, which the share has left: wait until its server has left it too"},
		{name: "a VM's machine still declares a share the move leaves out", setup: func(t *testing.T, s *Server, system, user context.Context) {
			// The VM no longer declares it; its controller has yet to take it
			// off its machine.
			vm := getVM(t, s, system, "db")
			vm.Spec.FileShares = nil
			apply(t, s, user, registry.VirtualMachine, vm)
		}, objs: []string{"VirtualMachine/db", "Disk/db-root"},
			req:  func(r *tenancyv1alpha1.MoveRequest) { r.FileShareNetworks = nil },
			want: "virtual machine db mounts file share files, which is not in the move: name it too"},
		{name: "the target holds a share of the name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			fs := fileShare("files", "1Gi")
			fs.Metadata.Project = "ops"
			apply(t, s, user, registry.FileShare, fs)
		}, want: "project ops already has a file share named files"},
		{name: "the target holds a machine of the server's name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			m := machine(shareServerName("files"), "n1")
			m.Metadata.Project = "ops"
			apply(t, s, system, registry.Machine, m)
		}, want: "project ops already has a machine named fs-files"},
		{name: "two of its networks land on one", req: landing("default"),
			want: "file share files: its networks default and back would both land on network default of project ops: name another network of project ops for back"},
		{name: "a network it lands on does not exist", req: landing("nope"),
			want: "file share files: network nope of project ops, where its network back would land, does not exist or is being deleted"},
		{name: "a network it lands on is being deleted", setup: func(t *testing.T, s *Server, system, user context.Context) {
			apply(t, s, system, registry.Network, &networkv1alpha1.Network{
				Metadata: &metav1.ObjectMeta{Project: "ops", Name: "dying", Finalizers: []string{"test.hangar.dev/hold"}},
				Spec:     &networkv1alpha1.NetworkSpec{Ipv4Cidr: "10.4.0.0/24"},
			})
			if _, err := s.backend(registry.Network).Delete(system, resource.Key{Project: "ops", Name: "dying"}, nil); err != nil {
				t.Fatal(err)
			}
		}, req: landing("dying"),
			want: "file share files: network dying of project ops, where its network back would land, does not exist or is being deleted"},
		{name: "the networks it lands on overlap", setup: func(t *testing.T, s *Server, system, user context.Context) {
			applyNetwork(t, s, system, "ops", "half", "10.0.0.128/25")
		}, req: func(r *tenancyv1alpha1.MoveRequest) {
			r.FileShareNetworks[0].TargetNetwork = "half"
			r.Interfaces[0].Network = "half"
		}, want: `file share "files" cannot be on networks half (10.0.0.128/25) and default (10.0.0.0/24), whose ranges overlap`},
		{name: "a client's interface lands where the share does not", setup: func(t *testing.T, s *Server, system, user context.Context) {
			applyNetwork(t, s, system, "ops", "other", "10.3.0.0/24")
		}, req: func(r *tenancyv1alpha1.MoveRequest) { r.Interfaces[0].Network = "other" },
			want: "virtual machine db mounts file share files from network back over eth0, which lands on network other of project ops, where the share does not land (it lands on default, store): " +
				"land network back of file share files on network other, or eth0 of virtual machine db on one of default, store"},
		{name: "the target's own limits", setup: func(t *testing.T, s *Server, system, user context.Context) {
			p := getIn[*tenancyv1alpha1.Project](t, s, system, registry.Project, "", "ops")
			p.Spec.Limits = &tenancyv1alpha1.Limits{FileShares: proto.Int32(0)}
			apply(t, s, user, registry.Project, p)
		}, want: `quota exceeded: project "ops"'s file_shares limit is 0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, system, user := moving(t)
			sharedFiles(t, s, system, user)
			type key struct {
				r         registry.Resource
				name, uid string
			}
			var kept []key
			for _, k := range []key{{r: registry.FileShare, name: "files"}, {r: registry.Machine, name: shareServerName("files")}, {r: registry.Container, name: "app"}} {
				obj, err := s.get(system, k.r, resource.Key{Project: "web", Name: k.name})
				if err != nil || obj == nil {
					t.Fatalf("%s %s: %v", k.r.Kind, k.name, err)
				}
				k.uid = objectUID(obj)
				kept = append(kept, k)
			}
			if tc.setup != nil {
				tc.setup(t, s, system, user)
			}
			req := sharedReq(true, tc.objs...)
			if tc.req != nil {
				tc.req(req)
			}
			preview, err := callMove(s, user, req)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(preview.GetRefusals(), func(r string) bool { return strings.Contains(r, tc.want) }) {
				t.Errorf("refusals %q, want one saying %q", preview.GetRefusals(), tc.want)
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
			// What the target holds of a name is not what web held: a case
			// may put one there, or take web's away.
			for _, k := range kept {
				if there, _ := s.get(system, k.r, resource.Key{Project: req.GetTargetProject(), Name: k.name}); there != nil && objectUID(there) == k.uid {
					t.Errorf("a refused move moved %s %s", k.r.Kind, k.name)
				}
			}
		})
	}
}

// TestAClientWithNoMachineMountsFromItsOwnNetwork: a VM whose Machine is
// gone, or not made yet, mounts its share from the first of its own
// networks the share is on, as its Machine will (settleNetwork): db, on
// back alone, mounts files from back, though the share is on default
// first, and so mounts the server's address on store, where back lands.
func TestAClientWithNoMachineMountsFromItsOwnNetwork(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	sharedFiles(t, s, system, user)
	if _, _, err := s.store.Delete(system, s.backend(registry.Machine).storeKey(resource.Key{Project: "web", Name: vmMachineName("db")}), 0); err != nil {
		t.Fatal(err)
	}
	res, err := callMove(s, user, sharedReq(false))
	if err != nil {
		t.Fatal(err)
	}
	if c := changeFor(res, "VirtualMachine", "db", "mount of file share files"); c.GetOldValue() != serverOnBack+":/" || c.GetNewValue() != "10.2.0.2:/" {
		t.Errorf("db's mount: %v, want %s:/ to 10.2.0.2:/", c, serverOnBack)
	}
	if getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "ops", "db") == nil {
		t.Error("db did not move")
	}
}

// TestAFileShareMoveRequestIsChecked: a request mapping a network of a
// share it does not name, one twice, one not a name, or one the share is
// not on is invalid.
func TestAFileShareMoveRequestIsChecked(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	sharedFiles(t, s, system, user)
	for name, change := range map[string]func(*tenancyv1alpha1.MoveRequest){
		"a share the move does not name": func(r *tenancyv1alpha1.MoveRequest) { r.FileShareNetworks[0].FileShare = "other" },
		"a network given twice": func(r *tenancyv1alpha1.MoveRequest) {
			r.FileShareNetworks = append(r.FileShareNetworks, &tenancyv1alpha1.MoveFileShareNetwork{FileShare: "files", Network: "back"})
		},
		"a network not a name":          func(r *tenancyv1alpha1.MoveRequest) { r.FileShareNetworks[0].Network = "Back_End" },
		"a target network not a name":   func(r *tenancyv1alpha1.MoveRequest) { r.FileShareNetworks[0].TargetNetwork = "Back_End" },
		"a network the share is not on": func(r *tenancyv1alpha1.MoveRequest) { r.FileShareNetworks[0].Network = "front" },
	} {
		req := sharedReq(true)
		change(req)
		_, err := callMove(s, user, req)
		wantCodeOf(t, err, connect.CodeInvalidArgument, name)
	}
}

// TestAFileShareMoveNeedsGrantsOnTheShareAlone: the caller needs delete in
// the source and apply in the target on the share, and none on its
// server's Machine, as on no other Machine.
func TestAFileShareMoveNeedsGrantsOnTheShareAlone(t *testing.T) {
	t.Parallel()
	perms := func(rs ...registry.Resource) []string {
		var out []string
		for _, r := range rs {
			out = append(out, authz.Permission(r, authz.Get), authz.Permission(r, authz.Delete), authz.Permission(r, authz.Apply))
		}
		return out
	}
	s, system, user := movingWith(t, withSecrets(keyring(t, secrets.NewKEK("k1")), nil), func(c *Config) {
		c.ExtraRoles = map[string]authz.Role{
			"test.mover":           authz.NewRole(authz.TenantLevel, perms(registry.VirtualMachine, registry.Container, registry.Disk, registry.FileShare)...),
			"test.mover-no-shares": authz.NewRole(authz.TenantLevel, perms(registry.VirtualMachine, registry.Container, registry.Disk)...),
		}
	})
	sharedFiles(t, s, system, user)
	as := func(email, role string) context.Context {
		addMember(t, s, email)
		if _, err := s.backend(registry.RoleBinding).Apply(system, binding(usernameOf(email)+"-a", email, role,
			&iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Tenant{Tenant: "acme"}})); err != nil {
			t.Fatal(err)
		}
		return auth.WithPrincipal(user, auth.Principal{Type: auth.User, ID: email})
	}
	_, err := callMove(s, as("noshares@example.com", "test.mover-no-shares"), sharedReq(true))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a move by someone who may not move file shares")
	if err == nil || !strings.Contains(err.Error(), "file share files") && !strings.Contains(err.Error(), "fileshare files") {
		t.Errorf("the refusal %v does not name the share", err)
	}
	res, err := callMove(s, as("mover@example.com", "test.mover"), sharedReq(false))
	if err != nil {
		t.Fatalf("a move by someone who may move the share and its clients, and no Machine: %v", err)
	}
	if len(res.GetRefusals()) > 0 {
		t.Errorf("refused: %v", res.GetRefusals())
	}
}

// TestAMountAtTheSameAddressIsKept: a client whose share's server gets, in
// the target, the address it had is told the mount is kept, which is
// nothing for the user to do; a VM's mount at a new address still is.
func TestAMountAtTheSameAddressIsKept(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	sharedFiles(t, s, system, user)
	// The server at the first address of default, which ops frees.
	server := getMachine(t, s, system, resource.Key{Project: "web", Name: shareServerName("files")})
	server.Spec.Interfaces[0].Ipv4 = movedIPv4
	stored(t, s, system, registry.Machine, server)
	if _, err := s.backend(registry.Machine).Delete(system, resource.Key{Project: "ops", Name: "held"}, nil); err != nil {
		t.Fatal(err)
	}
	preview, err := callMove(s, user, sharedReq(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.GetRefusals()) > 0 {
		t.Fatalf("preview refused: %v", preview.GetRefusals())
	}
	want := "10.0.0.2:/"
	if c := changeFor(preview, "Container", "app", "mount of file share files"); c.GetOldValue() != want || c.GetNewValue() != want ||
		c.GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_KEPT || c.GetActionRequired() {
		t.Errorf("the container's mount %v, want %s kept", c, want)
	}
	if c := changeFor(preview, "VirtualMachine", "db", "mount of file share files"); c.GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_CHANGED || !c.GetActionRequired() {
		t.Errorf("the VM's mount at a new address %v, want changed, for the user to change", c)
	}
}
