package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jonboulle/clockwork"
	"google.golang.org/protobuf/types/known/timestamppb"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/conditions"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// secretCanary is in every value the apiserver gives, so a test can look
// for it where no value may be.
const secretCanary = "CANARY-node-5e1d"

// secretsGuest is a guest that takes values as hangar-init does, as far as
// the agent can tell: released once it has every Secret named, its env
// HMACs those of that delivery.
type secretsGuest struct {
	driver.Guest
	names []string
	held  driver.GuestSecrets
	given [][]driver.GuestSecret
	asked int
	err   error
}

func (g *secretsGuest) SecretsStatus(context.Context, string) (driver.GuestSecrets, error) {
	g.asked++
	return g.held, g.err
}

func (g *secretsGuest) SetSecrets(_ context.Context, _ string, s []driver.GuestSecret) (driver.GuestSecrets, error) {
	if g.err != nil {
		return driver.GuestSecrets{}, g.err
	}
	g.given = append(g.given, s)
	if len(g.held.Held) == 0 {
		for _, n := range g.names {
			g.held.Held = append(g.held.Held, driver.HeldSecret{Name: n})
		}
	}
	got := map[string]string{}
	for _, x := range s {
		got[x.Name] = x.ContentHMAC
	}
	if !g.held.Released && len(got) < len(g.names) {
		return g.held, nil
	}
	for i, h := range g.held.Held {
		if v, ok := got[h.Name]; ok {
			g.held.Held[i].ContentHMAC = v
			if !g.held.Released && h.Name == "api" {
				g.held.Held[i].EnvHMAC = v
			}
		}
	}
	g.held.Released = true
	return g.held, nil
}

// secretSource answers ResolveWorkloadSecrets with secrets, or err, and
// counts the asks.
type secretSource struct {
	secrets []*nodev1.WorkloadSecret
	err     error
	asks    int
	last    *nodev1.ResolveWorkloadSecretsRequest
}

func (s *secretSource) ResolveWorkloadSecrets(_ context.Context, req *connect.Request[nodev1.ResolveWorkloadSecretsRequest]) (*connect.Response[nodev1.ResolveWorkloadSecretsResponse], error) {
	s.asks++
	s.last = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&nodev1.ResolveWorkloadSecretsResponse{Secrets: s.secrets}), nil
}

func given(name, hmac string, data map[string]string) *nodev1.WorkloadSecret {
	ws := &nodev1.WorkloadSecret{Name: name, ContentHmac: hmac, Data: map[string][]byte{}}
	for k, v := range data {
		ws.Data[k] = []byte(secretCanary + "-" + v)
	}
	return ws
}

// secretsWorld is an agent whose machine web/ct-app, m1, reads db's
// password as a file and api's token as TOKEN, running since boot.
type secretsWorld struct {
	a      *Agent
	g      *secretsGuest
	src    *secretSource
	clock  *clockwork.FakeClock
	log    *bytes.Buffer
	m      *computev1alpha1.Machine
	spec   driver.VMSpec
	booted time.Time
}

func newSecretsWorld(t *testing.T) *secretsWorld {
	t.Helper()
	w := &secretsWorld{
		g:     &secretsGuest{names: []string{"db", "api"}},
		src:   &secretSource{secrets: []*nodev1.WorkloadSecret{given("db", "h-db-1", map[string]string{"password": "db-1"}), given("api", "h-api-1", map[string]string{"token": "api-1"})}},
		clock: clockwork.NewFakeClock(),
		log:   &bytes.Buffer{},
	}
	w.a = &Agent{
		cfg: Config{
			Clock: w.clock, Drivers: &Drivers{Guest: w.g},
			Log: slog.New(slog.NewTextHandler(w.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
		},
		workloadSecrets: w.src,
		secretGuests:    map[string]*guestSecrets{},
	}
	w.m = &computev1alpha1.Machine{
		Metadata: &metav1.ObjectMeta{Project: "web", Name: "ct-app", Uid: "m1"},
		Spec: &computev1alpha1.MachineSpec{Boot: &computev1alpha1.MachineSpec_Container{Container: &computev1alpha1.ContainerBoot{SecretContents: []*computev1alpha1.ContainerBootSecretContent{
			{Name: "db", ContentHmac: "h-db-1"}, {Name: "api", ContentHmac: "h-api-1"},
		}}}},
	}
	w.spec = driver.VMSpec{
		MachineUID: "m1", Machine: "web/ct-app",
		SecretFiles: []driver.SecretFile{{Source: "db", Target: "db", Key: "password", Mode: 0o400}},
		SecretEnv:   []driver.SecretEnv{{Name: "TOKEN", Secret: "api", Key: "token"}},
	}
	w.booted = w.clock.Now()
	return w
}

// ensure has the agent see the machine running, as ensureVM found it.
func (w *secretsWorld) ensure(t *testing.T) (*observation, error) {
	t.Helper()
	obs := &observation{
		phase:   computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING,
		conds:   []*metav1.Condition{{Type: computeapi.MachineReady, Status: metav1.ConditionStatus_CONDITION_STATUS_TRUE, Reason: computeapi.ReasonRunning}},
		started: timestamppb.New(w.booted),
		applied: true,
	}
	return w.a.ensureGuestSecrets(t.Context(), w.m, w.spec, obs, nil)
}

func (w *secretsWorld) setContents(hmacs map[string]string) {
	boot := w.m.GetSpec().GetContainer()
	boot.SecretContents = nil
	for _, n := range []string{"db", "api"} {
		boot.SecretContents = append(boot.SecretContents, &computev1alpha1.ContainerBootSecretContent{Name: n, ContentHmac: hmacs[n]})
	}
}

func ready(obs *observation) *metav1.Condition {
	return conditions.Find(obs.conds, computeapi.MachineReady)
}

// TestAGuestIsGivenItsSecretsOnceAtBoot: on its first sight of a boot the
// agent asks the guest what it holds, then gives it every Secret's values,
// and the machine reads Ready only once the guest has started its
// process; nothing is asked again until the machine says the data changed;
// the log says what was given, by HMAC, and never holds a value.
func TestAGuestIsGivenItsSecretsOnceAtBoot(t *testing.T) {
	w := newSecretsWorld(t)
	w.g.err = errors.New("the guest agent does not answer")
	obs, err := w.ensure(t)
	if c := ready(obs); c.GetStatus() == metav1.ConditionStatus_CONDITION_STATUS_TRUE || c.GetReason() != computeapi.ReasonWaitingForSecrets || !errors.Is(err, controller.ErrWaiting) {
		t.Fatalf("a guest not answering: %v, %v; want WaitingForSecrets", c, err)
	}
	w.g.err = nil
	obs, err = w.ensure(t)
	if err != nil || ready(obs).GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE {
		t.Fatalf("given its secrets: %v, %v", ready(obs), err)
	}
	if len(w.g.given) != 1 || len(w.g.given[0]) != 2 {
		t.Fatalf("the guest was given %v", w.g.given)
	}
	for _, s := range w.g.given[0] {
		if len(s.Data) != 1 {
			t.Errorf("%s was given %d keys, want the one read", s.Name, len(s.Data))
		}
		for k, v := range s.Data {
			if !bytes.HasPrefix(v, []byte(secretCanary)) {
				t.Errorf("%s's %s was given as %q", s.Name, k, v)
			}
		}
	}
	asks, statuses := w.src.asks, w.g.asked
	for range 3 {
		if obs, err = w.ensure(t); err != nil || ready(obs).GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE {
			t.Fatalf("seen again: %v, %v", ready(obs), err)
		}
	}
	if w.src.asks != asks || w.g.asked != statuses || len(w.g.given) != 1 {
		t.Errorf("seen again with nothing changed, the apiserver was asked %d more times, the guest %d, given %d", w.src.asks-asks, w.g.asked-statuses, len(w.g.given)-1)
	}
	want := []*computev1alpha1.ContainerSecretStatus{{Name: "db", DeliveredHmac: "h-db-1"}, {Name: "api", DeliveredHmac: "h-api-1", EnvHmac: "h-api-1"}}
	if got := w.a.secretsStatus(w.m, obs); !slices.EqualFunc(got, want, func(a, b *computev1alpha1.ContainerSecretStatus) bool { return a.String() == b.String() }) {
		t.Errorf("status %v, want %v", got, want)
	}
	if !strings.Contains(w.log.String(), "gave the machine's guest its secrets") || !strings.Contains(w.log.String(), "h-db-1") {
		t.Errorf("the log does not say what was given:\n%s", w.log)
	}
	if strings.Contains(w.log.String(), secretCanary) {
		t.Errorf("the log holds a value:\n%s", w.log)
	}

	// A new boot is a new first sight; its guest holds nothing.
	w.booted = w.booted.Add(time.Minute)
	w.g.held = driver.GuestSecrets{}
	if obs, _ = w.ensure(t); len(w.g.given) != 2 || ready(obs).GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE {
		t.Errorf("a new boot: given %d times, %v", len(w.g.given), ready(obs))
	}
}

// TestAnAgentRestartedAsksTheGuestFirst: an agent that did not see the
// boot gives a guest that holds what the machine says nothing, and one that
// holds older data the new.
func TestAnAgentRestartedAsksTheGuestFirst(t *testing.T) {
	w := newSecretsWorld(t)
	w.g.held = driver.GuestSecrets{Released: true, Held: []driver.HeldSecret{{Name: "db", ContentHMAC: "h-db-1"}, {Name: "api", ContentHMAC: "h-api-1", EnvHMAC: "h-api-1"}}}
	if obs, err := w.ensure(t); err != nil || ready(obs).GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE || w.src.asks != 0 || len(w.g.given) != 0 {
		t.Errorf("a guest holding what the machine says: %v %v, asked %d, given %d", ready(obs), err, w.src.asks, len(w.g.given))
	}
	w.a.secretGuests = map[string]*guestSecrets{}
	w.setContents(map[string]string{"db": "h-db-2", "api": "h-api-1"})
	w.src.secrets[0] = given("db", "h-db-2", map[string]string{"password": "db-2"})
	if _, err := w.ensure(t); err != nil || len(w.g.given) != 1 || w.g.held.Held[0].ContentHMAC != "h-db-2" {
		t.Errorf("a guest holding older data: %v, given %v", err, w.g.given)
	}
}

// TestNewDataReachesARunningGuest: once the machine says a Secret's data
// changed, the running guest is given the new values; the machine stays
// Ready, and its status says the env holds the older.
func TestNewDataReachesARunningGuest(t *testing.T) {
	w := newSecretsWorld(t)
	if _, err := w.ensure(t); err != nil {
		t.Fatal(err)
	}
	w.setContents(map[string]string{"db": "h-db-1", "api": "h-api-2"})
	w.src.secrets[1] = given("api", "h-api-2", map[string]string{"token": "api-2"})
	obs, err := w.ensure(t)
	if err != nil || ready(obs).GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE || len(w.g.given) != 2 {
		t.Fatalf("new data: %v %v, given %d times", ready(obs), err, len(w.g.given))
	}
	got := w.a.secretsStatus(w.m, obs)
	if len(got) != 2 || got[1].GetDeliveredHmac() != "h-api-2" || got[1].GetEnvHmac() != "h-api-1" {
		t.Errorf("status %v: want api delivered h-api-2, its env h-api-1", got)
	}

	// A Secret deleted holds nothing back, and what runs keeps its values.
	w.setContents(map[string]string{"db": "", "api": "h-api-2"})
	w.src.secrets[0] = &nodev1.WorkloadSecret{Name: "db", Missing: "does not exist"}
	if obs, err = w.ensure(t); err != nil || ready(obs).GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE || len(w.g.given) != 2 {
		t.Errorf("a Secret deleted: %v %v, given %d times", ready(obs), err, len(w.g.given))
	}
}

// TestAMissingSecretHoldsTheContainer: a Secret the apiserver does not
// give, or a key it lacks, holds the process back with the reason naming
// it, nothing given; the apiserver is asked again 10s on, then twice as
// long each time up to five minutes, at once when the machine says the
// data changed; and the guest starts once it is there.
func TestAMissingSecretHoldsTheContainer(t *testing.T) {
	for name, tc := range map[string]struct {
		db     *nodev1.WorkloadSecret
		reason string
		names  string
	}{
		"missing": {&nodev1.WorkloadSecret{Name: "db", Missing: "does not exist"}, computeapi.ReasonSecretNotFound, `secret "db" does not exist`},
		"of another type": {&nodev1.WorkloadSecret{Name: "db", Missing: "is of type registry-auth, not opaque"},
			computeapi.ReasonSecretNotFound, `secret "db" is of type registry-auth`},
		"lacking a key": {given("db", "h-db-1", map[string]string{"user": "x"}), computeapi.ReasonSecretKeyNotFound, `secret "db" holds no key "password"`},
	} {
		t.Run(name, func(t *testing.T) {
			w := newSecretsWorld(t)
			w.src.secrets[0] = tc.db
			w.setContents(map[string]string{"api": "h-api-1"})
			obs, err := w.ensure(t)
			if c := ready(obs); c.GetReason() != tc.reason || !strings.Contains(c.GetMessage(), tc.names) || !errors.Is(err, controller.ErrWaiting) {
				t.Fatalf("got %v, %v; want %s naming %s", c, err, tc.reason, tc.names)
			}
			if len(w.g.given) != 0 {
				t.Errorf("a guest missing a secret was given %v", w.g.given)
			}
			if obs.phase != computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING || obs.started == nil {
				t.Errorf("a held guest reads as %v, started %v", obs.phase, obs.started)
			}
			for _, wait := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second} {
				w.clock.Advance(wait - time.Second)
				before := w.src.asks
				if obs, _ = w.ensure(t); w.src.asks != before || ready(obs).GetReason() != tc.reason {
					t.Errorf("%v into a wait of %v: asked %d more times, %v", wait-time.Second, wait, w.src.asks-before, ready(obs))
				}
				w.clock.Advance(time.Second)
				if _, _ = w.ensure(t); w.src.asks != before+1 {
					t.Errorf("not asked again after a wait of %v", wait)
				}
			}
			for range 10 {
				w.clock.Advance(noKeyMax)
				_, _ = w.ensure(t)
			}
			if wait := w.a.secretGuests["m1"].wait; wait != noKeyMax {
				t.Errorf("the wait grew to %v, want %v", wait, noKeyMax)
			}
			// Applied: the machine says so, and it is asked for at once.
			w.src.secrets[0] = given("db", "h-db-1", map[string]string{"password": "db-1"})
			w.setContents(map[string]string{"db": "h-db-1", "api": "h-api-1"})
			before := w.src.asks
			if obs, err = w.ensure(t); err != nil || ready(obs).GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_TRUE || w.src.asks != before+1 {
				t.Errorf("applied: %v %v, asked %d more times", ready(obs), err, w.src.asks-before)
			}
		})
	}
}

// stopsHypervisor records the VMs it is asked to stop.
type stopsHypervisor struct {
	driver.Hypervisor
	mu      sync.Mutex
	stopped []string
}

func (h *stopsHypervisor) Stop(_ context.Context, uid string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = append(h.stopped, uid)
	return nil
}

func (h *stopsHypervisor) RemoveTPMKey(context.Context, string) error { return nil }

// TestAnOldGuestIsStoppedAsTooOld: a guest that cannot be given its
// Secrets, as one whose hangar-init predates them, whether the agent finds
// so asking what it holds or giving it them, is stopped, and the machine
// reads Ready=False GuestTooOld, not running, while it stops.
func TestAnOldGuestIsStoppedAsTooOld(t *testing.T) {
	for _, when := range []string{"asked what it holds", "given its secrets"} {
		t.Run(when, func(t *testing.T) {
			w := newSecretsWorld(t)
			hv := &stopsHypervisor{}
			w.a.cfg.Drivers.Hypervisor = hv
			w.a.stops = newStops()
			cannot := fmt.Errorf("%w: its secrets", driver.ErrGuestCannot)
			if when == "asked what it holds" {
				w.g.err = cannot
			} else {
				w.a.secretGuests["m1"] = &guestSecrets{boot: w.booted, handled: map[string]string{}}
				w.g.err = cannot
			}
			obs, err := w.ensure(t)
			w.a.stops.wg.Wait()
			c := ready(obs)
			if c.GetStatus() != metav1.ConditionStatus_CONDITION_STATUS_FALSE || c.GetReason() != computeapi.ReasonGuestTooOld || !errors.Is(err, controller.ErrWaiting) {
				t.Errorf("an old guest: %v, %v; want GuestTooOld, waiting", c, err)
			}
			if obs.phase == computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING {
				t.Errorf("an old guest being stopped reads %v", obs.phase)
			}
			if !slices.Equal(hv.stopped, []string{"m1"}) {
				t.Errorf("stopped %q, want m1", hv.stopped)
			}
			if len(w.g.given) != 0 {
				t.Errorf("an old guest was given %v", w.g.given)
			}
			if _, ok := w.a.secretGuests["m1"]; ok {
				t.Error("the agent keeps what it knew of the old guest's boot")
			}
		})
	}
}

// TestOnlyTheKeysTheBootReadsGoToTheGuest: of a Secret the apiserver
// answers with more keys than the VM's spec reads, as for a machine a
// generation ahead of its VM, the guest is given those it reads alone; of
// a Secret read whole, every key.
func TestOnlyTheKeysTheBootReadsGoToTheGuest(t *testing.T) {
	w := newSecretsWorld(t)
	w.g.names = []string{"db", "api", "tls"}
	w.spec.SecretFiles = append(w.spec.SecretFiles, driver.SecretFile{Source: "tls", Target: "tls", Mode: 0o400})
	w.src.secrets = []*nodev1.WorkloadSecret{
		given("db", "h-db-1", map[string]string{"password": "db-1", "user": "app"}),
		given("api", "h-api-1", map[string]string{"token": "api-1", "other": "x"}),
		given("tls", "h-tls-1", map[string]string{"tls.crt": "crt", "tls.key": "key"}),
	}
	w.setContents(map[string]string{"db": "h-db-1", "api": "h-api-1"})
	if _, err := w.ensure(t); err != nil {
		t.Fatal(err)
	}
	if len(w.g.given) != 1 {
		t.Fatalf("given %d times", len(w.g.given))
	}
	want := map[string][]string{"db": {"password"}, "api": {"token"}, "tls": {"tls.crt", "tls.key"}}
	for _, s := range w.g.given[0] {
		if got := slices.Sorted(maps.Keys(s.Data)); !slices.Equal(got, want[s.Name]) {
			t.Errorf("%s was given keys %q, want %q", s.Name, got, want[s.Name])
		}
	}
}

// TestSecretEnvIsLeftToTheGuest: an env var taking its value from a Secret
// is not in what the VM runs, which its boot disk holds, not even empty or
// as the image sets it: the guest sets it; its spec says where from.
func TestSecretEnvIsLeftToTheGuest(t *testing.T) {
	boot := &computev1alpha1.ContainerBoot{
		Env: []*computev1alpha1.EnvVar{
			{Name: "TOKEN", ValueFrom: &computev1alpha1.EnvVarSource{SecretKeyRef: &computev1alpha1.SecretKeySelector{Name: "api", Key: "token"}}},
			{Name: "MODE", Value: "prod"},
		},
		Secrets: []*computev1alpha1.ContainerSecret{{Source: "db", Target: "db", Key: "password", Uid: 1000, Gid: 1000, Mode: 0o440}},
	}
	run := runSpec(boot, driver.ImageConfig{Env: []string{"PATH=/bin", "TOKEN=from-the-image"}})
	if want := []string{"PATH=/bin", "MODE=prod"}; !slices.Equal(run.Env, want) {
		t.Errorf("the VM runs env %q, want %q", run.Env, want)
	}
	if got, want := secretEnv(boot), []driver.SecretEnv{{Name: "TOKEN", Secret: "api", Key: "token"}}; !slices.Equal(got, want) {
		t.Errorf("secret env %v, want %v", got, want)
	}
	if got, want := secretFiles(boot), []driver.SecretFile{{Source: "db", Target: "db", Key: "password", UID: 1000, GID: 1000, Mode: 0o440}}; !slices.Equal(got, want) {
		t.Errorf("secret files %v, want %v", got, want)
	}
}

// TestAGuestRefusingItsSecretsIsHeld: a guest refusing the values, or an
// apiserver not answering, holds the process back, saying so, and the
// error holds no value.
func TestAGuestRefusingItsSecretsIsHeld(t *testing.T) {
	w := newSecretsWorld(t)
	w.src.err = connect.NewError(connect.CodeUnavailable, errors.New("apiserver down"))
	obs, err := w.ensure(t)
	if c := ready(obs); c.GetReason() != computeapi.ReasonWaitingForSecrets || !strings.Contains(c.GetMessage(), "apiserver down") || !errors.Is(err, controller.ErrWaiting) {
		t.Errorf("an apiserver down: %v, %v", c, err)
	}
	w.src.err = nil
	w.clock.Advance(noKeyMax)
	w.g.held = driver.GuestSecrets{}
	w.a.secretGuests = map[string]*guestSecrets{}
	if _, err := w.ensure(t); err != nil {
		t.Fatal(err)
	}
	w.a.secretGuests["m1"].held.Released = false
	w.g.held.Released = false
	w.g.err = errors.New("refused: secret \"db\" holds no key \"password\"")
	w.clock.Advance(noKeyMax)
	obs, _ = w.ensure(t)
	if c := ready(obs); c.GetReason() != computeapi.ReasonWaitingForSecrets || strings.Contains(c.GetMessage(), secretCanary) {
		t.Errorf("a guest refusing: %v", c)
	}
}

// TestAVMsSecretIsAskedForAlone: the metadata service's source asks the
// apiserver for the one Secret a VM's guest reads, of its machine, and
// gives its data; a Secret answered missing, or a refusal, is none to give,
// and any other error is an error.
func TestAVMsSecretIsAskedForAlone(t *testing.T) {
	src := &secretSource{secrets: []*nodev1.WorkloadSecret{given("db", "h-db", map[string]string{"password": "db-1"})}}
	a := &Agent{workloadSecrets: src}
	data, ok, err := a.metadataSecret(t.Context(), "web", "vm-app", "db")
	if err != nil || !ok || string(data["password"]) != secretCanary+"-db-1" {
		t.Errorf("a secret given: %t, %v", ok, err)
	}
	if want := (&nodev1.ResolveWorkloadSecretsRequest{Project: "web", Machine: "vm-app", Secret: "db"}); src.last.GetProject() != want.Project ||
		src.last.GetMachine() != want.Machine || src.last.GetSecret() != want.Secret {
		t.Errorf("asked %v, want %v", src.last, want)
	}
	for what, c := range map[string]struct {
		secrets []*nodev1.WorkloadSecret
		err     error
		failed  bool
	}{
		"missing":            {[]*nodev1.WorkloadSecret{{Name: "db", Missing: "does not exist"}}, nil, false},
		"another secret":     {[]*nodev1.WorkloadSecret{given("api", "h-api", map[string]string{"token": "t"})}, nil, false},
		"none":               {nil, nil, false},
		"refused":            {nil, connect.NewError(connect.CodePermissionDenied, errors.New("denied")), false},
		"the apiserver away": {nil, connect.NewError(connect.CodeUnavailable, errors.New("away")), true},
	} {
		src.secrets, src.err = c.secrets, c.err
		data, ok, err := a.metadataSecret(t.Context(), "web", "vm-app", "db")
		if ok || data != nil || (err != nil) != c.failed {
			t.Errorf("%s: %d keys, %t, %v", what, len(data), ok, err)
		}
	}
}
