package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	metav1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/meta/v1"
	"github.com/YukinaMochizuki/hangar/gen/go/hangar/registry"
	secretsv1alpha1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/secrets/v1alpha1"
	"github.com/YukinaMochizuki/hangar/internal/secrets"
)

// createSecretCmd is "create secret", under create.
func (a *app) createSecretCmd() *cobra.Command {
	secret := &cobra.Command{Use: "secret", Short: "Create or replace a secret; its values are read from files, or for an opaque one also given as literals"}
	secret.AddCommand(a.createRegistrySecretCmd(), a.createTailscaleSecretCmd(), a.createOpaqueSecretCmd())
	return secret
}

func (a *app) createOpaqueSecretCmd() *cobra.Command {
	var literals, files []string
	var createOnly bool
	cmd := &cobra.Command{
		Use:   "opaque NAME [--from-file [KEY=]FILE|-]... [--from-literal KEY=VALUE]...",
		Short: "Create or replace an opaque secret, whose keys a container reads as files or env",
		Long: `Create or replace an opaque secret, holding keys of your own that a
container reads as files under /run/secrets or as env vars (its spec.secrets
and an env var's valueFrom.secretKeyRef name it). Each key is a file name:
letters, digits, '-', '_' and '.', neither "." nor starting with ".."; at
most 64 KiB in all. Its values are write-only: nothing shows them again,
and every apply replaces all of them, so a key left out is removed.

--from-file KEY=FILE reads a key's value from a file, or "-" for stdin;
without KEY=, the file's base name is the key. --from-literal KEY=VALUE
takes the value from the command line, where shell history and the process
list keep it: a file is the safer way. Both repeat, as kubectl's do.

With --create-only, a secret whose name exists is refused and left as it is.`,
		Example: `  hangar create secret opaque db --from-literal username=app --from-file password=./db-password
  hangar create secret opaque tls --from-file ./tls.crt --from-file ./tls.key`,
		Args: args(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := opaqueData(literals, files, cmd.InOrStdin())
			if err != nil {
				return err
			}
			sec := &secretsv1alpha1.Secret{
				Metadata: &metav1.ObjectMeta{Name: args[0]},
				Spec:     &secretsv1alpha1.SecretSpec{Type: secretsv1alpha1.SecretType_SECRET_TYPE_OPAQUE, Data: data},
			}
			done, err := a.applySecret(cmd, sec, "the keys", createOnly)
			if err != nil {
				return err
			}
			keys := "keys"
			if len(data) == 1 {
				keys = "key"
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s, with %d %s\n", done, len(data), keys)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&files, "from-file", nil, "a key's value from a file, as [KEY=]FILE, or KEY=- for stdin; repeatable")
	cmd.Flags().StringArrayVar(&literals, "from-literal", nil, "a key's value given here, as KEY=VALUE; repeatable")
	cmd.Flags().BoolVar(&createOnly, "create-only", false, "refuse a secret that exists instead of replacing it")
	return cmd
}

// opaqueData is the data --from-literal and --from-file give, each key
// once and stdin read at most once. Its errors name keys and files, never
// a value: a literal with no "=" is said by its place, not its text.
func opaqueData(literals, files []string, stdin io.Reader) (map[string][]byte, error) {
	if len(literals)+len(files) == 0 {
		return nil, usageErr("--from-file or --from-literal is required")
	}
	data := map[string][]byte{}
	add := func(key string, v []byte) error {
		if _, ok := data[key]; ok {
			return usageErr("key %q is given twice", key)
		}
		if err := secrets.ValidOpaqueKey(key); err != nil {
			return usageErr("%v", err)
		}
		data[key] = v
		return nil
	}
	stdinRead := false
	for _, f := range files {
		key, path, named := strings.Cut(f, "=")
		if !named {
			path, key = f, filepath.Base(f)
		}
		if path == "" || (path == "-" && !named) {
			return nil, usageErr("--from-file %q names no file: KEY=FILE, FILE, or KEY=- for stdin", f)
		}
		if path == "-" {
			if stdinRead {
				return nil, usageErr("stdin is read once: only one --from-file KEY=- is taken")
			}
			stdinRead = true
		}
		v, err := readFileOrStdin(path, stdin)
		if err != nil {
			return nil, err
		}
		if err := add(key, v); err != nil {
			return nil, err
		}
	}
	for i, l := range literals {
		key, v, ok := strings.Cut(l, "=")
		if !ok {
			return nil, usageErr("--from-literal number %d is not KEY=VALUE", i+1)
		}
		if err := add(key, []byte(v)); err != nil {
			return nil, err
		}
	}
	return data, nil
}

func (a *app) createRegistrySecretCmd() *cobra.Command {
	var from string
	var createOnly bool
	cmd := &cobra.Command{
		Use:   "registry NAME --from-docker-config FILE|-",
		Short: "Create or replace a registry-auth secret from a Docker config",
		Long: `Create or replace a registry-auth secret, holding registry logins in the
Docker config format, as docker login writes it (~/.docker/config.json, or
"-" for stdin). Its values are write-only: nothing shows them again.
A config whose logins live in a credential helper ("credsStore") holds none;
write one with them instead.

With --create-only, a secret whose name exists is refused and left as it is.`,
		Args: args(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if from == "" {
				return usageErr("--from-docker-config is required")
			}
			data, err := readFileOrStdin(from, cmd.InOrStdin())
			if err != nil {
				return err
			}
			sec := &secretsv1alpha1.Secret{
				Metadata: &metav1.ObjectMeta{Name: args[0]},
				Spec: &secretsv1alpha1.SecretSpec{
					Type: secretsv1alpha1.SecretType_SECRET_TYPE_REGISTRY_AUTH,
					Data: map[string][]byte{secrets.DockerConfigKey: data},
				},
			}
			done, err := a.applySecret(cmd, sec, from, createOnly)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s, for %d registries\n", done, len(secrets.Registries(sec.Spec.Data)))
			return nil
		},
	}
	cmd.Flags().StringVar(&from, "from-docker-config", "", "Docker config file, or - for stdin")
	cmd.Flags().BoolVar(&createOnly, "create-only", false, "refuse a secret that exists instead of replacing it")
	return cmd
}

func (a *app) createTailscaleSecretCmd() *cobra.Command {
	var from string
	var createOnly bool
	cmd := &cobra.Command{
		Use:   "tailscale NAME --auth-key-file FILE|-",
		Short: "Create or replace a tailscale-auth secret from a Tailscale auth key",
		Long: `Create or replace a tailscale-auth secret, holding the Tailscale auth key
a container joins a tailnet with (its spec.tailscale.auth_secret names the
secret), read from a file, or "-" for stdin. Its value is write-only:
nothing shows it again.

With --create-only, a secret whose name exists is refused and left as it is.`,
		Args: args(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if from == "" {
				return usageErr("--auth-key-file is required")
			}
			data, err := readFileOrStdin(from, cmd.InOrStdin())
			if err != nil {
				return err
			}
			sec := &secretsv1alpha1.Secret{
				Metadata: &metav1.ObjectMeta{Name: args[0]},
				Spec: &secretsv1alpha1.SecretSpec{
					Type: secretsv1alpha1.SecretType_SECRET_TYPE_TAILSCALE_AUTH,
					Data: map[string][]byte{secrets.TailscaleAuthKey: data},
				},
			}
			done, err := a.applySecret(cmd, sec, from, createOnly)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), done)
			return nil
		},
	}
	cmd.Flags().StringVar(&from, "auth-key-file", "", "file holding the auth key, or - for stdin")
	cmd.Flags().BoolVar(&createOnly, "create-only", false, "refuse a secret that exists instead of replacing it")
	return cmd
}

// applySecret checks sec, read from the file from, and applies it, or
// creates it with createOnly, in the project the command names, and says
// what it did, such as "secret/pull created".
func (a *app) applySecret(cmd *cobra.Command, sec *secretsv1alpha1.Secret, from string, createOnly bool) (string, error) {
	// Checked here too, so a bad file never leaves the machine.
	if err := secrets.Validate(sec.Spec.Type, sec.Spec.Data); err != nil {
		return "", usageErr("%s: %v", from, err)
	}
	cl, c, err := a.client()
	if err != nil {
		return "", err
	}
	if sec.Metadata.Project, err = a.projectFor(registry.Secret, c); err != nil {
		return "", err
	}
	apply := cl.Apply
	if createOnly {
		apply = cl.Create
	}
	res, err := apply(cmd.Context(), registry.Secret, sec)
	if createOnly && connect.CodeOf(err) == connect.CodeAlreadyExists {
		return "", &exitError{code: ExitConflict, err: fmt.Errorf("secret/%s already exists, and --create-only leaves it as it is", sec.Metadata.Name)}
	}
	if err != nil {
		return "", err
	}
	verb := "applied"
	if res.Created {
		verb = "created"
	}
	return objectName(registry.Secret, res.Object) + " " + verb, nil
}

// readFileOrStdin reads a file, or stdin for "-", up to a bound past what
// a secret may hold.
func readFileOrStdin(path string, stdin io.Reader) ([]byte, error) {
	r := stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, secrets.MaxDataSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > secrets.MaxDataSize {
		return nil, usageErr("%s is larger than a secret may hold (%d bytes)", path, secrets.MaxDataSize)
	}
	return b, nil
}
