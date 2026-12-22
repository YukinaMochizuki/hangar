package apiserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	iamv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/iam/v1alpha1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	secretsv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1"
	tenancyv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/tenancy/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
)

// vmReading is a VM of project web, booting the image noble, whose guest
// reads the Secrets names.
func vmReading(name string, names ...string) *computev1alpha1.VirtualMachine {
	vm := vmFromImage(name, "noble")
	vm.Spec.Secrets = names
	return vm
}

// withNoble gives the platform the image noble, which vmReading boots.
func withNoble(t *testing.T, s *Server, system context.Context) {
	t.Helper()
	if _, err := s.backend(registry.Image).Apply(system, image("noble")); err != nil {
		t.Fatal(err)
	}
}

// firmwareReading is a machine on node booting the disk root-<name>
// through the firmware, as a VM's controller writes it, naming the Secrets
// names.
func firmwareReading(name, node string, names ...string) *computev1alpha1.Machine {
	m := vmMachine(name, "root-"+name, node, computev1alpha1.MachineRunState_MACHINE_RUN_STATE_RUNNING)
	m.Metadata.Name = name
	m.GetSpec().GetFirmware().Secrets = names
	return m
}

// withRoots makes the disk each of machines boots.
func withRoots(t *testing.T, s *Server, user context.Context, machines ...*computev1alpha1.Machine) {
	t.Helper()
	for _, m := range machines {
		if root := m.GetSpec().GetFirmware().GetRootDisk(); root != "" {
			if _, err := s.backend(registry.Disk).Apply(user, disk(root, "10Gi")); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestAVMsSecretsAreValidated: a VM's secrets each name a Secret by a valid
// name, once, at most MaxVMSecrets of them; its machine's are checked
// alike.
func TestAVMsSecretsAreValidated(t *testing.T) {
	t.Parallel()
	s, system, user := running(t)
	withNoble(t, s, system)
	withRoots(t, s, user, firmwareReading("checked-machine", ""))
	many := make([]string, MaxVMSecrets+1)
	for i := range many {
		many[i] = fmt.Sprintf("s%d", i)
	}
	for _, c := range []struct {
		what  string
		names []string
		ok    bool
	}{
		{"none", nil, true},
		{"two", []string{"db", "api"}, true},
		{"as many as allowed", many[:MaxVMSecrets], true},
		{"too many", many, false},
		{"a name twice", []string{"db", "api", "db"}, false},
		{"an empty name", []string{""}, false},
		{"a name that is no name", []string{"DB"}, false},
		{"a path", []string{"db/password"}, false},
	} {
		_, err := s.backend(registry.VirtualMachine).Apply(user, vmReading("checked", c.names...))
		if c.ok && err != nil {
			t.Errorf("%s: %v", c.what, err)
		}
		if !c.ok && connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v, want invalid", c.what, err)
		}
		m := firmwareReading("checked-machine", "", c.names...)
		_, err = s.backend(registry.Machine).Apply(system, m)
		if c.ok && err != nil {
			t.Errorf("a machine's, %s: %v", c.what, err)
		}
		if !c.ok && connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("a machine's, %s: %v, want invalid", c.what, err)
		}
	}
}

// TestNamingASecretInAVMNeedsUse: a VM whose spec names a Secret is applied
// only by a caller who holds secrets.secrets.use in its project, at every
// apply, whether the Secret exists or not. Root, the tenant's and
// project's owners and the project's editors apply one; a role that may
// apply VMs but not use secrets (test.deployer) is refused for want of
// use, and applies one that names none.
func TestNamingASecretInAVMNeedsUse(t *testing.T) {
	t.Parallel()
	const deployer = "test.deployer"
	s, system, user := runningWith(t, func(c *Config) {
		withSecrets(keyring(t, secrets.NewKEK("k1")), nil)(c)
		c.ExtraRoles = map[string]authz.Role{deployer: authz.NewRole(authz.ProjectLevel,
			authz.Permission(registry.VirtualMachine, authz.Get), authz.Permission(registry.VirtualMachine, authz.Apply),
			authz.Permission(registry.Disk, authz.Get), authz.Permission(registry.Disk, authz.Apply))}
	})
	withNoble(t, s, system)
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
		deployer:         bound("deployer@example.com", deployer, web),
	}
	for role, ctx := range callers {
		holds := role != deployer
		for what, vm := range map[string]*computev1alpha1.VirtualMachine{
			"a secret":                   vmReading("reads-"+usernameOf(role), "db"),
			"a secret that is not there": vmReading("missing-"+usernameOf(role), "nothing"),
		} {
			_, err := s.backend(registry.VirtualMachine).Apply(ctx, vm)
			switch {
			case holds && err != nil:
				t.Errorf("%s, %s: %v", role, what, err)
			case !holds && connect.CodeOf(err) != connect.CodePermissionDenied:
				t.Errorf("%s, %s: %v, want denied", role, what, err)
			case !holds && !strings.Contains(err.Error(), "secrets.secrets.use"):
				t.Errorf("%s, %s: the refusal does not name secrets.secrets.use: %v", role, what, err)
			}
		}
	}
	dctx := callers[deployer]
	if _, err := s.backend(registry.VirtualMachine).Apply(dctx, vmReading("plain")); err != nil {
		t.Errorf("the deployer, a VM that names no secret: %v", err)
	}
	// At every apply, not only the one that first names it.
	vm := getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "web", "reads-tenant-owner")
	vm.Spec.UserData = "#cloud-config\n{}\n"
	if _, err := s.backend(registry.VirtualMachine).Apply(dctx, vm); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("the deployer, changing the user-data of a VM that names a secret: %v, want denied", err)
	}
}

// TestOnlyAnOpaqueSecretReachesAVM: a VM naming a Secret of another type is
// refused, naming its type.
func TestOnlyAnOpaqueSecretReachesAVM(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, withSecrets(keyring(t, secrets.NewKEK("k1")), nil))
	withNoble(t, s, system)
	sb := s.backend(registry.Secret)
	for _, sec := range []*secretsv1alpha1.Secret{
		registrySecret("reg", dockerConfig("ghcr.io", "me", secretCanary)), tailscaleSecret("ts", tailscaleCanary),
		opaqueSecret("db", map[string]string{"password": opaqueCanary}),
	} {
		if _, err := sb.Apply(user, sec); err != nil {
			t.Fatal(err)
		}
	}
	for name, says := range map[string]string{"reg": "is of type registry-auth", "ts": "is of type tailscale-auth"} {
		_, err := s.backend(registry.VirtualMachine).Apply(user, vmReading("typed", "db", name))
		if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want invalid saying %s", name, err, says)
		}
	}
	if _, err := s.backend(registry.VirtualMachine).Apply(user, vmReading("typed", "db")); err != nil {
		t.Errorf("an opaque secret: %v", err)
	}
}

// TestAMissingVMSecretIsAWarning: a VM naming a Secret that does not exist,
// or is being deleted, is admitted with a warning naming it, which says
// nothing of a container; one whose Secrets are all there has none.
func TestAMissingVMSecretIsAWarning(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, withSecrets(keyring(t, secrets.NewKEK("k1")), nil))
	withNoble(t, s, system)
	sb := s.backend(registry.Secret)
	if _, err := sb.Apply(user, opaqueSecret("db", map[string]string{"password": opaqueCanary})); err != nil {
		t.Fatal(err)
	}
	deleting := opaqueSecret("deleting", map[string]string{"password": opaqueCanary})
	deleting.Metadata.Finalizers = []string{"test/hold"}
	if _, err := sb.Apply(system, deleting); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Delete(user, resource.Key{Project: "web", Name: "deleting"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what string
		vm   *computev1alpha1.VirtualMachine
		want []string
	}{
		{"all there", vmReading("ok", "db"), nil},
		{"a secret that is not there", vmReading("missing", "db", "later"), []string{`secret "later" does not exist in project "web"`}},
		{"a secret being deleted", vmReading("deleting", "deleting"), []string{`secret "deleting" does not exist in project "web"`}},
	} {
		res, err := s.backend(registry.VirtualMachine).Apply(user, c.vm)
		if err != nil {
			t.Errorf("%s: %v", c.what, err)
			continue
		}
		if len(res.Warnings) != len(c.want) {
			t.Errorf("%s: warnings %q, want %d", c.what, res.Warnings, len(c.want))
			continue
		}
		for i, w := range c.want {
			if !strings.Contains(res.Warnings[i], w) || !strings.Contains(res.Warnings[i], "metadata service") || strings.Contains(res.Warnings[i], "container") {
				t.Errorf("%s: warning %q, want it to say %s, of the VM's metadata service", c.what, res.Warnings[i], w)
			}
		}
	}
}

// TestDeletingASecretAVMNamesWarns: deleting a Secret VMs name is allowed,
// and the answer names them apart from the containers; a VM that names
// another Secret is not named.
func TestDeletingASecretAVMNamesWarns(t *testing.T) {
	t.Parallel()
	s, system, user := runningWith(t, withSecrets(keyring(t, secrets.NewKEK("k1")), nil))
	withNoble(t, s, system)
	sb := s.backend(registry.Secret)
	for _, n := range []string{"db", "other"} {
		if _, err := sb.Apply(user, opaqueSecret(n, map[string]string{"password": opaqueCanary})); err != nil {
			t.Fatal(err)
		}
	}
	for _, vm := range []*computev1alpha1.VirtualMachine{vmReading("web", "db"), vmReading("batch", "other", "db"), vmReading("elsewhere", "other")} {
		if _, err := s.backend(registry.VirtualMachine).Apply(user, vm); err != nil {
			t.Fatal(err)
		}
	}
	applyCtr(t, s, user, reading("app", []*computev1alpha1.ContainerSecret{{Source: "db"}}))
	res, err := sb.Delete(user, resource.Key{Project: "web", Name: "db"}, nil)
	if err != nil {
		t.Fatalf("deleting a secret in use: %v", err)
	}
	if got := res.Warnings; len(got) != 2 || !strings.Contains(got[0], `containers app still name secret "db"`) ||
		!strings.Contains(got[1], `virtual machines batch, web still name secret "db"`) {
		t.Errorf("warnings %q, want one naming the container app, one the VMs batch and web", got)
	}
	if secretIn(t, s, system, "web", "db") != nil {
		t.Error("the secret in use is still there")
	}
}

// TestAVMsMachineCarriesItsSecrets: a VM's machine names the Secrets the VM
// names, and changing them changes nothing else of the machine.
func TestAVMsMachineCarriesItsSecrets(t *testing.T) {
	t.Parallel()
	s, system, user := controlled(t, "n1")
	nodeWithRoom(t, s, system, "n1", 8192)
	withNoble(t, s, system)
	vm := vmReading("web", "db", "api")
	if _, err := s.backend(registry.VirtualMachine).Apply(user, vm); err != nil {
		t.Fatal(err)
	}
	m := waitMachine(t, s, system, "vm-web", "placed with its secrets", func(m *computev1alpha1.Machine) bool {
		return m.GetSpec().GetNode() == "n1" && len(m.GetSpec().GetFirmware().GetSecrets()) > 0
	})
	if got := m.GetSpec().GetFirmware().GetSecrets(); !slices.Equal(got, []string{"db", "api"}) {
		t.Errorf("the machine's secrets %v, want db, api", got)
	}
	vm.Spec.Secrets = []string{"api"}
	if _, err := s.backend(registry.VirtualMachine).Apply(user, vm); err != nil {
		t.Fatal(err)
	}
	after := waitMachine(t, s, system, "vm-web", "given the new secrets", func(m *computev1alpha1.Machine) bool {
		return slices.Equal(m.GetSpec().GetFirmware().GetSecrets(), []string{"api"})
	})
	was, now := proto.Clone(m.GetSpec()).(*computev1alpha1.MachineSpec), proto.Clone(after.GetSpec()).(*computev1alpha1.MachineSpec)
	was.GetFirmware().Secrets, now.GetFirmware().Secrets = nil, nil
	if !proto.Equal(was, now) {
		t.Errorf("new secrets changed the machine's spec beyond them:\n%v\n%v", was, now)
	}
}

// TestResolveWorkloadSecretsForAVM: a node gets, for a firmware machine
// placed on it, each Secret the machine names, whole, and with a filter
// only the one asked for, if the machine names it; one missing, being
// deleted or not opaque comes with the reason and no data. No one else
// gets anything, and no log line holds a value. The filter holds for a
// container machine too, which is still given only the keys it reads.
func TestResolveWorkloadSecretsForAVM(t *testing.T) {
	t.Parallel()
	log := &lockedBuffer{}
	s, system, user := runningWith(t, func(c *Config) {
		withSecrets(keyring(t, secrets.NewKEK("k1")), log)(c)
		c.Nodes = []string{"n1", "n2"}
	})
	sb := s.backend(registry.Secret)
	for _, sec := range []*secretsv1alpha1.Secret{
		opaqueSecret("db", map[string]string{"password": opaqueCanary, "user": "app"}),
		opaqueSecret("api", map[string]string{"token": opaqueCanary}),
		opaqueSecret("unnamed", map[string]string{"x": opaqueCanary}),
		registrySecret("reg", dockerConfig("ghcr.io", "me", secretCanary)),
	} {
		if _, err := sb.Apply(user, sec); err != nil {
			t.Fatal(err)
		}
	}
	deleting := opaqueSecret("deleting", map[string]string{"password": opaqueCanary})
	deleting.Metadata.Finalizers = []string{"test/hold"}
	if _, err := sb.Apply(system, deleting); err != nil {
		t.Fatal(err)
	}
	if _, err := sb.Delete(user, resource.Key{Project: "web", Name: "deleting"}, nil); err != nil {
		t.Fatal(err)
	}
	mb := s.backend(registry.Machine)
	leaving := firmwareReading("vm-leaving", "n1", "db")
	leaving.Metadata.Finalizers = []string{NodeCleanupFinalizer}
	ctrMachine := machine("ctr-on-n1", "n1")
	ctrMachine.GetSpec().GetContainer().Env = []*computev1alpha1.EnvVar{secretEnv("PASS", "db", "password"), secretEnv("TOKEN", "api", "token")}
	// Neither a container's nor a VM's: it names no Secret.
	server := machine("fs-on-n1", "n1")
	server.Spec.Boot = &computev1alpha1.MachineSpec_FileShareServer{FileShareServer: &computev1alpha1.FileShareServerBoot{FileShare: "data", Size: "1Gi"}}
	machines := []*computev1alpha1.Machine{
		firmwareReading("vm-on-n1", "n1", "db", "reg", "gone", "deleting"),
		firmwareReading("vm-plain", "n1"),
		firmwareReading("vm-on-n2", "n2", "db"),
		firmwareReading("vm-unplaced", "", "db"),
		ctrMachine, server, leaving,
	}
	withRoots(t, s, user, machines...)
	for _, m := range machines {
		if _, err := mb.Apply(system, m); err != nil {
			t.Fatalf("machine %s: %v", m.GetMetadata().GetName(), err)
		}
	}
	if _, err := mb.Delete(system, resource.Key{Project: "web", Name: "vm-leaving"}, nil); err != nil {
		t.Fatal(err)
	}
	h := workloadSecrets{s}
	ask := func(ctx context.Context, machine, only string) ([]*nodev1.WorkloadSecret, error) {
		res, err := h.ResolveWorkloadSecrets(ctx, connect.NewRequest(&nodev1.ResolveWorkloadSecretsRequest{Project: "web", Machine: machine, Secret: only}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetSecrets(), nil
	}
	hmac := func(name string) string {
		return secretIn(t, s, system, "web", name).GetSpec().GetSealed().GetContentHmac()
	}
	same := func(what string, got, want []*nodev1.WorkloadSecret) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s: got %d secrets, want %d", what, len(got), len(want))
			return
		}
		for i := range want {
			if !proto.Equal(got[i], want[i]) {
				t.Errorf("%s: secret %d: got %s (%d keys), want %s (%d keys), missing %q", what, i, got[i].GetName(), len(got[i].GetData()), want[i].GetName(), len(want[i].GetData()), got[i].GetMissing())
			}
		}
	}
	n1, n2 := asNode(user, "n1"), asNode(user, "n2")
	db := &nodev1.WorkloadSecret{Name: "db", Data: map[string][]byte{"password": []byte(opaqueCanary), "user": []byte("app")}, ContentHmac: hmac("db")}
	got, err := ask(n1, "vm-on-n1", "")
	if err != nil {
		t.Fatalf("its node: %v", err)
	}
	same("all it names", got, []*nodev1.WorkloadSecret{
		db,
		{Name: "reg", Missing: "is of type registry-auth, not opaque"},
		{Name: "gone", Missing: "does not exist"},
		{Name: "deleting", Missing: "does not exist"},
	})
	got, err = ask(n1, "vm-on-n1", "db")
	if err != nil {
		t.Fatal(err)
	}
	same("the one asked for", got, []*nodev1.WorkloadSecret{db})
	for _, only := range []string{"unnamed", "api", "nothing"} {
		if got, err := ask(n1, "vm-on-n1", only); err != nil || len(got) != 0 {
			t.Errorf("a secret the machine does not name, %s: %d secrets, %v", only, len(got), err)
		}
	}
	if got, err := ask(n1, "vm-plain", "db"); err != nil || len(got) != 0 {
		t.Errorf("a machine that names none: %d secrets, %v", len(got), err)
	}
	if got, err := ask(n2, "vm-on-n2", "db"); err != nil || len(got) != 1 {
		t.Errorf("the other node, for its own: %d secrets, %v", len(got), err)
	}
	got, err = ask(n1, "ctr-on-n1", "db")
	if err != nil {
		t.Fatal(err)
	}
	same("a container machine's, filtered", got, []*nodev1.WorkloadSecret{{Name: "db", Data: map[string][]byte{"password": []byte(opaqueCanary)}, ContentHmac: hmac("db")}})
	for _, c := range []struct {
		what    string
		ctx     context.Context
		machine string
	}{
		{"another node's machine", n2, "vm-on-n1"},
		{"a machine on no node", n1, "vm-unplaced"},
		{"a machine being deleted", n1, "vm-leaving"},
		{"a file share's server", n1, "fs-on-n1"},
		{"a machine that does not exist", n1, "nowhere"},
		{"the project's owner", user, "vm-on-n1"},
		{"the system", system, "vm-on-n1"},
	} {
		got, err := ask(c.ctx, c.machine, "db")
		if connect.CodeOf(err) != connect.CodePermissionDenied || got != nil {
			t.Errorf("%s: %d secrets, %v; want denied", c.what, len(got), err)
			continue
		}
		if want := `may not have the secrets of machine "` + c.machine + `" in project "web"`; !strings.Contains(err.Error(), want) {
			t.Errorf("%s: the refusal %q does not read as every other", c.what, err)
		}
	}
	l := log.String()
	if !strings.Contains(l, "a workload secret given") || !strings.Contains(l, "machine=vm-on-n1") {
		t.Errorf("the log does not say what was given:\n%s", l)
	}
	asBytes := fmt.Sprintf("%v", []byte(opaqueCanary))
	for _, v := range []string{"CANARY", secretCanary, asBytes, base64.StdEncoding.EncodeToString([]byte(opaqueCanary))} {
		if strings.Contains(l, v) {
			t.Errorf("the log holds a value, as %s:\n%s", v, l)
		}
	}
}

// TestAMovedVMsSecretsAreCopied: moving a VM copies the Secrets it names,
// and needs secrets.secrets.use in the target, as applying it there would.
func TestAMovedVMsSecretsAreCopied(t *testing.T) {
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
			"test.mover":   authz.NewRole(authz.TenantLevel, perms(registry.VirtualMachine, registry.Disk, registry.Secret)...),
			"test.use-ops": authz.NewRole(authz.ProjectLevel, authz.SecretUse),
		}
	})
	stoppedTPMVM(t, s, system, user)
	if _, err := s.backend(registry.Secret).Apply(user, opaqueSecret("creds", map[string]string{"password": opaqueCanary})); err != nil {
		t.Fatal(err)
	}
	vm := getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "web", "db")
	vm.Spec.Secrets = []string{"creds"}
	if _, err := s.backend(registry.VirtualMachine).Apply(user, vm); err != nil {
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
	req := func(validateOnly bool) *tenancyv1alpha1.MoveRequest { return moveReq(validateOnly, vmMove...) }

	_, err := callMove(s, as("nouse@example.com", map[string]*iamv1alpha1.BindingScope{"test.mover": tenant, "test.use-ops": web}), req(true))
	wantCodeOf(t, err, connect.CodePermissionDenied, "a move by someone who may not use secrets in the target")
	if err == nil || !strings.Contains(err.Error(), `virtual machine db read secret "creds" in project "ops": that needs secrets.secrets.use there`) {
		t.Errorf("the refusal %v does not say what it needs", err)
	}
	if _, err := callMove(s, as("use@example.com", map[string]*iamv1alpha1.BindingScope{"test.mover": tenant, "test.use-ops": ops}), req(true)); err != nil {
		t.Errorf("a move by someone who may use secrets in the target: %v", err)
	}

	res, err := callMove(s, user, req(false))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(res.GetChanges(), func(c *tenancyv1alpha1.MoveChange) bool {
		return c.GetObject().GetKind() == registry.Secret.Kind && c.GetObject().GetName() == "creds"
	})
	if i < 0 || res.GetChanges()[i].GetType() != tenancyv1alpha1.MoveChangeType_MOVE_CHANGE_TYPE_COPIED ||
		!strings.Contains(res.GetChanges()[i].GetNote(), "for virtual machine db") {
		t.Errorf("changes %v, want creds copied for virtual machine db", res.GetChanges())
	}
	copied := secretIn(t, s, system, "ops", "creds")
	data, err := s.cfg.Secrets.Open(secretObject(copied), copied.GetSpec().GetSealed())
	if err != nil || string(data["password"]) != opaqueCanary {
		t.Errorf("creds in ops does not open to its data: %v", err)
	}
	if got := getIn[*computev1alpha1.VirtualMachine](t, s, system, registry.VirtualMachine, "ops", "db").GetSpec().GetSecrets(); !slices.Equal(got, []string{"creds"}) {
		t.Errorf("the moved VM names %v", got)
	}
}
