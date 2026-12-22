package apiserver

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	computev1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/compute/v1alpha1"
	nodev1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/node/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	secretsv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/object"
	"github.com/YukinaMochizuki/hangar/internal/apimachinery/resource"
	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/authz"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
	"github.com/YukinaMochizuki/hangar/internal/store"
)

// A container's processes read opaque Secrets of its project as files
// under /run/secrets and as env vars. Its spec names them; its machine
// carries the names and each Secret's content HMAC; its node alone gets the
// values, through WorkloadSecretService (docs/decisions/workload-secrets.md).
// A VM's guest reads the opaque Secrets its spec names from the metadata
// service, which asks the same service for one at each request.

// MaxContainerSecrets bounds a container's spec.secrets.
const MaxContainerSecrets = 16

// MaxVMSecrets bounds a VM's spec.secrets.
const MaxVMSecrets = 16

// defaultSecretMode is the mode of a secret's files where spec.secrets
// gives none.
const defaultSecretMode = 0o400

// secretTypeName is a Secret type as people write it, such as
// "registry-auth".
func secretTypeName(t secretsv1alpha1.SecretType) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(t.String(), "SECRET_TYPE_"), "_", "-"))
}

// secretTarget is where a container's secret is under /run/secrets.
func secretTarget(s *computev1alpha1.ContainerSecret) string {
	return cmp.Or(s.GetTarget(), s.GetSource())
}

// workloadSecretNames are the Secrets secs and env name for a workload's
// processes to read, each once, in the order first named.
func workloadSecretNames(secs []*computev1alpha1.ContainerSecret, env []*computev1alpha1.EnvVar) []string {
	var names []string
	add := func(n string) {
		if n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	for _, s := range secs {
		add(s.GetSource())
	}
	for _, e := range env {
		add(e.GetValueFrom().GetSecretKeyRef().GetName())
	}
	return names
}

// secretKeysNamed is, by Secret, the keys secs and env read of it; a
// Secret one of secs mounts whole maps to nil.
func secretKeysNamed(secs []*computev1alpha1.ContainerSecret, env []*computev1alpha1.EnvVar) map[string][]string {
	out := map[string][]string{}
	whole := map[string]bool{}
	for _, s := range secs {
		if s.GetKey() == "" {
			whole[s.GetSource()] = true
		} else {
			out[s.GetSource()] = append(out[s.GetSource()], s.GetKey())
		}
	}
	for _, e := range env {
		if ref := e.GetValueFrom().GetSecretKeyRef(); ref != nil {
			out[ref.GetName()] = append(out[ref.GetName()], ref.GetKey())
		}
	}
	for n := range whole {
		out[n] = nil
	}
	return out
}

// validateWorkloadSecrets checks the secrets and env of a container's spec,
// or, with machine, of a machine's spec.container, whose targets and modes
// its controller has set; field is the spec's path, for errors.
func validateWorkloadSecrets(field string, secs []*computev1alpha1.ContainerSecret, env []*computev1alpha1.EnvVar, machine bool) error {
	if len(secs) > MaxContainerSecrets {
		return invalid("%s.secrets: %d, at most %d", field, len(secs), MaxContainerSecrets)
	}
	targets := map[string]bool{}
	for i, s := range secs {
		f := fmt.Sprintf("%s.secrets[%d]", field, i)
		if err := ValidName(s.GetSource()); err != nil {
			return invalid("%s.source: %v", f, err)
		}
		if s.GetTarget() == "" && machine {
			return invalid("%s.target is required", f)
		}
		target := secretTarget(s)
		// A file name of its own under /run/secrets, as a key is one of its
		// directory.
		if err := secrets.ValidOpaqueKey(target); err != nil {
			return invalid("%s.target must be a single path segment: %v", f, err)
		}
		if targets[target] {
			return invalid("%s.target: /run/secrets/%s is named twice", f, target)
		}
		targets[target] = true
		if k := s.GetKey(); k != "" {
			if err := secrets.ValidOpaqueKey(k); err != nil {
				return invalid("%s.key: %v", f, err)
			}
		}
		if s.GetMode() > 0o777 {
			return invalid("%s.mode %#o is not permission bits, at most 0777", f, s.GetMode())
		}
		if s.GetMode() == 0 && machine {
			return invalid("%s.mode is required", f)
		}
	}
	for i, e := range env {
		from := e.GetValueFrom()
		if from == nil {
			continue
		}
		f := fmt.Sprintf("%s.env[%d]", field, i)
		ref := from.GetSecretKeyRef()
		switch {
		case e.GetName() == "" || strings.Contains(e.GetName(), "="):
			return invalid("%s.name %q is empty or holds =", f, e.GetName())
		case e.GetValue() != "":
			return invalid("%s: value and value_from are exclusive", f)
		case ref == nil:
			return invalid("%s.value_from.secret_key_ref is required", f)
		}
		if err := ValidName(ref.GetName()); err != nil {
			return invalid("%s.value_from.secret_key_ref.name: %v", f, err)
		}
		if err := secrets.ValidOpaqueKey(ref.GetKey()); err != nil {
			return invalid("%s.value_from.secret_key_ref.key: %v", f, err)
		}
	}
	return nil
}

// checkSecretsUsable refuses a workload in project that names a Secret p
// may not use there, or one of another type than opaque. A Secret that
// does not exist yet is the boot's to wait for (warnMissingSecrets).
func (s *Server) checkSecretsUsable(ctx context.Context, p auth.Principal, project, what string, names []string) error {
	for _, n := range names {
		if !s.authz.Allowed(p, authz.SecretUse, authz.Target{Project: project}) {
			return denied("%s may not have %s read secret %q: that needs %s in project %q", p, what, n, authz.SecretUse, project)
		}
	}
	for _, n := range names {
		sec, err := s.liveSecret(ctx, project, n)
		if err != nil {
			return apiError(err)
		}
		if t := sec.GetSpec().GetType(); sec != nil && t != secretsv1alpha1.SecretType_SECRET_TYPE_OPAQUE {
			return invalid("secret %q in project %q is of type %s: only an opaque secret reaches a workload", n, project, secretTypeName(t))
		}
	}
	return nil
}

// liveSecret is Secret name of project, nil if there is none or it is being
// deleted.
func (s *Server) liveSecret(ctx context.Context, project, name string) (*secretsv1alpha1.Secret, error) {
	obj, err := s.get(ctx, registry.Secret, resource.Key{Project: project, Name: name})
	if err != nil || obj == nil {
		return nil, err
	}
	sec := obj.(*secretsv1alpha1.Secret)
	if sec.GetMetadata().GetDeleteTime() != nil {
		return nil, nil
	}
	return sec, nil
}

// warnContainer warns of the Secrets a stored container names that do not
// exist, and of the keys it reads that a Secret does not hold.
func warnContainer(ctx context.Context, s *Server, obj proto.Message) []string {
	c := obj.(*computev1alpha1.Container)
	project := c.GetMetadata().GetProject()
	keys := secretKeysNamed(c.GetSpec().GetSecrets(), c.GetSpec().GetEnv())
	var out []string
	for _, n := range workloadSecretNames(c.GetSpec().GetSecrets(), c.GetSpec().GetEnv()) {
		sec, err := s.liveSecret(ctx, project, n)
		if err != nil {
			s.log.Error("reading a secret a container names", "project", project, "secret", n, "error", err)
			continue
		}
		if sec == nil {
			out = append(out, fmt.Sprintf("secret %q does not exist in project %q: the container waits for it to start", n, project))
			continue
		}
		// The keys are the controller's to say, once it has seen this data.
		if sec.GetStatus().GetObservedGeneration() != sec.GetMetadata().GetGeneration() {
			continue
		}
		for _, k := range keys[n] {
			if !slices.Contains(sec.GetStatus().GetKeys(), k) {
				out = append(out, fmt.Sprintf("secret %q in project %q holds no key %q: the container waits for it to start", n, project, k))
			}
		}
	}
	return out
}

// warnSecretDeleted names the containers and VMs of a deleted Secret's
// project that still name it for their processes to read.
func warnSecretDeleted(ctx context.Context, s *Server, obj proto.Message) []string {
	meta := obj.(*secretsv1alpha1.Secret).GetMetadata()
	var out []string
	users, err := s.secretUsers(ctx, registry.Container, meta.GetProject(), meta.GetName())
	if err != nil {
		s.log.Error("listing the containers that name a deleted secret", "project", meta.GetProject(), "secret", meta.GetName(), "error", err)
	} else if len(users) > 0 {
		out = append(out, fmt.Sprintf("containers %s still name secret %q: what runs keeps the values it holds, and their next boot waits for a secret of its name",
			strings.Join(users, ", "), meta.GetName()))
	}
	vms, err := s.secretUsers(ctx, registry.VirtualMachine, meta.GetProject(), meta.GetName())
	if err != nil {
		s.log.Error("listing the virtual machines that name a deleted secret", "project", meta.GetProject(), "secret", meta.GetName(), "error", err)
	} else if len(vms) > 0 {
		out = append(out, fmt.Sprintf("virtual machines %s still name secret %q: their metadata service answers it as not found from now on",
			strings.Join(vms, ", "), meta.GetName()))
	}
	return out
}

// secretUsers are the containers or VMs of project, as r says, not being
// deleted, that name Secret name for their processes to read, sorted.
func (s *Server) secretUsers(ctx context.Context, r registry.Resource, project, name string) ([]string, error) {
	objs, _, err := s.store.List(ctx, store.ListOptions{Kind: r.Kind, Project: project})
	if err != nil {
		return nil, err
	}
	b := s.backend(r)
	var users []string
	for _, o := range objs {
		obj, err := b.decode(o)
		if err != nil {
			return nil, err
		}
		var names []string
		switch w := obj.(type) {
		case *computev1alpha1.Container:
			names = workloadSecretNames(w.GetSpec().GetSecrets(), w.GetSpec().GetEnv())
		case *computev1alpha1.VirtualMachine:
			names = w.GetSpec().GetSecrets()
		}
		if meta := object.Meta(obj); meta.GetDeleteTime() == nil && slices.Contains(names, name) {
			users = append(users, meta.GetName())
		}
	}
	slices.Sort(users)
	return users, nil
}

// machineSecrets are a container's secrets as its machine carries them,
// with target and mode set.
func machineSecrets(secs []*computev1alpha1.ContainerSecret) []*computev1alpha1.ContainerSecret {
	if len(secs) == 0 {
		return nil
	}
	out := make([]*computev1alpha1.ContainerSecret, len(secs))
	for i, s := range secs {
		c := proto.Clone(s).(*computev1alpha1.ContainerSecret)
		c.Target = secretTarget(s)
		if c.Mode == 0 {
			c.Mode = defaultSecretMode
		}
		out[i] = c
	}
	return out
}

// secretContents is the content HMAC of each Secret of project a machine
// names in boot, empty for one that is missing or not opaque, which its
// node can be given nothing of.
func (s *Server) secretContents(ctx context.Context, project string, boot *computev1alpha1.ContainerBoot) ([]*computev1alpha1.ContainerBootSecretContent, error) {
	var out []*computev1alpha1.ContainerBootSecretContent
	for _, n := range workloadSecretNames(boot.GetSecrets(), boot.GetEnv()) {
		sec, err := s.liveSecret(ctx, project, n)
		if err != nil {
			return nil, err
		}
		c := &computev1alpha1.ContainerBootSecretContent{Name: n}
		if sec.GetSpec().GetType() == secretsv1alpha1.SecretType_SECRET_TYPE_OPAQUE {
			c.ContentHmac = sec.GetSpec().GetSealed().GetContentHmac()
		}
		out = append(out, c)
	}
	return out, nil
}

// containerSecretStatus is what container c's machine m, its own, says it
// holds of the Secrets c names; none for a container that names none.
func containerSecretStatus(c *computev1alpha1.Container, m *computev1alpha1.Machine) []*computev1alpha1.ContainerSecretStatus {
	names := workloadSecretNames(c.GetSpec().GetSecrets(), c.GetSpec().GetEnv())
	if len(names) == 0 || !ownedBy(m.GetMetadata(), c.GetMetadata().GetUid()) {
		return nil
	}
	var out []*computev1alpha1.ContainerSecretStatus
	for _, st := range m.GetStatus().GetSecrets() {
		if slices.Contains(names, st.GetName()) {
			out = append(out, proto.Clone(st).(*computev1alpha1.ContainerSecretStatus))
		}
	}
	return out
}

// workloadSecrets serves WorkloadSecretService to node agents.
type workloadSecrets struct{ s *Server }

// ResolveWorkloadSecrets gives the node the opaque Secrets a machine placed
// on it names: a container machine's, each with only the keys it reads; a
// firmware machine's, whole. Every refusal says the same, so a node learns
// nothing of machines that are not its own. It logs what it gave, by HMAC,
// never a value.
func (h workloadSecrets) ResolveWorkloadSecrets(ctx context.Context, req *connect.Request[nodev1.ResolveWorkloadSecretsRequest]) (*connect.Response[nodev1.ResolveWorkloadSecretsResponse], error) {
	s := h.s
	p, ok := auth.FromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrNoCredentials)
	}
	key := resource.Key{Project: req.Msg.GetProject(), Name: req.Msg.GetMachine()}
	refuse := func() error {
		s.log.Warn("workload secrets refused", "principal", p.String(), "project", key.Project, "machine", key.Name)
		return denied("%s may not have the secrets of machine %q in project %q", p, key.Name, key.Project)
	}
	if p.Type != auth.Node || !slices.Contains(s.cfg.Nodes, p.ID) {
		return nil, refuse()
	}
	if ValidName(key.Project) != nil || ValidName(key.Name) != nil {
		return nil, refuse()
	}
	obj, err := s.get(ctx, registry.Machine, key)
	if err != nil {
		return nil, apiError(err)
	}
	m, _ := obj.(*computev1alpha1.Machine)
	if m == nil || m.GetSpec().GetNode() != p.ID || m.GetMetadata().GetDeleteTime() != nil {
		return nil, refuse()
	}
	var names []string
	var keys map[string][]string // nil: every Secret whole
	if boot := m.GetSpec().GetContainer(); boot != nil {
		names, keys = workloadSecretNames(boot.GetSecrets(), boot.GetEnv()), secretKeysNamed(boot.GetSecrets(), boot.GetEnv())
	} else if fw := m.GetSpec().GetFirmware(); fw != nil {
		names = fw.GetSecrets()
	} else {
		return nil, refuse()
	}
	if only := req.Msg.GetSecret(); only != "" {
		names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n != only })
	}
	res := &nodev1.ResolveWorkloadSecretsResponse{}
	for _, n := range names {
		ws, err := s.workloadSecret(ctx, key.Project, n, keys[n])
		if err != nil {
			return nil, err
		}
		if ws.GetMissing() != "" {
			s.log.Info("a workload secret not given", "node", p.ID, "project", key.Project, "machine", key.Name, "secret", n, "missing", ws.GetMissing())
		} else {
			s.log.Info("a workload secret given", "node", p.ID, "project", key.Project, "machine", key.Name, "secret", n,
				"keys", slices.Sorted(maps.Keys(ws.GetData())), "content_hmac", ws.GetContentHmac())
		}
		res.Secrets = append(res.Secrets, ws)
	}
	return connect.NewResponse(res), nil
}

// workloadSecret is Secret name of project as a workload is given it: its
// data, only keys where keys is not nil, or why there is none.
func (s *Server) workloadSecret(ctx context.Context, project, name string, keys []string) (*nodev1.WorkloadSecret, error) {
	out := &nodev1.WorkloadSecret{Name: name}
	if s.cfg.Secrets == nil {
		out.Missing = "cannot be opened: the apiserver has no key-encryption key"
		return out, nil
	}
	sec, err := s.liveSecret(ctx, project, name)
	if err != nil {
		return nil, apiError(err)
	}
	switch {
	case sec == nil:
		out.Missing = "does not exist"
		return out, nil
	case sec.GetSpec().GetType() != secretsv1alpha1.SecretType_SECRET_TYPE_OPAQUE:
		out.Missing = "is of type " + secretTypeName(sec.GetSpec().GetType()) + ", not opaque"
		return out, nil
	}
	data, err := s.cfg.Secrets.Open(secretObject(sec), sec.GetSpec().GetSealed())
	if err != nil {
		s.log.Error("a secret does not open", "project", project, "secret", name, "error", err)
		out.Missing = "does not open"
		return out, nil
	}
	if keys != nil {
		for k := range data {
			if !slices.Contains(keys, k) {
				delete(data, k)
			}
		}
	}
	out.Data, out.ContentHmac = data, sec.GetSpec().GetSealed().GetContentHmac()
	return out, nil
}
