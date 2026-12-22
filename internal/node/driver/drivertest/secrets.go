package drivertest

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/YukinaMochizuki/hangar/internal/node/driver"
	"github.com/YukinaMochizuki/hangar/internal/testutil"
)

// SecretPrograms are the programs the secrets part runs in a guest, as the
// guest's root holds them.
type SecretPrograms struct {
	// Read prints the file at path, and fails if there is none.
	Read func(path string) []string
	// Stat prints the mode, in octal, and the owner's uid and gid of the
	// file or directory at path, as "MODE UID GID".
	Stat func(path string) []string
	// Write writes a file at path, and fails if it cannot.
	Write func(path string) []string
	// MainEnv prints the value of the environment variable name in the
	// container's main process, and fails if it has not started.
	MainEnv func(name string) []string
	// Env prints the value of the environment variable name in its own
	// environment.
	Env func(name string) []string
}

// secretValue is a Secret's value as the part gives it: a canary, looked
// for where no value may be.
func secretValue(s string) []byte { return []byte("CANARY-drivertest-" + s) }

func guestSecret(name, hmac string, data map[string]string) driver.GuestSecret {
	s := driver.GuestSecret{Name: name, ContentHMAC: hmac, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = secretValue(v)
	}
	return s
}

// secrets boots a container that reads db's password as /run/secrets/db,
// tls whole as /run/secrets/tls and api's token as TOKEN: its process waits
// until it has every Secret and key, its files are then read-only with the
// owners and modes given, its env takes TOKEN over the image's, and an
// exec's too; new values swap its files and leave its env alone; values of
// a Secret it does not name are refused; nothing of a value is on its boot
// disk or its log; and, started again, it waits again.
func secrets(t *testing.T, h Host) {
	ctx := t.Context()
	p := h.Secrets
	spec := vmSpec(t, h, "m1", driver.RestartAlways)
	spec.Run.Env = append(spec.Run.Env, "TOKEN=from-the-image")
	spec.SecretFiles = []driver.SecretFile{
		{Source: "db", Target: "db", Key: "password", UID: 1000, GID: 1000, Mode: 0o440},
		{Source: "tls", Target: "tls", Mode: 0o400},
	}
	spec.SecretEnv = []driver.SecretEnv{{Name: "TOKEN", Secret: "api", Key: "token"}}
	t.Cleanup(func() {
		_ = h.Hypervisor.Stop(ctx, "m1")
		_ = h.Hypervisor.DeleteLogs(ctx, "m1")
		_ = h.Network.DeleteInterfaces(ctx, "m1")
		_ = h.Storage.DeleteRoot(ctx, "m1")
	})
	must(t, h.Hypervisor.Start(ctx, spec))
	testutil.EventuallyWithin(t, vmWait, "the guest agent answering", func() bool { return h.Guest.Ready(ctx, "m1") == nil })
	started, _ := vmOf(t, h, "m1")
	run := func(args []string) execRun {
		t.Helper()
		return drain(t, startExec(t, ctx, h, driver.ExecSpec{Process: driver.RunSpec{Command: args}}))
	}
	out := func(what string, args []string) string {
		t.Helper()
		r := run(args)
		r.check(t, what, 0, 0)
		return r.stdout
	}
	held := func(what string, ok func(driver.GuestSecrets) bool) driver.GuestSecrets {
		t.Helper()
		st, err := h.Guest.SecretsStatus(ctx, "m1")
		if err != nil || !ok(st) {
			t.Fatalf("%s: the guest holds %+v, %v", what, st, err)
		}
		return st
	}
	waiting := func(what string) {
		t.Helper()
		held(what, func(st driver.GuestSecrets) bool { return !st.Released })
		if r := run(p.MainEnv("TOKEN")); r.err == nil && r.exit.Exit.Code == 0 {
			t.Errorf("%s: the main process runs, with TOKEN %q", what, r.stdout)
		}
		if r := run(p.Read("/run/secrets/db")); r.err == nil && r.exit.Exit.Code == 0 {
			t.Errorf("%s: /run/secrets/db holds %q", what, r.stdout)
		}
	}

	waiting("given nothing")
	if _, err := h.Guest.SetSecrets(ctx, "m1", []driver.GuestSecret{
		guestSecret("db", "h-db-1", map[string]string{"password": "db-1"}),
		guestSecret("tls", "h-tls-1", map[string]string{"tls.crt": "crt-1", "tls.key": "key-1"}),
	}); err != nil {
		t.Fatal(err)
	}
	waiting("given db and tls, not api")
	for what, s := range map[string]driver.GuestSecret{
		"a secret not named": guestSecret("other", "h", map[string]string{"token": "x"}),
		"a key not read":     guestSecret("api", "h", map[string]string{"token": "x", "other": "x"}),
		"a key read missing": guestSecret("api", "h", map[string]string{"other": "x"}),
	} {
		if _, err := h.Guest.SetSecrets(ctx, "m1", []driver.GuestSecret{s}); !errors.Is(err, driver.ErrSecretsRefused) {
			t.Errorf("%s: %v, want ErrSecretsRefused", what, err)
		} else if strings.Contains(err.Error(), "CANARY") {
			t.Errorf("%s: the refusal holds a value: %v", what, err)
		}
	}
	waiting("given what it refused")
	st, err := h.Guest.SetSecrets(ctx, "m1", []driver.GuestSecret{guestSecret("api", "h-api-1", map[string]string{"token": "api-1"})})
	if err != nil {
		t.Fatal(err)
	}
	want := []driver.HeldSecret{{Name: "db", ContentHMAC: "h-db-1"}, {Name: "tls", ContentHMAC: "h-tls-1"}, {Name: "api", ContentHMAC: "h-api-1", EnvHMAC: "h-api-1"}}
	if !st.Released || !equalHeld(st.Held, want) {
		t.Errorf("given every secret, the guest holds %+v, want released with %+v", st, want)
	}
	testutil.EventuallyWithin(t, vmWait, "the main process running with TOKEN", func() (bool, string) {
		r := run(p.MainEnv("TOKEN"))
		return r.err == nil && r.exit.Exit.Code == 0 && r.stdout == string(secretValue("api-1"))+"\n", r.stdout + r.stderr
	})
	if got := out("an exec's TOKEN", p.Env("TOKEN")); !strings.HasPrefix(got, string(secretValue("api-1"))+"\n") {
		t.Errorf("an exec's TOKEN: %q", got)
	}
	for path, want := range map[string]string{
		"/run/secrets/db":          string(secretValue("db-1")),
		"/run/secrets/tls/tls.crt": string(secretValue("crt-1")),
		"/run/secrets/tls/tls.key": string(secretValue("key-1")),
	} {
		if got := out("reading "+path, p.Read(path)); got != want {
			t.Errorf("%s holds %q, want %q", path, got, want)
		}
	}
	for path, want := range map[string]string{
		"/run/secrets/db":          "440 1000 1000",
		"/run/secrets/tls":         "500 0 0",
		"/run/secrets/tls/tls.key": "400 0 0",
	} {
		if got := strings.TrimSpace(out("stat "+path, p.Stat(path))); got != want {
			t.Errorf("%s is %q, want %q", path, got, want)
		}
	}
	for _, path := range []string{"/run/secrets/db", "/run/secrets/new"} {
		if r := run(p.Write(path)); r.err == nil && r.exit.Exit.Code == 0 {
			t.Errorf("the container wrote %s", path)
		}
	}

	// New values reach the files, not the env, and restart nothing.
	if st, err = h.Guest.SetSecrets(ctx, "m1", []driver.GuestSecret{
		guestSecret("db", "h-db-2", map[string]string{"password": "db-2"}),
		guestSecret("api", "h-api-2", map[string]string{"token": "api-2"}),
	}); err != nil {
		t.Fatal(err)
	}
	want = []driver.HeldSecret{{Name: "db", ContentHMAC: "h-db-2"}, {Name: "tls", ContentHMAC: "h-tls-1"}, {Name: "api", ContentHMAC: "h-api-2", EnvHMAC: "h-api-1"}}
	if !equalHeld(st.Held, want) {
		t.Errorf("rotated, the guest holds %+v, want %+v", st.Held, want)
	}
	if got := out("reading /run/secrets/db, rotated", p.Read("/run/secrets/db")); got != string(secretValue("db-2")) {
		t.Errorf("/run/secrets/db, rotated, holds %q", got)
	}
	if got := out("TOKEN, rotated", p.MainEnv("TOKEN")); got != string(secretValue("api-1"))+"\n" {
		t.Errorf("TOKEN, rotated: %q, want the value it started with", got)
	}
	if vm, _ := vmOf(t, h, "m1"); !vm.Started.Equal(started.Started) || vm.SpecHash != spec.Hash() {
		t.Errorf("the VM started again for new values: %+v, was %+v", vm, started)
	}

	if h.BootDiskBytes != nil {
		if b := h.BootDiskBytes(t, "m1"); bytes.Contains(b, []byte("CANARY")) || !bytes.Contains(b, []byte("password")) {
			t.Errorf("the boot disk holds a value, or not the key it names: %q", b)
		}
	}
	for _, r := range readLog(t, h.Hypervisor, "m1", driver.LogOptions{Tail: driver.AllLines}) {
		if bytes.Contains(r.Data, []byte("CANARY")) {
			t.Errorf("the console log holds a value: %q", r.Data)
		}
	}

	if h.Exit == nil {
		return
	}
	h.Exit(t, "m1", 1)
	testutil.EventuallyWithin(t, vmWait, "the VM started again", func() bool {
		vm, ok := vmOf(t, h, "m1")
		return ok && vm.State == driver.VMRunning && vm.Started.After(started.Started) && h.Guest.Ready(ctx, "m1") == nil
	})
	waiting("started again")
}

func equalHeld(a, b []driver.HeldSecret) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
