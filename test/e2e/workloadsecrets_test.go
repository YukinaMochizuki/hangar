package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	secretsv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/conditions"
	"github.com/YukinaMochizuki/hangar/internal/apiserver"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/node/metadata"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// workloadCanary is in every Secret value these tests apply, so they can
// look for it where no value may be.
const workloadCanary = "CANARY-e2e-41ac"

func workloadValue(v string) string { return workloadCanary + "-" + v }

// lockedBuffer is a log both servers write to at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newWorkloadSecretsWorld is a world whose apiserver holds a keyring, and
// whose apiserver, agent and metadata service log, at debug, to the buffer
// returned.
func newWorkloadSecretsWorld(t *testing.T) (*world, *lockedBuffer) {
	t.Helper()
	keys, err := secrets.NewKeyring(secrets.NewKEK("test"))
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := newIdleWorldWith(t, func(c *apiserver.Config) { c.Secrets, c.Logger = keys, log })
	w.agentLog = log
	w.metadata = metadata.New(metadata.Config{Log: log})
	w.startAgent()
	t.Cleanup(func() {
		if strings.Contains(logs.String(), workloadCanary) {
			t.Errorf("a log holds a secret's value:\n%s", logs)
		}
	})
	return w, logs
}

// applyOpaque applies an opaque Secret holding data, each value made a
// canary.
func (w *world) applyOpaque(name string, data map[string]string) {
	w.t.Helper()
	d := map[string][]byte{}
	for k, v := range data {
		d[k] = []byte(workloadValue(v))
	}
	if _, err := w.root.Apply(context.Background(), registry.Secret, &secretsv1alpha1.Secret{
		Metadata: &metav1.ObjectMeta{Project: project, Name: name},
		Spec:     &secretsv1alpha1.SecretSpec{Type: secretsv1alpha1.SecretType_SECRET_TYPE_OPAQUE, Data: d},
	}); err != nil {
		w.t.Fatal(err)
	}
}

// secretHMAC is the content HMAC of Secret name, once its controller has
// seen its data.
func (w *world) secretHMAC(name string) string {
	w.t.Helper()
	var h string
	testutil.Eventually(w.t, "secret "+name+" seen", func() (bool, string) {
		s, ok := get[*secretsv1alpha1.Secret](w, registry.Secret, name)
		h = s.GetStatus().GetContentHmac()
		return ok && s.GetStatus().GetObservedGeneration() == s.GetMetadata().GetGeneration() && h != "", fmt.Sprintf("%v", s.GetStatus())
	})
	return h
}

// readingSecrets is a container reading db's password as /run/secrets/db,
// owned by 1000 with mode 0440, tls whole as /run/secrets/tls, and api's
// token as TOKEN.
func readingSecrets(name string) *computev1alpha1.Container {
	c := container(name, "nginx")
	c.Spec.Secrets = []*computev1alpha1.ContainerSecret{
		{Source: "db", Key: "password", Uid: 1000, Gid: 1000, Mode: 0o440},
		{Source: "tls"},
	}
	c.Spec.Env = []*computev1alpha1.EnvVar{
		{Name: "TOKEN", ValueFrom: &computev1alpha1.EnvVarSource{SecretKeyRef: &computev1alpha1.SecretKeySelector{Name: "api", Key: "token"}}},
		{Name: "MODE", Value: "prod"},
	}
	return c
}

func (w *world) applyContainerSecrets() {
	w.t.Helper()
	w.applyOpaque("db", map[string]string{"password": "db-1", "user": "app"})
	w.applyOpaque("tls", map[string]string{"tls.crt": "crt-1", "tls.key": "key-1"})
	w.applyOpaque("api", map[string]string{"token": "api-1"})
}

// in runs a program of the fake guest's in the container, through the
// apiserver, and returns its stdout and exit code.
func (w *world) in(name string, args ...string) (string, int32) {
	w.t.Helper()
	r := w.exec(name, &computev1alpha1.MachineExecStart{Command: args})
	if r.err != nil {
		w.t.Fatalf("exec %q: %v", args, r.err)
	}
	return r.stdout, r.exit.GetCode()
}

// containerSecrets is the container's status.secrets, by name.
func (w *world) containerSecrets(name string) map[string]*computev1alpha1.ContainerSecretStatus {
	w.t.Helper()
	c, _ := get[*computev1alpha1.Container](w, registry.Container, name)
	out := map[string]*computev1alpha1.ContainerSecretStatus{}
	for _, s := range c.GetStatus().GetSecrets() {
		out[s.GetName()] = s
	}
	return out
}

// TestAContainerReadsItsSecrets: a container naming opaque Secrets starts
// with its files under /run/secrets, read-only, with the owners and modes
// it names, and TOKEN in its env over the image's, an exec's too; its
// status says what it holds; and no value is in what its VM runs, which its
// boot disk is made of, nor in any log.
func TestAContainerReadsItsSecrets(t *testing.T) {
	t.Parallel()
	w, _ := newWorkloadSecretsWorld(t)
	w.applyContainerSecrets()
	w.apply(readingSecrets("app"))
	w.waitReason("app", "Running")
	uid := w.machine("app").GetMetadata().GetUid()
	if !w.host.MainStarted(uid) {
		t.Fatal("Running, and its process did not start")
	}
	for path, want := range map[string]string{
		"/run/secrets/db":          workloadValue("db-1"),
		"/run/secrets/tls/tls.crt": workloadValue("crt-1"),
		"/run/secrets/tls/tls.key": workloadValue("key-1"),
	} {
		if got, code := w.in("app", "readfile", path); got != want || code != 0 {
			t.Errorf("%s holds %q (exit %d), want %q", path, got, code, want)
		}
	}
	if got, _ := w.in("app", "readfile", "/run/secrets/db/user"); strings.Contains(got, workloadCanary) {
		t.Errorf("a key not read reached the guest: %q", got)
	}
	for path, want := range map[string]string{"/run/secrets/db": "440 1000 1000\n", "/run/secrets/tls": "500 0 0\n", "/run/secrets/tls/tls.key": "400 0 0\n"} {
		if got, _ := w.in("app", "statfile", path); got != want {
			t.Errorf("%s is %q, want %q", path, got, want)
		}
	}
	if _, code := w.in("app", "writefile", "/run/secrets/db"); code == 0 {
		t.Error("the container wrote /run/secrets/db")
	}
	if got, _ := w.in("app", "mainenv", "TOKEN"); got != workloadValue("api-1")+"\n" {
		t.Errorf("the process's TOKEN: %q", got)
	}
	if got, _ := w.in("app", "show", "TOKEN", "MODE"); !strings.HasPrefix(got, workloadValue("api-1")+"\nprod\n") {
		t.Errorf("an exec's TOKEN and MODE: %q", got)
	}

	vm := w.host.Snapshot().VMs[uid]
	b, err := json.Marshal(vm.Spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), workloadCanary) {
		t.Errorf("what the VM runs holds a value: %s", b)
	}
	for _, kv := range vm.Spec.Run.Env {
		if strings.HasPrefix(kv, "TOKEN=") {
			t.Errorf("what the VM runs sets %q", kv)
		}
	}
	db, api := w.secretHMAC("db"), w.secretHMAC("api")
	testutil.Eventually(t, "the container's status.secrets", func() (bool, string) {
		st := w.containerSecrets("app")
		return st["db"].GetDeliveredHmac() == db && st["db"].GetEnvHmac() == "" && st["api"].GetDeliveredHmac() == api && st["api"].GetEnvHmac() == api,
			fmt.Sprintf("%v", st)
	})
}

// TestAMissingSecretHoldsTheContainer: a container naming a Secret that
// does not exist, or a key it lacks, is held, its process never started,
// Ready False with the reason naming it; once the Secret is applied it
// starts by itself.
func TestAMissingSecretHoldsTheContainer(t *testing.T) {
	t.Parallel()
	w, _ := newWorkloadSecretsWorld(t)
	w.applyOpaque("tls", map[string]string{"tls.crt": "crt-1"})
	w.applyOpaque("api", map[string]string{"token": "api-1"})
	w.apply(readingSecrets("app"))
	c := w.waitReason("app", computeapi.ReasonSecretNotFound)
	if r := ready(c); !strings.Contains(r.GetMessage(), `"db"`) {
		t.Errorf("SecretNotFound does not name db: %v", r)
	}
	uid := w.machine("app").GetMetadata().GetUid()
	if w.host.MainStarted(uid) {
		t.Error("the process started without its secrets")
	}
	if got, code := w.in("app", "readfile", "/run/secrets/tls/tls.crt"); code == 0 {
		t.Errorf("a held container has its files: %q", got)
	}

	w.applyOpaque("db", map[string]string{"user": "app"})
	c = w.waitReason("app", computeapi.ReasonSecretKeyNotFound)
	if r := ready(c); !strings.Contains(r.GetMessage(), `"password"`) {
		t.Errorf("SecretKeyNotFound does not name the key: %v", r)
	}
	if w.host.MainStarted(uid) {
		t.Error("the process started without a key it reads")
	}

	w.applyOpaque("db", map[string]string{"password": "db-1"})
	w.waitReason("app", "Running")
	if !w.host.MainStarted(uid) {
		t.Error("Running, and its process did not start")
	}
	if got, _ := w.in("app", "readfile", "/run/secrets/db"); got != workloadValue("db-1") {
		t.Errorf("/run/secrets/db: %q", got)
	}
}

// TestNewDataReachesTheFilesNotTheEnv: new data in a Secret a running
// container reads replaces its files, restarting nothing; its env keeps the
// value it started with, and its status says the env is older; changing
// which Secrets it names, or where, restarts it.
func TestNewDataReachesTheFilesNotTheEnv(t *testing.T) {
	t.Parallel()
	w, _ := newWorkloadSecretsWorld(t)
	w.applyContainerSecrets()
	w.apply(readingSecrets("app"))
	w.waitReason("app", "Running")
	uid := w.machine("app").GetMetadata().GetUid()
	before := w.host.Snapshot().VMs[uid]
	apiWas := w.secretHMAC("api")

	w.applyOpaque("db", map[string]string{"password": "db-2", "user": "app"})
	w.applyOpaque("api", map[string]string{"token": "api-2"})
	testutil.Eventually(t, "/run/secrets/db rotated", func() (bool, string) {
		got, _ := w.in("app", "readfile", "/run/secrets/db")
		return got == workloadValue("db-2"), got
	})
	apiNow := w.secretHMAC("api")
	testutil.Eventually(t, "the status saying the env is older", func() (bool, string) {
		st := w.containerSecrets("app")["api"]
		return st.GetDeliveredHmac() == apiNow && st.GetEnvHmac() == apiWas, fmt.Sprintf("%v", st)
	})
	if got, _ := w.in("app", "mainenv", "TOKEN"); got != workloadValue("api-1")+"\n" {
		t.Errorf("the process's TOKEN after a rotation: %q, want the value it started with", got)
	}
	w.waitReason("app", "Running")
	if vm := w.host.Snapshot().VMs[uid]; vm.Boots != before.Boots || !vm.Started.Equal(before.Started) {
		t.Errorf("new data restarted the VM: booted %d times, was %d", vm.Boots, before.Boots)
	}

	c := readingSecrets("app")
	c.Spec.Secrets[0].Target = "pg"
	w.apply(c)
	testutil.Eventually(t, "the VM started again with the new target", func() (bool, string) {
		vm := w.host.Snapshot().VMs[uid]
		return vm.Started.After(before.Started) && vm.SpecHash != before.SpecHash && len(vm.Spec.SecretFiles) == 2 && vm.Spec.SecretFiles[0].Target == "pg",
			fmt.Sprintf("started %v, %+v", vm.Started, vm.Spec.SecretFiles)
	})
	w.waitReason("app", "Running")
	if got, _ := w.in("app", "readfile", "/run/secrets/pg"); got != workloadValue("db-2") {
		t.Errorf("/run/secrets/pg: %q", got)
	}
}

// TestAnOldGuestIsStopped: a guest that cannot be given its secrets, as
// one from before hangar-init could, is stopped as the agent first sees
// it, so its process does not run without them, and its next boot, on the
// node's init, gets them.
func TestAnOldGuestIsStopped(t *testing.T) {
	t.Parallel()
	w, logs := newWorkloadSecretsWorld(t)
	w.applyContainerSecrets()
	w.apply(readingSecrets("app"))
	w.waitReason("app", "Running")
	uid := w.machine("app").GetMetadata().GetUid()
	before := w.host.Snapshot().VMs[uid]
	stops := w.host.HypervisorStops(uid)

	// An agent first seeing a guest of an older hangar-init.
	w.stopAgent()
	w.host.OldSecretsGuest(uid)
	w.startAgent()
	testutil.Eventually(t, "the old guest stopped and booted again", func() (bool, string) {
		vm := w.host.Snapshot().VMs[uid]
		return w.host.HypervisorStops(uid) > stops && vm.Started.After(before.Started), fmt.Sprintf("stops %d, started %v", w.host.HypervisorStops(uid), vm.Started)
	})
	w.waitReason("app", "Running")
	if !w.host.MainStarted(uid) {
		t.Error("Running on the node's init, and its process did not start")
	}
	if !strings.Contains(logs.String(), "cannot be given its secrets") {
		t.Errorf("the agent did not say it stopped an old guest:\n%s", logs)
	}
	m := w.machine("app")
	if c := conditions.Find(m.GetStatus().GetConditions(), computeapi.MachineReady); c.GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE {
		t.Errorf("the machine after: %v", c)
	}
}
