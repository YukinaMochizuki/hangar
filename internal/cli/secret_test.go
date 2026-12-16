package cli_test

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/cli"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

const cliCanary = "cli-canary-9Wd3"

// TestCreateRegistrySecret: a registry secret is made from a Docker config,
// from a file or stdin, never the command line, and no output of the CLI
// shows its value again.
func TestCreateRegistrySecret(t *testing.T) {
	w := newWorld(t)
	w.as("alice@example.com")
	w.must(stack, "apply", "-f", "-")

	cfg := `{"auths":{"https://index.docker.io/v1/":{"username":"bot","password":"` + cliCanary + `"},"ghcr.io":{"identitytoken":"` + cliCanary + `"}}}`
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := w.must("", "create", "secret", "registry", "pull", "--from-docker-config", file); out != "secret/pull created, for 2 registries\n" {
		t.Errorf("create printed %q", out)
	}
	if out := w.must(cfg, "create", "secret", "registry", "pull", "--from-docker-config", "-"); out != "secret/pull applied, for 2 registries\n" {
		t.Errorf("create again from stdin printed %q", out)
	}
	var table string
	testutil.Eventually(t, "get secret listing both registries", func() (bool, string) {
		table = w.must("", "get", "secret")
		return strings.Contains(table, "ghcr.io,index.docker.io"), "\n" + table
	})
	if !strings.Contains(table, "REGISTRIES") || !strings.Contains(table, "ghcr.io,index.docker.io") {
		t.Errorf("get secret printed:\n%s", table)
	}
	var all strings.Builder
	all.WriteString(table)
	for _, args := range [][]string{
		{"get", "secret", "pull", "-o", "yaml"}, {"get", "secret", "pull", "-o", "json"}, {"get", "secrets", "-o", "yaml"},
	} {
		all.WriteString(w.must("", args...))
	}
	if strings.Contains(all.String(), cliCanary) || strings.Contains(all.String(), "sealed") {
		t.Errorf("the CLI showed the value or its sealed form:\n%s", all.String())
	}

	// --create-only creates a new secret, but refuses one that exists and
	// leaves it as it is: still holding both registries, not the one sent.
	one := `{"auths":{"ghcr.io":{"username":"bot","password":"` + cliCanary + `"}}}`
	if out := w.must(one, "create", "secret", "registry", "fresh", "--create-only", "--from-docker-config", "-"); out != "secret/fresh created, for 1 registries\n" {
		t.Errorf("create --create-only of a new secret printed %q", out)
	}
	r := w.run(one, "create", "secret", "registry", "pull", "--create-only", "--from-docker-config", "-")
	if r.code != cli.ExitConflict || !strings.Contains(r.err, "secret/pull already exists") || strings.Contains(r.out+r.err, cliCanary) {
		t.Errorf("create --create-only of an existing secret: exit %d, %q %q; want %d naming secret/pull", r.code, r.out, r.err, cli.ExitConflict)
	}
	if table := w.must("", "get", "secret"); !strings.Contains(table, "ghcr.io,index.docker.io") {
		t.Errorf("a refused create --create-only changed the secret:\n%s", table)
	}
	if help := w.must("", "create", "secret", "registry", "--help"); !strings.Contains(help, "--create-only") {
		t.Errorf("create secret registry --help does not show --create-only:\n%s", help)
	}

	for _, c := range []struct {
		what  string
		stdin string
		args  []string
	}{
		{"no file", "", []string{"create", "secret", "registry", "x"}},
		{"not a Docker config", `{"auths":{"ghcr.io":{"password":"` + cliCanary + `"`, []string{"create", "secret", "registry", "x", "--from-docker-config", "-"}},
		{"a login without a username", `{"auths":{"ghcr.io":{"password":"` + cliCanary + `"}}}`, []string{"create", "secret", "registry", "x", "--from-docker-config", "-"}},
	} {
		r := w.run(c.stdin, c.args...)
		if r.code == 0 || strings.Contains(r.out+r.err, cliCanary) {
			t.Errorf("%s: exit %d, %q %q", c.what, r.code, r.out, r.err)
		}
	}
}

// TestDeletePrintsWarnings: delete prints what the apiserver warns of a
// deletion on stderr, as apply prints its warnings, and says the object
// was deleted on stdout as ever.
func TestDeletePrintsWarnings(t *testing.T) {
	w := newWorld(t)
	w.as("alice@example.com")
	w.must(stack, "apply", "-f", "-")
	w.must(`apiVersion: secrets.hangarlab.cloud/v1alpha1
kind: Secret
metadata:
  name: db
spec:
  type: SECRET_TYPE_OPAQUE
  data:
    password: `+base64.StdEncoding.EncodeToString([]byte(cliCanary))+`
---
apiVersion: compute.hangarlab.cloud/v1alpha1
kind: Container
metadata:
  name: reader
spec:
  image: nginx:1
  secrets:
  - source: db
`, "apply", "-f", "-")
	r := w.run("", "delete", "secret", "db")
	if r.code != 0 || r.out != "secret/db deleted\n" {
		t.Errorf("delete: exit %d, printed %q", r.code, r.out)
	}
	if !strings.Contains(r.err, `warning: secret/db: containers reader still name secret "db"`) {
		t.Errorf("delete did not print the warning on stderr: %q", r.err)
	}
	if strings.Contains(r.out+r.err, cliCanary) {
		t.Errorf("delete showed the value: %q %q", r.out, r.err)
	}
}

// TestCreateOpaqueSecret: an opaque secret is made from --from-file and
// --from-literal, repeated, a file's base name its key when none is given;
// each apply replaces all its keys, and no output of the CLI, its errors
// included, shows a value.
func TestCreateOpaqueSecret(t *testing.T) {
	w := newWorld(t)
	w.as("alice@example.com")
	w.must(stack, "apply", "-f", "-")

	dir := t.TempDir()
	password := filepath.Join(dir, "db-password")
	cert := filepath.Join(dir, "tls.crt")
	for path, v := range map[string]string{password: "pw-" + cliCanary, cert: "cert-" + cliCanary} {
		if err := os.WriteFile(path, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := w.must("", "create", "secret", "opaque", "db", "--from-literal", "username=user-"+cliCanary, "--from-file", "password="+password, "--from-file", cert)
	if out != "secret/db created, with 3 keys\n" {
		t.Errorf("create printed %q", out)
	}
	var keys string
	testutil.Eventually(t, "get secret listing its keys", func() (bool, string) {
		keys = w.must("", "get", "secret", "db", "-o", "json")
		return strings.Contains(keys, "tls.crt"), keys
	})
	for _, k := range []string{"username", "password", "tls.crt"} {
		if !strings.Contains(keys, k) {
			t.Errorf("the secret's keys %s lack %s", keys, k)
		}
	}

	// A key from stdin; the apply replaces every key, so the others go.
	if out := w.must("token-"+cliCanary, "create", "secret", "opaque", "db", "--from-file", "token=-"); out != "secret/db applied, with 1 key\n" {
		t.Errorf("create again from stdin printed %q", out)
	}
	testutil.Eventually(t, "the secret holding the one key applied", func() (bool, string) {
		keys = w.must("", "get", "secret", "db", "-o", "json")
		return strings.Contains(keys, "token") && !strings.Contains(keys, "username"), keys
	})

	r := w.run("", "create", "secret", "opaque", "db", "--create-only", "--from-literal", "a="+cliCanary)
	if r.code != cli.ExitConflict || !strings.Contains(r.err, "secret/db already exists") {
		t.Errorf("create --create-only of an existing secret: exit %d, %q %q; want %d naming secret/db", r.code, r.out, r.err, cli.ExitConflict)
	}

	var all strings.Builder
	all.WriteString(r.out + r.err)
	for _, args := range [][]string{{"get", "secret"}, {"get", "secret", "db", "-o", "yaml"}, {"get", "secret", "db", "-o", "json"}} {
		all.WriteString(w.must("", args...))
	}

	for _, c := range []struct {
		what, stdin, want string
		args              []string
	}{
		{"no key", "", "--from-file or --from-literal is required", []string{"x"}},
		{"a literal with no =", "", "--from-literal number 1 is not KEY=VALUE", []string{"x", "--from-literal", cliCanary}},
		{"a key starting with ..", "", `key "..x" must be a file name`, []string{"x", "--from-literal", "..x=" + cliCanary}},
		{"a key with a slash", "", `key "a/b" must be a file name`, []string{"x", "--from-literal", "a/b=" + cliCanary}},
		{"a key twice", "", `key "a" is given twice`, []string{"x", "--from-literal", "a=" + cliCanary, "--from-literal", "a=" + cliCanary}},
		{"stdin twice", cliCanary, "stdin is read once", []string{"x", "--from-file", "a=-", "--from-file", "b=-"}},
		{"stdin with no key", cliCanary, "names no file", []string{"x", "--from-file", "-"}},
		// The OS words the error itself ("no such file" on Linux, "cannot
		// find the file" on Windows), so only the path is looked for.
		{"a file that is not there", "", filepath.Join(dir, "missing"), []string{"x", "--from-file", "a=" + filepath.Join(dir, "missing")}},
		{"more than a secret holds", strings.Repeat("v", 64*1024+1), "larger than a secret may hold", []string{"x", "--from-file", "a=-"}},
	} {
		r := w.run(c.stdin, append([]string{"create", "secret", "opaque"}, c.args...)...)
		if r.code == 0 || !strings.Contains(r.err, c.want) {
			t.Errorf("%s: exit %d, %q %q; want an error saying %q", c.what, r.code, r.out, r.err, c.want)
		}
		all.WriteString(r.out + r.err)
	}
	if strings.Contains(all.String(), cliCanary) || strings.Contains(all.String(), "sealed") {
		t.Errorf("the CLI showed a value or its sealed form:\n%s", all.String())
	}
	if help := w.must("", "create", "secret", "opaque", "--help"); !strings.Contains(help, "--from-literal") || !strings.Contains(help, "shell history") {
		t.Errorf("create secret opaque --help does not show --from-literal and its warning:\n%s", help)
	}
}

// TestCreateTailscaleSecret: a tailscale-auth secret is made from an auth
// key in a file or on stdin, and no output shows the key again.
func TestCreateTailscaleSecret(t *testing.T) {
	w := newWorld(t)
	w.as("alice@example.com")
	w.must(stack, "apply", "-f", "-")

	key := "tskey-auth-k" + cliCanary
	file := filepath.Join(t.TempDir(), "authkey")
	if err := os.WriteFile(file, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := w.must("", "create", "secret", "tailscale", "ts", "--auth-key-file", file); out != "secret/ts created\n" {
		t.Errorf("create printed %q", out)
	}
	if out := w.must(key, "create", "secret", "tailscale", "ts", "--auth-key-file", "-"); out != "secret/ts applied\n" {
		t.Errorf("create again from stdin printed %q", out)
	}
	all := w.must("", "get", "secret") + w.must("", "get", "secret", "ts", "-o", "yaml")
	if strings.Contains(all, cliCanary) || strings.Contains(all, "sealed") {
		t.Errorf("the CLI showed the key or its sealed form:\n%s", all)
	}
	for _, c := range []struct {
		what  string
		stdin string
		args  []string
	}{
		{"no file", "", []string{"create", "secret", "tailscale", "x"}},
		{"an empty key", "\n", []string{"create", "secret", "tailscale", "x", "--auth-key-file", "-"}},
		{"two words", key + " " + key, []string{"create", "secret", "tailscale", "x", "--auth-key-file", "-"}},
	} {
		r := w.run(c.stdin, c.args...)
		if r.code == 0 || strings.Contains(r.out+r.err, cliCanary) {
			t.Errorf("%s: exit %d, %q %q", c.what, r.code, r.out, r.err)
		}
	}
}
