package apiserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1/nodev1connect"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	secretsv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1/secretsv1alpha1connect"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
)

// opaqueCanary is a value no answer, log line or error may hold.
const opaqueCanary = "opaque-CANARY-x9Lw-value"

func opaqueSecret(name string, data map[string]string) *secretsv1alpha1.Secret {
	d := map[string][]byte{}
	for k, v := range data {
		d[k] = []byte(v)
	}
	return &secretsv1alpha1.Secret{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: name},
		Spec:     &secretsv1alpha1.SecretSpec{Type: secretsv1alpha1.SecretType_SECRET_TYPE_OPAQUE, Data: d},
	}
}

// secretEnv is an env var taking its value from key of Secret name.
func secretEnv(env, name, key string) *computev1alpha1.EnvVar {
	return &computev1alpha1.EnvVar{Name: env, ValueFrom: &computev1alpha1.EnvVarSource{
		SecretKeyRef: &computev1alpha1.SecretKeySelector{Name: name, Key: key},
	}}
}

// reading is ctr(name) reading the Secrets secs as files and env as env.
func reading(name string, secs []*computev1alpha1.ContainerSecret, env ...*computev1alpha1.EnvVar) *computev1alpha1.Container {
	c := ctr(name)
	c.Spec.Secrets, c.Spec.Env = secs, env
	return c
}

// TestOpaqueValuesAreNeverAnswered: no answer of an opaque Secret holds a
// value, nor does the container that reads it or its machine, an error or
// a log line; its status says its keys.
func TestOpaqueValuesAreNeverAnswered(t *testing.T) {
	t.Parallel()
	log := &lockedBuffer{}
	s, _, user := runningWith(t, func(c *Config) {
		withSecrets(keyring(t, secrets.NewKEK("k1")), log)(c)
		c.DisableControllers = false
	})
	b := s.backend(registry.Secret)
	res, err := b.Apply(user, opaqueSecret("db", map[string]string{"password": secretCanary, "user": "app"}))
	if err != nil {
		t.Fatal(err)
	}
	noValues(t, "apply", res.Object)
	applyCtr(t, s, user, reading("app", []*computev1alpha1.ContainerSecret{{Source: "db"}}, secretEnv("PASS", "db", "password")))
	waitSettled(t, s)
	got, err := b.Get(user, resource.Key{Project: "web", Name: "db"})
	if err != nil {
		t.Fatal(err)
	}
	noValues(t, "get", got)
	if keys := got.(*secretsv1alpha1.Secret).GetStatus().GetKeys(); !slices.Equal(keys, []string{"password", "user"}) {
		t.Errorf("status keys %v", keys)
	}
	list, err := b.List(user, resource.ListOptions{Project: "web"})
	if err != nil {
		t.Fatal(err)
	}
	noValues(t, "list", list.Items...)
	c, err := s.backend(registry.Container).Get(user, resource.Key{Project: "web", Name: "app"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.backend(registry.Machine).Get(user, resource.Key{Project: "web", Name: machineName("app")})
	if err != nil {
		t.Fatal(err)
	}
	noValues(t, "the container and its machine", c, m)
	bad := opaqueSecret("bad", map[string]string{"a/b": secretCanary})
	if _, err := b.Apply(user, bad); connect.CodeOf(err) != connect.CodeInvalidArgument || strings.Contains(err.Error(), secretCanary) {
		t.Errorf("a key that is no file name: %v", err)
	}
	deleted, err := b.Delete(user, resource.Key{Project: "web", Name: "db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	noValues(t, "delete", deleted.Object)
	if strings.Contains(log.String(), secretCanary) {
		t.Errorf("the log holds the value:\n%s", log.String())
	}
}

// TestWorkloadSecretsAreValidated: a container's secrets each name a Secret
// and a target that is a single path segment, unique, its source's name
// when empty; a key, if any, is a file name; a mode is permission bits. An
// env var takes a value or a Secret's key, not both. A machine's secrets
// have their target and mode set, which its controller does.
func TestWorkloadSecretsAreValidated(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	sec := func(source, target, key string, mode uint32) *computev1alpha1.ContainerSecret {
		return &computev1alpha1.ContainerSecret{Source: source, Target: target, Key: key, Mode: mode}
	}
	many := make([]*computev1alpha1.ContainerSecret, MaxContainerSecrets+1)
	for i := range many {
		many[i] = sec("s", "t"+strings.Repeat("x", i), "", 0)
	}
	for _, c := range []struct {
		what string
		secs []*computev1alpha1.ContainerSecret
		env  []*computev1alpha1.EnvVar
		ok   bool
	}{
		{"none", nil, nil, true},
		{"a secret by its name", []*computev1alpha1.ContainerSecret{sec("db", "", "", 0)}, nil, true},
		{"a key at a target, with an owner and mode", []*computev1alpha1.ContainerSecret{{Source: "db", Target: "db.pass", Key: "password", Uid: 1000, Gid: 1000, Mode: 0o440}}, nil, true},
		{"one secret at two targets", []*computev1alpha1.ContainerSecret{sec("db", "", "", 0), sec("db", "db-user", "user", 0)}, nil, true},
		{"an env var from a secret", nil, []*computev1alpha1.EnvVar{{Name: "PLAIN", Value: "x"}, secretEnv("PASS", "db", "password")}, true},
		{"mode 0777", []*computev1alpha1.ContainerSecret{sec("db", "", "", 0o777)}, nil, true},
		{"no source", []*computev1alpha1.ContainerSecret{sec("", "t", "", 0)}, nil, false},
		{"a source that is no name", []*computev1alpha1.ContainerSecret{sec("DB", "", "", 0)}, nil, false},
		{"a target with a slash", []*computev1alpha1.ContainerSecret{sec("db", "a/b", "", 0)}, nil, false},
		{"a target of ..", []*computev1alpha1.ContainerSecret{sec("db", "..", "", 0)}, nil, false},
		{"a target of .", []*computev1alpha1.ContainerSecret{sec("db", ".", "", 0)}, nil, false},
		{"a target of ..data, the guest's own", []*computev1alpha1.ContainerSecret{sec("db", "..data", "", 0)}, nil, false},
		{"a target too long", []*computev1alpha1.ContainerSecret{sec("db", strings.Repeat("t", 254), "", 0)}, nil, false},
		{"a key starting with ..", []*computev1alpha1.ContainerSecret{sec("db", "", "..x", 0)}, nil, false},
		{"a target twice", []*computev1alpha1.ContainerSecret{sec("db", "x", "", 0), sec("other", "x", "", 0)}, nil, false},
		{"a target that is another's source", []*computev1alpha1.ContainerSecret{sec("db", "", "", 0), sec("other", "db", "", 0)}, nil, false},
		{"a key with a slash", []*computev1alpha1.ContainerSecret{sec("db", "", "a/b", 0)}, nil, false},
		{"mode 01000", []*computev1alpha1.ContainerSecret{sec("db", "", "", 0o1000)}, nil, false},
		{"too many", many, nil, false},
		{"a value and a secret", nil, []*computev1alpha1.EnvVar{{Name: "PASS", Value: "x", ValueFrom: secretEnv("", "db", "password").GetValueFrom()}}, false},
		{"value_from naming nothing", nil, []*computev1alpha1.EnvVar{{Name: "PASS", ValueFrom: &computev1alpha1.EnvVarSource{}}}, false},
		{"no key", nil, []*computev1alpha1.EnvVar{secretEnv("PASS", "db", "")}, false},
		{"no secret", nil, []*computev1alpha1.EnvVar{secretEnv("PASS", "", "password")}, false},
		{"a key with a slash in env", nil, []*computev1alpha1.EnvVar{secretEnv("PASS", "db", "a/b")}, false},
		{"a key starting with .. in env", nil, []*computev1alpha1.EnvVar{secretEnv("PASS", "db", "..data")}, false},
		{"a key too long in env", nil, []*computev1alpha1.EnvVar{secretEnv("PASS", "db", strings.Repeat("k", 254))}, false},
		{"an env name with =", nil, []*computev1alpha1.EnvVar{secretEnv("A=B", "db", "password")}, false},
	} {
		_, err := s.backend(registry.Container).Apply(user, reading("checked", c.secs, c.env...))
		if c.ok && err != nil {
			t.Errorf("%s: %v", c.what, err)
		}
		if !c.ok && connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want invalid", c.what, err)
		}
	}
	mb := s.backend(registry.Machine)
	for what, cs := range map[string]*computev1alpha1.ContainerSecret{
		"no target": {Source: "db", Mode: 0o400},
		"no mode":   {Source: "db", Target: "db"},
	} {
		m := machine("checked", "")
		m.GetSpec().GetContainer().Secrets = []*computev1alpha1.ContainerSecret{cs}
		if _, err := mb.Apply(system, m); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("a machine's secret with %s: %v, want invalid", what, err)
		}
	}
	m := machine("checked", "")
	m.GetSpec().GetContainer().Secrets = []*computev1alpha1.ContainerSecret{{Source: "db", Target: "db", Mode: 0o400}}
	m.GetSpec().GetContainer().Env = []*computev1alpha1.EnvVar{secretEnv("PASS", "db", "password")}
	if _, err := mb.Apply(system, m); err != nil {
		t.Errorf("a machine as its controller writes it: %v", err)
	}
}

// TestNamingASecretNeedsUse: a container whose secrets or env name a Secret
// is applied only by a caller who holds secrets.secrets.use in its
// project, at every apply, whether the Secret exists or not. Root, the
// tenant's and project's owners and the project's editors apply one; a
// role that may apply containers but not use secrets (test.deployer) is
// refused for want of use, and applies one that names none or pulls with
// a Secret. The viewers are refused too, though for want of apply on
// containers: that they do not hold use is TestBuiltInRolesHoldExactly's
// to pin.
func TestNamingASecretNeedsUse(t *testing.T) {
	t.Parallel()
	const deployer = "test.deployer"
	s, system, user := runningWith(t, func(c *Config) {
		withSecrets(keyring(t, secrets.NewKEK("k1")), nil)(c)
		c.ExtraRoles = map[string]authz.Role{deployer: authz.NewRole(authz.ProjectLevel,
			authz.Permission(registry.Container, authz.Get), authz.Permission(registry.Container, authz.Apply))}
	})
	if _, err := s.backend(registry.Secret).Apply(user, opaqueSecret("db", map[string]string{"password": opaqueCanary})); err != nil {
		t.Fatal(err)
	}
	bound := func(email, role string, scope *iamv1alpha1.BindingScope) context.Context {
		addMember(t, s, email)
		if _, err := s.backend(registry.RoleBinding).Apply(system, binding(usernameOf(email), email, role, scope)); err != nil {
			t.Fatal(err)
		}
		return auth.WithPrincipal(system, auth.Principal{Type: auth.User, ID: email})
	}
	web := &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Project{Project: "web"}}
	callers := map[string]context.Context{
		"platform.root":  asRoot(t, s, system),
		"tenant.owner":   user,
		"project.owner":  bound("owner@example.com", "project.owner", web),
		"project.editor": bound("editor@example.com", "project.editor", web),
		"project.viewer": bound("viewer@example.com", "project.viewer", web),
		"tenant.viewer":  bound("tviewer@example.com", "tenant.viewer", &iamv1alpha1.BindingScope{Target: &iamv1alpha1.BindingScope_Tenant{Tenant: "acme"}}),
		deployer:         bound("deployer@example.com", deployer, web),
	}
	files := []*computev1alpha1.ContainerSecret{{Source: "db"}}
	for role, ctx := range callers {
		holds := role != deployer && !strings.HasSuffix(role, ".viewer")
		for what, c := range map[string]*computev1alpha1.Container{
			"files":                      reading("files-"+usernameOf(role), files),
			"env":                        reading("env-"+usernameOf(role), nil, secretEnv("PASS", "db", "password")),
			"a secret that is not there": reading("missing-"+usernameOf(role), nil, secretEnv("PASS", "nothing", "password")),
		} {
			_, err := s.backend(registry.Container).Apply(ctx, c)
			switch {
			case holds && err != nil:
				t.Errorf("%s, %s: %v", role, what, err)
			case !holds && connect.CodeOf(err) != connect.CodePermissionDenied:
				t.Errorf("%s, %s: %v, want denied", role, what, err)
			case role == deployer && !strings.Contains(err.Error(), "secrets.secrets.use"):
				t.Errorf("%s, %s: the refusal does not name secrets.secrets.use: %v", role, what, err)
			}
		}
	}
	dctx := callers[deployer]
	if _, err := s.backend(registry.Container).Apply(dctx, ctr("plain")); err != nil {
		t.Errorf("the deployer, a container that names no secret: %v", err)
	}
	pulling := ctr("pulling")
	pulling.Spec.ImagePullSecrets = []string{"db"}
	if _, err := s.backend(registry.Container).Apply(dctx, pulling); err != nil {
		t.Errorf("the deployer, a container that pulls with a secret: %v", err)
	}
	// At every apply, not only the one that first names it.
	c := getIn[*computev1alpha1.Container](t, s, system, registry.Container, "web", "files-tenant-owner")
	c.Spec.Image = "nginx:2"
	if _, err := s.backend(registry.Container).Apply(dctx, c); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("the deployer, changing the image of a container that names a secret: %v, want denied", err)
	}
}

// TestOnlyAnOpaqueSecretReachesAWorkload: a container naming a Secret of
// another type, as a file or in env, is refused, naming its type.
func TestOnlyAnOpaqueSecretReachesAWorkload(t *testing.T) {
	t.Parallel()
	s, _, user := runningWith(t, withSecrets(keyring(t, secrets.NewKEK("k1")), nil))
	sb := s.backend(registry.Secret)
	for _, sec := range []*secretsv1alpha1.Secret{
		registrySecret("reg", dockerConfig("ghcr.io", "me", secretCanary)), tailscaleSecret("ts", tailscaleCanary),
		opaqueSecret("db", map[string]string{"password": opaqueCanary}),
	} {
		if _, err := sb.Apply(user, sec); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, says string
	}{{"reg", "is of type registry-auth"}, {"ts", "is of type tailscale-auth"}} {
		for what, ct := range map[string]*computev1alpha1.Container{
			"files": reading("typed", []*computev1alpha1.ContainerSecret{{Source: c.name}}),
			"env":   reading("typed", nil, secretEnv("KEY", c.name, "authkey")),
		} {
			_, err := s.backend(registry.Container).Apply(user, ct)
			if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%s by %s: %v, want invalid saying %s", c.name, what, err, c.says)
			}
		}
	}
	if _, err := s.backend(registry.Container).Apply(user, reading("typed", []*computev1alpha1.ContainerSecret{{Source: "db"}}, secretEnv("PASS", "db", "password"))); err != nil {
		t.Errorf("an opaque secret: %v", err)
	}
}

// TestAMissingWorkloadSecretIsAWarning: a container naming a Secret that
// does not exist, or a key one does not hold, is admitted with a warning
// naming it; one whose Secrets and keys are all there has none.
func TestAMissingWorkloadSecretIsAWarning(t *testing.T) {
	t.Parallel()
	s, _, user := runningWith(t, func(c *Config) {
		withSecrets(keyring(t, secrets.NewKEK("k1")), nil)(c)
		c.DisableControllers = false
	})
	if _, err := s.backend(registry.Secret).Apply(user, opaqueSecret("db", map[string]string{"password": opaqueCanary, "user": "app"})); err != nil {
		t.Fatal(err)
	}
	// Its controller has said its keys.
	waitSettled(t, s)
	for _, c := range []struct {
		what string
		ct   *computev1alpha1.Container
		want []string
	}{
		{"all there", reading("ok", []*computev1alpha1.ContainerSecret{{Source: "db"}, {Source: "db", Target: "u", Key: "user"}}, secretEnv("PASS", "db", "password")), nil},
		{"a secret that is not there", reading("missing", []*computev1alpha1.ContainerSecret{{Source: "later"}}),
			[]string{`secret "later" does not exist in project "web"`}},
		{"a key that is not there", reading("nokey", []*computev1alpha1.ContainerSecret{{Source: "db", Key: "token"}}, secretEnv("PASS", "db", "pass")),
			[]string{`secret "db" in project "web" holds no key "token"`, `secret "db" in project "web" holds no key "pass"`}},
	} {
		res, err := s.backend(registry.Container).Apply(user, c.ct)
		if err != nil {
			t.Errorf("%s: %v", c.what, err)
			continue
		}
		if len(res.Warnings) != len(c.want) {
			t.Errorf("%s: warnings %q, want %d", c.what, res.Warnings, len(c.want))
			continue
		}
		for i, w := range c.want {
			if !strings.Contains(res.Warnings[i], w) {
				t.Errorf("%s: warning %q, want it to say %s", c.what, res.Warnings[i], w)
			}
		}
	}
}

// TestDeletingASecretInUseWarns: deleting a Secret is allowed while
// containers name it, and the answer names them; containers that pull with
// it, or are being deleted, are not named, and one no container names
// warns of nothing.
func TestDeletingASecretInUseWarns(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, withSecrets(keyring(t, secrets.NewKEK("k1")), nil))
	sb := s.backend(registry.Secret)
	for _, n := range []string{"db", "unused"} {
		if _, err := sb.Apply(user, opaqueSecret(n, map[string]string{"password": opaqueCanary})); err != nil {
			t.Fatal(err)
		}
	}
	pulling := ctr("pulling")
	pulling.Spec.ImagePullSecrets = []string{"db"}
	leaving := reading("leaving", []*computev1alpha1.ContainerSecret{{Source: "db"}})
	leaving.Metadata.Finalizers = []string{"test/hold"}
	for _, c := range []*computev1alpha1.Container{
		reading("files", []*computev1alpha1.ContainerSecret{{Source: "db"}}),
		reading("env", nil, secretEnv("PASS", "db", "password")),
		pulling, leaving,
	} {
		if _, err := s.backend(registry.Container).Apply(system, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.backend(registry.Container).Delete(system, resource.Key{Project: "web", Name: "leaving"}, nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler(auth.Chain{fixedAuth{auth.Principal{Type: auth.User, ID: "alice@example.com"}, true}}))
	t.Cleanup(srv.Close)
	res, err := secretsv1alpha1connect.NewSecretServiceClient(http.DefaultClient, srv.URL).
		DeleteSecret(t.Context(), connect.NewRequest(&secretsv1alpha1.DeleteSecretRequest{Project: "web", Name: "db"}))
	if err != nil {
		t.Fatalf("deleting a secret in use: %v", err)
	}
	if got := res.Msg.GetWarnings(); len(got) != 1 || !strings.Contains(got[0], `containers env, files still name secret "db"`) {
		t.Errorf("warnings %q, want one naming env and files", got)
	}
	if secretIn(t, s, system, "web", "db") != nil {
		t.Error("the secret in use is still there")
	}
	unused, err := sb.Delete(user, resource.Key{Project: "web", Name: "unused"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := unused.Warnings; len(got) != 0 {
		t.Errorf("a secret no container names: warnings %q", got)
	}
}

// TestResolveWorkloadSecrets: a node gets, for a container machine placed
// on it, each Secret the machine names, as files or in env, with only the
// keys it reads of one it does not mount whole, and its content HMAC; one
// that does not exist, is being deleted, or is not opaque comes with the
// reason and no data.
// No one else gets anything, a Secret the machine does not name is never
// given, and no log line holds a value.
func TestResolveWorkloadSecrets(t *testing.T) {
	t.Parallel()
	log := &lockedBuffer{}
	s, system, user := runningWith(t, func(c *Config) {
		withSecrets(keyring(t, secrets.NewKEK("k1")), log)(c)
		c.Nodes = []string{"n1", "n2"}
	})
	sb := s.backend(registry.Secret)
	for _, sec := range []*secretsv1alpha1.Secret{
		opaqueSecret("db", map[string]string{"password": opaqueCanary, "user": "app"}),
		opaqueSecret("api", map[string]string{"token": opaqueCanary, "other": opaqueCanary + "-other"}),
		opaqueSecret("unnamed", map[string]string{"x": opaqueCanary}),
		registrySecret("reg", dockerConfig("ghcr.io", "me", secretCanary)),
	} {
		if _, err := sb.Apply(user, sec); err != nil {
			t.Fatal(err)
		}
	}
	// A Secret whose deletion was accepted, held by a finalizer (which only
	// the system sets), is not given: its data is still stored.
	deleting := opaqueSecret("deleting", map[string]string{"password": opaqueCanary})
	deleting.Metadata.Finalizers = []string{"test/hold"}
	if _, err := sb.Apply(system, deleting); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Delete(user, resource.Key{Project: "web", Name: "deleting"}, nil); err != nil {
		t.Fatal(err)
	}
	if secretIn(t, s, system, "web", "deleting").GetMetadata().GetDeleteTime() == nil {
		t.Fatal("the held secret is not being deleted")
	}
	reads := func(name, node string, secs []*computev1alpha1.ContainerSecret, env ...*computev1alpha1.EnvVar) *computev1alpha1.Machine {
		m := machine(name, node)
		m.GetSpec().GetContainer().Secrets, m.GetSpec().GetContainer().Env = machineSecrets(secs), env
		return m
	}
	mb := s.backend(registry.Machine)
	leaving := reads("leaving-on-n1", "n1", []*computev1alpha1.ContainerSecret{{Source: "db"}})
	leaving.Metadata.Finalizers = []string{NodeCleanupFinalizer}
	for _, m := range []*computev1alpha1.Machine{
		reads("on-n1", "n1", []*computev1alpha1.ContainerSecret{{Source: "db"}, {Source: "reg"}, {Source: "gone"}, {Source: "deleting"}}, secretEnv("TOKEN", "api", "token")),
		reads("plain-on-n1", "n1", nil),
		reads("on-n2", "n2", []*computev1alpha1.ContainerSecret{{Source: "db"}}),
		reads("unplaced", "", []*computev1alpha1.ContainerSecret{{Source: "db"}}),
		reads("on-n3", "n3", []*computev1alpha1.ContainerSecret{{Source: "db"}}),
		leaving,
	} {
		if _, err := mb.Apply(system, m); err != nil {
			t.Fatalf("machine %s: %v", m.GetMetadata().GetName(), err)
		}
	}
	if _, err := mb.Delete(system, resource.Key{Project: "web", Name: "leaving-on-n1"}, nil); err != nil {
		t.Fatal(err)
	}
	h := workloadSecrets{s}
	ask := func(ctx context.Context, machine string) ([]*nodev1.WorkloadSecret, error) {
		res, err := h.ResolveWorkloadSecrets(ctx, connect.NewRequest(&nodev1.ResolveWorkloadSecretsRequest{Project: "web", Machine: machine}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetSecrets(), nil
	}
	n1, n2 := asNode(user, "n1"), asNode(user, "n2")
	got, err := ask(n1, "on-n1")
	if err != nil {
		t.Fatalf("its node: %v", err)
	}
	hmac := func(name string) string {
		return secretIn(t, s, system, "web", name).GetSpec().GetSealed().GetContentHmac()
	}
	want := []*nodev1.WorkloadSecret{
		{Name: "db", Data: map[string][]byte{"password": []byte(opaqueCanary), "user": []byte("app")}, ContentHmac: hmac("db")},
		{Name: "reg", Missing: "is of type registry-auth, not opaque"},
		{Name: "gone", Missing: "does not exist"},
		{Name: "deleting", Missing: "does not exist"},
		// Only the key its env reads.
		{Name: "api", Data: map[string][]byte{"token": []byte(opaqueCanary)}, ContentHmac: hmac("api")},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d secrets, want %d", len(got), len(want))
	}
	for i := range want {
		if !proto.Equal(got[i], want[i]) {
			t.Errorf("secret %d: got %s (%d keys), want %s (%d keys), missing %q", i, got[i].GetName(), len(got[i].GetData()), want[i].GetName(), len(want[i].GetData()), got[i].GetMissing())
		}
	}
	if want[0].GetContentHmac() == "" {
		t.Error("no content HMAC to compare")
	}
	if got, err := ask(n2, "on-n2"); err != nil || len(got) != 1 || got[0].GetName() != "db" {
		t.Errorf("the other node, for its own: %v, %v", got, err)
	}
	// Served, to nodes, as the other node-only services are.
	srv := httptest.NewServer(s.Handler(auth.Chain{fixedAuth{auth.Principal{Type: auth.Node, ID: "n2"}, true}}))
	t.Cleanup(srv.Close)
	if res, err := nodev1connect.NewWorkloadSecretServiceClient(http.DefaultClient, srv.URL).ResolveWorkloadSecrets(t.Context(),
		connect.NewRequest(&nodev1.ResolveWorkloadSecretsRequest{Project: "web", Machine: "on-n2"})); err != nil || len(res.Msg.GetSecrets()) != 1 {
		t.Errorf("over the API: %v", err)
	}
	if got, err := ask(n1, "plain-on-n1"); err != nil || len(got) != 0 {
		t.Errorf("a machine that names none: %v, %v", got, err)
	}
	for _, c := range []struct {
		what    string
		ctx     context.Context
		machine string
	}{
		{"another node's machine", n2, "on-n1"},
		{"a machine on no node", n1, "unplaced"},
		{"a machine being deleted", n1, "leaving-on-n1"},
		{"a machine that does not exist", n1, "nowhere"},
		{"an invalid name", n1, "On-N1"},
		{"a node this apiserver does not run", asNode(user, "n3"), "on-n3"},
		{"the project's owner", user, "on-n1"},
		{"the system", system, "on-n1"},
		{"a service token named as the node", auth.WithPrincipal(user, auth.Principal{Type: auth.ServiceToken, ID: "n1"}), "on-n1"},
	} {
		got, err := ask(c.ctx, c.machine)
		if connect.CodeOf(err) != connect.CodePermissionDenied || got != nil {
			t.Errorf("%s: %d secrets, %v; want denied", c.what, len(got), err)
			continue
		}
		if want := `may not have the secrets of machine "` + c.machine + `" in project "web"`; !strings.Contains(err.Error(), want) {
			t.Errorf("%s: the refusal %q does not read as every other", c.what, err)
		}
	}
	l := log.String()
	if !strings.Contains(l, "a workload secret given") || !strings.Contains(l, "content_hmac="+hmac("db")) {
		t.Errorf("the log does not say what was given, by HMAC:\n%s", l)
	}
	// As a log line could hold it: as text, as bytes, or in base64.
	asBytes := fmt.Sprintf("%v", []byte(opaqueCanary))
	for _, v := range []string{"CANARY", secretCanary, asBytes, base64.StdEncoding.EncodeToString([]byte(opaqueCanary))} {
		if strings.Contains(l, v) {
			t.Errorf("the log holds a value, as %s:\n%s", v, l)
		}
	}
}

// TestWorkloadSecretsAreMirrored: a container's machine carries its
// secrets with their targets and modes set, its env as written, and the
// content HMAC of each Secret they name, empty for one missing or not
// opaque. Applying new data to a Secret changes only that HMAC, and
// changes the machine's spec nowhere else.
func TestWorkloadSecretsAreMirrored(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, func(c *Config) {
		withSecrets(keyring(t, secrets.NewKEK("k1")), nil)(c)
		c.DisableControllers = false
	})
	sb := s.backend(registry.Secret)
	for _, sec := range []*secretsv1alpha1.Secret{
		opaqueSecret("db", map[string]string{"password": opaqueCanary}),
		opaqueSecret("api", map[string]string{"token": opaqueCanary}),
		registrySecret("reg", dockerConfig("ghcr.io", "me", secretCanary)),
	} {
		if _, err := sb.Apply(user, sec); err != nil {
			t.Fatal(err)
		}
	}
	files := []*computev1alpha1.ContainerSecret{{Source: "db"}, {Source: "db", Target: "pw", Key: "password", Uid: 7, Mode: 0o440}, {Source: "later"}}
	c := reading("app", files, &computev1alpha1.EnvVar{Name: "PLAIN", Value: "x"}, secretEnv("TOKEN", "api", "token"), secretEnv("PW", "pw", "password"))
	applyCtr(t, s, user, c)
	waitSettled(t, s)
	m := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "web", machineName("app"))
	boot := m.GetSpec().GetContainer()
	wantSecrets := []*computev1alpha1.ContainerSecret{
		{Source: "db", Target: "db", Mode: 0o400}, {Source: "db", Target: "pw", Key: "password", Uid: 7, Mode: 0o440}, {Source: "later", Target: "later", Mode: 0o400},
	}
	for i, w := range wantSecrets {
		if i >= len(boot.GetSecrets()) || !proto.Equal(boot.GetSecrets()[i], w) {
			t.Errorf("mirrored secrets %v, want %v", boot.GetSecrets(), wantSecrets)
			break
		}
	}
	if len(boot.GetEnv()) != 3 || !proto.Equal(boot.GetEnv()[1], secretEnv("TOKEN", "api", "token")) {
		t.Errorf("mirrored env %v", boot.GetEnv())
	}
	contents := func(m *computev1alpha1.Machine) map[string]string {
		out := map[string]string{}
		for _, c := range m.GetSpec().GetContainer().GetSecretContents() {
			out[c.GetName()] = c.GetContentHmac()
		}
		return out
	}
	was := contents(m)
	dbHMAC := secretIn(t, s, system, "web", "db").GetSpec().GetSealed().GetContentHmac()
	if want := map[string]string{"db": dbHMAC, "later": "", "api": secretIn(t, s, system, "web", "api").GetSpec().GetSealed().GetContentHmac(), "pw": ""}; len(was) != 4 ||
		was["db"] != want["db"] || was["api"] != want["api"] || was["later"] != "" || dbHMAC == "" {
		t.Errorf("secret contents %v, want %v", was, want)
	}

	if _, err := sb.Apply(user, opaqueSecret("db", map[string]string{"password": "rotated"})); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, s)
	now := getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "web", machineName("app"))
	got := contents(now)
	if got["db"] == was["db"] || got["db"] != secretIn(t, s, system, "web", "db").GetSpec().GetSealed().GetContentHmac() {
		t.Errorf("after new data, db's HMAC is %q, was %q", got["db"], was["db"])
	}
	if got["api"] != was["api"] || got["later"] != "" {
		t.Errorf("after new data in db, the others changed: %v, were %v", got, was)
	}
	before, after := proto.Clone(m.GetSpec()).(*computev1alpha1.MachineSpec), proto.Clone(now.GetSpec()).(*computev1alpha1.MachineSpec)
	before.GetContainer().SecretContents, after.GetContainer().SecretContents = nil, nil
	if !proto.Equal(before, after) {
		t.Errorf("new data changed the machine's spec beyond the HMAC:\n%v\nwas\n%v", after, before)
	}

	// A Secret made later under a name already named is seen, unless it is
	// not opaque.
	if _, err := sb.Apply(user, opaqueSecret("later", map[string]string{"k": "v"})); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Apply(user, registrySecret("pw", dockerConfig("ghcr.io", "me", secretCanary))); err != nil {
		t.Fatal(err)
	}
	waitSettled(t, s)
	got = contents(getIn[*computev1alpha1.Machine](t, s, system, registry.Machine, "web", machineName("app")))
	if got["later"] == "" {
		t.Error("a secret made after the container names it has no HMAC on its machine")
	}
	if h, ok := got["pw"]; !ok || h != "" {
		t.Errorf("a registry-auth secret made under a name named: HMAC %q, %t; want empty", h, ok)
	}
}

// TestASecretsStatusIsTheMachines: a container that names Secrets says what
// its own machine's node says it holds of them, and nothing of a Secret it
// does not name; one that names none says nothing.
func TestASecretsStatusIsTheMachines(t *testing.T) {
	t.Parallel()
	c := reading("app", []*computev1alpha1.ContainerSecret{{Source: "db"}}, secretEnv("TOKEN", "api", "token"))
	c.Metadata.Uid = "c-uid"
	m := machine(machineName("app"), "n1")
	m.Metadata.OwnerReferences = []*metav1.OwnerReference{{Kind: "Container", Name: "app", Uid: "c-uid", Controller: true}}
	m.Status = &computev1alpha1.MachineStatus{Secrets: []*computev1alpha1.ContainerSecretStatus{
		{Name: "db", DeliveredHmac: "h1"}, {Name: "api", DeliveredHmac: "h2", EnvHmac: "h0"}, {Name: "dropped", DeliveredHmac: "h3"},
	}}
	got := containerSecretStatus(c, m)
	if len(got) != 2 || !proto.Equal(got[0], m.Status.Secrets[0]) || !proto.Equal(got[1], m.Status.Secrets[1]) {
		t.Errorf("status %v", got)
	}
	m.Metadata.OwnerReferences[0].Uid = "another"
	if got := containerSecretStatus(c, m); got != nil {
		t.Errorf("from a machine not its own: %v", got)
	}
	m.Metadata.OwnerReferences[0].Uid = "c-uid"
	c.Spec.Secrets, c.Spec.Env = nil, nil
	if got := containerSecretStatus(c, m); got != nil {
		t.Errorf("a container that names none: %v", got)
	}
}

// TestAnExecTakesNoSecretEnv: an exec's env holds values alone.
func TestAnExecTakesNoSecretEnv(t *testing.T) {
	t.Parallel()
	err := checkExecStart(&computev1alpha1.MachineExecStart{Command: []string{"sh"}, Env: []*computev1alpha1.EnvVar{secretEnv("PASS", "db", "password")}})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("an exec with value_from: %v, want invalid", err)
	}
}

// TestAMovedContainersWorkloadSecretsAreCopied: moving a container copies
// the Secrets its processes read, as those it pulls with, and needs
// secrets.secrets.use in the target, as applying it there would.
func TestAMovedContainersWorkloadSecretsAreCopied(t *testing.T) {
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
			"test.mover":   authz.NewRole(authz.TenantLevel, perms(registry.Container, registry.Disk, registry.PublicEndpoint, registry.Secret)...),
			"test.use-ops": authz.NewRole(authz.ProjectLevel, authz.SecretUse),
		}
	})
	stoppedContainer(t, s, system, user)
	if _, err := s.backend(registry.Secret).Apply(user, opaqueSecret("creds", map[string]string{"password": opaqueCanary})); err != nil {
		t.Fatal(err)
	}
	c := getIn[*computev1alpha1.Container](t, s, system, registry.Container, "web", "api")
	c.Spec.Secrets = []*computev1alpha1.ContainerSecret{{Source: "creds"}}
	c.Spec.Env = []*computev1alpha1.EnvVar{secretEnv("PASS", "envonly", "password")}
	if _, err := s.backend(registry.Container).Apply(user, c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.backend(registry.Secret).Apply(user, opaqueSecret("envonly", map[string]string{"password": opaqueCanary})); err != nil {
		t.Fatal(err)
	}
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

	_, err := callMove(s, as("nouse@example.com", map[string]*iamv1alpha1.BindingScope{"test.mover": tenant, "test.use-ops": web}), moveReq(true, containerMove...))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a move by someone who may not use secrets in the target")
	if err == nil || !strings.Contains(err.Error(), `read secret "creds" in project "ops": that needs secrets.secrets.use there`) {
		t.Errorf("the refusal %v does not say what it needs", err)
	}
	if _, err := callMove(s, as("use@example.com", map[string]*iamv1alpha1.BindingScope{"test.mover": tenant, "test.use-ops": ops}), moveReq(true, containerMove...)); err != nil {
		t.Errorf("a move by someone who may use secrets in the target: %v", err)
	}

	res, err := callMove(s, user, moveReq(false, containerMove...))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"creds", "envonly"} {
		i := slices.IndexFunc(res.GetChanges(), func(c *tenancyv1alpha1.MoveChange) bool {
			return c.GetObject().GetKind() == registry.Secret.Kind && c.GetObject().GetName() == n
		})
		if i < 0 || res.GetChanges()[i].GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_COPIED {
			t.Errorf("secret %s: changes %v, want copied", n, res.GetChanges())
		}
		copied := secretIn(t, s, system, "ops", n)
		if copied.GetSpec().GetType() != secretsv1alpha1.SecretType_SECRET_TYPE_OPAQUE {
			t.Errorf("secret %s in ops: %v", n, copied)
		}
		data, err := s.cfg.Secrets.Open(secretObject(copied), copied.GetSpec().GetSealed())
		if err != nil || string(data["password"]) != opaqueCanary {
			t.Errorf("secret %s in ops does not open to its data: %v", n, err)
		}
	}
}
