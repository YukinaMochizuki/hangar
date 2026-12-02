package node

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jonboulle/clockwork"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1/computev1alpha1connect"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1/networkv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1/nodev1connect"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	storagev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/storage/v1alpha1/storagev1alpha1connect"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/object"
	"github.com/YukinaMochizuki/hangar/internal/apiserver"
	"github.com/YukinaMochizuki/hangar/internal/apiserver/apiservertest"
	"github.com/YukinaMochizuki/hangar/internal/client"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/node/driver/fake"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// afterAnswers runs, once each, the action for a procedure after its
// first answer, before the answer is read.
// A procedure in fail is not sent: its call fails as the connection would.
type afterAnswers struct {
	next connect.HTTPClient
	mu   sync.Mutex
	then map[string]func()
	fail map[string]bool
}

func (a *afterAnswers) Do(r *http.Request) (*http.Response, error) {
	a.mu.Lock()
	fail := a.fail[r.URL.Path]
	a.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("%s: the apiserver is unreachable", r.URL.Path)
	}
	resp, err := a.next.Do(r)
	a.mu.Lock()
	then := a.then[r.URL.Path]
	delete(a.then, r.URL.Path)
	a.mu.Unlock()
	if then != nil {
		then()
	}
	return resp, err
}

// moveWorld is an apiserver with no controllers, so what a test writes to
// its store stays as written, with the projects aa, web and zz, and an
// agent for its node on a fake host, not running: a test calls what it
// checks.
type moveWorld struct {
	t     *testing.T
	env   *apiservertest.Env
	host  *fake.Host
	a     *Agent
	hooks *afterAnswers
}

func newMoveWorld(t *testing.T, clock clockwork.Clock) *moveWorld {
	t.Helper()
	env := apiservertest.Start(t, func(c *apiserver.Config) { c.DisableControllers = true })
	env.Setup()
	for _, p := range []string{"aa", "zz"} {
		if _, err := env.As(apiservertest.Root).Apply(t.Context(), registry.Project, &tenancyv1alpha1.Project{
			Metadata: &metav1.ObjectMeta{Name: p}, Spec: &tenancyv1alpha1.ProjectSpec{Tenant: apiservertest.Tenant},
		}); err != nil {
			t.Fatal(err)
		}
	}
	host := fake.New()
	hooks := &afterAnswers{next: client.UnixSocket(env.Socket), then: map[string]func(){}, fail: map[string]bool{}}
	a, err := New(Config{
		Name: apiservertest.Node, HTTP: hooks, BaseURL: client.UnixSocketURL, Clock: clock,
		UsagePoll: creditPoll, CreditCheckpoint: time.Hour,
		Drivers: &Drivers{Images: host.Images(), Storage: host.Storage(), Network: host.Network(), Hypervisor: host.Hypervisor(), Guest: host.Guest()},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &moveWorld{t: t, env: env, host: host, a: a, hooks: hooks}
}

// put stores m as kind r's object at project/name, as it is.
func (w *moveWorld) put(r registry.Resource, project, name string, m proto.Message) {
	w.t.Helper()
	data, err := proto.Marshal(m)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.env.Store.Create(w.t.Context(), store.Key{Kind: r.Kind, Project: project, Name: name}, data); err != nil {
		w.t.Fatal(err)
	}
}

// move moves kind r's object at from/name to project to, as MoveService
// does in the store: one write, its uid kept.
func (w *moveWorld) move(r registry.Resource, from, to, name string) {
	w.t.Helper()
	ctx := w.t.Context()
	err := w.env.Store.Txn(ctx, func(tx store.Tx) error {
		o, err := tx.Get(ctx, store.Key{Kind: r.Kind, Project: from, Name: name})
		if err != nil {
			return err
		}
		m := r.Message.New().Interface()
		if err := proto.Unmarshal(o.Data, m); err != nil {
			return err
		}
		object.Meta(m).Project = to
		data, err := proto.Marshal(m)
		if err != nil {
			return err
		}
		_, err = tx.Move(ctx, o.Key, store.Key{Kind: r.Kind, Project: to, Name: name}, data, o.Revision)
		return err
	})
	if err != nil {
		w.t.Fatalf("moving %s %s/%s to %s: %v", r.Kind, from, name, to, err)
	}
}

// update has fn change kind r's object at project/name, in place.
func (w *moveWorld) update(r registry.Resource, project, name string, fn func(proto.Message)) {
	w.t.Helper()
	ctx := w.t.Context()
	key := store.Key{Kind: r.Kind, Project: project, Name: name}
	o, err := w.env.Store.Get(ctx, key)
	if err != nil {
		w.t.Fatal(err)
	}
	m := r.Message.New().Interface()
	if err := proto.Unmarshal(o.Data, m); err != nil {
		w.t.Fatal(err)
	}
	fn(m)
	data, err := proto.Marshal(m)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.env.Store.Update(ctx, key, data, o.Revision); err != nil {
		w.t.Fatal(err)
	}
}

// fillPages stores a page of the API's default page size of machines,
// disks and file shares bound to the node in project web, which aa lists
// before and zz after.
func (w *moveWorld) fillPages() {
	for i := range 100 {
		name := fmt.Sprintf("o%03d", i)
		w.put(registry.Machine, "web", name, &computev1alpha1.Machine{
			Metadata: &metav1.ObjectMeta{Project: "web", Name: name, Uid: "m-" + name}, Spec: &computev1alpha1.MachineSpec{Node: apiservertest.Node}})
		w.put(registry.Disk, "web", name, &storagev1alpha1.Disk{
			Metadata: &metav1.ObjectMeta{Project: "web", Name: name, Uid: "d-" + name}, Status: &storagev1alpha1.DiskStatus{Node: apiservertest.Node}})
		w.put(registry.FileShare, "web", name, &storagev1alpha1.FileShare{
			Metadata: &metav1.ObjectMeta{Project: "web", Name: name, Uid: "f-" + name}, Status: &storagev1alpha1.FileShareStatus{Node: apiservertest.Node}})
	}
}

// TestASweepKeepsWhatMovesWhileItReads: a machine, a disk and a file share
// bound to the node, moving from zz to aa, a project listed before web's
// page, right after the sweep reads what is bound to the node, keep what
// they have on the host; what no object accounts for goes, a credit ledger
// included. Another three move only after the first page of a paged list
// of their kind, which the sweep no longer reads: they guard against a
// sweep that decides from one again, which would miss them.
func TestASweepKeepsWhatMovesWhileItReads(t *testing.T) {
	w := newMoveWorld(t, clockwork.NewRealClock())
	ctx := t.Context()
	w.fillPages()
	for _, name := range []string{"moving", "late"} {
		w.put(registry.Machine, "zz", name, &computev1alpha1.Machine{
			Metadata: &metav1.ObjectMeta{Project: "zz", Name: name, Uid: name}, Spec: &computev1alpha1.MachineSpec{Node: apiservertest.Node}})
		w.put(registry.Disk, "zz", name, &storagev1alpha1.Disk{
			Metadata: &metav1.ObjectMeta{Project: "zz", Name: name, Uid: name + "-disk"}, Status: &storagev1alpha1.DiskStatus{Node: apiservertest.Node}})
		w.put(registry.FileShare, "zz", name, &storagev1alpha1.FileShare{
			Metadata: &metav1.ObjectMeta{Project: "zz", Name: name, Uid: name + "-share"}, Status: &storagev1alpha1.FileShareStatus{Node: apiservertest.Node}})
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fill := func(dir string) error { return os.WriteFile(filepath.Join(dir, "image"), []byte("app"), 0o600) }
	must(w.host.Storage().EnsureBase(ctx, "sha256:a", 0, fill))
	must(w.host.Network().EnsureNetwork(ctx, driver.NetworkSpec{UID: "net", CIDR: netip.MustParsePrefix("10.0.0.0/24"), Transit: netip.MustParsePrefix("100.64.0.0/31")}))
	for i, uid := range []string{"gone", "late", "moving"} {
		_, err := w.host.Storage().EnsureRoot(ctx, uid, "sha256:a", 1<<30)
		must(err)
		must(w.host.Hypervisor().PutTPMKey(ctx, uid, make([]byte, 32)))
		_, err = w.host.Network().EnsureInterface(ctx, driver.Interface{MachineUID: uid, Name: "eth0", NetworkUID: "net", MAC: fmt.Sprintf("02:00:00:00:00:%02x", i+2),
			Address: netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 2)}), 24), Gateway: netip.MustParseAddr("10.0.0.1")})
		must(err)
		_, err = w.host.Storage().EnsureVolume(ctx, uid+"-disk", 1<<30, "")
		must(err)
		_, err = w.host.Storage().EnsureShareVolume(ctx, uid+"-share", 1<<30)
		must(err)
	}
	// As a reconcile of a moved machine's old key keeps it, the machine
	// gone before its new key's reconcile took it on.
	w.a.credits.track(movingBurstable("zz", "ghost", "ghost"), time.Now())

	read := false
	w.hooks.then[nodev1connect.NodeInventoryServiceGetNodeInventoryProcedure] = func() {
		read = true
		w.move(registry.Machine, "zz", "aa", "moving")
		w.move(registry.Disk, "zz", "aa", "moving")
		w.move(registry.FileShare, "zz", "aa", "moving")
	}
	w.hooks.then[computev1alpha1connect.MachineServiceListMachinesProcedure] = func() { w.move(registry.Machine, "zz", "aa", "late") }
	w.hooks.then[storagev1alpha1connect.DiskServiceListDisksProcedure] = func() { w.move(registry.Disk, "zz", "aa", "late") }
	w.hooks.then[storagev1alpha1connect.FileShareServiceListFileSharesProcedure] = func() { w.move(registry.FileShare, "zz", "aa", "late") }
	if err := w.a.sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if !read {
		t.Fatal("the sweep did not read what is bound to the node")
	}

	want := []string{"late", "moving"}
	roots, err := w.host.Storage().Roots(ctx)
	must(err)
	var got []string
	for _, r := range roots {
		got = append(got, r.MachineUID)
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("root disks %v, want %v", got, want)
	}
	keys, err := w.host.Hypervisor().TPMKeys(ctx)
	must(err)
	if slices.Sort(keys); !slices.Equal(keys, want) {
		t.Errorf("TPM keys %v, want %v", keys, want)
	}
	ifaces, err := w.host.Network().Interfaces(ctx)
	must(err)
	got = nil
	for _, i := range ifaces {
		got = append(got, i.MachineUID)
	}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("interfaces of %v, want %v", got, want)
	}
	vols, err := w.host.Storage().Volumes(ctx)
	must(err)
	got = nil
	for _, v := range vols {
		got = append(got, v.DiskUID)
	}
	if slices.Sort(got); !slices.Equal(got, []string{"late-disk", "moving-disk"}) {
		t.Errorf("volumes of %v, want the moved disks'", got)
	}
	shareVols, err := w.host.Storage().ShareVolumes(ctx)
	must(err)
	got = nil
	for _, v := range shareVols {
		got = append(got, v.ShareUID)
	}
	if slices.Sort(got); !slices.Equal(got, []string{"late-share", "moving-share"}) {
		t.Errorf("share volumes of %v, want the moved shares'", got)
	}
	if v, ok := w.a.credits.view("ghost", creditPoll); ok {
		t.Errorf("the ledger of a machine gone is kept: %+v", v)
	}
}

// TestASweepKeepsTheBaseOfADiskStillToBeMade: a disk not made yet keeps
// the base of the image it is to be made from, gone or being deleted,
// whether bound here, bound nowhere, or bound here only after the sweep
// read what is bound to the node, though it moves between two pages of a
// list of disks (which the sweep no longer reads); and so does a disk
// admitted after that read, from a custom image deleted then. A base
// nothing uses goes.
func TestASweepKeepsTheBaseOfADiskStillToBeMade(t *testing.T) {
	for _, c := range []struct {
		name string
		// custom says the disk was admitted from a custom image, gone,
		// not from a catalogue image being deleted.
		custom bool
		node   string
		// bindAfterRead binds the disk here once the sweep has read what
		// is bound to the node.
		bindAfterRead bool
		// admitAfterRead stores the disk, and deletes its custom image,
		// once the sweep has read what is bound to the node.
		admitAfterRead bool
	}{
		{"custom image, bound nowhere", true, "", false, false},
		{"custom image, bound here after the read", true, "", true, false},
		{"custom image, bound here", true, apiservertest.Node, false, false},
		{"custom image, admitted after the read", true, "", false, true},
		{"catalogue image, bound here", false, apiservertest.Node, false, false},
		{"catalogue image, bound nowhere", false, "", false, false},
		{"catalogue image, bound here after the read", false, "", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newMoveWorld(t, clockwork.NewRealClock())
			ctx := t.Context()
			w.fillPages()
			disk := &storagev1alpha1.Disk{
				Metadata: &metav1.ObjectMeta{Project: "zz", Name: "pending", Uid: "pending"},
				Status:   &storagev1alpha1.DiskStatus{Node: c.node},
			}
			base := "sha256:bb"
			if c.custom {
				base = driver.CustomImageBase("ci-uid")
				disk.Metadata.Annotations = map[string]string{computeapi.CustomImageOf: "ci-uid"}
				disk.Spec = &storagev1alpha1.DiskSpec{Size: "1Gi", Source: &storagev1alpha1.DiskSource{Source: &storagev1alpha1.DiskSource_Image{Image: &storagev1alpha1.ImageSource{Project: "zz", Name: "captured"}}}}
			} else {
				w.put(registry.Image, "", "old", &storagev1alpha1.Image{
					Metadata: &metav1.ObjectMeta{Name: "old", Uid: "old-image", DeleteTime: timestamppb.Now()}, Spec: &storagev1alpha1.ImageSpec{Sha256: "bb"}})
				disk.Spec = &storagev1alpha1.DiskSpec{Size: "1Gi", Source: &storagev1alpha1.DiskSource{Source: &storagev1alpha1.DiskSource_Image{Image: &storagev1alpha1.ImageSource{Name: "old"}}}}
			}
			if c.admitAfterRead {
				w.put(registry.CustomImage, "zz", "captured", &storagev1alpha1.CustomImage{Metadata: &metav1.ObjectMeta{Project: "zz", Name: "captured", Uid: "ci-uid"}})
			} else {
				w.put(registry.Disk, "zz", "pending", disk)
			}
			for _, b := range []string{base, "sha256:unused"} {
				if err := w.host.Storage().EnsureImageBase(ctx, b, 1<<20, func(string) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			read := false
			w.hooks.then[nodev1connect.NodeInventoryServiceGetNodeInventoryProcedure] = func() {
				read = true
				if c.admitAfterRead {
					w.put(registry.Disk, "zz", "pending", disk)
					if _, _, err := w.env.Store.Delete(ctx, store.Key{Kind: registry.CustomImage.Kind, Project: "zz", Name: "captured"}, 0); err != nil {
						t.Fatal(err)
					}
				}
				if c.bindAfterRead {
					w.update(registry.Disk, "zz", "pending", func(m proto.Message) {
						m.(*storagev1alpha1.Disk).Status.Node = apiservertest.Node
					})
				}
			}
			w.hooks.then[storagev1alpha1connect.DiskServiceListDisksProcedure] = func() { w.move(registry.Disk, "zz", "aa", "pending") }
			if err := w.a.sweep(ctx); err != nil {
				t.Fatal(err)
			}
			if !read {
				t.Fatal("the sweep did not read what is bound to the node")
			}
			bases, err := w.host.Storage().ImageBases(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(bases, []string{base}) {
				t.Errorf("image bases %v, want the disk's, %s, alone", bases, base)
			}
		})
	}
}

// movingBurstable is a stopped burstable machine on the node, granted
// launch credits and with none written yet.
func movingBurstable(project, name, uid string) *computev1alpha1.Machine {
	return &computev1alpha1.Machine{
		Metadata: &metav1.ObjectMeta{Project: project, Name: name, Uid: uid},
		Spec: &computev1alpha1.MachineSpec{
			Node:      apiservertest.Node,
			Resources: &computev1alpha1.Resources{Cpu: "2", Memory: "1Gi", CpuBaseline: 20},
			RunState:  computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED,
			CpuLaunch: granted,
		},
	}
}

func (w *moveWorld) machine(project, name string) *computev1alpha1.Machine {
	w.t.Helper()
	m, err := w.a.getMachine(w.t.Context(), controller.Key{Project: project, Name: name})
	if err != nil {
		w.t.Fatal(err)
	}
	return m
}

// TestACreditLedgerFollowsItsMachineAcrossAMove: a machine moved to
// another project with launch credits not written yet keeps its ledger,
// whichever of its keys is reconciled first, and its balance is written at
// its new key, as of when the ledger was made.
func TestACreditLedgerFollowsItsMachineAcrossAMove(t *testing.T) {
	for _, oldFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("old key first %t", oldFirst), func(t *testing.T) {
			clock := clockwork.NewFakeClockAt(creditT0)
			w := newMoveWorld(t, clock)
			ctx := t.Context()
			w.put(registry.Machine, "zz", "burst", movingBurstable("zz", "burst", "burst-uid"))
			oldKey, newKey := controller.Key{Project: "zz", Name: "burst"}, controller.Key{Project: "aa", Name: "burst"}
			if err := w.a.reconcileMachine(ctx, oldKey); err != nil {
				t.Fatal(err)
			}
			if v, ok := w.a.credits.view("burst-uid", creditPoll); !ok || v.balance <= 0 {
				t.Fatalf("before the move the ledger is %+v %t, want launch credits", v, ok)
			}
			w.move(registry.Machine, "zz", "aa", "burst")
			clock.Advance(time.Hour)
			keys := []controller.Key{oldKey, newKey}
			if !oldFirst {
				keys = []controller.Key{newKey, oldKey}
			}
			for _, k := range keys {
				if err := w.a.reconcileMachine(ctx, k); err != nil {
					t.Fatalf("reconciling %v: %v", k, err)
				}
			}
			w.a.writeCredits(ctx, time.Hour)
			st := w.machine("aa", "burst").GetStatus().GetCpuCredits()
			if st == nil || st.GetBalance() <= 0 || !st.GetAsOf().AsTime().Equal(creditT0) {
				t.Errorf("the moved machine's credits are %v, want its launch credits as of %v", st, creditT0)
			}
		})
	}
}

// TestACreditLedgerGoesWithItsMachine: a machine's ledger is dropped when
// a reconcile of its key finds the machine deleted, or placed on another
// node, neither of which leaves it on this one.
func TestACreditLedgerGoesWithItsMachine(t *testing.T) {
	for _, c := range []struct {
		name string
		gone func(w *moveWorld)
	}{
		{"deleted", func(w *moveWorld) {
			if _, _, err := w.env.Store.Delete(w.t.Context(), store.Key{Kind: registry.Machine.Kind, Project: "zz", Name: "burst"}, 0); err != nil {
				w.t.Fatal(err)
			}
		}},
		{"placed on another node", func(w *moveWorld) {
			w.update(registry.Machine, "zz", "burst", func(m proto.Message) { m.(*computev1alpha1.Machine).Spec.Node = "n2" })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newMoveWorld(t, clockwork.NewFakeClockAt(creditT0))
			ctx := t.Context()
			w.put(registry.Machine, "zz", "burst", movingBurstable("zz", "burst", "burst-uid"))
			key := controller.Key{Project: "zz", Name: "burst"}
			if err := w.a.reconcileMachine(ctx, key); err != nil {
				t.Fatal(err)
			}
			if _, ok := w.a.credits.view("burst-uid", creditPoll); !ok {
				t.Fatal("the machine has no ledger")
			}
			c.gone(w)
			if err := w.a.reconcileMachine(ctx, key); err != nil {
				t.Fatal(err)
			}
			if v, ok := w.a.credits.view("burst-uid", creditPoll); ok {
				t.Errorf("the ledger of a machine %s is kept: %+v", c.name, v)
			}
		})
	}
}

// flakyNetwork fails the next fails EnsureInterface calls.
type flakyNetwork struct {
	driver.Network
	fails int
}

func (f *flakyNetwork) EnsureInterface(ctx context.Context, i driver.Interface) (driver.Interface, error) {
	if f.fails > 0 {
		f.fails--
		return driver.Interface{}, fmt.Errorf("machine %s's %s: the tap could not be made", i.MachineUID, i.Name)
	}
	return f.Network.EnsureInterface(ctx, i)
}

// TestAStoppedMachineLeavesNetworksItLeft: a stopped machine gives up each
// interface on a network its spec no longer puts it on: moved to another
// project, once its new key is reconciled; with an interface moved to
// another network; with a network that no longer exists. What it keeps it
// keeps as it was, MAC, IPv6 and all, and one on its own networks keeps
// everything, as a stop does. The API failing to say which network is which
// leaves its interfaces alone, and a tap it keeps that could not be made
// again is made by the next reconcile.
func TestAStoppedMachineLeavesNetworksItLeft(t *testing.T) {
	w := newMoveWorld(t, clockwork.NewRealClock())
	ctx := t.Context()
	prefix := netip.MustParsePrefix("2001:db8:0:1::/64")
	w.host.SetIPv6Prefix(prefix)
	w.a.cfg.IPv6Prefix = prefix
	nets := map[string]string{"zz/default": "net-zz", "aa/default": "net-aa", "aa/lan": "net-aa-lan"}
	for key, uid := range nets {
		project, name, _ := strings.Cut(key, "/")
		w.put(registry.Network, project, name, &networkv1alpha1.Network{
			Metadata: &metav1.ObjectMeta{Project: project, Name: name, Uid: uid},
			Spec:     &networkv1alpha1.NetworkSpec{Ipv4Cidr: "10.0.0.0/24"},
		})
		if err := w.host.Network().EnsureNetwork(ctx, driver.NetworkSpec{UID: uid, CIDR: netip.MustParsePrefix("10.0.0.0/24"),
			Transit: netip.MustParsePrefix("100.64.0.0/31")}); err != nil {
			t.Fatal(err)
		}
	}
	stopped := func(project, name string, nics ...*computev1alpha1.MachineInterface) {
		w.put(registry.Machine, project, name, &computev1alpha1.Machine{
			Metadata: &metav1.ObjectMeta{Project: project, Name: name, Uid: name},
			Spec: &computev1alpha1.MachineSpec{
				Node:       apiservertest.Node,
				RunState:   computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED,
				Interfaces: nics,
			},
		})
	}
	nic := func(name, network, addr, v6 string) *computev1alpha1.MachineInterface {
		n := &computev1alpha1.MachineInterface{Name: name, Network: network, Ipv4: addr}
		if v6 != "" {
			n.Ipv6 = v6 + "/128"
		}
		return n
	}
	// held puts an interface of machine uid on the host, as its last run
	// left it, and returns it as the agent asked for it.
	held := func(uid, name, network, addr, v6 string, server bool) driver.Interface {
		t.Helper()
		i := driver.Interface{
			MachineUID: uid, Name: name, NetworkUID: network, MAC: mac(uid, name),
			Address: netip.MustParsePrefix(addr), Gateway: netip.MustParseAddr("10.0.0.1"), FileShareServer: server,
		}
		if v6 != "" {
			i.IPv6 = netip.MustParseAddr(v6)
		}
		if _, err := w.host.Network().EnsureInterface(ctx, i); err != nil {
			t.Fatal(err)
		}
		return i
	}
	reconcile := func(project, name string) error {
		return w.a.reconcileMachine(ctx, controller.Key{Project: project, Name: name})
	}
	// onHost checks the host holds exactly want, every field but the
	// driver's device as asked.
	onHost := func(when string, want ...driver.Interface) {
		t.Helper()
		ifaces, err := w.host.Network().Interfaces(ctx)
		if err != nil {
			t.Fatal(err)
		}
		key := func(i driver.Interface) string { return i.MachineUID + "/" + i.Name }
		got := map[string]driver.Interface{}
		for _, i := range ifaces {
			i.Device = ""
			got[key(i)] = i
		}
		ok := len(got) == len(want)
		for _, i := range want {
			ok = ok && got[key(i)] == i
		}
		if !ok {
			t.Errorf("%s, the host holds %+v, want %+v", when, got, want)
		}
	}

	stopped("zz", "moved", nic("eth0", "default", "10.0.0.2/24", "2001:db8:0:1::2"))
	held("moved", "eth0", "net-zz", "10.0.0.2/24", "2001:db8:0:1::2", false)
	stopped("aa", "rewired", nic("eth0", "lan", "10.0.0.4/24", "2001:db8:0:1::4"), nic("eth1", "default", "10.0.0.5/24", ""))
	rewired := held("rewired", "eth0", "net-aa-lan", "10.0.0.4/24", "2001:db8:0:1::4", true)
	held("rewired", "eth1", "net-zz", "10.0.0.5/24", "", false)
	stopped("zz", "stays", nic("eth0", "default", "10.0.0.6/24", "2001:db8:0:1::6"))
	stays := held("stays", "eth0", "net-zz", "10.0.0.6/24", "2001:db8:0:1::6", false)
	stopped("aa", "orphan", nic("eth0", "nowhere", "10.0.0.7/24", ""))
	held("orphan", "eth0", "net-aa", "10.0.0.7/24", "", false)

	// The move, as MoveService writes it: its interface on the target's
	// default network, at an address of it, its IPv6 kept.
	w.move(registry.Machine, "zz", "aa", "moved")
	w.update(registry.Machine, "aa", "moved", func(m proto.Message) {
		m.(*computev1alpha1.Machine).Spec.Interfaces = []*computev1alpha1.MachineInterface{nic("eth0", "default", "10.0.0.3/24", "2001:db8:0:1::2")}
	})
	for _, k := range []string{"zz/moved", "aa/moved", "aa/rewired", "zz/stays", "aa/orphan"} {
		project, name, _ := strings.Cut(k, "/")
		if err := reconcile(project, name); err != nil {
			t.Fatalf("reconciling %s: %v", k, err)
		}
	}
	onHost("after the reconciles", rewired, stays)
	if m := w.machine("aa", "moved"); m.GetStatus().GetPhase() != computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED {
		t.Errorf("the moved machine is %v, want it stopped", m.GetStatus().GetPhase())
	}

	// The API not answering which network is which: nothing goes.
	stopped("aa", "unanswered", nic("eth0", "default", "10.0.0.8/24", ""))
	unanswered := held("unanswered", "eth0", "net-zz", "10.0.0.8/24", "", false)
	getNetwork := networkv1alpha1connect.NetworkServiceGetNetworkProcedure
	w.hooks.mu.Lock()
	w.hooks.fail[getNetwork] = true
	w.hooks.mu.Unlock()
	if err := reconcile("aa", "unanswered"); err == nil {
		t.Error("a reconcile that could not read the machine's networks succeeded")
	}
	onHost("with the API not answering", rewired, stays, unanswered)
	w.hooks.mu.Lock()
	delete(w.hooks.fail, getNetwork)
	w.hooks.mu.Unlock()
	if err := reconcile("aa", "unanswered"); err != nil {
		t.Fatal(err)
	}
	onHost("with the API back", rewired, stays)

	// A tap it keeps that could not be made again after the removal is
	// made by the next reconcile.
	stopped("aa", "retried", nic("eth0", "lan", "10.0.0.9/24", "2001:db8:0:1::9"), nic("eth1", "default", "10.0.0.10/24", ""))
	retried := held("retried", "eth0", "net-aa-lan", "10.0.0.9/24", "2001:db8:0:1::9", false)
	held("retried", "eth1", "net-zz", "10.0.0.10/24", "", false)
	real := w.a.cfg.Drivers.Network
	w.a.cfg.Drivers.Network = &flakyNetwork{Network: real, fails: 1}
	if err := reconcile("aa", "retried"); err == nil {
		t.Error("a reconcile whose tap could not be made succeeded")
	}
	w.a.cfg.Drivers.Network = real
	onHost("with the kept tap not made again", rewired, stays)
	if err := reconcile("aa", "retried"); err != nil {
		t.Fatal(err)
	}
	onHost("after the retry", rewired, stays, retried)
}

// TestAMovedServersNetworksAreFollowed: a file share's server, moved to
// another project, cuts what it cuts in its new project's networks once
// its new key is reconciled, though it does not run.
func TestAMovedServersNetworksAreFollowed(t *testing.T) {
	w := newMoveWorld(t, clockwork.NewRealClock())
	ctx := t.Context()
	srv := &computev1alpha1.Machine{
		Metadata: &metav1.ObjectMeta{Project: "zz", Name: "fs-data", Uid: "srv"},
		Spec: &computev1alpha1.MachineSpec{
			Node:     apiservertest.Node,
			RunState: computev1alpha1.MachineRunState_MACHINE_RUN_STATE_STOPPED,
			Boot: &computev1alpha1.MachineSpec_FileShareServer{FileShareServer: &computev1alpha1.FileShareServerBoot{
				FileShare: "data", Size: "1Gi",
			}},
			Interfaces: []*computev1alpha1.MachineInterface{{Name: "eth0", Network: "lan"}},
		},
	}
	w.put(registry.Machine, "zz", "fs-data", srv)
	// As its last run in its old project left it.
	w.a.revoking.on("srv", serverNets(srv), nil)
	w.move(registry.Machine, "zz", "aa", "fs-data")
	if err := w.a.reconcileMachine(ctx, controller.Key{Project: "aa", Name: "fs-data"}); err != nil {
		t.Fatal(err)
	}
	want := []controller.Key{{Project: "aa", Name: "lan"}}
	w.a.revoking.mu.Lock()
	got := w.a.revoking.nets["srv"]
	w.a.revoking.mu.Unlock()
	if !slices.Equal(got, want) {
		t.Errorf("the moved server's networks are %v, want %v", got, want)
	}
}
