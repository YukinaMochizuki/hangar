package apiserver

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth/session"
	"github.com/YukinaMochizuki/hangar/internal/auth/token"
	"github.com/YukinaMochizuki/hangar/internal/store"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// TestNoBindingOutlivesItsToken races bindings naming a token against the
// token's delete, and reads the store's history in order: when the token is
// gone, no binding naming it may be left, not even for the moment before
// the garbage collector would find it.
func TestNoBindingOutlivesItsToken(t *testing.T) {
	t.Parallel()
	s, system, _ := running(t)
	ctx := t.Context()
	rev, err := s.store.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var events []store.Event
	var seen int64 // the revision of the last event watched
	watchCtx, stop := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		_ = s.store.Watch(watchCtx, store.WatchOptions{SinceRevision: rev}, func(ev store.Event) error {
			mu.Lock()
			events = append(events, ev)
			seen = ev.Revision
			mu.Unlock()
			return nil
		})
	}()

	const rounds, binders = 8, 6
	for round := range rounds {
		name := fmt.Sprintf("racer-%d", round)
		serviceToken(t, s, system, "web", name)
		var wg sync.WaitGroup
		for i := range binders {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = s.backend(registry.RoleBinding).Apply(system, &iamv1alpha1.RoleBinding{
					Metadata: &metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", name, i)},
					Spec: &iamv1alpha1.RoleBindingSpec{
						Subject: &iamv1alpha1.Subject{Subject: &iamv1alpha1.Subject_ServiceToken{ServiceToken: "web/" + name}},
						Role:    "project.viewer",
						Scope:   &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Project{Project: "web"}},
					},
				})
			}()
		}
		if _, err := s.backend(registry.ServiceToken).Delete(system, resource.Key{Project: "web", Name: name}, nil); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
	}
	// Every token goes in the end. The garbage collector's work here grows
	// with load, so the bound is on it following each next write, not on all
	// of it: stalled with a token left, it follows none.
	for {
		objs, _, err := s.store.List(ctx, store.ListOptions{Kind: registry.ServiceToken.Kind})
		if err != nil {
			t.Fatal(err)
		}
		if len(objs) == 0 {
			break
		}
		followed := s.gc.status().Followed
		testutil.Eventually(t, fmt.Sprintf("the garbage collector to follow past revision %d, with %d tokens left", followed, len(objs)), func() bool {
			return s.gc.status().Followed > followed
		})
	}
	// The replay needs every event through the last token's delete.
	last, err := s.store.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, fmt.Sprintf("the watch to reach revision %d", last), func() (bool, string) {
		mu.Lock()
		defer mu.Unlock()
		return seen >= last, fmt.Sprintf("revision %d", seen)
	})
	stop()
	<-watched

	// Replay: the bindings naming each token, as of each revision.
	mu.Lock()
	defer mu.Unlock()
	naming := map[string]map[string]bool{} // token subject -> binding names
	subjectOf := map[string]string{}       // binding name -> token subject
	gone := 0
	for _, ev := range events {
		switch ev.Object.Kind {
		case registry.RoleBinding.Kind:
			if ev.Type == store.EventDeleted {
				if sub, ok := subjectOf[ev.Object.Name]; ok {
					delete(naming[sub], ev.Object.Name)
				}
				continue
			}
			var rb iamv1alpha1.RoleBinding
			if err := proto.Unmarshal(ev.Object.Data, &rb); err != nil {
				t.Fatal(err)
			}
			sub := rb.GetSpec().GetSubject().GetServiceToken()
			if sub == "" {
				continue
			}
			if naming[sub] == nil {
				naming[sub] = map[string]bool{}
			}
			subjectOf[ev.Object.Name] = sub
			naming[sub][ev.Object.Name] = true
		case registry.ServiceToken.Kind:
			if ev.Type != store.EventDeleted {
				continue
			}
			gone++
			sub := ev.Object.Project + "/" + ev.Object.Name
			if left := naming[sub]; len(left) > 0 {
				t.Errorf("token %s went at revision %d with bindings naming it left: %v", sub, ev.Revision, left)
			}
		}
	}
	if gone != rounds {
		t.Errorf("saw %d tokens go, want %d", gone, rounds)
	}
}

// issueToken creates the service token of key and returns its secret, which
// works.
func issueToken(t *testing.T, s *Server, user context.Context, key resource.Key) token.Secret {
	t.Helper()
	res, err := tokenIssuer{s}.CreateServiceToken(user, connect.NewRequest(&iamv1alpha1.CreateServiceTokenRequest{Project: key.Project, Name: key.Name}))
	if err != nil {
		t.Fatal(err)
	}
	secret := token.Secret(res.Msg.GetSecret())
	if err := s.sessions.Stands(user, secret, session.TypeService, ""); err != nil {
		t.Fatalf("the secret just issued: %v", err)
	}
	return secret
}

// TestACascadeLeavesALaterTokensSecret: a sweep cascades a token as it
// listed it. The secret of one that took its name since keeps working.
func TestACascadeLeavesALaterTokensSecret(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, func(c *Config) { c.Credentials = c.Store.(store.Credentials) })
	b := s.backend(registry.ServiceToken)
	key := resource.Key{Project: "web", Name: "deployer"}
	serviceToken(t, s, system, key.Project, key.Name)
	if _, err := s.backend(registry.RoleBinding).Apply(system, &iamv1alpha1.RoleBinding{
		Metadata: &metav1.ObjectMeta{Name: "held", Finalizers: []string{holdFinalizer}},
		Spec: &iamv1alpha1.RoleBindingSpec{
			Subject: &iamv1alpha1.Subject{Subject: &iamv1alpha1.Subject_ServiceToken{ServiceToken: "web/deployer"}},
			Role:    "project.viewer",
			Scope:   &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Project{Project: "web"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Delete(system, key, nil); err != nil {
		t.Fatal(err)
	}
	listed, err := b.Get(system, key)
	if err != nil {
		t.Fatal(err)
	}
	if !s.isCascading(b, listed) {
		t.Fatal("the old token is not cascading")
	}
	waitSettled(t, s)
	if err := s.RemoveFinalizer(system, registry.RoleBinding, resource.Key{Name: "held"}, holdFinalizer); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "the old token gone", deleted(b, system, key))

	secret := issueToken(t, s, user, key)
	s.sweepObject(system, b, key, listed)
	if err := s.sessions.Stands(system, secret, session.TypeService, ""); err != nil {
		t.Errorf("a cascade of the old token revoked the new one's secret: %v", err)
	}
}

// TestADeleteLeavesALaterTokensSecret: a delete revokes the token's secret
// after it is stored, by when the token may be gone and its name another's.
func TestADeleteLeavesALaterTokensSecret(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, func(c *Config) { c.Credentials = c.Store.(store.Credentials) })
	b := s.backend(registry.ServiceToken)
	key := resource.Key{Project: "web", Name: "deployer"}
	issueToken(t, s, user, key)

	revoke, release := b.hooks.afterDelete, make(chan struct{})
	b.hooks.afterDelete = func(ctx context.Context, s *Server, key resource.Key, uid string) error {
		<-release
		return revoke(ctx, s, key, uid)
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.Delete(system, key, nil)
		done <- err
	}()
	free := sync.OnceFunc(func() { close(release) })
	defer free()
	testutil.Eventually(t, "the old token gone", deleted(b, system, key))
	secret := issueToken(t, s, user, key)

	free()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := s.sessions.Stands(system, secret, session.TypeService, ""); err != nil {
		t.Errorf("the old token's delete revoked the new one's secret: %v", err)
	}
}
