package apiserver

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/store"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// container makes a Container in project "web" as the system and returns
// it as stored.
func container(t *testing.T, s *Server, system context.Context, name string) *computev1alpha1.Container {
	t.Helper()
	res, err := s.backend(registry.Container).Apply(system, ctr(name))
	if err != nil {
		t.Fatal(err)
	}
	return res.Object.(*computev1alpha1.Container)
}

// ownBy makes the container name owned by its project and by owners, and
// nothing else, as the system can.
func ownBy(t *testing.T, s *Server, system context.Context, name string, owners ...*computev1alpha1.Container) {
	t.Helper()
	b := s.backend(registry.Container)
	got, err := b.Get(system, resource.Key{Project: "web", Name: name})
	if err != nil {
		t.Fatal(err)
	}
	c := got.(*computev1alpha1.Container)
	refs := slices.DeleteFunc(c.GetMetadata().GetOwnerReferences(), func(r *metav1.OwnerReference) bool {
		return r.GetKind() == registry.Container.Kind
	})
	for _, o := range owners {
		refs = append(refs, &metav1.OwnerReference{
			ApiVersion: registry.Container.APIVersion(), Kind: registry.Container.Kind,
			Name: o.GetMetadata().GetName(), Uid: o.GetMetadata().GetUid(),
		})
	}
	c.Metadata.OwnerReferences = refs
	if _, err := b.Apply(system, c); err != nil {
		t.Fatal(err)
	}
}

// indexed returns the names of the containers the owner index holds as
// owned by c, once the garbage collector has followed every write.
func indexed(t *testing.T, s *Server, c *computev1alpha1.Container) []string {
	t.Helper()
	waitSettled(t, s)
	keys, _, ok := s.ownerIdx.lookup(c.GetMetadata().GetUid())
	if !ok {
		t.Fatal("the owner index is not built")
	}
	var names []string
	for _, k := range keys {
		names = append(names, k.Name)
	}
	return names
}

func ctrKey(name string) resource.Key { return resource.Key{Project: "web", Name: name} }

func TestOwnerIndexFollowsReferencesAddedAndRemoved(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	b := s.backend(registry.Container)
	owner := container(t, s, system, "owner")
	container(t, s, system, "dep")
	if got := indexed(t, s, owner); len(got) != 0 {
		t.Fatalf("owned before any reference: %v", got)
	}

	ownBy(t, s, system, "dep", owner)
	if got := indexed(t, s, owner); !slices.Equal(got, []string{"dep"}) {
		t.Errorf("after the reference was added: %v, want [dep]", got)
	}

	ownBy(t, s, system, "dep")
	if got := indexed(t, s, owner); len(got) != 0 {
		t.Errorf("after the reference was removed: %v, want none", got)
	}

	if _, err := b.Delete(user, ctrKey("owner"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "owner gone", deleted(b, user, ctrKey("owner")))
	waitSettled(t, s)
	if _, err := b.Get(user, ctrKey("dep")); err != nil {
		t.Errorf("deleting its former owner collected dep: %v", err)
	}
}

func TestOwnerIndexDropsADependentDeletedFirst(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	b := s.backend(registry.Container)
	owner := container(t, s, system, "owner")
	container(t, s, system, "dep")
	ownBy(t, s, system, "dep", owner)
	if got := indexed(t, s, owner); !slices.Equal(got, []string{"dep"}) {
		t.Fatalf("owned: %v, want [dep]", got)
	}

	if _, err := b.Delete(user, ctrKey("dep"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "dep gone", deleted(b, user, ctrKey("dep")))
	if got := indexed(t, s, owner); len(got) != 0 {
		t.Errorf("after the dependent went: %v, want none", got)
	}

	if _, err := b.Delete(user, ctrKey("owner"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "owner gone", deleted(b, user, ctrKey("owner")))
	waitSettled(t, s)
	s.ownerIdx.mu.Lock()
	defer s.ownerIdx.mu.Unlock()
	if deps, ok := s.ownerIdx.m.dependents[owner.GetMetadata().GetUid()]; ok {
		t.Errorf("the index still holds the owner, with %v", deps)
	}
	if uids, ok := s.ownerIdx.m.owners[store.Key{Kind: registry.Container.Kind, Project: "web", Name: "dep"}]; ok {
		t.Errorf("the index still holds the deleted dependent, naming %v", uids)
	}
}

func TestOwnerIndexFollowsAMoveBetweenOwners(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	b := s.backend(registry.Container)
	first := container(t, s, system, "first")
	second := container(t, s, system, "second")
	container(t, s, system, "dep")
	ownBy(t, s, system, "dep", first)
	ownBy(t, s, system, "dep", second)
	if got := indexed(t, s, first); len(got) != 0 {
		t.Errorf("the former owner still owns %v", got)
	}
	if got := indexed(t, s, second); !slices.Equal(got, []string{"dep"}) {
		t.Errorf("the new owner owns %v, want [dep]", got)
	}

	if _, err := b.Delete(user, ctrKey("first"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "first gone", deleted(b, user, ctrKey("first")))
	waitSettled(t, s)
	if _, err := b.Get(user, ctrKey("dep")); err != nil {
		t.Fatalf("deleting its former owner collected dep: %v", err)
	}
	if _, err := b.Delete(user, ctrKey("second"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "deleting its owner collects dep", deleted(b, user, ctrKey("dep")))
}

func TestOwnerIndexRebuildsOnRestart(t *testing.T) {
	t.Parallel()
	db := filepath.Join(t.TempDir(), "hangar.db")
	s, system, user, stop := stoppableAt(t, db, func(*Config) {})
	b := s.backend(registry.Container)
	owner := container(t, s, system, "owner")
	gone := container(t, s, system, "gone")
	for _, name := range []string{"dep", "moved"} {
		container(t, s, system, name)
		ownBy(t, s, system, name, owner)
	}
	ownBy(t, s, system, "moved", gone)
	if _, err := b.Delete(user, ctrKey("gone"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "gone gone", deleted(b, user, ctrKey("gone")))
	waitSettled(t, s)
	stop()

	s, ctx, _ := serve(t, db, func(*Config) {})
	user = auth.WithPrincipal(ctx, auth.Principal{Type: auth.User, ID: "alice@example.com"})
	if got := indexed(t, s, owner); !slices.Equal(got, []string{"dep"}) {
		t.Errorf("after a restart the owner owns %v, want [dep]", got)
	}
	if got := indexed(t, s, gone); len(got) != 0 {
		t.Errorf("after a restart a deleted owner owns %v", got)
	}
	b = s.backend(registry.Container)
	if _, err := b.Delete(user, ctrKey("owner"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "deleting the owner collects dep", deleted(b, user, ctrKey("dep")))
}

// TestAReferenceAddedToAGoneOwnerIsCollected: an owner's delete takes only
// what named it then, so a reference added later to an owner already gone
// is caught when it is written, not left to the periodic sweep.
func TestAReferenceAddedToAGoneOwnerIsCollected(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	b := s.backend(registry.Container)
	owner := container(t, s, system, "owner")
	container(t, s, system, "dep")
	if _, err := b.Delete(user, ctrKey("owner"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "owner gone", deleted(b, user, ctrKey("owner")))
	waitSettled(t, s)

	ownBy(t, s, system, "dep", owner)
	testutil.Eventually(t, "dep, naming a gone owner, collected", deleted(b, user, ctrKey("dep")))
}

// TestCascadeSeesWritesNotYetFollowed checks what a cascade relies on to
// conclude nothing is left: the dependents the index does not hold yet,
// written after the revision it is as of.
func TestCascadeSeesWritesNotYetFollowed(t *testing.T) {
	t.Parallel()
	s, system, _ := running(t)
	owner := container(t, s, system, "owner")
	waitSettled(t, s)
	rev, err := s.store.Revision(system)
	if err != nil {
		t.Fatal(err)
	}
	container(t, s, system, "dep")
	ownBy(t, s, system, "dep", owner)
	container(t, s, system, "other")

	keys, ok, err := s.ownedSince(system, owner.GetMetadata().GetUid(), rev, nil)
	if err != nil || !ok {
		t.Fatalf("ownedSince: %v, %v", ok, err)
	}
	want := []store.Key{{Kind: registry.Container.Kind, Project: "web", Name: "dep"}}
	if !slices.Equal(keys, want) {
		t.Errorf("written since the index: %v, want %v", keys, want)
	}
}

// moveContainers moves the containers named from web to project to in one
// write (docs/decisions/project-move.md), leaving their owner references
// as they are.
func moveContainers(t *testing.T, s *Server, ctx context.Context, to string, names ...string) {
	t.Helper()
	b := s.backend(registry.Container)
	err := s.store.Txn(ctx, func(tx store.Tx) error {
		for _, name := range names {
			from := b.storeKey(ctrKey(name))
			o, err := tx.Get(ctx, from)
			if err != nil {
				return err
			}
			obj, err := b.decode(o)
			if err != nil {
				return err
			}
			obj.(*computev1alpha1.Container).GetMetadata().Project = to
			data, err := encode(obj)
			if err != nil {
				return err
			}
			next := from
			next.Project = to
			if _, err := tx.Move(ctx, from, next, data, o.Revision); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestAMoveKeepsWhatItOwnsAndIsIndexedAtItsNewKey: an owner and what it
// owns move together, in either order within the write. The uid lives on,
// so nothing it owns is collected, and the index holds the dependent at
// its new key alone, which deleting the owner there then finds.
func TestAMoveKeepsWhatItOwnsAndIsIndexedAtItsNewKey(t *testing.T) {
	t.Parallel()
	// With the dependent first, the owner's move finds it at its new key,
	// where a move taken for a deletion would collect it.
	for _, order := range [][]string{{"dep", "owner"}, {"owner", "dep"}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			t.Parallel()
			s, system, _ := running(t)
			b := s.backend(registry.Container)
			owner := container(t, s, system, "owner")
			dep := container(t, s, system, "dep")
			ownBy(t, s, system, "dep", owner)
			if got := indexed(t, s, owner); !slices.Equal(got, []string{"dep"}) {
				t.Fatalf("owned before the move: %v, want [dep]", got)
			}

			moveContainers(t, s, system, "prod", order...)
			waitSettled(t, s)
			keys, _, ok := s.ownerIdx.lookup(owner.GetMetadata().GetUid())
			want := []store.Key{{Kind: registry.Container.Kind, Project: "prod", Name: "dep"}}
			if !ok || !slices.Equal(keys, want) {
				t.Errorf("after the move the index holds %v (built: %v), want %v", keys, ok, want)
			}
			for _, c := range []*computev1alpha1.Container{owner, dep} {
				name := c.GetMetadata().GetName()
				got, err := b.Get(system, resource.Key{Project: "prod", Name: name})
				if err != nil {
					t.Errorf("%s, moved, was collected: %v", name, err)
					continue
				}
				meta := got.(*computev1alpha1.Container).GetMetadata()
				if meta.GetUid() != c.GetMetadata().GetUid() {
					t.Errorf("%s has uid %s after the move, want %s", name, meta.GetUid(), c.GetMetadata().GetUid())
				}
				if meta.GetDeleteTime() != nil {
					t.Errorf("%s, moved, is being collected", name)
				}
			}

			prodKey := func(name string) resource.Key { return resource.Key{Project: "prod", Name: name} }
			if _, err := b.Delete(system, prodKey("owner"), nil); err != nil {
				t.Fatal(err)
			}
			testutil.Eventually(t, "deleting the moved owner collects the moved dep", deleted(b, system, prodKey("dep")))
		})
	}
}

// TestADependentMovedWithoutItsOwnerIsCollected: owners are checked at a
// moved object's new key, where an owner left behind is not.
func TestADependentMovedWithoutItsOwnerIsCollected(t *testing.T) {
	t.Parallel()
	s, system, _ := running(t)
	b := s.backend(registry.Container)
	owner := container(t, s, system, "owner")
	container(t, s, system, "dep")
	ownBy(t, s, system, "dep", owner)
	waitSettled(t, s)

	moveContainers(t, s, system, "prod", "dep")
	testutil.Eventually(t, "dep, moved without its owner, collected", deleted(b, system, resource.Key{Project: "prod", Name: "dep"}))
	if _, err := b.Get(system, ctrKey("owner")); err != nil {
		t.Errorf("the owner left behind went: %v", err)
	}
}

// TestASweepCollectsOnlyTheObjectItJudged: a sweep judges an object as it
// listed it. One that took its name since, with an owner alive, stays.
func TestASweepCollectsOnlyTheObjectItJudged(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	b := s.backend(registry.Container)
	gone := container(t, s, system, "gone")
	container(t, s, system, "dep")
	ownBy(t, s, system, "dep", gone)
	listed, err := b.Get(system, ctrKey("dep"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Delete(user, ctrKey("gone"), nil); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "dep collected with its owner", deleted(b, user, ctrKey("dep")))

	alive := container(t, s, system, "alive")
	now := container(t, s, system, "dep")
	ownBy(t, s, system, "dep", alive)
	waitSettled(t, s)

	s.sweepObject(system, b, ctrKey("dep"), listed)
	waitSettled(t, s)
	got, err := b.Get(system, ctrKey("dep"))
	if err != nil {
		t.Fatalf("a sweep that judged the old dep orphaned deleted the new one: %v", err)
	}
	meta := got.(*computev1alpha1.Container).GetMetadata()
	if meta.GetUid() != now.GetMetadata().GetUid() {
		t.Errorf("dep has uid %s, want the new one's, %s", meta.GetUid(), now.GetMetadata().GetUid())
	}
	if meta.GetDeleteTime() != nil {
		t.Errorf("a sweep that judged the old dep orphaned is deleting the new one")
	}
}

// holdFinalizer keeps a test's dependent, being deleted, until the test
// removes it.
const holdFinalizer = "hangarlab.cloud/machine"

// heldContainer makes a container of the name, owned by owner, which stays
// once deleted until holdFinalizer is removed.
func heldContainer(t *testing.T, s *Server, system context.Context, name string, owner *computev1alpha1.Container) {
	t.Helper()
	c := ctr(name)
	c.Metadata.Finalizers = []string{holdFinalizer}
	if _, err := s.backend(registry.Container).Apply(system, c); err != nil {
		t.Fatal(err)
	}
	ownBy(t, s, system, name, owner)
}

// TestACascadeFinishesOnlyTheObjectItChecked: a sweep cascades an object as
// it listed it. One that took its name since keeps its finalizer, and with
// it its place after its own dependents, whether it is being deleted or not.
func TestACascadeFinishesOnlyTheObjectItChecked(t *testing.T) {
	t.Parallel()
	for _, deleting := range []bool{true, false} {
		t.Run(fmt.Sprintf("newer one being deleted: %v", deleting), func(t *testing.T) {
			t.Parallel()
			s, system, _ := running(t)
			b := s.backend(registry.Container)
			heldContainer(t, s, system, "old-dep", container(t, s, system, "owner"))
			if _, err := b.Delete(system, ctrKey("owner"), nil); err != nil {
				t.Fatal(err)
			}
			listed, err := b.Get(system, ctrKey("owner"))
			if err != nil {
				t.Fatal(err)
			}
			if !s.isCascading(b, listed) {
				t.Fatal("the old owner is not cascading")
			}
			waitSettled(t, s)
			if err := s.RemoveFinalizer(system, registry.Container, ctrKey("old-dep"), holdFinalizer); err != nil {
				t.Fatal(err)
			}
			testutil.Eventually(t, "the old owner gone", deleted(b, system, ctrKey("owner")))

			now := container(t, s, system, "owner")
			heldContainer(t, s, system, "dep", now)
			if deleting {
				if _, err := b.Delete(system, ctrKey("owner"), nil); err != nil {
					t.Fatal(err)
				}
			}
			waitSettled(t, s)

			s.sweepObject(system, b, ctrKey("owner"), listed)
			waitSettled(t, s)
			got, err := b.Get(system, ctrKey("owner"))
			if err != nil {
				t.Fatalf("a cascade of the old owner let the new one go before its dependent: %v", err)
			}
			meta := got.(*computev1alpha1.Container).GetMetadata()
			if meta.GetUid() != now.GetMetadata().GetUid() {
				t.Errorf("owner has uid %s, want the new one's, %s", meta.GetUid(), now.GetMetadata().GetUid())
			}
			if !slices.Contains(meta.GetFinalizers(), dependentsFinalizer) {
				t.Errorf("a cascade of the old owner took the new one's finalizer: it has %v", meta.GetFinalizers())
			}
		})
	}
}

// TestOwnerIndexReplaysWhatItsListingSaw checks the start: the listing
// that builds the index may already show writes the watch then delivers
// again, which must leave it as the store is.
func TestOwnerIndexReplaysWhatItsListingSaw(t *testing.T) {
	t.Parallel()
	key := func(name string) store.Key { return store.Key{Kind: "Container", Project: "web", Name: name} }
	m := newOwnerMap()
	// As listed: a owned by o2 (it was owned by o1 first), b owned by o1,
	// c already deleted.
	m.set(key("a"), []string{"o2"})
	m.set(key("b"), []string{"o1"})
	var x ownerIndex
	x.install(10, m)
	ev := func(typ store.EventType, rev int64, name string) store.Event {
		return store.Event{Type: typ, Revision: rev, Object: store.Object{Key: key(name)}}
	}
	x.apply(ev(store.EventCreated, 11, "a"), []string{"o1"})
	x.apply(ev(store.EventCreated, 12, "c"), []string{"o1"})
	x.apply(ev(store.EventCreated, 13, "b"), []string{"o1"})
	x.apply(ev(store.EventUpdated, 14, "a"), []string{"o2"})
	x.apply(ev(store.EventDeleted, 15, "c"), []string{"o1"})

	for owner, want := range map[string][]store.Key{"o1": {key("b")}, "o2": {key("a")}} {
		got, rev, ok := x.lookup(owner)
		if !ok || rev != 15 || !slices.Equal(got, want) {
			t.Errorf("%s owns %v as of %d (built: %v), want %v as of 15", owner, got, rev, ok, want)
		}
	}

	// A move of b, replayed after a listing that saw it, leaves b held at
	// its new key alone.
	moved := key("b")
	moved.Project = "prod"
	x.m.set(moved, []string{"o1"})
	x.m.remove(key("b"))
	x.apply(store.Event{Type: store.EventMoved, Revision: 16, Object: store.Object{Key: moved}, From: key("b")}, []string{"o1"})
	if got, _, _ := x.lookup("o1"); !slices.Equal(got, []store.Key{moved}) {
		t.Errorf("after a move replayed o1 owns %v, want %v", got, []store.Key{moved})
	}
	if n := len(x.m.owners); n != 2 {
		t.Errorf("the index holds %d objects, want 2: %v", n, fmt.Sprint(x.m.owners))
	}
}
