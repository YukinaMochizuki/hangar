package apiserver_test

import (
	"context"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// moveContainer moves a container to another project of its tenant in the
// store, as a move does (docs/decisions/project-move.md), labelling it
// moved=true on the way, so its old data and its new tell apart.
func (e *env) moveContainer(from, to, name string) {
	e.t.Helper()
	ctx := context.Background()
	err := e.store.Txn(ctx, func(tx store.Tx) error {
		k := store.Key{Kind: registry.Container.Kind, Project: from, Name: name}
		o, err := tx.Get(ctx, k)
		if err != nil {
			return err
		}
		var c computev1alpha1.Container
		if err := proto.Unmarshal(o.Data, &c); err != nil {
			return err
		}
		c.GetMetadata().Project = to
		if c.GetMetadata().Labels == nil {
			c.GetMetadata().Labels = map[string]string{}
		}
		c.GetMetadata().Labels["moved"] = "true"
		data, err := proto.Marshal(&c)
		if err != nil {
			return err
		}
		next := k
		next.Project = to
		_, err = tx.Move(ctx, k, next, data, o.Revision)
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// TestAMoveIsWatchedAsEachWatchMaySeeIt: a container moves from web to
// prod. A watch that asks for moves gets one MOVED naming the project it
// left when its caller may read both sides, whether it watches both
// projects or either one; one that does not gets DELETED in web, with the
// data it had there, and ADDED in prod, each as far as it looks. bob, who
// may view web alone when it moves, sees it go from web, as it was, and
// nothing of prod, watching everywhere or web; carol, who may view prod
// alone, sees it come to prod. bob's grant on prod, made after the move,
// shows him what follows it there and not the move.
func TestAMoveIsWatchedAsEachWatchMaySeeIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.setupTenant(alice, "acme", "web")
	e.setupTenant(bob, "bobco", "app")
	a, b := e.as(alice), e.as(bob)
	must[tenancyv1alpha1.ApplyProjectResponse](t)(a.projects.ApplyProject(ctx, connect.NewRequest(project("prod", "acme"))))
	must[computev1alpha1.ApplyContainerResponse](t)(a.containers.ApplyContainer(ctx, applyContainer(container("web", "api", "nginx"))))
	must[iamv1alpha1.ApplyRoleBindingResponse](t)(a.bindings.ApplyRoleBinding(ctx, binding("bob-views-web", bob, "project.viewer", projectScope("web"))))
	const carol = "carol@example.com"
	e.addMember(carol)
	must[iamv1alpha1.ApplyRoleBindingResponse](t)(a.bindings.ApplyRoleBinding(ctx, binding("carol-views-prod", carol, "project.viewer", projectScope("prod"))))
	c := e.as(carol)
	e.waitSettled()

	type watcher struct {
		name   string
		events <-chan *computev1alpha1.WatchContainersResponse
		want   []string
	}
	open := func(c clients, req *computev1alpha1.WatchContainersRequest) <-chan *computev1alpha1.WatchContainersResponse {
		t.Helper()
		stream, err := c.containers.WatchContainers(ctx, connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		events := collect(t, stream)
		<-events // the opening bookmark
		return events
	}
	watchers := []watcher{
		{"alice, everywhere, with moves", open(a, &computev1alpha1.WatchContainersRequest{Moves: true}),
			[]string{"MOVED prod/api (moved) from web", "ADDED web/end", "ADDED prod/end"}},
		{"alice, everywhere, without moves", open(a, &computev1alpha1.WatchContainersRequest{}),
			[]string{"DELETED web/api", "ADDED prod/api (moved)", "ADDED web/end", "ADDED prod/end"}},
		{"alice, in web, with moves", open(a, &computev1alpha1.WatchContainersRequest{Project: "web", Moves: true}),
			[]string{"MOVED prod/api (moved) from web", "ADDED web/end"}},
		{"alice, in prod, with moves", open(a, &computev1alpha1.WatchContainersRequest{Project: "prod", Moves: true}),
			[]string{"MOVED prod/api (moved) from web", "ADDED prod/end"}},
		{"alice, in web, without moves", open(a, &computev1alpha1.WatchContainersRequest{Project: "web"}),
			[]string{"DELETED web/api", "ADDED web/end"}},
		{"alice, in prod, without moves", open(a, &computev1alpha1.WatchContainersRequest{Project: "prod"}),
			[]string{"ADDED prod/api (moved)", "ADDED prod/end"}},
		{"bob, everywhere, with moves", open(b, &computev1alpha1.WatchContainersRequest{Moves: true}),
			[]string{"DELETED web/api", "ADDED web/end", "ADDED prod/end", "ADDED app/end"}},
		{"bob, in web, with moves", open(b, &computev1alpha1.WatchContainersRequest{Project: "web", Moves: true}),
			[]string{"DELETED web/api", "ADDED web/end"}},
		{"carol, in prod, with moves", open(c, &computev1alpha1.WatchContainersRequest{Project: "prod", Moves: true}),
			[]string{"ADDED prod/api (moved)", "ADDED prod/end"}},
	}
	e.moveContainer("web", "prod", "api")
	must[iamv1alpha1.ApplyRoleBindingResponse](t)(a.bindings.ApplyRoleBinding(ctx, binding("bob-views-prod", bob, "project.viewer", projectScope("prod"))))
	// A container in each project after the move closes what each watch
	// reads, so one that saw more would show it.
	for _, k := range []struct {
		c       clients
		project string
	}{{a, "web"}, {a, "prod"}, {b, "app"}} {
		must[computev1alpha1.ApplyContainerResponse](t)(k.c.containers.ApplyContainer(ctx, applyContainer(container(k.project, "end", "nginx"))))
	}
	for _, w := range watchers {
		var got []string
		for len(got) < len(w.want) {
			ev, ok := <-w.events
			if !ok {
				t.Fatalf("%s: the watch ended; got %q", w.name, got)
			}
			if ev.GetType() == metav1.EventType_EVENT_TYPE_BOOKMARK {
				continue
			}
			got = append(got, describeContainerEvent(ev))
		}
		if !slices.Equal(got, w.want) {
			t.Errorf("%s got %q, want %q", w.name, got, w.want)
		}
	}
}

func describeContainerEvent(ev *computev1alpha1.WatchContainersResponse) string {
	m := ev.GetContainer().GetMetadata()
	s := ev.GetType().String()[len("EVENT_TYPE_"):] + " " + m.GetProject() + "/" + m.GetName()
	if m.GetLabels()["moved"] != "" {
		s += " (moved)"
	}
	if p := ev.GetPreviousProject(); p != "" {
		s += " from " + p
	}
	return s
}
