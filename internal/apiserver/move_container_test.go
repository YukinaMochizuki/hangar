package apiserver

import (
	"bytes"
	"context"
	"errors"
	"maps"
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
	secretsv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// The registry login and tailscale auth key container api's Secrets hold.
var (
	movedLogin   = dockerConfig("registry.example.com", "deploy", secretCanary)
	movedAuthKey = tailscaleCanary
)

// stoppedContainer makes, in web, the Secrets regcred (a registry login)
// and ts (a tailscale auth key), the disk cache, made on n1, and the
// container api, asked to stop: it mounts cache, pulls with regcred, joins
// a tailnet with ts, has the alias frontend on its interface and the public
// port http, whose endpoint api-http its controller has made and reported.
// Its machine is as its controller writes it, which n1 has stopped.
func stoppedContainer(t *testing.T, s *Server, system, user context.Context) {
	t.Helper()
	for _, sec := range []*secretsv1alpha1.Secret{registrySecret("regcred", movedLogin), tailscaleSecret("ts", movedAuthKey)} {
		sec.Metadata.Labels = map[string]string{"team": "web"}
		sec.Metadata.Annotations = map[string]string{"note": "rotated monthly"}
		if _, err := s.backend(registry.Secret).Apply(user, sec); err != nil {
			t.Fatal(err)
		}
	}
	madeDisk(t, s, system, user, "cache", "n1", "10Gi")
	c := mounting(ctr("api"), "cache")
	c.Spec.RunState = ctrStopped
	c.Spec.ImagePullSecrets = []string{"regcred"}
	c.Spec.Tailscale = &computev1alpha1.ContainerTailscale{AuthSecret: "ts"}
	c.Spec.Interfaces = []*computev1alpha1.NetworkInterface{{Network: computeapi.DefaultNetwork, Aliases: []string{"frontend"}}}
	c.Spec.Ports = []*computev1alpha1.ContainerPort{{Name: "http", Port: 8080, Public: true}}
	res, err := s.backend(registry.Container).Apply(user, c)
	if err != nil {
		t.Fatal(err)
	}
	c = res.Object.(*computev1alpha1.Container)
	owner := &metav1.OwnerReference{
		ApiVersion: registry.Container.APIVersion(), Kind: registry.Container.Kind,
		Name: "api", Uid: c.GetMetadata().GetUid(), Controller: true,
	}

	spec, err := machineSpec("api", c.GetSpec(), nil)
	if err != nil {
		t.Fatal(err)
	}
	spec.Node = "n1"
	spec.Interfaces[0].Ipv4, spec.Interfaces[0].Ipv6 = movedIPv4, movedIPv6
	mres, err := s.backend(registry.Machine).Apply(system, &computev1alpha1.Machine{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: machineName("api"), OwnerReferences: []*metav1.OwnerReference{owner}},
		Spec:     spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := mres.Object.(*computev1alpha1.Machine)
	reportMachine(t, s, system, m, computev1alpha1.MachinePhase_MACHINE_PHASE_STOPPED, m.GetMetadata().GetGeneration())

	ep := endpoint(containerEndpointName("api", "http"), "api", 8080, private)
	ep.Spec = containerEndpointSpec("api", 8080)
	ep.Metadata.OwnerReferences = []*metav1.OwnerReference{proto.Clone(owner).(*metav1.OwnerReference)}
	if _, err := s.backend(registry.PublicEndpoint).Create(system, ep); err != nil {
		t.Fatal(err)
	}
	if _, err := s.backend(registry.PublicEndpoint).UpdateStatus(system, resource.Key{Project: "web", Name: "api-http"}, &networkv1alpha1.PublicEndpointStatus{
		Hostname: "api-http-web.hangarlab.dev", Url: "https://api-http-web.hangarlab.dev", Machine: machineName("api"), Node: "n1",
	}, nil); err != nil {
		t.Fatal(err)
	}
}

// containerMove is what moving api names.
var containerMove = []string{"Container/api", "Disk/cache"}

func secretIn(t *testing.T, s *Server, system context.Context, project, name string) *secretsv1alpha1.Secret {
	t.Helper()
	return getIn[*secretsv1alpha1.Secret](t, s, system, registry.Secret, project, name)
}

// TestAStoppedContainerMovesWithWhatItOwns: a stopped container moves with
// the disk it mounts, its machine and its public port's endpoint, each
// keeping its uid; its machine gets an IPv4 address of the target's
// network and keeps its IPv6 one; its endpoint takes its hostname in the
// target for good, and the old one stays claimed; the Secrets it names are
// copied, with uids of their own, and open for their new keys to the same
// data, and the source's are left as they were. The preview says so
// beforehand, and is what the move does.
func TestAStoppedContainerMovesWithWhatItOwns(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedContainer(t, s, system, user)
	type key struct {
		r    registry.Resource
		name string
	}
	owned := []key{{registry.Container, "api"}, {registry.Machine, machineName("api")}, {registry.PublicEndpoint, "api-http"}, {registry.Disk, "cache"}}
	uids := map[string]string{} // by kind and name
	for _, k := range owned {
		obj, err := s.get(system, k.r, resource.Key{Project: "web", Name: k.name})
		if err != nil || obj == nil {
			t.Fatalf("%s %s: %v", k.r.Kind, k.name, err)
		}
		uids[k.r.Kind+"/"+k.name] = objectUID(obj)
	}
	sources := map[string]*secretsv1alpha1.Secret{"regcred": secretIn(t, s, system, "web", "regcred"), "ts": secretIn(t, s, system, "web", "ts")}

	preview, err := callMove(s, user, moveReq(true, containerMove...))
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.GetRefusals()) > 0 || preview.GetPreview() == "" {
		t.Fatalf("preview refused: %v", preview.GetRefusals())
	}
	if secretIn(t, s, system, "ops", "regcred") != nil || getIn[*computev1alpha1.Container](t, s, system, registry.Container, "ops", "api") != nil {
		t.Fatal("a preview wrote")
	}
	for _, want := range []struct{ what, was, now string }{
		{"DNS name", "api.web.hangar.internal", "api.ops.hangar.internal"},
		{"DNS name (alias on eth0)", "frontend.web.hangar.internal", "frontend.ops.hangar.internal"},
		{"network of eth0", "web/default", "ops/default"},
		{"security groups of eth0", "web/default", "ops/default"},
		{"IPv4 address of eth0", movedIPv4, "10.0.0.3/24"},
		{"IPv6 address of eth0", movedIPv6, movedIPv6},
		{"URL", "https://api-http-web.hangarlab.dev", "https://api-http-ops.hangarlab.dev"},
		{"tailnet node", "api", "api"},
	} {
		c := changeOf(preview, want.what)
		if c.GetOldValue() != want.was || c.GetNewValue() != want.now {
			t.Errorf("change %q: %v, want %s to %s", want.what, c, want.was, want.now)
		}
	}
	if c := changeOf(preview, "URL"); !strings.Contains(c.GetNote(), "stops working for good, and its hostname is never given to anyone else") {
		t.Errorf("the URL change does not say the old one stops working for good: %q", c.GetNote())
	}
	if c := changeOf(preview, "tailnet node"); !strings.Contains(c.GetNote(), "keeps its identity") {
		t.Errorf("the tailnet change does not say a node keeps its identity: %q", c.GetNote())
	}
	// Its machine, endpoint and Secrets under it, a disk named on its own;
	// only the URL is for the user to act on: a container is told its new
	// addresses.
	wantOutline(t, preview,
		"Container/api MOVES_WITH project",
		"Container/api CHANGED DNS name",
		"Container/api CHANGED DNS name (alias on eth0)",
		"Container/api CHANGED network of eth0",
		"Container/api CHANGED security groups of eth0",
		"Container/api CHANGED IPv4 address of eth0",
		"Container/api KEPT IPv6 address of eth0",
		"Container/api KEPT tailnet node",
		"Machine/"+machineName("api")+" (Container/api) MOVES_WITH project",
		"PublicEndpoint/api-http (Container/api) MOVES_WITH project",
		"PublicEndpoint/api-http (Container/api) CHANGED URL !",
		"Secret/regcred (Container/api) COPIED secret regcred",
		"Secret/ts (Container/api) COPIED secret ts",
		"Disk/cache MOVES_WITH project",
	)
	if c := changeOf(preview, "secret regcred"); c.GetOldValue() != "" || c.GetNewValue() != "" || !strings.Contains(c.GetNote(), "Copied to project ops for container api") {
		t.Errorf("the secret change %v", c)
	}

	req := moveReq(false, containerMove...)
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
	for _, k := range owned {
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
	nic := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", machineName("api")).GetSpec().GetInterfaces()[0]
	if nic.GetIpv4() != "10.0.0.3/24" || nic.GetIpv6() != movedIPv6 || nic.GetNetwork() != "default" || !slices.Equal(nic.GetAliases(), []string{"frontend"}) {
		t.Errorf("moved machine's interface %v", nic)
	}
	ep := getIn[*networkv1alpha1.PublicEndpoint](t, s, system, registry.PublicEndpoint, "ops", "api-http")
	if st := ep.GetStatus(); st.GetHostname() != "" || st.GetUrl() != "" || st.GetMachine() != "" || st.GetNode() != "" {
		t.Errorf("the moved endpoint's status still says where it was served: %v", st)
	}
	for _, project := range []string{"web", "ops"} {
		claim := endpointClaim(resource.Key{Project: project, Name: "api-http"})
		o, err := s.store.Get(system, claim.key)
		if err != nil {
			t.Errorf("the claim on %s: %v", claim.what, err)
		} else if string(o.Data) != claim.holder {
			t.Errorf("the claim on %s is held by %q", claim.what, o.Data)
		}
	}
	for name, src := range sources {
		if now := secretIn(t, s, system, "web", name); !proto.Equal(now, src) {
			t.Errorf("secret %s of web changed: %v, was %v", name, now, src)
		}
		cp := secretIn(t, s, system, "ops", name)
		if cp == nil {
			t.Errorf("secret %s not copied to ops", name)
			continue
		}
		if cp.GetMetadata().GetUid() == src.GetMetadata().GetUid() {
			t.Errorf("the copy of secret %s has the source's uid", name)
		}
		if cp.GetSpec().GetType() != src.GetSpec().GetType() {
			t.Errorf("the copy of secret %s is of type %v", name, cp.GetSpec().GetType())
		}
		if !maps.Equal(cp.GetMetadata().GetLabels(), src.GetMetadata().GetLabels()) || !maps.Equal(cp.GetMetadata().GetAnnotations(), src.GetMetadata().GetAnnotations()) {
			t.Errorf("the copy of secret %s has labels %v and annotations %v, the source %v and %v", name,
				cp.GetMetadata().GetLabels(), cp.GetMetadata().GetAnnotations(), src.GetMetadata().GetLabels(), src.GetMetadata().GetAnnotations())
		}
		got, err := s.cfg.Secrets.Open(secretObject(cp), cp.GetSpec().GetSealed())
		if err != nil {
			t.Errorf("the copy of secret %s does not open for its new key: %v", name, err)
			continue
		}
		want, err := s.cfg.Secrets.Open(secretObject(src), src.GetSpec().GetSealed())
		if err != nil {
			t.Fatal(err)
		}
		if !maps.EqualFunc(got, want, bytes.Equal) {
			t.Errorf("the copy of secret %s holds other data", name)
		}
		if _, err := s.cfg.Secrets.Open(secretObject(src), cp.GetSpec().GetSealed()); err == nil {
			t.Errorf("the copy of secret %s opens for the source's key", name)
		}
	}
	// The moved container is applied as any other.
	c := getIn[*computev1alpha1.Container](t, s, system, registry.Container, "ops", "api")
	c.Metadata.Labels = map[string]string{"moved": "yes"}
	if _, err := s.backend(registry.Container).Apply(user, c); err != nil {
		t.Errorf("applying the moved container: %v", err)
	}
}

// TestAContainerMoveIsRefusedSayingWhy: each case that keeps a container
// from moving is answered by a preview as a refusal naming it, and refuses
// the move, which then writes nothing.
func TestAContainerMoveIsRefusedSayingWhy(t *testing.T) {
	t.Parallel()
	inOps := func(t *testing.T, s *Server, ctx context.Context, r registry.Resource, obj proto.Message) {
		t.Helper()
		if _, err := s.backend(r).Apply(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, s *Server, system, user context.Context)
		objs   []string
		target string
		want   string
	}{
		{name: "the container asks to run", setup: func(t *testing.T, s *Server, system, user context.Context) {
			c := getIn[*computev1alpha1.Container](t, s, system, registry.Container, "web", "api")
			c.Spec.RunState = computev1alpha1.ContainerRunState_CONTAINER_RUN_STATE_RUNNING
			applyCtr(t, s, user, c)
		}, want: "container api is not asked to stop: stop it (hangar stop ct api)"},
		{name: "the machine is not reported stopped", setup: func(t *testing.T, s *Server, system, user context.Context) {
			m := getMachine(t, s, system, resource.Key{Project: "web", Name: machineName("api")})
			reportMachine(t, s, system, m, computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING, m.GetMetadata().GetGeneration())
		}, want: "container api has not been reported stopped yet: wait until it has (hangar stop ct api --wait)"},
		{name: "a disk the container mounts is left out", objs: []string{"Container/api"},
			want: "container api mounts disk cache, which is not in the move"},
		{name: "a container mounting a disk moved is left out", objs: []string{"Disk/cache"},
			want: "disk cache is mounted by container api, which is not in the move"},
		{name: "the container mounts a file share", setup: func(t *testing.T, s *Server, system, user context.Context) {
			c := getIn[*computev1alpha1.Container](t, s, system, registry.Container, "web", "api")
			c.Spec.Volumes = append(c.Spec.Volumes, &computev1alpha1.ContainerVolume{Type: "volume", SourceKind: sourceKindFileShare, Source: "files", Target: "/files"})
			applyCtr(t, s, user, c)
		}, want: "container api mounts file share files, which is not in the move: name it too"},
		{name: "an address points at the container", setup: func(t *testing.T, s *Server, system, user context.Context) {
			inOps(t, s, user, registry.Address, &networkv1alpha1.Address{
				Metadata: &metav1.ObjectMeta{Project: "web", Name: "api-ip"},
				Spec: &networkv1alpha1.AddressSpec{Target: &networkv1alpha1.AddressTarget{
					Object: &networkv1alpha1.AddressTarget_Container{Container: "api"}, Interface: "eth0",
				}},
			})
		}, want: "address api-ip points at container api"},
		{name: "a port forward points at the container", setup: func(t *testing.T, s *Server, system, user context.Context) {
			applyForward(t, s, user, forward("api-ssh", "api", "eth0", networkv1alpha1.Protocol_PROTOCOL_TCP, 22))
		}, want: "port forward api-ssh points at container api"},
		{name: "a public endpoint of the user's points at the container", setup: func(t *testing.T, s *Server, system, user context.Context) {
			inOps(t, s, user, registry.PublicEndpoint, endpoint("api-site", "api", 8080, private))
		}, want: "public endpoint api-site points at container api"},
		{name: "an endpoint service points at the container", setup: func(t *testing.T, s *Server, system, user context.Context) {
			inOps(t, s, user, registry.EndpointService, service("api-svc", "api", networkv1alpha1.Protocol_PROTOCOL_TCP, 8080, ""))
		}, want: "endpoint service api-svc points at container api"},
		{name: "a public endpoint in the target names the container", setup: func(t *testing.T, s *Server, system, user context.Context) {
			inOps(t, s, user, registry.PublicEndpoint, endpointIn("ops", "site", "api", 8080, private))
		}, want: "public endpoint site in project ops names container api"},
		{name: "the target holds a container of the name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			c := ctr("api")
			c.Metadata.Project = "ops"
			applyCtr(t, s, user, c)
		}, want: "project ops already has a container named api"},
		{name: "the target holds a machine of the name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			m := machine(machineName("api"), "n1")
			m.Metadata.Project = "ops"
			inOps(t, s, system, registry.Machine, m)
		}, want: "project ops already has a machine named ct-api"},
		{name: "the target holds an endpoint of the name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			inOps(t, s, user, registry.PublicEndpoint, endpointIn("ops", "api-http", "other", 8080, private))
		}, want: "project ops already has a public endpoint named api-http"},
		{name: "another endpoint holds the hostname in the target", setup: func(t *testing.T, s *Server, system, user context.Context) {
			// Endpoint api of project http-ops has the label api-http-ops,
			// which api-http would have in ops.
			project(t, s, user, "http-ops")
			inOps(t, s, user, registry.PublicEndpoint, endpointIn("http-ops", "api", "x", 8080, private))
		}, want: `public endpoint api-http: its hostname label "api-http-ops" in project ops is held by another public endpoint`},
		{name: "the endpoint's hostname is not a DNS label in the target", setup: func(t *testing.T, s *Server, system, user context.Context) {
			project(t, s, user, strings.Repeat("o", 55))
		}, target: strings.Repeat("o", 55), want: "public endpoint api-http: hostname label"},
		{name: "the alias is held in the target", setup: func(t *testing.T, s *Server, system, user context.Context) {
			c := ctr("frontend")
			c.Metadata.Project = "ops"
			applyCtr(t, s, user, c)
		}, want: `container api: alias "frontend" is the name of`},
		{name: "the target's own limits", setup: func(t *testing.T, s *Server, system, user context.Context) {
			obj, err := s.get(system, registry.Project, resource.Key{Name: "ops"})
			if err != nil {
				t.Fatal(err)
			}
			p := obj.(*tenancyv1alpha1.Project)
			p.Spec.Limits = &tenancyv1alpha1.Limits{PublicEndpoints: proto.Int32(0)}
			inOps(t, s, user, registry.Project, p)
		}, want: `quota exceeded: project "ops"'s public_endpoints limit is 0`},
		{name: "the target has the secret with other data", setup: func(t *testing.T, s *Server, system, user context.Context) {
			sec := registrySecret("regcred", dockerConfig("registry.example.com", "deploy", "another"))
			sec.Metadata.Project = "ops"
			inOps(t, s, user, registry.Secret, sec)
		}, want: "project ops already has a secret regcred whose data differs from the one container api names in project web: give it the same data, delete it, or name another secret instead"},
		{name: "the target has the secret of another type", setup: func(t *testing.T, s *Server, system, user context.Context) {
			sec := tailscaleSecret("regcred", movedAuthKey)
			sec.Metadata.Project = "ops"
			inOps(t, s, user, registry.Secret, sec)
		}, want: "project ops already has a secret regcred of another type than the one container api names in project web: delete it, or name another secret instead"},
		{name: "an endpoint the container owns is being deleted", setup: func(t *testing.T, s *Server, system, user context.Context) {
			ep := getIn[*networkv1alpha1.PublicEndpoint](t, s, system, registry.PublicEndpoint, "web", "api-http")
			ep.Metadata.Finalizers = []string{"test.hangar.dev/hold"}
			inOps(t, s, system, registry.PublicEndpoint, ep)
			if _, err := s.backend(registry.PublicEndpoint).Delete(system, resource.Key{Project: "web", Name: "api-http"}, nil); err != nil {
				t.Fatal(err)
			}
		}, want: "public endpoint api-http is being deleted: wait until it is gone, then move"},
		{name: "the target has an endpoint of a port's name", setup: func(t *testing.T, s *Server, system, user context.Context) {
			withAdminPort(t, s, system, user)
			inOps(t, s, user, registry.PublicEndpoint, endpointIn("ops", "api-admin", "other", 9000, private))
		}, want: "container api: project ops already has a public endpoint named api-admin, the one its public port admin would get there"},
		{name: "another endpoint holds a port's hostname in the target", setup: func(t *testing.T, s *Server, system, user context.Context) {
			withAdminPort(t, s, system, user)
			// Endpoint api of project admin-ops has the label api-admin-ops,
			// which api-admin would have in ops.
			project(t, s, user, "admin-ops")
			inOps(t, s, user, registry.PublicEndpoint, endpointIn("admin-ops", "api", "x", 9000, private))
		}, want: `container api: the endpoint of its public port admin would have the hostname label "api-admin-ops" in project ops, which is held by another public endpoint`},
		{name: "the target's secret is being deleted", setup: func(t *testing.T, s *Server, system, user context.Context) {
			sec := tailscaleSecret("ts", movedAuthKey)
			sec.Metadata.Project = "ops"
			sec.Metadata.Finalizers = []string{"test.hangar.dev/hold"}
			inOps(t, s, system, registry.Secret, sec)
			if _, err := s.backend(registry.Secret).Delete(user, resource.Key{Project: "ops", Name: "ts"}, nil); err != nil {
				t.Fatal(err)
			}
		}, want: "project ops has a secret ts that is being deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, system, user := moving(t)
			stoppedContainer(t, s, system, user)
			if tc.setup != nil {
				tc.setup(t, s, system, user)
			}
			objs := cmpOr(tc.objs, containerMove)
			req := moveReq(true, objs...)
			if tc.target != "" {
				req.TargetProject = tc.target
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
			if getIn[*computev1alpha1.Container](t, s, system, registry.Container, "web", "api") == nil {
				t.Error("a refused move moved the container")
			}
			if secretIn(t, s, system, req.GetTargetProject(), "ts") != nil && tc.name != "the target's secret is being deleted" {
				t.Error("a refused move copied a secret")
			}
		})
	}
}

// withAdminPort gives container api the public port admin, whose endpoint
// its controller has yet to make.
func withAdminPort(t *testing.T, s *Server, system, user context.Context) {
	t.Helper()
	c := getIn[*computev1alpha1.Container](t, s, system, registry.Container, "web", "api")
	c.Spec.Ports = append(c.Spec.Ports, &computev1alpha1.ContainerPort{Name: "admin", Port: 9000, Public: true})
	applyCtr(t, s, user, c)
}

func cmpOr(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

// TestAMoveUsesASecretTheTargetHas: a Secret the target has of the same
// type and data is used as it is, whether the two compare by their content
// HMACs, both sealed under the current KEK, or by their data, one sealed
// under a previous one; one the source does not have is copied from
// nowhere, and the preview says whether the container finds one in the
// target.
func TestAMoveUsesASecretTheTargetHas(t *testing.T) {
	t.Parallel()
	k1, k2 := secrets.NewKEK("k1"), secrets.NewKEK("k2")
	s, system, user := movingWith(t, withSecrets(keyring(t, k2, k1), nil))
	stoppedContainer(t, s, system, user)
	c := getIn[*computev1alpha1.Container](t, s, system, registry.Container, "web", "api")
	c.Spec.ImagePullSecrets = append(c.Spec.ImagePullSecrets, "gone", "theirs")
	applyCtr(t, s, user, c)
	for _, sec := range []*secretsv1alpha1.Secret{registrySecret("regcred", movedLogin), tailscaleSecret("ts", movedAuthKey), registrySecret("theirs", movedLogin)} {
		sec.Metadata.Project = "ops"
		if _, err := s.backend(registry.Secret).Apply(user, sec); err != nil {
			t.Fatal(err)
		}
	}
	// ts of ops as it was sealed under k1, before k2 was made current.
	have := secretIn(t, s, system, "ops", "ts")
	old, err := keyring(t, k1).Seal(secretObject(have), map[string][]byte{secrets.TailscaleAuthKey: []byte(movedAuthKey)})
	if err != nil {
		t.Fatal(err)
	}
	have.Spec.Sealed = old
	data, err := encode(have)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Update(system, s.backend(registry.Secret).storeKey(resource.Key{Project: "ops", Name: "ts"}), data, have.GetMetadata().GetResourceVersion()); err != nil {
		t.Fatal(err)
	}
	before := map[string]*secretsv1alpha1.Secret{"regcred": secretIn(t, s, system, "ops", "regcred"), "ts": secretIn(t, s, system, "ops", "ts")}

	res, err := callMove(s, user, moveReq(false, containerMove...))
	if err != nil {
		t.Fatal(err)
	}
	for name, was := range before {
		i := slices.IndexFunc(res.GetChanges(), func(c *tenancyv1alpha1.MoveChange) bool {
			return c.GetObject().GetKind() == registry.Secret.Kind && c.GetObject().GetName() == name
		})
		if i < 0 || res.GetChanges()[i].GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_REUSED {
			t.Errorf("secret %s: change %v, want reused", name, res.GetChanges())
		}
		if now := secretIn(t, s, system, "ops", name); !proto.Equal(now, was) {
			t.Errorf("secret %s of ops changed: %v, was %v", name, now, was)
		}
	}
	i := slices.IndexFunc(res.GetChanges(), func(c *tenancyv1alpha1.MoveChange) bool { return c.GetObject().GetName() == "gone" })
	if i < 0 || res.GetChanges()[i].GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MISSING ||
		!strings.Contains(res.GetChanges()[i].GetNote(), "Neither project web nor project ops has it, though container api names it") {
		t.Errorf("a secret neither project has: changes %v", res.GetChanges())
	}
	i = slices.IndexFunc(res.GetChanges(), func(c *tenancyv1alpha1.MoveChange) bool { return c.GetObject().GetName() == "theirs" })
	if i < 0 || res.GetChanges()[i].GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_REUSED || !strings.Contains(res.GetChanges()[i].GetNote(), "will use the one project ops has") {
		t.Errorf("a secret the target alone has: changes %v", res.GetChanges())
	}
	if secretIn(t, s, system, "ops", "gone") != nil {
		t.Error("a secret the source does not have was made in the target")
	}
	// By name, not in the order the container names them.
	var order []string
	for _, c := range res.GetChanges() {
		if c.GetObject().GetKind() == registry.Secret.Kind {
			order = append(order, c.GetObject().GetName())
		}
	}
	if want := []string{"gone", "regcred", "theirs", "ts"}; !slices.Equal(order, want) {
		t.Errorf("secrets in the order %v, want %v", order, want)
	}
}

// TestAContainerMoveHeldToAStalePreviewIsRefused: a Secret changed after
// the preview refuses a move held to it.
func TestAContainerMoveHeldToAStalePreviewIsRefused(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedContainer(t, s, system, user)
	preview, err := callMove(s, user, moveReq(true, containerMove...))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.backend(registry.Secret).Apply(user, registrySecret("regcred", dockerConfig("registry.example.com", "deploy", "rotated"))); err != nil {
		t.Fatal(err)
	}
	req := moveReq(false, containerMove...)
	req.Preview = preview.GetPreview()
	_, err = callMove(s, user, req)
	wantCodeOf(t, err, connect.CodeAborted, "a move held to a preview older than a change of a secret it copies")
	if secretIn(t, s, system, "ops", "regcred") != nil {
		t.Error("a move refused as stale copied a secret")
	}
}

// TestAContainerMoveNeedsGrantsOnWhatMovesWithIt: the caller needs delete
// in the source and apply in the target on each endpoint the container
// owns, and, for each Secret it names, get on Secrets in the source and
// apply on them in the target, even for one the source does not have.
func TestAContainerMoveNeedsGrantsOnWhatMovesWithIt(t *testing.T) {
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
			"test.mover":        authz.NewRole(authz.TenantLevel, perms(registry.Container, registry.Disk, registry.PublicEndpoint)...),
			"test.mover-no-eps": authz.NewRole(authz.TenantLevel, perms(registry.Container, registry.Disk)...),
			"test.secrets":      authz.NewRole(authz.ProjectLevel, authz.Permission(registry.Secret, authz.Apply)),
			"test.secrets-read": authz.NewRole(authz.ProjectLevel, authz.Permission(registry.Secret, authz.Get)),
		}
	})
	stoppedContainer(t, s, system, user)
	as := func(email string, roles map[string]*iamv1alpha1.BindingScope) context.Context {
		addMember(t, s, email)
		i := 0
		for role, scope := range roles {
			i++
			if _, err := s.backend(registry.RoleBinding).Apply(system, binding(usernameOf(email)+"-"+string(rune('a'+i)), email, role, scope)); err != nil {
				t.Fatal(err)
			}
		}
		return auth.WithPrincipal(user, auth.Principal{Type: auth.User, ID: email})
	}
	tenant := &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Tenant{Tenant: "acme"}}
	ops := &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Project{Project: "ops"}}
	web := &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Project{Project: "web"}}
	wantDenied := func(err error, what, says string) {
		t.Helper()
		wantCodeOf(t, err, connect.CodePermissionDenied, what)
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: the refusal %v does not say %q", what, err, says)
		}
	}

	_, err := callMove(s, as("noeps@example.com", map[string]*iamv1alpha1.BindingScope{"test.mover-no-eps": tenant, "test.secrets": ops, "test.secrets-read": web}), moveReq(true, containerMove...))
	wantDenied(err, "a move by someone who may not move the container's endpoint", "api-http")
	_, err = callMove(s, as("noapply@example.com", map[string]*iamv1alpha1.BindingScope{"test.mover": tenant, "test.secrets-read": web}), moveReq(true, containerMove...))
	wantDenied(err, "a move by someone who may not write secrets in the target", "may not apply secret regcred in project ops")
	noGet := as("noget@example.com", map[string]*iamv1alpha1.BindingScope{"test.mover": tenant, "test.secrets": ops})
	_, err = callMove(s, noGet, moveReq(true, containerMove...))
	wantDenied(err, "a move by someone who may not read secrets in the source", "may not get secret regcred in project web")
	res, err := callMove(s, as("mover@example.com", map[string]*iamv1alpha1.BindingScope{"test.mover": tenant, "test.secrets": ops, "test.secrets-read": web}), moveReq(true, containerMove...))
	if err != nil {
		t.Fatalf("a move by someone who may read secrets in the source and write them in the target: %v", err)
	}
	if len(res.GetRefusals()) > 0 {
		t.Errorf("refused: %v", res.GetRefusals())
	}

	// With no secret of the names in the source, not reading it there is
	// refused all the same, and says nothing of what either project holds.
	for _, n := range []string{"regcred", "ts"} {
		if _, err := s.backend(registry.Secret).Delete(user, resource.Key{Project: "web", Name: n}, nil); err != nil {
			t.Fatal(err)
		}
		if secretIn(t, s, system, "web", n) != nil {
			t.Fatalf("secret %s is still in web", n)
		}
	}
	_, err = callMove(s, noGet, moveReq(true, containerMove...))
	wantDenied(err, "a move naming secrets the source does not have, by someone who may not read secrets there", "may not get secret regcred in project web")
}

// TestAContainersInterfaceLandsWhereAsked: a request may name a moved
// container's interface, which lands on the network it names.
func TestAContainersInterfaceLandsWhereAsked(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedContainer(t, s, system, user)
	if _, err := s.backend(registry.Network).Apply(system, &networkv1alpha1.Network{
		Metadata: &metav1.ObjectMeta{Project: "ops", Name: "back"}, Spec: &networkv1alpha1.NetworkSpec{Ipv4Cidr: "10.1.0.0/24"},
	}); err != nil {
		t.Fatal(err)
	}
	req := moveReq(false, containerMove...)
	req.Interfaces = []*tenancyv1alpha1.MoveInterface{{Machine: &tenancyv1alpha1.MoveObject{Kind: "Container", Name: "api"}, Interface: "eth0", Network: "back"}}
	if _, err := callMove(s, user, req); err != nil {
		t.Fatal(err)
	}
	if nic := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "ops", machineName("api")).GetSpec().GetInterfaces()[0]; nic.GetNetwork() != "back" || nic.GetIpv4() != "10.1.0.2/24" {
		t.Errorf("moved interface %v, want on back at 10.1.0.2/24", nic)
	}
	if got := getIn[*computev1alpha1.Container](t, s, system, registry.Container, "ops", "api").GetSpec().GetInterfaces(); len(got) != 1 || got[0].GetNetwork() != "back" {
		t.Errorf("moved container's interfaces %v", got)
	}
	// A VM of the container's name is not the container.
	req = moveReq(true, containerMove...)
	req.Interfaces = []*tenancyv1alpha1.MoveInterface{{Machine: &tenancyv1alpha1.MoveObject{Kind: "VirtualMachine", Name: "api"}, Interface: "eth0"}}
	_, err := callMove(s, user, req)
	wantCodeOf(t, err, connect.CodeInvalidArgument, "an interface of a VM the move does not name")
}

// TestASecretBeingDeletedInTheSourceIsNotCopied: a source Secret being
// deleted is one the container already finds none of, and is not copied.
func TestASecretBeingDeletedInTheSourceIsNotCopied(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedContainer(t, s, system, user)
	sec := registrySecret("regcred", movedLogin)
	sec.Metadata.Labels = map[string]string{"team": "web"}
	sec.Metadata.Annotations = map[string]string{"note": "rotated monthly"}
	sec.Metadata.Finalizers = []string{"test.hangar.dev/hold"}
	if _, err := s.backend(registry.Secret).Apply(system, sec); err != nil {
		t.Fatal(err)
	}
	if _, err := s.backend(registry.Secret).Delete(user, resource.Key{Project: "web", Name: "regcred"}, nil); err != nil {
		t.Fatal(err)
	}
	if secretIn(t, s, system, "web", "regcred").GetMetadata().GetDeleteTime() == nil {
		t.Fatal("secret regcred is not being deleted")
	}
	res, err := callMove(s, user, moveReq(false, containerMove...))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(res.GetChanges(), func(c *tenancyv1alpha1.MoveChange) bool { return c.GetObject().GetName() == "regcred" })
	if i < 0 || res.GetChanges()[i].GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_MISSING {
		t.Errorf("secret regcred, being deleted: changes %v, want none copied", res.GetChanges())
	}
	if secretIn(t, s, system, "ops", "regcred") != nil {
		t.Error("a secret being deleted in the source was copied")
	}
}

// TestAMoveNotWrittenLeavesNothingInTheTarget: a preview, and a move
// refused after it has taken its endpoint's hostname and copied its
// Secrets, leave neither the hostname claim nor a copy in the target.
func TestAMoveNotWrittenLeavesNothingInTheTarget(t *testing.T) {
	t.Parallel()
	s, system, user := moving(t)
	stoppedContainer(t, s, system, user)
	claim := endpointClaim(resource.Key{Project: "ops", Name: "api-http"})
	nothingLeft := func(after string) {
		t.Helper()
		if _, err := s.store.Get(system, claim.key); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("after %s, the claim on %s in ops: %v", after, claim.what, err)
		}
		for _, n := range []string{"regcred", "ts"} {
			if secretIn(t, s, system, "ops", n) != nil {
				t.Errorf("after %s, secret %s is in ops", after, n)
			}
		}
	}
	if _, err := callMove(s, user, moveReq(true, containerMove...)); err != nil {
		t.Fatal(err)
	}
	nothingLeft("a preview")

	// The target's limits refuse it once it has written: tallied after.
	obj, err := s.get(system, registry.Project, resource.Key{Name: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	p := obj.(*tenancyv1alpha1.Project)
	p.Spec.Limits = &tenancyv1alpha1.Limits{PublicEndpoints: proto.Int32(0)}
	if _, err := s.backend(registry.Project).Apply(user, p); err != nil {
		t.Fatal(err)
	}
	_, err = callMove(s, user, moveReq(false, containerMove...))
	wantCodeOf(t, err, connect.CodeFailedPrecondition, "a move over the target's limits")
	nothingLeft("a refused move")
}
