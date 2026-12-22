package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/internal/computeapi"
	"github.com/YukinaMochizuki/hangar/internal/controller"
	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// A container's processes read opaque Secrets of its project as files
// under /run/secrets and as env vars (docs/decisions/workload-secrets.md).
// Its VM's boot disk names them, never a value: on its first sight of each
// boot, and whenever the machine says a Secret's data changed, the agent
// asks the apiserver for the values (WorkloadSecretService) and gives them
// to the guest (Guest.SetSecrets), keeping them for that call alone and
// logging none. The guest holds its process until it has them all, and the
// machine reads Ready=False meanwhile; once it runs, new values replace its
// files and leave its env as it started. A guest that cannot be given them,
// from before it could, is stopped, so its process never runs without
// them.

// secretRetry is how long a guest waiting on a Secret or key the
// apiserver does not give waits before it is asked for again, then twice
// as long each time up to noKeyMax: the Secret may be applied at any time,
// and a change of its data has the machine reconciled at once anyway.
const secretRetry = 10 * time.Second

// secretsTimeout bounds asking the apiserver for a machine's Secrets,
// which a reconcile does under the host lock.
const secretsTimeout = 10 * time.Second

// guestSecrets is what the agent knows of a container's guest's Secrets in
// one boot.
type guestSecrets struct {
	boot time.Time
	// held is what the guest last said it holds.
	held driver.GuestSecrets
	// handled is, by Secret, the content HMAC the machine said when its
	// values were last given, or that the guest held when first asked: a
	// change of the machine's has them given again.
	handled map[string]string
	// cond is why the guest still waits, nil until a try failed; tried is
	// what the machine said then, and retryAt when to try again, after
	// waiting wait.
	cond    *metav1.Condition
	tried   map[string]string
	retryAt time.Time
	wait    time.Duration
}

// secretContents is, by Secret, the content HMAC container machine m
// says each Secret it names holds, empty for one missing.
func secretContents(m *computev1alpha1.Machine) map[string]string {
	out := map[string]string{}
	for _, c := range m.GetSpec().GetContainer().GetSecretContents() {
		out[c.GetName()] = c.GetContentHmac()
	}
	return out
}

// secretFiles and secretEnv are what a container machine's boot names of
// its Secrets, as its VM's spec carries them.
func secretFiles(boot *computev1alpha1.ContainerBoot) []driver.SecretFile {
	var out []driver.SecretFile
	for _, s := range boot.GetSecrets() {
		out = append(out, driver.SecretFile{Source: s.GetSource(), Target: s.GetTarget(), Key: s.GetKey(), UID: s.GetUid(), GID: s.GetGid(), Mode: s.GetMode()})
	}
	return out
}

func secretEnv(boot *computev1alpha1.ContainerBoot) []driver.SecretEnv {
	var out []driver.SecretEnv
	for _, e := range boot.GetEnv() {
		if ref := e.GetValueFrom().GetSecretKeyRef(); ref != nil {
			out = append(out, driver.SecretEnv{Name: e.GetName(), Secret: ref.GetName(), Key: ref.GetKey()})
		}
	}
	return out
}

// secretKeys is, by Secret, the keys spec's guest reads of it, nil for one
// a file reads whole.
func secretKeys(spec driver.VMSpec) map[string][]string {
	out := map[string][]string{}
	whole := map[string]bool{}
	for _, f := range spec.SecretFiles {
		if f.Key == "" {
			whole[f.Source] = true
		} else {
			out[f.Source] = append(out[f.Source], f.Key)
		}
	}
	for _, e := range spec.SecretEnv {
		out[e.Secret] = append(out[e.Secret], e.Key)
	}
	for n := range whole {
		out[n] = nil
	}
	return out
}

// ensureGuestSecrets gives the running guest of container machine m,
// whose VM runs spec and was found running as obs says, its Secrets'
// values: on the agent's first sight of each boot, once the guest says
// what it holds, and whenever m says a Secret's data changed since. Until
// the guest has them all it holds its process, and the machine reads
// MachineReady=False in place of obs's True. A guest that cannot take them
// is stopped. err is what ensureVM returned with obs. The caller holds the
// host lock.
func (a *Agent) ensureGuestSecrets(ctx context.Context, m *computev1alpha1.Machine, spec driver.VMSpec, obs *observation, err error) (*observation, error) {
	uid := spec.MachineUID
	boot := obs.started.AsTime()
	want := secretContents(m)
	g := a.secretGuests[uid]
	if g == nil || !g.boot.Equal(boot) {
		gctx, cancel := context.WithTimeout(ctx, guestTimeout)
		held, herr := a.cfg.Drivers.Guest.SecretsStatus(gctx, uid)
		cancel()
		switch {
		case errors.Is(herr, driver.ErrGuestCannot):
			return a.stopTooOld(ctx, spec)
		case herr != nil:
			return waitingForSecrets(obs, secretsFalse(computeapi.ReasonWaitingForSecrets, fmt.Sprintf("asking the guest what it holds of its secrets: %v", herr))),
				errors.Join(err, fmt.Errorf("%w: machine %s's guest's secrets: %w", controller.ErrWaiting, spec.Machine, herr))
		}
		g = &guestSecrets{boot: boot, held: held, handled: map[string]string{}}
		if held.Released {
			for _, h := range held.Held {
				g.handled[h.Name] = h.ContentHMAC
			}
		}
		a.secretGuests[uid] = g
	}
	changed := slices.ContainsFunc(slices.Collect(maps.Keys(want)), func(n string) bool { return want[n] != "" && want[n] != g.handled[n] })
	due := !g.held.Released || changed
	if due && (g.retryAt.IsZero() || !a.cfg.Clock.Now().Before(g.retryAt) || !maps.Equal(g.tried, want)) {
		if tooOld := a.giveSecrets(ctx, m, spec, g, want); tooOld {
			return a.stopTooOld(ctx, spec)
		}
	}
	if g.held.Released {
		return obs, err
	}
	cond := g.cond
	if cond == nil {
		cond = secretsFalse(computeapi.ReasonWaitingForSecrets, "the guest waits for its secrets")
	}
	return waitingForSecrets(obs, cond), errors.Join(err, fmt.Errorf("%w: machine %s: %s", controller.ErrWaiting, spec.Machine, cond.GetMessage()))
}

// giveSecrets asks the apiserver for the values of the Secrets container
// machine m names and gives the guest of g's boot those it can: all of
// them, before the guest runs its process, or each that is whole, after.
// What fails is kept on g, to be tried again after a while; tooOld says
// the guest cannot take them. The values are kept nowhere and logged
// nowhere; the errors here are the apiserver's and the guest's, which hold
// none.
func (a *Agent) giveSecrets(ctx context.Context, m *computev1alpha1.Machine, spec driver.VMSpec, g *guestSecrets, want map[string]string) (tooOld bool) {
	project, name := m.GetMetadata().GetProject(), m.GetMetadata().GetName()
	fail := func(cond *metav1.Condition) bool {
		g.cond, g.tried = cond, maps.Clone(want)
		g.wait = noKeyWait(g.wait, secretRetry)
		g.retryAt = a.cfg.Clock.Now().Add(g.wait)
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, secretsTimeout)
	res, err := a.workloadSecrets.ResolveWorkloadSecrets(rctx, connect.NewRequest(&nodev1.ResolveWorkloadSecretsRequest{Project: project, Machine: name}))
	cancel()
	if err != nil {
		a.cfg.Log.Warn("asking for the machine's secrets", "machine_uid", spec.MachineUID, "project", project, "machine", name, "error", err)
		return fail(secretsFalse(computeapi.ReasonWaitingForSecrets, fmt.Sprintf("the node could not get the secrets: %v", err)))
	}
	keys := secretKeys(spec)
	var give []driver.GuestSecret
	var missing *metav1.Condition
	for _, ws := range res.Msg.GetSecrets() {
		n := ws.GetName()
		need, named := keys[n]
		if !named {
			continue // named by a newer spec than the VM runs
		}
		if why := ws.GetMissing(); why != "" {
			missing = cmpCond(missing, secretsFalse(computeapi.ReasonSecretNotFound, fmt.Sprintf("secret %q %s", n, why)))
			continue
		}
		if k := slices.IndexFunc(need, func(k string) bool { _, ok := ws.GetData()[k]; return !ok }); k >= 0 {
			missing = cmpCond(missing, secretsFalse(computeapi.ReasonSecretKeyNotFound, fmt.Sprintf("secret %q holds no key %q", n, need[k])))
			continue
		}
		// Only the keys this boot reads: the apiserver answers for the
		// machine as it is now, which may read others than its VM.
		data := ws.GetData()
		if need != nil {
			data = map[string][]byte{}
			for _, k := range need {
				data[k] = ws.GetData()[k]
			}
		}
		give = append(give, driver.GuestSecret{Name: n, Data: data, ContentHMAC: ws.GetContentHmac()})
	}
	for n := range keys {
		if !slices.ContainsFunc(res.Msg.GetSecrets(), func(ws *nodev1.WorkloadSecret) bool { return ws.GetName() == n }) {
			missing = cmpCond(missing, secretsFalse(computeapi.ReasonSecretNotFound, fmt.Sprintf("secret %q is not given for this machine", n)))
		}
	}
	if missing != nil && !g.held.Released {
		return fail(missing)
	}
	if len(give) > 0 {
		gctx, cancel := context.WithTimeout(ctx, guestTimeout)
		held, err := a.cfg.Drivers.Guest.SetSecrets(gctx, spec.MachineUID, give)
		cancel()
		switch {
		case errors.Is(err, driver.ErrGuestCannot):
			return true
		case err != nil:
			a.cfg.Log.Warn("giving the machine's guest its secrets", "machine_uid", spec.MachineUID, "project", project, "machine", name, "error", err)
			return fail(secretsFalse(computeapi.ReasonWaitingForSecrets, fmt.Sprintf("giving the guest its secrets: %v", err)))
		}
		g.held = held
		given := map[string]string{}
		for _, s := range give {
			given[s.Name] = s.ContentHMAC
			g.handled[s.Name] = want[s.Name]
		}
		a.cfg.Log.Info("gave the machine's guest its secrets", "machine_uid", spec.MachineUID, "project", project, "machine", name, "content_hmacs", given)
	}
	if missing != nil {
		// What runs keeps what it holds of these; the machine saying they
		// changed has them asked for again.
		return fail(missing)
	}
	g.handled, g.cond, g.tried, g.retryAt, g.wait = maps.Clone(want), nil, nil, time.Time{}, 0
	return false
}

// cmpCond keeps the first of the reasons a guest waits found.
func cmpCond(had, c *metav1.Condition) *metav1.Condition {
	if had != nil {
		return had
	}
	return c
}

// stopTooOld stops a container's guest that cannot be given its Secrets,
// as one from before it could, so its process does not run without them:
// started again, it boots on the node's hangar-init.
func (a *Agent) stopTooOld(ctx context.Context, spec driver.VMSpec) (*observation, error) {
	uid := spec.MachineUID
	a.cfg.Log.Warn("the machine's guest cannot be given its secrets, as one started before it could; stopping it, to start again on the node's init",
		"machine", spec.Machine, "machine_uid", uid)
	delete(a.secretGuests, uid)
	obs := notReady(computev1alpha1.MachinePhase_MACHINE_PHASE_CREATING, computeapi.ReasonGuestTooOld,
		"the guest's init, from before it could be given secrets, was stopped so the container does not run without them; it starts again on the node's")
	// The reconcile's context: the stop outlives the guest's timeout.
	return obs, errors.Join(fmt.Errorf("%w: machine %s's guest is too old for its secrets", controller.ErrWaiting, spec.Machine), a.stopVM(ctx, uid))
}

func secretsFalse(reason, msg string) *metav1.Condition {
	return &metav1.Condition{Type: computeapi.MachineReady, Status: metav1.ConditionStatus_CONDITION_STATUS_FALSE, Reason: reason, Message: msg}
}

// waitingForSecrets is obs, a running machine's, with cond in place of
// its MachineReady.
func waitingForSecrets(obs *observation, cond *metav1.Condition) *observation {
	held := *obs
	held.conds = []*metav1.Condition{proto.Clone(cond).(*metav1.Condition)}
	for _, c := range obs.conds {
		if c.GetType() != computeapi.MachineReady {
			held.conds = append(held.conds, c)
		}
	}
	return &held
}

// secretsStatus is what the running guest of machine m, as its reconcile
// observed obs, holds of the Secrets m names, for its status; none before
// it has started its process, or for a machine not running.
func (a *Agent) secretsStatus(m *computev1alpha1.Machine, obs *observation) []*computev1alpha1.ContainerSecretStatus {
	if obs.phase != computev1alpha1.MachinePhase_MACHINE_PHASE_RUNNING {
		return nil
	}
	// A reconcile stuck on a step of a running VM sees no boot: what is
	// known is of the one running.
	g := a.secretGuests[m.GetMetadata().GetUid()]
	if g == nil || !g.held.Released || obs.started != nil && !g.boot.Equal(obs.started.AsTime()) {
		return nil
	}
	var out []*computev1alpha1.ContainerSecretStatus
	for _, h := range g.held.Held {
		out = append(out, &computev1alpha1.ContainerSecretStatus{Name: h.Name, DeliveredHmac: h.ContentHMAC, EnvHmac: h.EnvHMAC})
	}
	return out
}

// metadataSecret is Secret name that firmware machine of project names, as
// the metadata service gives it to the machine's guest: asked of the
// apiserver at each request and kept nowhere, so a new value or a deleted
// Secret is seen at once. A refusal, such as for a machine being deleted,
// is none to give.
func (a *Agent) metadataSecret(ctx context.Context, project, machine, name string) (map[string][]byte, bool, error) {
	res, err := a.workloadSecrets.ResolveWorkloadSecrets(ctx, connect.NewRequest(&nodev1.ResolveWorkloadSecretsRequest{Project: project, Machine: machine, Secret: name}))
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	for _, ws := range res.Msg.GetSecrets() {
		if ws.GetName() == name && ws.GetMissing() == "" {
			return ws.GetData(), true, nil
		}
	}
	return nil, false, nil
}
