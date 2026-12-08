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

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	networkv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/network/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/conditions"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
)

const (
	proxyARP    = networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_PROXY_ARP
	staticRoute = networkv1alpha1.Ipv4PoolAnnounce_IPV4_POOL_ANNOUNCE_STATIC_ROUTE
)

// ipv4Pool is a PROXY_ARP pool of cidrs on every node that lets tenant acme
// in.
func ipv4Pool(name string, cidrs ...string) *networkv1alpha1.IPv4Pool {
	return &networkv1alpha1.IPv4Pool{
		Metadata: &metav1.ObjectMeta{Name: name},
		Spec: &networkv1alpha1.IPv4PoolSpec{
			DisplayName: "Office LAN", Cidrs: cidrs, Announce: proxyARP, Tenants: []string{"acme"},
		},
	}
}

// routedNetwork is a ROUTED network of project web drawing cidr from pool.
func routedNetwork(name, pool, cidr string) *networkv1alpha1.Network {
	n := network(name, cidr)
	n.Spec.Routing = networkv1alpha1.NetworkRouting_NETWORK_ROUTING_ROUTED
	n.Spec.Ipv4Pool = pool
	return n
}

func applyPool(t *testing.T, s *Server, ctx context.Context, pool *networkv1alpha1.IPv4Pool) {
	t.Helper()
	if _, err := s.backend(registry.IPv4Pool).Apply(ctx, pool); err != nil {
		t.Fatalf("applying pool %s: %v", pool.GetMetadata().GetName(), err)
	}
}

// wantRefusal checks err's code, and that its message says what.
func wantRefusal(t *testing.T, err error, code connect.Code, says, what string) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Errorf("%s: got %v, want %s", what, err, code)
		return
	}
	if !strings.Contains(err.Error(), says) {
		t.Errorf("%s: %v does not say %q", what, err, says)
	}
}

func TestIPv4PoolAdmission(t *testing.T) {
	t.Parallel()
	s, system, _ := running(t)
	root := asRoot(t, s, system)
	b := s.backend(registry.IPv4Pool)
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/22", "192.168.50.0/24"))
	static := ipv4Pool("static", "198.51.100.0/24")
	static.Spec.Announce, static.Spec.Nodes = staticRoute, []string{"node-1"}
	applyPool(t, s, root, static)

	with := func(cidrs []string, edit func(*networkv1alpha1.IPv4PoolSpec)) *networkv1alpha1.IPv4Pool {
		p := ipv4Pool("p", cidrs...)
		if edit != nil {
			edit(p.Spec)
		}
		return p
	}
	one := []string{"172.30.0.0/24"}
	for what, p := range map[string]*networkv1alpha1.IPv4Pool{
		"no display name":           with(one, func(s *networkv1alpha1.IPv4PoolSpec) { s.DisplayName = " " }),
		"no range":                  with(nil, nil),
		"not a range":               with([]string{"bogus"}, nil),
		"an IPv6 range":             with([]string{"fd00::/64"}, nil),
		"host bits":                 with([]string{"172.30.0.1/24"}, nil),
		"a range wider than /8":     with([]string{"0.0.0.0/7"}, nil),
		"a range narrower than /29": with([]string{"172.30.0.0/30"}, nil),
		"this network":              with([]string{"0.1.0.0/16"}, nil),
		"the transit range":         with([]string{"100.64.4.0/24"}, nil),
		"around the transit range":  with([]string{"100.0.0.0/8"}, nil),
		"loopback":                  with([]string{"127.1.0.0/16"}, nil),
		"link-local":                with([]string{"169.254.169.0/24"}, nil),
		"multicast":                 with([]string{"224.0.0.0/24"}, nil),
		"reserved above multicast":  with([]string{"240.0.0.0/8"}, nil),
		"two ranges overlapping":    with([]string{"172.30.0.0/24", "172.30.0.128/25"}, nil),
		"no announce":               with(one, func(s *networkv1alpha1.IPv4PoolSpec) { s.Announce = 0 }),
		"a static route to no node": with(one, func(s *networkv1alpha1.IPv4PoolSpec) { s.Announce = staticRoute }),
		"a static route to two nodes": with(one, func(s *networkv1alpha1.IPv4PoolSpec) {
			s.Announce, s.Nodes = staticRoute, []string{"node-1", "node-2"}
		}),
		"a node not a name":    with(one, func(s *networkv1alpha1.IPv4PoolSpec) { s.Nodes = []string{"Node 1"} }),
		"a node named twice":   with(one, func(s *networkv1alpha1.IPv4PoolSpec) { s.Nodes = []string{"n", "n"} }),
		"a tenant named twice": with(one, func(s *networkv1alpha1.IPv4PoolSpec) { s.Tenants = []string{"acme", "acme"} }),
	} {
		_, err := b.Apply(root, p)
		wantCodeOf(t, err, connect.CodeInvalidArgument, what)
	}
	for what, p := range map[string]*networkv1alpha1.IPv4Pool{
		"a range inside another pool's": with([]string{"10.20.1.0/24"}, nil),
		"a range around another pool's": with([]string{"192.168.0.0/16"}, nil),
		"a tenant that does not exist":  with(one, func(s *networkv1alpha1.IPv4PoolSpec) { s.Tenants = []string{"nobody"} }),
	} {
		_, err := b.Apply(root, p)
		wantCodeOf(t, err, connect.CodeFailedPrecondition, what)
	}
	_, err := b.Apply(root, with([]string{"10.20.3.0/24"}, nil))
	wantRefusal(t, err, connect.CodeFailedPrecondition, `IPv4Pool "lan"`, "a range overlapping another pool's names it")
	// A pool may grow, and a public range is a company's to set aside.
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/21", "192.168.50.0/24", "203.0.113.0/29"))
}

// TestOnlyPlatformRootWritesIPv4Pools: a tenant's owner, whom a pool lets
// in, reads it and writes nothing of it; root writes it.
func TestOnlyPlatformRootWritesIPv4Pools(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	root := asRoot(t, s, system)
	b := s.backend(registry.IPv4Pool)
	_, err := b.Apply(user, ipv4Pool("mine", "10.20.0.0/22"))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a tenant owner making a pool")
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/22"))
	if _, err := b.Get(user, resource.Key{Name: "lan"}); err != nil {
		t.Errorf("the owner of a tenant the pool lets in reading it: %v", err)
	}
	_, err = b.Apply(user, ipv4Pool("lan", "10.20.0.0/21"))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a tenant owner growing a pool it reads")
	_, err = b.Delete(user, resource.Key{Name: "lan"}, nil)
	wantCodeOf(t, err, connect.CodePermissionDenied, "a tenant owner deleting a pool it reads")
	_, err = b.UpdateStatus(user, resource.Key{Name: "lan"}, &networkv1alpha1.IPv4PoolStatus{FreeAddresses: 1}, nil)
	wantCodeOf(t, err, connect.CodePermissionDenied, "a tenant owner writing a pool's status")
	if _, err := b.Delete(root, resource.Key{Name: "lan"}, nil); err != nil {
		t.Errorf("root deleting a pool nothing uses: %v", err)
	}
}

// TestIPv4PoolReaders: a pool is read by the people of the tenants it
// lists, anywhere in them, and by root and every node. Of the tenants it
// lists, each reader sees those it reads the pool through, so a person of
// two sees which of theirs it serves; root and the nodes see them all.
func TestIPv4PoolReaders(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	root := asRoot(t, s, system)
	bob := otherTenant(t, s)
	bind := func(email, name, role string, scope *iamv1alpha1.BindingScope) context.Context {
		t.Helper()
		if _, err := s.backend(registry.RoleBinding).Apply(system, &iamv1alpha1.RoleBinding{
			Metadata: &metav1.ObjectMeta{Name: name},
			Spec: &iamv1alpha1.RoleBindingSpec{
				Subject: &iamv1alpha1.Subject{Subject: &iamv1alpha1.Subject_User{User: email}},
				Role:    role,
				Scope:   scope,
			},
		}); err != nil {
			t.Fatal(err)
		}
		return auth.WithPrincipal(system, auth.Principal{Type: auth.User, ID: email})
	}
	web := &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Project{Project: "web"}}
	addMember(t, s, "viewer@example.com")
	viewer := bind("viewer@example.com", "web-viewer", "project.viewer", web)
	addMember(t, s, "dual@example.com")
	bind("dual@example.com", "web-dual", "project.viewer", web)
	dual := bind("dual@example.com", "other-dual", "tenant.viewer", &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Tenant{Tenant: "other"}})
	// A tenant none of them is in.
	if _, err := s.backend(registry.Tenant).Apply(system, &tenancyv1alpha1.Tenant{Metadata: &metav1.ObjectMeta{Name: "third"}}); err != nil {
		t.Fatal(err)
	}
	both := ipv4Pool("both", "10.20.0.0/22")
	both.Spec.Tenants = []string{"acme", "other", "third"}
	applyPool(t, s, root, both)
	theirs := ipv4Pool("theirs", "10.30.0.0/22")
	theirs.Spec.Tenants = []string{"other", "third"}
	applyPool(t, s, root, theirs)
	applyPool(t, s, root, &networkv1alpha1.IPv4Pool{
		Metadata: &metav1.ObjectMeta{Name: "roots"},
		Spec:     &networkv1alpha1.IPv4PoolSpec{DisplayName: "Lab", Cidrs: []string{"10.40.0.0/22"}, Announce: proxyARP},
	})
	b := s.backend(registry.IPv4Pool)
	list := func(ctx context.Context) map[string][]string {
		t.Helper()
		res, err := b.List(ctx, resource.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		for _, o := range res.Items {
			p := o.(*networkv1alpha1.IPv4Pool)
			out[p.GetMetadata().GetName()] = p.GetSpec().GetTenants()
		}
		return out
	}
	all := map[string][]string{"both": {"acme", "other", "third"}, "theirs": {"other", "third"}, "roots": nil}
	for who, tt := range map[string]struct {
		ctx  context.Context
		want map[string][]string
	}{
		"acme's owner":                 {user, map[string][]string{"both": {"acme"}}},
		"a viewer of acme's web":       {viewer, map[string][]string{"both": {"acme"}}},
		"other's owner":                {bob, map[string][]string{"both": {"other"}, "theirs": {"other"}}},
		"a viewer of web and of other": {dual, map[string][]string{"both": {"acme", "other"}, "theirs": {"other"}}},
		"root":                         {root, all},
		"a node":                       {asNode(system, "node-1"), all},
	} {
		got := list(tt.ctx)
		if len(got) != len(tt.want) {
			t.Errorf("%s lists %v; want %v", who, got, tt.want)
			continue
		}
		for name, ts := range tt.want {
			if g, ok := got[name]; !ok || !slices.Equal(g, ts) {
				t.Errorf("%s reads pool %s with spec.tenants %v; want %v", who, name, g, ts)
			}
		}
	}
	got, err := b.Get(user, resource.Key{Name: "both"})
	if err != nil {
		t.Fatal(err)
	}
	if ts := got.(*networkv1alpha1.IPv4Pool).GetSpec().GetTenants(); !slices.Equal(ts, []string{"acme"}) {
		t.Errorf("acme's owner gets pool both with spec.tenants %v; want [acme]", ts)
	}
	// What one reader is answered changes nothing another reads.
	if got := list(root)["both"]; !slices.Equal(got, all["both"]) {
		t.Errorf("after others read it, root reads pool both with spec.tenants %v", got)
	}
	for _, name := range []string{"theirs", "roots", "nowhere"} {
		_, err := b.Get(user, resource.Key{Name: name})
		wantCodeOf(t, err, connect.CodePermissionDenied, "acme's owner getting pool "+name)
	}
	_, err = b.Apply(viewer, ipv4Pool("mine", "10.50.0.0/24"))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a viewer making a pool")

	// A watch sends what a list would, and with what a list holds: a change
	// to theirs is not acme's to see; one to both is, with acme alone of its
	// tenants.
	since, err := s.store.Revision(system)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(user, 10*time.Second)
	defer cancel()
	seen := make(chan *networkv1alpha1.IPv4Pool, 16)
	watched := make(chan error, 1)
	go func() {
		watched <- b.Watch(ctx, resource.WatchOptions{SinceRevision: since}, func(ev resource.Event) error {
			if ev.Object != nil {
				seen <- ev.Object.(*networkv1alpha1.IPv4Pool)
			}
			return nil
		})
	}()
	theirs.Metadata.Labels = map[string]string{"changed": "1"}
	applyPool(t, s, root, theirs)
	both.Metadata.Labels = map[string]string{"changed": "1"}
	applyPool(t, s, root, both)
	select {
	case p := <-seen:
		if p.GetMetadata().GetName() != "both" || !slices.Equal(p.GetSpec().GetTenants(), []string{"acme"}) {
			t.Errorf("acme's owner's watch sent pool %s with spec.tenants %v; want both, with [acme]",
				p.GetMetadata().GetName(), p.GetSpec().GetTenants())
		}
	case err := <-watched:
		t.Fatalf("the watch ended: %v", err)
	case <-ctx.Done():
		t.Fatal("acme's owner's watch sent nothing")
	}
	cancel()

	// Taking acme off the list takes its read.
	both.Spec.Tenants = []string{"other"}
	applyPool(t, s, root, both)
	if names := list(user); len(names) != 0 {
		t.Errorf("acme's owner, off every list, lists %v", names)
	}
}

func TestRoutedNetworkAdmission(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	root := asRoot(t, s, system)
	bob := otherTenant(t, s)
	b := s.backend(registry.Network)
	lan := ipv4Pool("lan", "10.20.0.0/16", "198.51.100.0/24")
	applyPool(t, s, root, lan)
	theirs := ipv4Pool("theirs", "10.30.0.0/16")
	theirs.Spec.Tenants = []string{"other"}
	applyPool(t, s, root, theirs)

	applyNet(t, s, user, routedNetwork("office", "lan", "10.20.1.0/24"))
	applyNet(t, s, user, routedNetwork("smallest", "lan", "198.51.100.8/29"))
	applyNet(t, s, user, routedNetwork("wide", "lan", "10.20.128.0/17"))
	applyNet(t, s, user, routedNetwork("public", "lan", "198.51.100.64/26"))
	// NAT networks keep their rules, and may overlap a routed one.
	applyNet(t, s, user, network("private", "10.20.1.0/24"))

	for what, n := range map[string]*networkv1alpha1.Network{
		"no pool":                     routedNetwork("n", "", "10.20.2.0/24"),
		"a pool not a name":           routedNetwork("n", "Lan", "10.20.2.0/24"),
		"a range outside the pool":    routedNetwork("n", "lan", "10.21.0.0/24"),
		"a range around the pool's":   routedNetwork("n", "lan", "198.51.100.0/23"),
		"a range narrower than /29":   routedNetwork("n", "lan", "198.51.100.16/30"),
		"a range wider than /16":      routedNetwork("n", "lan", "10.20.0.0/15"),
		"the default network routed":  routedNetwork(computeapi.DefaultNetwork, "lan", DefaultNetworkCIDR),
		"a NAT network naming a pool": func() *networkv1alpha1.Network { n := network("n", "10.1.0.0/24"); n.Spec.Ipv4Pool = "lan"; return n }(),
		"an explicit NAT naming a pool": func() *networkv1alpha1.Network {
			n := routedNetwork("n", "lan", "10.1.0.0/24")
			n.Spec.Routing = networkv1alpha1.NetworkRouting_NETWORK_ROUTING_NAT
			return n
		}(),
		"a routing this apiserver lacks": func() *networkv1alpha1.Network { n := network("n", "10.1.0.0/24"); n.Spec.Routing = 7; return n }(),
	} {
		_, err := b.Apply(user, n)
		wantCodeOf(t, err, connect.CodeInvalidArgument, what)
	}
	_, err := b.Apply(user, routedNetwork("n", "lan", "10.20.1.128/25"))
	wantRefusal(t, err, connect.CodeFailedPrecondition, `"office"`, "a range inside another routed network of the project")
	_, err = b.Apply(user, routedNetwork("n", "lan", "10.20.0.0/23"))
	wantRefusal(t, err, connect.CodeFailedPrecondition, "overlaps", "a range around another routed network of the project")

	// Another tenant's project, once let in, draws from the same ranges.
	shop := func(n *networkv1alpha1.Network) *networkv1alpha1.Network { n.Metadata.Project = "shop"; return n }
	_, err = b.Apply(bob, shop(routedNetwork("office", "lan", "10.20.1.0/26")))
	wantRefusal(t, err, connect.CodePermissionDenied, `IPv4Pool "lan"`, "a tenant the pool does not let in")
	lan.Spec.Tenants = []string{"acme", "other"}
	applyPool(t, s, root, lan)
	_, err = b.Apply(bob, shop(routedNetwork("office", "lan", "10.20.1.0/26")))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || strings.Contains(err.Error(), "web") || strings.Contains(err.Error(), `"office"`) {
		t.Errorf("a range another tenant's routed network holds: got %v, want FailedPrecondition naming nothing of theirs", err)
	}
	applyNet(t, s, bob, shop(routedNetwork("office", "lan", "10.20.2.0/24")))

	// Whether a pool exists is not said to those it does not let in.
	_, err = b.Apply(user, routedNetwork("n", "theirs", "10.30.0.0/24"))
	wantRefusal(t, err, connect.CodePermissionDenied, `IPv4Pool "theirs"`, "a pool that lets another tenant in")
	_, err = b.Apply(user, routedNetwork("n", "nowhere", "10.40.0.0/24"))
	wantRefusal(t, err, connect.CodePermissionDenied, `IPv4Pool "nowhere"`, "a pool that does not exist")
	_, err = b.Apply(root, routedNetwork("n", "nowhere", "10.40.0.0/24"))
	wantRefusal(t, err, connect.CodeFailedPrecondition, "does not exist", "root naming a pool that does not exist")
	// Root draws from any pool, for any project.
	applyNet(t, s, root, routedNetwork("lab", "theirs", "10.30.0.0/24"))

	// Routing and pool never change.
	nat := network("office", "10.20.1.0/24")
	_, err = b.Apply(user, nat)
	wantCodeOf(t, err, connect.CodeInvalidArgument, "a routed network made NAT")
	moved := routedNetwork("office", "theirs", "10.20.1.0/24")
	_, err = b.Apply(user, moved)
	wantCodeOf(t, err, connect.CodeInvalidArgument, "a routed network's pool changed")

	// A tenant taken off a pool's list keeps its networks, and may still
	// change them, though it makes no new one.
	lan.Spec.Tenants = []string{"other"}
	applyPool(t, s, root, lan)
	labelled := routedNetwork("office", "lan", "10.20.1.0/24")
	labelled.Metadata.Labels = map[string]string{"team": "it"}
	if _, err := b.Apply(user, labelled); err != nil {
		t.Errorf("relabelling a routed network of a tenant taken off its pool's list: %v", err)
	}
	_, err = b.Apply(user, routedNetwork("more", "lan", "10.20.3.0/24"))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a new routed network of a tenant taken off the pool's list")
}

// TestAPoolInUseNeitherShrinksNorGoes: a pool keeps every range its routed
// networks hold, those being deleted included, and stays while any draws
// from it; the refusal names them.
func TestAPoolInUseNeitherShrinksNorGoes(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	root := asRoot(t, s, system)
	pools := s.backend(registry.IPv4Pool)
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/22", "10.30.0.0/24"))
	applyNet(t, s, user, routedNetwork("office", "lan", "10.20.1.0/24"))

	_, err := pools.Apply(root, ipv4Pool("lan", "10.20.0.0/24", "10.30.0.0/24"))
	wantRefusal(t, err, connect.CodeFailedPrecondition, "web/office", "shrinking a pool from under a routed network")
	_, err = pools.Apply(root, ipv4Pool("lan", "10.20.0.0/22"))
	if err != nil {
		t.Errorf("dropping a range no network holds: %v", err)
	}
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/23"))
	_, err = pools.Delete(root, resource.Key{Name: "lan"}, nil)
	wantRefusal(t, err, connect.CodeFailedPrecondition, "web/office", "deleting a pool in use")

	// A network being deleted, held by its finalizer, still holds its
	// range: no new one takes it, and the pool keeps it.
	if _, err := s.backend(registry.Network).Delete(user, resource.Key{Project: "web", Name: "office"}, nil); err != nil {
		t.Fatal(err)
	}
	if n := getNetwork(t, s, system, "office"); n.GetMetadata().GetDeleteTime() == nil {
		t.Fatal("the network went at once; this test needs it held")
	}
	_, err = s.backend(registry.Network).Apply(user, routedNetwork("again", "lan", "10.20.1.0/24"))
	wantCodeOf(t, err, connect.CodeFailedPrecondition, "a range a network being deleted holds")
	_, err = pools.Delete(root, resource.Key{Name: "lan"}, nil)
	wantRefusal(t, err, connect.CodeFailedPrecondition, "web/office", "deleting a pool a network being deleted draws from")

	if err := s.RemoveFinalizer(system, registry.Network, resource.Key{Project: "web", Name: "office"}, NetworkInUseFinalizer); err != nil {
		t.Fatal(err)
	}
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/24"))
	if _, err := pools.Delete(root, resource.Key{Name: "lan"}, nil); err != nil {
		t.Errorf("deleting a pool once its last network is gone: %v", err)
	}
	_, err = s.backend(registry.Network).Apply(root, routedNetwork("late", "lan", "10.20.0.0/24"))
	wantCodeOf(t, err, connect.CodeFailedPrecondition, "a routed network of a deleted pool")
}

// TestRoutedRangesRace: of routed networks made at once on one range, one
// is made; and a pool shrinking as a network is made on what it drops
// never leaves the network outside it.
func TestRoutedRangesRace(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	root := asRoot(t, s, system)
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/16"))
	const n = 10
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			// Ranges of different sizes over one address.
			_, errs[i] = s.backend(registry.Network).Apply(user, routedNetwork(fmt.Sprintf("n%d", i), "lan", fmt.Sprintf("10.20.0.0/%d", 20+i)))
		})
	}
	wg.Wait()
	made := 0
	for i, err := range errs {
		switch connect.CodeOf(err) {
		case connect.CodeFailedPrecondition:
		default:
			if err != nil {
				t.Errorf("n%d: %v", i, err)
				continue
			}
			made++
		}
	}
	if made != 1 {
		t.Errorf("%d routed networks were made on one address; want 1", made)
	}

	for i := range 10 {
		big := fmt.Sprintf("10.%d.0.0/23", 100+i)
		pool := fmt.Sprintf("p%d", i)
		applyPool(t, s, root, &networkv1alpha1.IPv4Pool{
			Metadata: &metav1.ObjectMeta{Name: pool},
			Spec:     &networkv1alpha1.IPv4PoolSpec{DisplayName: "P", Cidrs: []string{big}, Announce: proxyARP, Tenants: []string{"acme"}},
		})
		var netErr, poolErr error
		wg.Go(func() {
			_, netErr = s.backend(registry.Network).Apply(user, routedNetwork("late-"+pool, pool, fmt.Sprintf("10.%d.1.0/24", 100+i)))
		})
		wg.Go(func() {
			_, poolErr = s.backend(registry.IPv4Pool).Apply(root, &networkv1alpha1.IPv4Pool{
				Metadata: &metav1.ObjectMeta{Name: pool},
				Spec:     &networkv1alpha1.IPv4PoolSpec{DisplayName: "P", Cidrs: []string{fmt.Sprintf("10.%d.0.0/24", 100+i)}, Announce: proxyARP, Tenants: []string{"acme"}},
			})
		})
		wg.Wait()
		if netErr == nil && poolErr == nil {
			t.Errorf("pool %s shrank from under a routed network made at once", pool)
		}
		if netErr != nil && poolErr != nil {
			t.Errorf("pool %s: both refused: %v; %v", pool, netErr, poolErr)
		}
	}
}

func TestIPv4PoolStatusCountsItsNetworks(t *testing.T) {
	t.Parallel()
	s, system, user := controlled(t)
	root := asRoot(t, s, system)
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/22", "10.30.0.0/29"))
	key := resource.Key{Name: "lan"}
	counted := func(allocated []string, free int64) func(*networkv1alpha1.IPv4Pool) bool {
		return func(p *networkv1alpha1.IPv4Pool) bool {
			st := p.GetStatus()
			return slices.Equal(st.GetAllocated(), allocated) && st.GetFreeAddresses() == free &&
				conditions.IsTrue(st.GetConditions(), IPv4PoolReady) && st.GetObservedGeneration() == p.GetMetadata().GetGeneration()
		}
	}
	waitObject(t, s, system, registry.IPv4Pool, key, "an unused pool counted", counted(nil, 1024+8))
	applyNet(t, s, user, routedNetwork("b", "lan", "10.20.2.0/24"))
	applyNet(t, s, user, routedNetwork("a", "lan", "10.30.0.0/29"))
	applyNet(t, s, user, routedNetwork("c", "lan", "10.20.0.0/28"))
	applyNet(t, s, user, network("private", "10.20.1.0/24"))
	waitObject(t, s, system, registry.IPv4Pool, key, "three networks counted, in address order",
		counted([]string{"10.20.0.0/28", "10.20.2.0/24", "10.30.0.0/29"}, 1024+8-16-256-8))
	if _, err := s.backend(registry.Network).Delete(user, resource.Key{Project: "web", Name: "b"}, nil); err != nil {
		t.Fatal(err)
	}
	waitGone(t, s, system, registry.Network, "b")
	waitObject(t, s, system, registry.IPv4Pool, key, "a deleted network's range given back",
		counted([]string{"10.20.0.0/28", "10.30.0.0/29"}, 1024+8-16-8))
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/22", "10.30.0.0/29", "10.40.0.0/24"))
	waitObject(t, s, system, registry.IPv4Pool, key, "a grown pool counted",
		counted([]string{"10.20.0.0/28", "10.30.0.0/29"}, 1024+8+256-16-8))
	waitSettled(t, s)
	settled := mustGet[*networkv1alpha1.IPv4Pool](t, s, system, registry.IPv4Pool, key).GetMetadata().GetResourceVersion()
	applyNet(t, s, user, network("other", "10.9.0.0/24"))
	waitSettled(t, s)
	if now := mustGet[*networkv1alpha1.IPv4Pool](t, s, system, registry.IPv4Pool, key).GetMetadata().GetResourceVersion(); now != settled {
		t.Errorf("a settled pool was written again: at %d, then at %d", settled, now)
	}
}

// onRouted is a container of memMiB on network alone.
func onRouted(name, network string, memMiB int64) *computev1alpha1.Container {
	c := sized(name, memMiB)
	c.Spec.Interfaces = []*computev1alpha1.NetworkInterface{{Network: network}}
	return c
}

// TestRoutedMachinesRunOnThePoolsNodes: a machine on a routed network runs
// only on a node its pool names, however much room another has, and waits,
// saying why, while none fits.
func TestRoutedMachinesRunOnThePoolsNodes(t *testing.T) {
	t.Parallel()
	s, system, user := controlled(t, "big", "small", "third")
	root := asRoot(t, s, system)
	nodeWithRoom(t, s, system, "big", 8192)
	nodeWithRoom(t, s, system, "small", 2048)
	nodeWithRoom(t, s, system, "third", 1024)
	static := ipv4Pool("office", "10.20.0.0/22")
	static.Spec.Announce, static.Spec.Nodes = staticRoute, []string{"small"}
	applyPool(t, s, root, static)
	applyPool(t, s, root, ipv4Pool("everywhere", "10.30.0.0/22"))
	applyNet(t, s, user, routedNetwork("office", "office", "10.20.0.0/24"))
	applyNet(t, s, user, routedNetwork("lan", "everywhere", "10.30.0.0/24"))

	applyCtr(t, s, user, onRouted("routed", "office", 512))
	waitMachine(t, s, system, "ct-routed", "placed on its pool's node", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "small"
	})
	applyCtr(t, s, user, onRouted("anywhere", "lan", 512))
	waitMachine(t, s, system, "ct-anywhere", "placed where most room is, its pool naming no node", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "big"
	})
	applyCtr(t, s, user, ctr("private"))
	waitMachine(t, s, system, "ct-private", "placed where most room is", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "big"
	})

	// small has 1536Mi left: what does not fit there waits, though big has
	// room. It is on a pool of its own, which no placed machine holds to
	// its node.
	moving := ipv4Pool("moving", "10.40.0.0/24")
	moving.Spec.Announce, moving.Spec.Nodes = staticRoute, []string{"small"}
	applyPool(t, s, root, moving)
	applyNet(t, s, user, routedNetwork("moving", "moving", "10.40.0.0/24"))
	applyCtr(t, s, user, onRouted("large", "moving", 2048))
	m := waitMachine(t, s, system, "ct-large", "told no node of its pool has room", func(m *computev1alpha1.Machine) bool {
		return scheduled(m).GetStatus() == metav1.ConditionStatus_CONDITION_STATUS_FALSE
	})
	if msg := scheduled(m).GetMessage(); !strings.Contains(msg, "IPv4Pool moving") || !strings.Contains(msg, "small") {
		t.Errorf("Scheduled says %q; want it to name the pool and its node", msg)
	}

	// The pool moved to a node that is not registered: nothing fits.
	moving.Spec.Nodes = []string{"gone"}
	applyPool(t, s, root, moving)
	waitMachine(t, s, system, "ct-large", "told its pool's node is not registered", func(m *computev1alpha1.Machine) bool {
		msg := scheduled(m).GetMessage()
		return strings.Contains(msg, "IPv4Pool moving") && strings.Contains(msg, "not registered")
	})
	// And to big, where it fits: the machine waiting goes there.
	moving.Spec.Nodes = []string{"big"}
	applyPool(t, s, root, moving)
	waitMachine(t, s, system, "ct-large", "placed once its pool names a node with room", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "big" && scheduled(m).GetStatus() == metav1.ConditionStatus_CONDITION_STATUS_TRUE
	})

	// Two pools of no node in common leave nowhere.
	for pool, node := range map[string]string{"third-only": "third", "small-only": "small"} {
		p := ipv4Pool(pool, map[string]string{"third-only": "10.50.0.0/24", "small-only": "10.60.0.0/24"}[pool])
		p.Spec.Nodes = []string{node}
		applyPool(t, s, root, p)
		applyNet(t, s, user, routedNetwork(pool, pool, p.Spec.Cidrs[0]))
	}
	both := sized("both", 256)
	both.Spec.Interfaces = []*computev1alpha1.NetworkInterface{{Network: "third-only"}, {Network: "small-only"}}
	applyCtr(t, s, user, both)
	waitMachine(t, s, system, "ct-both", "told its pools share no node", func(m *computev1alpha1.Machine) bool {
		msg := scheduled(m).GetMessage()
		return scheduled(m).GetStatus() == metav1.ConditionStatus_CONDITION_STATUS_FALSE &&
			strings.Contains(msg, "third-only") && strings.Contains(msg, "small-only") && strings.Contains(msg, "none in common")
	})
}

// TestRoutedNodesOfAPoolGone: where a machine may run when its routed
// network's pool is gone, which admission never lets happen while the
// network is there, so the test removes the pool from the store itself.
func TestRoutedNodesOfAPoolGone(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	root := asRoot(t, s, system)
	applyPool(t, s, root, ipv4Pool("lan", "10.20.0.0/22"))
	applyNet(t, s, user, routedNetwork("office", "lan", "10.20.0.0/24"))
	r, why, err := s.routedNodes(system, "web", []string{"office", computeapi.DefaultNetwork})
	if err != nil || why != "" || r != nil {
		t.Errorf("a PROXY_ARP pool naming no node restricts nothing: got %v, %q, %v", r, why, err)
	}
	if _, _, err := s.store.Delete(system, s.backend(registry.IPv4Pool).storeKey(resource.Key{Name: "lan"}), 0); err != nil {
		t.Fatal(err)
	}
	_, why, err = s.routedNodes(system, "web", []string{"office"})
	if err != nil || !strings.Contains(why, "IPv4Pool lan, which does not exist") {
		t.Errorf("a machine of a pool gone: got %q, %v", why, err)
	}
}

// TestAPoolKeepsTheNodesItsMachinesRunOn: a pool's nodes may not leave out
// the node of a placed machine on one of its routed networks, naming the
// machine and its node; naming no node, or more, is fine.
func TestAPoolKeepsTheNodesItsMachinesRunOn(t *testing.T) {
	t.Parallel()
	s, system, user := controlled(t, "big", "small")
	root := asRoot(t, s, system)
	nodeWithRoom(t, s, system, "big", 8192)
	nodeWithRoom(t, s, system, "small", 2048)
	lan := ipv4Pool("lan", "10.20.0.0/22")
	applyPool(t, s, root, lan)
	applyNet(t, s, user, routedNetwork("office", "lan", "10.20.0.0/24"))
	applyCtr(t, s, user, onRouted("api", "office", 512))
	waitMachine(t, s, system, "ct-api", "placed where most room is, its pool naming no node", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "big"
	})
	pools := s.backend(registry.IPv4Pool)

	lan.Spec.Nodes = []string{"small"}
	_, err := pools.Apply(root, lan)
	wantRefusal(t, err, connect.CodeFailedPrecondition, "web/Container/api on node big", "a pool naming nodes that leave out a machine's")
	lan.Spec.Nodes = []string{"big", "small"}
	applyPool(t, s, root, lan)
	lan.Spec.Nodes = []string{"small"}
	_, err = pools.Apply(root, lan)
	wantRefusal(t, err, connect.CodeFailedPrecondition, "web/Container/api on node big", "a pool dropping a machine's node")
	static := ipv4Pool("lan", "10.20.0.0/22")
	static.Spec.Announce, static.Spec.Nodes = staticRoute, []string{"small"}
	_, err = pools.Apply(root, static)
	wantRefusal(t, err, connect.CodeFailedPrecondition, "web/Container/api on node big", "a pool made a static route to another node")
	lan.Spec.Nodes = []string{"big"}
	applyPool(t, s, root, lan)
	lan.Spec.Nodes = nil
	applyPool(t, s, root, lan)

	// A machine being deleted is on its node until the node lets it go;
	// once it is gone, the pool may leave its node.
	if _, err := s.backend(registry.Container).Delete(user, resource.Key{Project: "web", Name: "api"}, nil); err != nil {
		t.Fatal(err)
	}
	m := waitMachine(t, s, system, "ct-api", "marked for deletion", func(m *computev1alpha1.Machine) bool {
		return m.GetMetadata().GetDeleteTime() != nil
	})
	lan.Spec.Nodes = []string{"small"}
	_, err = pools.Apply(root, lan)
	wantRefusal(t, err, connect.CodeFailedPrecondition, "web/Container/api on node big", "a pool dropping the node of a machine being deleted")
	reportMachine(t, s, system, m, computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, m.GetMetadata().GetGeneration(),
		&metav1.Condition{Type: MachineReleased, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: "Cleaned"})
	waitGone(t, s, system, registry.Machine, "ct-api")
	applyPool(t, s, root, lan)
}

// TestAPlacedMachineJoinsOnlyARoutedNetworkOnItsNode: a placed machine
// joining a routed network whose pool leaves out its node is refused, as a
// placed container naming a disk on another node is, and its container
// says so, naming the pool and the node.
func TestAPlacedMachineJoinsOnlyARoutedNetworkOnItsNode(t *testing.T) {
	t.Parallel()
	s, system, user := controlled(t, "big", "small")
	root := asRoot(t, s, system)
	nodeWithRoom(t, s, system, "big", 8192)
	nodeWithRoom(t, s, system, "small", 2048)
	static := ipv4Pool("office", "10.20.0.0/22")
	static.Spec.Announce, static.Spec.Nodes = staticRoute, []string{"small"}
	applyPool(t, s, root, static)
	applyPool(t, s, root, ipv4Pool("everywhere", "10.30.0.0/22"))
	applyNet(t, s, user, routedNetwork("office", "office", "10.20.0.0/24"))
	applyNet(t, s, user, routedNetwork("lan", "everywhere", "10.30.0.0/24"))
	applyCtr(t, s, user, sized("api", 512))
	waitMachine(t, s, system, "ct-api", "placed where most room is", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "big"
	})

	joins := func(networks ...string) *computev1alpha1.Container {
		c := sized("api", 512)
		for _, n := range networks {
			c.Spec.Interfaces = append(c.Spec.Interfaces, &computev1alpha1.NetworkInterface{Network: n})
		}
		return c
	}
	applyCtr(t, s, user, joins(computeapi.DefaultNetwork, "office"))
	c := waitContainer(t, s, system, "api", "refused its machine", func(c *computev1alpha1.Container) bool {
		return containerReady(c).GetReason() == "MachineRefused"
	})
	if msg := containerReady(c).GetMessage(); !strings.Contains(msg, "node big") || !strings.Contains(msg, "IPv4Pool office") {
		t.Errorf("Ready says %q; want it to name the node and the pool", msg)
	}
	if m := getMachine(t, s, system, resource.Key{Project: "web", Name: "ct-api"}); slices.Contains(machineNetworks(m.GetSpec()), "office") {
		t.Errorf("the machine joined network office on node %s", m.GetSpec().GetNode())
	}
	// A pool naming no node takes it wherever it is.
	applyCtr(t, s, user, joins(computeapi.DefaultNetwork, "lan"))
	waitMachine(t, s, system, "ct-api", "on network lan", func(m *computev1alpha1.Machine) bool {
		return slices.Contains(machineNetworks(m.GetSpec()), "lan") && m.GetSpec().GetNode() == "big"
	})
}

// TestPoolNodesRacePlacements: a pool leaving out a node as a machine of
// its network is placed there never lets both through.
func TestPoolNodesRacePlacements(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	root := asRoot(t, s, system)
	for i := range 10 {
		pool, net := fmt.Sprintf("p%d", i), fmt.Sprintf("n%d", i)
		p := ipv4Pool(pool, fmt.Sprintf("10.%d.0.0/24", 100+i))
		applyPool(t, s, root, p)
		applyNet(t, s, user, routedNetwork(net, pool, fmt.Sprintf("10.%d.0.0/24", 100+i)))
		c := onRouted(fmt.Sprintf("c%d", i), net, 512)
		applyCtr(t, s, user, c)
		c = waitContainer(t, s, system, c.GetMetadata().GetName(), "stored", func(*computev1alpha1.Container) bool { return true })
		m, err := s.ensureMachine(system, c, nil)
		if err != nil {
			t.Fatal(err)
		}
		placed := proto.Clone(m).(*computev1alpha1.Machine)
		placed.Spec.Node = "a"
		p.Spec.Nodes = []string{"b"}
		var wg sync.WaitGroup
		var placeErr, poolErr error
		wg.Go(func() { _, placeErr = s.backend(registry.Machine).Apply(system, placed) })
		wg.Go(func() { _, poolErr = s.backend(registry.IPv4Pool).Apply(root, p) })
		wg.Wait()
		if placeErr == nil && poolErr == nil {
			t.Errorf("pool %s left out node a as a machine of its network was placed there", pool)
		}
		if placeErr != nil && poolErr != nil {
			t.Errorf("pool %s: both refused: %v; %v", pool, placeErr, poolErr)
		}
	}
}

// TestNATIsUnsetRouting: a network's routing left out and NAT are one, so
// applying either over the other is no change of an immutable field; what
// is applied is stored.
func TestNATIsUnsetRouting(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	b := s.backend(registry.Network)
	nat := func(name, cidr string) *networkv1alpha1.Network {
		n := network(name, cidr)
		n.Spec.Routing = networkv1alpha1.NetworkRouting_NETWORK_ROUTING_NAT
		return n
	}
	applyNet(t, s, user, network("old", "10.1.0.0/24"))
	if _, err := b.Apply(user, nat("old", "10.1.0.0/24")); err != nil {
		t.Errorf("NAT applied over routing left out: %v", err)
	}
	if got := getNetwork(t, s, system, "old").GetSpec().GetRouting(); got != networkv1alpha1.NetworkRouting_NETWORK_ROUTING_NAT {
		t.Errorf("stored routing %v; want NAT, as applied", got)
	}
	applyNet(t, s, user, nat("new", "10.2.0.0/24"))
	if _, err := b.Apply(user, network("new", "10.2.0.0/24")); err != nil {
		t.Errorf("routing left out applied over NAT: %v", err)
	}
	if got := getNetwork(t, s, system, "new").GetSpec().GetRouting(); got != networkv1alpha1.NetworkRouting_NETWORK_ROUTING_UNSPECIFIED {
		t.Errorf("stored routing %v; want it left out, as applied", got)
	}
	// Default too: it is always NAT, written either way.
	if _, err := b.Apply(system, nat(computeapi.DefaultNetwork, DefaultNetworkCIDR)); err != nil {
		t.Errorf("the default network written NAT: %v", err)
	}
	// Routed is still another routing.
	routed := network("new", "10.2.0.0/24")
	routed.Spec.Routing = networkv1alpha1.NetworkRouting_NETWORK_ROUTING_ROUTED
	_, err := b.Apply(user, routed)
	wantRefusal(t, err, connect.CodeInvalidArgument, "spec.routing", "a NAT network made routed")
}

// TestAMoveLandsAPlacedMachineOnlyOnItsPoolsNodes: a move refuses a placed
// machine whose interface would land on a routed network whose pool leaves
// out its node, naming the pool and the node, and takes one whose pool
// names no node.
func TestAMoveLandsAPlacedMachineOnlyOnItsPoolsNodes(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	root := asRoot(t, s, system)
	stoppedTPMVM(t, s, system, user)
	static := ipv4Pool("office", "10.20.0.0/22")
	static.Spec.Announce, static.Spec.Nodes = staticRoute, []string{"n2"}
	applyPool(t, s, root, static)
	applyPool(t, s, root, ipv4Pool("everywhere", "10.30.0.0/22"))
	for name, pool := range map[string]string{"office": "office", "lan": "everywhere"} {
		n := routedNetwork(name, pool, map[string]string{"office": "10.20.0.0/24", "lan": "10.30.0.0/24"}[name])
		n.Metadata.Project = "ops"
		applyNet(t, s, user, n)
	}
	landOn := func(network string) *tenancyv1alpha1.MoveResponse {
		t.Helper()
		req := moveReq(true, "VirtualMachine/db", "Disk/db-root", "Disk/data")
		req.Interfaces = []*tenancyv1alpha1.MoveInterface{{
			Machine: &tenancyv1alpha1.MoveObject{Kind: "VirtualMachine", Name: "db"}, Interface: "eth0", Network: network,
		}}
		res, err := callMove(s, user, req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := landOn("office"); !slices.ContainsFunc(res.GetRefusals(), func(r string) bool {
		return strings.Contains(r, "node n1") && strings.Contains(r, "IPv4Pool office")
	}) {
		t.Errorf("refusals %q, want one naming node n1 and IPv4Pool office", res.GetRefusals())
	}
	if res := landOn("lan"); len(res.GetRefusals()) != 0 {
		t.Errorf("landing on a routed network of a pool naming no node: refused %q", res.GetRefusals())
	}
}
