package fake

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
)

// A container's guest holds its process until SetSecrets has given every
// Secret and key its VM's spec names, as hangar-init does: it then has the
// files under /run/secrets, read-only, and the process starts with the
// secret env set over its own. Later values replace the files of the
// Secrets given and leave the env alone. An exec gets each secret env var
// it does not set itself. Its exec programs read what it holds:
//
//	readfile PATH   prints the file at PATH, 1 if there is none
//	statfile PATH   prints the file's "MODE UID GID", MODE in octal
//	mainenv NAME    prints the main process's NAME, 1 before it started
//	writefile PATH  writes the file at PATH: 1 under /run/secrets, which
//	                is read-only, 0 elsewhere
//
// A guest made old (OldSecretsGuest) answers as a hangar-init from before
// secrets, until its VM is started again.

// secretGuest is what a container's guest holds of its Secrets, in its
// current boot.
type secretGuest struct {
	files []driver.SecretFile
	env   []driver.SecretEnv
	// names are the Secrets named, in the order first named; keys the
	// keys read of each, nil for one a file reads whole.
	names []string
	keys  map[string][]string
	// values are each Secret's as last taken; released says the process
	// started, with envVals over its own env, envHMAC each Secret's HMAC as
	// the env took it.
	values   map[string]driver.GuestSecret
	released bool
	envHMAC  map[string]string
	envVals  []string
	// deliveries counts the times the files were written.
	deliveries int
	// old answers as a hangar-init from before secrets.
	old bool
}

// secretFileView is a file, or directory, under /run/secrets.
type secretFileView struct {
	data     []byte
	dir      bool
	mode     uint32
	uid, gid uint32
}

// bootSecrets gives a booting container's guest what its spec names of
// Secrets, and none of their values.
func (h *Host) bootSecrets(v *vm) {
	if h.secretGuests == nil {
		h.secretGuests = map[string]*secretGuest{}
	}
	g := &secretGuest{files: v.spec.SecretFiles, env: v.spec.SecretEnv, keys: map[string][]string{}, values: map[string]driver.GuestSecret{}}
	add := func(name, key string) {
		if !slices.Contains(g.names, name) {
			g.names = append(g.names, name)
		}
		if key != "" && !slices.Contains(g.keys[name], key) {
			g.keys[name] = append(g.keys[name], key)
		}
	}
	whole := map[string]bool{}
	for _, f := range g.files {
		if f.Key == "" {
			whole[f.Source] = true
		}
		add(f.Source, f.Key)
	}
	for _, e := range g.env {
		add(e.Secret, e.Key)
	}
	for n := range whole {
		g.keys[n] = nil
	}
	g.released = len(g.names) == 0
	h.secretGuests[v.MachineUID] = g
}

// secretGuestLocked is the machine's running container guest's secrets.
// Callers hold h.mu.
func (h *Host) secretGuestLocked(machineUID string) (*secretGuest, error) {
	v, ok := h.vms[machineUID]
	if !ok || v.State != driver.VMRunning {
		return nil, errUnknownVM
	}
	if h.silent[machineUID] {
		return nil, fmt.Errorf("the guest agent of machine %s does not answer", machineUID)
	}
	g := h.secretGuests[machineUID]
	if g == nil {
		return nil, fmt.Errorf("machine %s's guest is no container's", machineUID)
	}
	if g.old {
		return nil, fmt.Errorf("%w: its secrets", driver.ErrGuestCannot)
	}
	return g, nil
}

// OldSecretsGuest has the machine's running guest answer as a hangar-init
// from before secrets, until its VM is started again.
func (h *Host) OldSecretsGuest(machineUID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if g := h.secretGuests[machineUID]; g != nil {
		g.old = true
	}
}

// MainStarted reports whether the machine's running guest has started its
// process, and MainEnv is the env it started it with.
func (h *Host) MainStarted(machineUID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := h.secretGuests[machineUID]
	v, ok := h.vms[machineUID]
	return ok && v.State == driver.VMRunning && g != nil && g.released && !g.old
}

func (h *Host) MainEnv(machineUID string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mainEnvLocked(machineUID)
}

func (h *Host) mainEnvLocked(machineUID string) []string {
	g, v := h.secretGuests[machineUID], h.vms[machineUID]
	if g == nil || v == nil || !g.released {
		return nil
	}
	return withEnvs(v.spec.Run.Env, g.envVals, true)
}

// SecretDeliveries counts the times the machine's running guest wrote its
// secrets' files.
func (h *Host) SecretDeliveries(machineUID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if g := h.secretGuests[machineUID]; g != nil {
		return g.deliveries
	}
	return 0
}

// withEnvs is env with each of vals, NAME=VALUE, set over its own, or,
// with over false, only those it does not set.
func withEnvs(env, vals []string, over bool) []string {
	out := slices.Clone(env)
	for _, kv := range vals {
		name, _, _ := strings.Cut(kv, "=")
		has := func(o string) bool { return strings.HasPrefix(o, name+"=") }
		switch {
		case over:
			out = append(slices.DeleteFunc(out, has), kv)
		case !slices.ContainsFunc(out, has):
			out = append(out, kv)
		}
	}
	return out
}

// filesLocked are the files and directories under /run/secrets, by path.
func (g *secretGuest) filesLocked() map[string]secretFileView {
	if !g.released {
		return nil
	}
	out := map[string]secretFileView{}
	for _, f := range g.files {
		p := path.Join("/run/secrets", f.Target)
		mode := f.Mode
		if mode == 0 {
			mode = 0o400
		}
		data := g.values[f.Source].Data
		if f.Key != "" {
			out[p] = secretFileView{data: data[f.Key], mode: mode, uid: f.UID, gid: f.GID}
			continue
		}
		out[p] = secretFileView{dir: true, mode: 0o500, uid: f.UID, gid: f.GID}
		for k, v := range data {
			out[path.Join(p, k)] = secretFileView{data: v, mode: mode, uid: f.UID, gid: f.GID}
		}
	}
	return out
}

func badKey(k string) bool {
	return k == "" || k == "." || k == ".." || strings.ContainsAny(k, "/\x00")
}

func (d guest) SetSecrets(_ context.Context, machineUID string, secrets []driver.GuestSecret) (driver.GuestSecrets, error) {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	g, err := d.h.secretGuestLocked(machineUID)
	if err != nil {
		return driver.GuestSecrets{}, err
	}
	next := map[string]driver.GuestSecret{}
	for n, v := range g.values {
		next[n] = v
	}
	for _, s := range secrets {
		keys, named := g.keys[s.Name]
		if !named {
			return driver.GuestSecrets{}, fmt.Errorf("%w: secret %q is not one the boot disk names", driver.ErrSecretsRefused, s.Name)
		}
		for k := range s.Data {
			if badKey(k) || keys != nil && !slices.Contains(keys, k) {
				return driver.GuestSecrets{}, fmt.Errorf("%w: secret %q: key %q is not one the boot disk reads", driver.ErrSecretsRefused, s.Name, k)
			}
		}
		for _, k := range keys {
			if _, ok := s.Data[k]; !ok {
				return driver.GuestSecrets{}, fmt.Errorf("%w: secret %q holds no key %q", driver.ErrSecretsRefused, s.Name, k)
			}
		}
		if keys == nil && len(s.Data) == 0 {
			return driver.GuestSecrets{}, fmt.Errorf("%w: secret %q holds no key", driver.ErrSecretsRefused, s.Name)
		}
		c := s
		c.Data = map[string][]byte{}
		for k, v := range s.Data {
			c.Data[k] = slices.Clone(v)
		}
		next[s.Name] = c
	}
	g.values = next
	if g.released || len(next) == len(g.names) {
		g.deliveries++
	}
	if !g.released && len(next) == len(g.names) {
		g.released = true
		g.envHMAC = map[string]string{}
		for _, e := range g.env {
			g.envVals = append(g.envVals, e.Name+"="+string(next[e.Secret].Data[e.Key]))
			g.envHMAC[e.Secret] = next[e.Secret].ContentHMAC
		}
	}
	return g.status(), nil
}

func (d guest) SecretsStatus(_ context.Context, machineUID string) (driver.GuestSecrets, error) {
	d.h.mu.Lock()
	defer d.h.mu.Unlock()
	g, err := d.h.secretGuestLocked(machineUID)
	if err != nil {
		return driver.GuestSecrets{}, err
	}
	return g.status(), nil
}

func (g *secretGuest) status() driver.GuestSecrets {
	out := driver.GuestSecrets{Released: g.released}
	for _, n := range g.names {
		h := driver.HeldSecret{Name: n}
		if g.released {
			h.ContentHMAC, h.EnvHMAC = g.values[n].ContentHMAC, g.envHMAC[n]
		}
		out.Held = append(out.Held, h)
	}
	return out
}

// secretsProgram runs one of the exec programs that read what the guest
// holds of its secrets, if args names one. Callers do not hold h.mu.
func (h *Host) secretsProgram(machineUID string, args []string) (out string, code int, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	g := h.secretGuests[machineUID]
	var files map[string]secretFileView
	if g != nil {
		files = g.filesLocked()
	}
	p := path.Clean(get(args, 1))
	switch args[0] {
	case "readfile":
		f, exists := files[p]
		if !exists || f.dir {
			return "readfile: " + p + ": no such file\n", 1, true
		}
		return string(f.data), 0, true
	case "statfile":
		f, exists := files[p]
		if !exists {
			return "statfile: " + p + ": no such file\n", 1, true
		}
		return fmt.Sprintf("%o %d %d\n", f.mode, f.uid, f.gid), 0, true
	case "mainenv":
		if g == nil || !g.released || g.old {
			return "mainenv: the main process has not started\n", 1, true
		}
		for _, kv := range h.mainEnvLocked(machineUID) {
			if v, found := strings.CutPrefix(kv, get(args, 1)+"="); found {
				return v + "\n", 0, true
			}
		}
		return "\n", 0, true
	case "writefile":
		if p == "/run/secrets" || strings.HasPrefix(p, "/run/secrets/") {
			return "writefile: " + p + ": read-only file system\n", 1, true
		}
		return "", 0, true
	}
	return "", 0, false
}

// secretExecEnvLocked is the env of an exec in the machine's guest: env,
// with each secret env var it does not set. Callers hold h.mu.
func (h *Host) secretExecEnvLocked(machineUID string, env []string) []string {
	g := h.secretGuests[machineUID]
	if g == nil || !g.released {
		return env
	}
	return withEnvs(env, g.envVals, false)
}
