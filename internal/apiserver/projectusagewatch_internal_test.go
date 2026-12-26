package apiserver

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jonboulle/clockwork"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1/tenancyv1alpha1connect"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// usageStream is a watch of project web's usage, read message by message.
type usageStream struct {
	msgs chan *tenancyv1alpha1.WatchProjectUsageResponse
	// err has why it ended, after the last message.
	err    chan error
	cancel context.CancelFunc
}

func (w *execWorld) watchProjectUsage(t *testing.T, user string) *usageStream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	st := &usageStream{msgs: make(chan *tenancyv1alpha1.WatchProjectUsageResponse, 16), err: make(chan error, 1), cancel: cancel}
	req := connect.NewRequest(&tenancyv1alpha1.WatchProjectUsageRequest{Project: "web"})
	req.Header().Set(auth.DevUserHeader, user)
	go func() {
		stream, err := tenancyv1alpha1connect.NewProjectCapabilityServiceClient(http.DefaultClient, w.url).WatchProjectUsage(ctx, req)
		if err != nil {
			st.err <- err
			return
		}
		defer func() { _ = stream.Close() }()
		for stream.Receive() {
			st.msgs <- proto.CloneOf(stream.Msg())
		}
		st.err <- stream.Err()
	}()
	return st
}

// next is the stream's next message, which states every as its interval.
func (st *usageStream) next(t *testing.T, every time.Duration) *tenancyv1alpha1.ProjectUsageResponse {
	t.Helper()
	select {
	case m := <-st.msgs:
		if m.GetInterval().AsDuration() != every {
			t.Fatalf("a message every %v, want every %v", m.GetInterval().AsDuration(), every)
		}
		return m.GetUsage()
	case err := <-st.err:
		t.Fatalf("the watch ended: %v", err)
	case <-time.After(testutil.Wait):
		t.Fatal("no message came")
	}
	return nil
}

// endWith checks the stream ends with code, whatever messages came before.
func (st *usageStream) endWith(t *testing.T, code connect.Code, what string) {
	t.Helper()
	select {
	case err := <-st.err:
		wantCodeOf(t, err, code, what)
	case <-time.After(testutil.Wait):
		t.Fatalf("the watch went on: %s", what)
	}
}

// newUsageWatchWorld is a project usage world on a fake clock, its nodes n1
// and n2 connected.
func newUsageWatchWorld(t *testing.T) (w *memoryPoolWorld, clock *clockwork.FakeClock, n1, n2 *usageProjectNode) {
	t.Helper()
	clock = clockwork.NewFakeClockAt(usageAt)
	w, n1, n2 = newProjectUsageWorld(t, func(c *Config) { c.Clock = clock })
	w.connectNodeAs(t, "n1", n1)
	w.connectNodeAs(t, "n2", n2)
	return w, clock, n1, n2
}

// sampleFast sets project web's spec.fast_usage_sampling, as the platform.
func (w *memoryPoolWorld) sampleFast(t *testing.T, on *bool) {
	t.Helper()
	if _, err := w.s.backend(registry.Project).Apply(auth.WithPrincipal(context.Background(), auth.SystemPrincipal), webProject(on)); err != nil {
		t.Fatal(err)
	}
}

func webProject(fast *bool) *tenancyv1alpha1.Project {
	return &tenancyv1alpha1.Project{Metadata: &metav1.ObjectMeta{Name: "web"}, Spec: &tenancyv1alpha1.ProjectSpec{Tenant: "acme", FastUsageSampling: fast}}
}

// heldAt is how many calls to node are open.
func (w *execWorld) heldAt(node string) int {
	w.s.nodeCalls.mu.Lock()
	defer w.s.nodeCalls.mu.Unlock()
	return w.s.nodeCalls.perNode[node]
}

// TestWatchProjectUsage: the first message has the kept hour, and each
// later one, ten seconds after, the last sample and only the minutes
// finished since. The project's setting makes the messages of an open watch
// come every two seconds, the nodes asked to sample as often, and taken
// away makes them ten again; the nodes are asked for no more in between.
func TestWatchProjectUsage(t *testing.T) {
	t.Parallel()
	w, clock, n1, n2 := newUsageWatchWorld(t)
	st := w.watchProjectUsage(t, "alice@example.com")
	res := st.next(t, 10*time.Second)
	if got := pointTimes(res.GetPoints()); got != "12:00" || !slices.Equal(usedNames(res), []string{"Container/api", "VirtualMachine/vm1"}) || res.GetNodesUnread() != 0 {
		t.Errorf("the first message has points of %q, machines %v, %d nodes unread; want the kept hour of both", got, usedNames(res), res.GetNodesUnread())
	}
	wantUsed(t, "the latest CPUs", res.GetLatest().GetCpus(), 1.25, 0, 0)

	for _, n := range []*usageProjectNode{n1, n2} {
		n.change(func() {
			n.web = proto.CloneOf(n.web)
			n.web.Gathering = timestamppb.New(used(2))
			n.web.Points = append(n.web.Points, nodePoint(used(1), 1))
		})
	}
	clock.Advance(10 * time.Second)
	if got := pointTimes(st.next(t, 10*time.Second).GetPoints()); got != "12:01" {
		t.Errorf("the second message has points of %q, want 12:01 alone", got)
	}
	clock.Advance(10 * time.Second)
	if got := pointTimes(st.next(t, 10*time.Second).GetPoints()); got != "" {
		t.Errorf("a message with no minute finished since has points of %q", got)
	}
	if n1.fast.Load() || n2.fast.Load() {
		t.Error("a node was asked to sample a project without the setting fast")
	}

	w.sampleFast(t, proto.Bool(true))
	clock.Advance(10 * time.Second)
	st.next(t, 2*time.Second)
	clock.Advance(2 * time.Second)
	st.next(t, 2*time.Second)
	if !n1.fast.Load() || !n2.fast.Load() {
		t.Error("a node was not asked to sample a project with the setting fast")
	}

	w.sampleFast(t, proto.Bool(false))
	clock.Advance(2 * time.Second)
	st.next(t, 10*time.Second)
	if n1.fast.Load() || n2.fast.Load() {
		t.Error("a node was asked to sample fast after the setting was taken away")
	}
	asked := n1.asks.Load()
	for range 5 {
		clock.Advance(2 * time.Second)
	}
	st.next(t, 10*time.Second)
	if got := n1.asks.Load() - asked; got != 1 {
		t.Errorf("a node was asked %d times in ten seconds without the setting, want once", got)
	}
}

// TestWatchProjectUsageEndsWithItsAccess: a machine whose kind the caller
// may get no longer goes unnamed from the next message, and the watch ends
// once it may get neither, giving back the calls it held; so does one the
// client leaves. One who never had access opens none.
func TestWatchProjectUsageEndsWithItsAccess(t *testing.T) {
	t.Parallel()
	w, clock, _, _ := newUsageWatchWorld(t)
	system := auth.WithPrincipal(context.Background(), auth.SystemPrincipal)
	bindings := w.s.backend(registry.RoleBinding)
	const user = "bob@example.com"
	w.watchProjectUsage(t, user).endWith(t, connect.CodePermissionDenied, "one with no role in the project")

	web := &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Project{Project: "web"}}
	tenant := &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Tenant{Tenant: "acme"}}
	for _, b := range []*iamv1alpha1.RoleBinding{binding("bob-views", user, "project.viewer", web), binding("bob-gets", user, getterRole, tenant)} {
		if _, err := bindings.Apply(system, b); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(name string) {
		t.Helper()
		if _, err := bindings.Delete(system, resource.Key{Name: name}, nil); err != nil {
			t.Fatal(err)
		}
	}
	st := w.watchProjectUsage(t, user)
	if res := st.next(t, 10*time.Second); len(res.GetMachines()) != 2 {
		t.Fatalf("machines %v, want both", usedNames(res))
	}
	remove("bob-views")
	clock.Advance(10 * time.Second)
	if res := st.next(t, 10*time.Second); !slices.Equal(usedNames(res), []string{"Container/api"}) || res.GetOther().GetMachines() != 2 {
		t.Errorf("machines %v and %d others, want the VM among the others", usedNames(res), res.GetOther().GetMachines())
	}
	if w.heldAt("n1") != 1 || w.heldAt("n2") != 1 {
		t.Errorf("the watch holds %d and %d calls at its nodes, want one each", w.heldAt("n1"), w.heldAt("n2"))
	}
	remove("bob-gets")
	clock.Advance(10 * time.Second)
	st.endWith(t, connect.CodePermissionDenied, "the last role taken away")
	testutil.Eventually(t, "the ended watch's calls are given back", func() bool { return w.heldAt("n1") == 0 && w.heldAt("n2") == 0 })

	st = w.watchProjectUsage(t, "alice@example.com")
	st.next(t, 10*time.Second)
	st.cancel()
	testutil.Eventually(t, "the calls of a watch left are given back", func() bool { return w.heldAt("n1") == 0 && w.heldAt("n2") == 0 })
}

// TestWatchProjectUsageIsRecheckedAsAStream: the watch's authorization is
// among what its stream is rechecked for, so losing it ends one that waits
// for a node, before its next message.
func TestWatchProjectUsageIsRecheckedAsAStream(t *testing.T) {
	t.Parallel()
	w, clock, n1, _ := newUsageWatchWorld(t)
	st := w.watchProjectUsage(t, "dave@example.com")
	st.next(t, 10*time.Second)
	n1.change(func() { n1.wait = true })
	clock.Advance(10 * time.Second) // the message being made waits for n1
	testutil.Eventually(t, "n1 is asked again", func() bool { return n1.asks.Load() == 2 })
	if _, err := w.s.backend(registry.RoleBinding).Delete(auth.WithPrincipal(context.Background(), auth.SystemPrincipal),
		resource.Key{Name: "getter-" + usernameOf("dave@example.com")}, nil); err != nil {
		t.Fatal(err)
	}
	clock.Advance(auth.RecheckInterval)
	st.endWith(t, connect.CodePermissionDenied, "its role taken away")
	if n := len(st.msgs); n != 0 {
		t.Errorf("%d messages came after the recheck was due", n)
	}
}

// TestWatchProjectUsageWithinTheTenantsCalls: a watch holds one of the
// tenant's calls at each node, so it is refused where the tenant has none
// left; one open goes on without a node that dropped and has no call for
// it.
func TestWatchProjectUsageWithinTheTenantsCalls(t *testing.T) {
	t.Parallel()
	w, clock, n1, _ := newUsageWatchWorld(t)
	setDefaultPlan(t, w.s, &tenancyv1alpha1.Limits{MachineCalls: proto.Int32(2)})
	st := w.watchProjectUsage(t, "alice@example.com")
	st.next(t, 10*time.Second)
	w.watchProjectUsage(t, "alice@example.com").endWith(t, connect.CodeResourceExhausted, "with the tenant's two calls held")

	setDefaultPlan(t, w.s, &tenancyv1alpha1.Limits{MachineCalls: proto.Int32(1)})
	w.connectNodeAs(t, "n1", n1) // again: its call is to be begun anew
	clock.Advance(10 * time.Second)
	if res := st.next(t, 10*time.Second); res.GetNodesUnread() != 1 {
		t.Errorf("%d nodes unread, want n1", res.GetNodesUnread())
	}
	setDefaultPlan(t, w.s, &tenancyv1alpha1.Limits{MachineCalls: proto.Int32(2)})
	clock.Advance(10 * time.Second)
	if res := st.next(t, 10*time.Second); res.GetNodesUnread() != 0 {
		t.Errorf("%d nodes unread once there is a call for n1", res.GetNodesUnread())
	}
}

// TestWatchProjectUsageWithoutANode: a node that hangs is left out of the
// messages, and not asked again for a while, so it holds up one message and
// not every one.
func TestWatchProjectUsageWithoutANode(t *testing.T) {
	t.Parallel()
	w, clock, n1, n2 := newUsageWatchWorld(t)
	w.s.projectUsageTimeout = 200 * time.Millisecond
	w.sampleFast(t, proto.Bool(true))
	n2.change(func() { n2.wait = true })
	st := w.watchProjectUsage(t, "alice@example.com")
	for range 3 {
		if res := st.next(t, 2*time.Second); res.GetNodesUnread() != 1 || res.GetLatest() == nil {
			t.Errorf("%d nodes unread, latest %v; want n1's without n2", res.GetNodesUnread(), res.GetLatest())
		}
		clock.Advance(2 * time.Second)
	}
	st.next(t, 2*time.Second)
	if n1.asks.Load() != 4 || n2.asks.Load() != 1 {
		t.Errorf("n1 was asked %d times and n2, hung, %d; want 4 and 1", n1.asks.Load(), n2.asks.Load())
	}
	n2.change(func() { n2.wait = false })
	clock.Advance(2 * time.Second) // ten seconds after it was asked
	st.next(t, 2*time.Second)
	clock.Advance(2 * time.Second)
	if res := st.next(t, 2*time.Second); res.GetNodesUnread() != 0 {
		t.Errorf("%d nodes unread after n2 answers again", res.GetNodesUnread())
	}
}

// TestFastUsageSamplingIsThePlatforms: a tenant's owner neither turns
// spec.fast_usage_sampling on nor off, whether it makes the project or
// applies it, and reads it; an apply that leaves it out keeps it.
func TestFastUsageSamplingIsThePlatforms(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	projects := s.backend(registry.Project)
	stored := func() bool {
		t.Helper()
		obj, err := projects.Get(user, resource.Key{Name: "web"})
		if err != nil {
			t.Fatal(err)
		}
		return obj.(*tenancyv1alpha1.Project).GetSpec().GetFastUsageSampling()
	}
	apply := func(as context.Context, fast *bool, want connect.Code, what string) {
		t.Helper()
		if _, err := projects.Apply(as, webProject(fast)); want != 0 {
			wantCodeOf(t, err, want, what)
		} else if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	apply(user, proto.Bool(true), connect.CodePermissionDenied, "an owner turning it on")
	made := webProject(proto.Bool(true))
	made.Metadata.Name = "mine"
	_, err := projects.Apply(user, made)
	wantCodeOf(t, err, connect.CodePermissionDenied, "an owner making a project with it on")
	apply(user, proto.Bool(false), 0, "an owner saying it is off, as it is")
	apply(system, proto.Bool(true), 0, "the platform turning it on")
	if !stored() {
		t.Error("the owner does not read it on")
	}
	apply(user, proto.Bool(false), connect.CodePermissionDenied, "an owner turning it off")
	apply(user, nil, 0, "an owner's apply that leaves it out")
	apply(system, nil, 0, "the platform's that leaves it out")
	if !stored() {
		t.Error("an apply that leaves it out turned it off")
	}
	apply(system, proto.Bool(false), 0, "the platform turning it off")
	if stored() {
		t.Error("it is still on")
	}
}
