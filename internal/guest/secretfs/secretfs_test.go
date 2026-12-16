package secretfs_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
	"github.com/YukinaMochizuki/hangar/internal/guest/secretfs"
)

// canary is in every value given, so a test can look for it where no value
// may be.
const canary = "CANARY-7f3a"

func value(s string) []byte { return []byte(canary + "-" + s) }

// newStore is a store, in a directory of its own, of db's password as
// /run/secrets/db, tls whole as /run/secrets/tls, and api's token as env
// TOKEN, each file owned by the test's user.
func newStore(t *testing.T) (*secretfs.Store, string) {
	t.Helper()
	dir := t.TempDir()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = f.Close()
		// A Secret's directory is 0500, which a user's RemoveAll cannot
		// empty.
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	uid, gid := uint32(os.Getuid()), uint32(os.Getgid())
	s, err := secretfs.New(f, []*guestv1.SecretFile{
		{Source: "db", Target: "db", Key: "password", Uid: uid, Gid: gid, Mode: 0o440},
		{Source: "tls", Target: "tls", Uid: uid, Gid: gid, Mode: 0o400},
	}, []*guestv1.SecretEnv{{Name: "TOKEN", Secret: "api", Key: "token"}})
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func db(v, hmac string) *guestv1.SecretData {
	return &guestv1.SecretData{Name: "db", Data: map[string][]byte{"password": value(v)}, ContentHmac: hmac}
}

func tls(v, hmac string) *guestv1.SecretData {
	return &guestv1.SecretData{Name: "tls", Data: map[string][]byte{"tls.crt": value("crt-" + v), "tls.key": value("key-" + v)}, ContentHmac: hmac}
}

func api(v, hmac string) *guestv1.SecretData {
	return &guestv1.SecretData{Name: "api", Data: map[string][]byte{"token": value(v)}, ContentHmac: hmac}
}

func released(s *secretfs.Store) bool {
	select {
	case <-s.Released():
		return true
	default:
		return false
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// TestTheProcessWaitsForEverySecretAndKey: the store releases the process
// only once it has every Secret and key it names, and writes nothing until
// then; it then holds each file as the boot disk says, and the env values.
func TestTheProcessWaitsForEverySecretAndKey(t *testing.T) {
	s, dir := newStore(t)
	if released(s) {
		t.Fatal("released with nothing given")
	}
	if err := s.Give([]*guestv1.SecretData{db("1", "h-db-1")}, false); err != nil {
		t.Fatal(err)
	}
	if released(s) {
		t.Fatal("released with db alone")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("wrote %v before it had every secret", entries)
	}
	if st := s.Status(); st.GetReleased() || slices.ContainsFunc(st.GetSecrets(), func(h *guestv1.HeldSecret) bool { return h.GetContentHmac() != "" }) {
		t.Errorf("status before release: %v", st)
	}
	if got := s.Env([]string{"PATH=/bin"}); !slices.Equal(got, []string{"PATH=/bin"}) {
		t.Errorf("env before release: %q", got)
	}
	if err := s.Give([]*guestv1.SecretData{tls("1", "h-tls-1"), api("1", "h-api-1")}, false); err != nil {
		t.Fatal(err)
	}
	if !released(s) {
		t.Fatal("not released with every secret")
	}
	if got := read(t, filepath.Join(dir, "db")); got != string(value("1")) {
		t.Errorf("/run/secrets/db: %q", got)
	}
	if m := mode(t, filepath.Join(dir, "db")); m != 0o440 {
		t.Errorf("/run/secrets/db's mode: %v, want 0440", m)
	}
	if got := read(t, filepath.Join(dir, "tls", "tls.key")); got != string(value("key-1")) {
		t.Errorf("/run/secrets/tls/tls.key: %q", got)
	}
	if m := mode(t, filepath.Join(dir, "tls")); m != 0o500 {
		t.Errorf("/run/secrets/tls's mode: %v, want 0500", m)
	}
	if m := mode(t, filepath.Join(dir, "tls", "tls.crt")); m != 0o400 {
		t.Errorf("/run/secrets/tls/tls.crt's mode: %v, want 0400", m)
	}
	if _, err := os.Stat(filepath.Join(dir, "api")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a secret read by env alone has a file: %v", err)
	}
	env := s.Env([]string{"PATH=/bin", "TOKEN=from-the-image"})
	if want := []string{"PATH=/bin", "TOKEN=" + string(value("1"))}; !slices.Equal(env, want) {
		t.Errorf("env: %q, want %q", env, want)
	}
	want := &guestv1.SecretsStatusResponse{Released: true, Secrets: []*guestv1.HeldSecret{
		{Name: "db", ContentHmac: "h-db-1"}, {Name: "tls", ContentHmac: "h-tls-1"}, {Name: "api", ContentHmac: "h-api-1", EnvHmac: "h-api-1"},
	}}
	if st := s.Status(); !proto.Equal(st, want) {
		t.Errorf("status: %v, want %v", st, want)
	}
}

func releasedStore(t *testing.T) (*secretfs.Store, string) {
	t.Helper()
	s, dir := newStore(t)
	if err := s.Give([]*guestv1.SecretData{db("1", "h-db-1"), tls("1", "h-tls-1"), api("1", "h-api-1")}, false); err != nil {
		t.Fatal(err)
	}
	return s, dir
}

// TestARotationSwapsTheFilesAndNotTheEnv: values given once the process
// runs replace the files of the Secrets given, in a new directory ..data
// points to, the one before gone; the env and its HMAC stay as at release.
func TestARotationSwapsTheFilesAndNotTheEnv(t *testing.T) {
	s, dir := releasedStore(t)
	before, err := os.Readlink(filepath.Join(dir, secretfs.Data))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Give([]*guestv1.SecretData{db("2", "h-db-2"), api("2", "h-api-2")}, false); err != nil {
		t.Fatal(err)
	}
	after, err := os.Readlink(filepath.Join(dir, secretfs.Data))
	if err != nil || after == before {
		t.Fatalf("..data is %q after, %q before: %v", after, before, err)
	}
	if _, err := os.Stat(filepath.Join(dir, before)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory before, %s, is left: %v", before, err)
	}
	if got := read(t, filepath.Join(dir, "db")); got != string(value("2")) {
		t.Errorf("/run/secrets/db after: %q", got)
	}
	if got := read(t, filepath.Join(dir, "tls", "tls.crt")); got != string(value("crt-1")) {
		t.Errorf("/run/secrets/tls/tls.crt, not given again: %q", got)
	}
	if env := s.Env(nil); !slices.Equal(env, []string{"TOKEN=" + string(value("1"))}) {
		t.Errorf("env after: %q", env)
	}
	want := []*guestv1.HeldSecret{
		{Name: "db", ContentHmac: "h-db-2"}, {Name: "tls", ContentHmac: "h-tls-1"}, {Name: "api", ContentHmac: "h-api-2", EnvHmac: "h-api-1"},
	}
	if st := s.Status(); !slices.EqualFunc(st.GetSecrets(), want, func(a, b *guestv1.HeldSecret) bool { return proto.Equal(a, b) }) {
		t.Errorf("status after: %v, want %v", st.GetSecrets(), want)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{after, secretfs.Data, "db", "tls"}; !slices.Equal(names, want) {
		t.Errorf("the directory holds %q, want %q", names, want)
	}
}

// TestADeliveryInPartsSwapsOnce: a rotation given in several parts leaves
// every file as it was until its last part, then swaps them all at once;
// a part refused drops the parts before it, so nothing of that delivery is
// ever written.
func TestADeliveryInPartsSwapsOnce(t *testing.T) {
	s, dir := releasedStore(t)
	link := func() string {
		t.Helper()
		l, err := os.Readlink(filepath.Join(dir, secretfs.Data))
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	files := func() []string {
		t.Helper()
		return []string{read(t, filepath.Join(dir, "db")), read(t, filepath.Join(dir, "tls", "tls.crt")), read(t, filepath.Join(dir, "tls", "tls.key"))}
	}
	old, before, status := files(), link(), s.Status()
	for _, part := range [][]*guestv1.SecretData{{db("2", "h-db-2")}, {api("2", "h-api-2")}} {
		if err := s.Give(part, true); err != nil {
			t.Fatal(err)
		}
		if got := files(); !slices.Equal(got, old) || link() != before {
			t.Fatalf("after a part with more to come: %q, ..data %s; want all as before, %s", got, link(), before)
		}
		if st := s.Status(); !proto.Equal(st, status) {
			t.Errorf("status after a part with more to come: %v, was %v", st, status)
		}
	}
	if err := s.Give([]*guestv1.SecretData{tls("2", "h-tls-2")}, false); err != nil {
		t.Fatal(err)
	}
	want := []string{string(value("2")), string(value("crt-2")), string(value("key-2"))}
	if got := files(); !slices.Equal(got, want) || link() == before {
		t.Errorf("after the last part: %q, ..data %s; want all new, not %s", got, link(), before)
	}
	if h := s.Status().GetSecrets(); h[0].GetContentHmac() != "h-db-2" || h[2].GetContentHmac() != "h-api-2" || h[2].GetEnvHmac() != "h-api-1" {
		t.Errorf("status after the last part: %v", h)
	}

	// A refused part drops the delivery it belongs to.
	if err := s.Give([]*guestv1.SecretData{db("3", "h-db-3")}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Give([]*guestv1.SecretData{{Name: "other", Data: map[string][]byte{"k": value("x")}}}, false); !errors.Is(err, secretfs.ErrRefused) {
		t.Fatalf("a part of a secret not named: %v", err)
	}
	if err := s.Give([]*guestv1.SecretData{tls("4", "h-tls-4")}, false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "db")); got != string(value("2")) {
		t.Errorf("/run/secrets/db after a refused delivery and the next: %q, want the value before it", got)
	}
}

// TestAReaderSeesOneDeliveryOrTheNext: a reader of a Secret's directory
// never reads one file of a delivery and another of the next, however the
// rotations fall.
func TestAReaderSeesOneDeliveryOrTheNext(t *testing.T) {
	s, dir := releasedStore(t)
	var stop atomic.Bool
	var mixed atomic.Value
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			d, err := os.Open(filepath.Join(dir, "tls"))
			if err != nil {
				continue // between a removal and the link to the next
			}
			crt, err1 := readAt(int(d.Fd()), "tls.crt")
			key, err2 := readAt(int(d.Fd()), "tls.key")
			_ = d.Close()
			if err1 != nil || err2 != nil {
				continue // its directory removed under it
			}
			if strings.TrimPrefix(crt, canary+"-crt-") != strings.TrimPrefix(key, canary+"-key-") {
				mixed.Store(crt + " with " + key)
			}
		}
	}()
	for i := 2; i < 200; i++ {
		if err := s.Give([]*guestv1.SecretData{tls(fmt.Sprint(i), fmt.Sprint("h-tls-", i))}, false); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()
	if m := mixed.Load(); m != nil {
		t.Errorf("a reader read %s", m)
	}
}

func readAt(dir int, name string) (string, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	b := make([]byte, 256)
	n, err := f.Read(b)
	return string(b[:n]), err
}

// TestWhatTheStoreRefuses: values of a Secret or key the boot disk does
// not name, a key no file may be named, or a Secret lacking a key read are
// refused, and nothing of the call is taken, before release or after; no
// refusal holds a value.
func TestWhatTheStoreRefuses(t *testing.T) {
	for name, give := range map[string][]*guestv1.SecretData{
		"a secret not named":   {{Name: "other", Data: map[string][]byte{"k": value("x")}}},
		"a key not read":       {{Name: "db", Data: map[string][]byte{"password": value("x"), "user": value("x")}}},
		"a key read missing":   {{Name: "api", Data: map[string][]byte{}}},
		"a key with a slash":   {{Name: "tls", Data: map[string][]byte{"../escape": value("x")}}},
		"a key that is ..":     {{Name: "tls", Data: map[string][]byte{"..": value("x")}}},
		"a whole secret empty": {{Name: "tls"}},
	} {
		for _, when := range []string{"before release", "after release"} {
			t.Run(name+" "+when, func(t *testing.T) {
				s, dir := newStore(t)
				if when == "after release" {
					s, dir = releasedStore(t)
				}
				before := s.Status()
				// With values that would complete the set, so a call taken
				// in part shows.
				all := append([]*guestv1.SecretData{db("9", "h-db-9"), tls("9", "h-tls-9"), api("9", "h-api-9")}, give...)
				err := s.Give(all, false)
				if !errors.Is(err, secretfs.ErrRefused) {
					t.Fatalf("given %v: %v, want refused", give, err)
				}
				if strings.Contains(err.Error(), canary) {
					t.Errorf("the refusal holds a value: %v", err)
				}
				if st := s.Status(); !proto.Equal(st, before) {
					t.Errorf("status after a refused call: %v, was %v", st, before)
				}
				if _, err := os.Stat(filepath.Join(dir, "escape")); err == nil {
					t.Error("a key wrote outside its directory")
				}
				if when == "after release" {
					if got := read(t, filepath.Join(dir, "db")); got != string(value("1")) {
						t.Errorf("/run/secrets/db after a refused call: %q", got)
					}
				}
			})
		}
	}
}

// TestWhatABootDiskMayNotName: a target or key no file of its own may be
// named, one the store's own names start with, or a target twice, is no
// store.
func TestWhatABootDiskMayNotName(t *testing.T) {
	for name, tc := range map[string]struct {
		files []*guestv1.SecretFile
		env   []*guestv1.SecretEnv
	}{
		"a target with a slash":  {files: []*guestv1.SecretFile{{Source: "a", Target: "x/y"}}},
		"a target of ..":         {files: []*guestv1.SecretFile{{Source: "a", Target: ".."}}},
		"the target ..data":      {files: []*guestv1.SecretFile{{Source: "a", Target: secretfs.Data}}},
		"a target starting ..":   {files: []*guestv1.SecretFile{{Source: "a", Target: "..1"}}},
		"a target twice":         {files: []*guestv1.SecretFile{{Source: "a", Target: "x"}, {Source: "b", Target: "x"}}},
		"a key with a slash":     {files: []*guestv1.SecretFile{{Source: "a", Target: "x", Key: "../y"}}},
		"a mode past 0777":       {files: []*guestv1.SecretFile{{Source: "a", Target: "x", Mode: 0o4755}}},
		"an env name with =":     {env: []*guestv1.SecretEnv{{Name: "A=B", Secret: "a", Key: "k"}}},
		"an env with no key":     {env: []*guestv1.SecretEnv{{Name: "A", Secret: "a"}}},
		"an env with a bad name": {env: []*guestv1.SecretEnv{{Name: "", Secret: "a", Key: "k"}}},
	} {
		f, err := os.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := secretfs.New(f, tc.files, tc.env); err == nil {
			t.Errorf("%s: a store", name)
		}
		_ = f.Close()
	}
}

// TestAStoreOfNoSecretsReleasesAtOnce: a boot disk naming no Secret holds
// nothing back, and takes no values.
func TestAStoreOfNoSecretsReleasesAtOnce(t *testing.T) {
	f, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s, err := secretfs.New(f, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !released(s) {
		t.Error("held with no secrets")
	}
	if err := s.Give([]*guestv1.SecretData{db("1", "h")}, false); !errors.Is(err, secretfs.ErrRefused) {
		t.Errorf("values given a store of none: %v", err)
	}
}

// TestAnExecTakesTheSecretEnvItDoesNotSet: an exec's env gets each secret
// env var its own does not set, as the process was started with it.
func TestAnExecTakesTheSecretEnvItDoesNotSet(t *testing.T) {
	s, _ := releasedStore(t)
	if got, want := s.ExecEnv([]string{"PATH=/bin"}), []string{"PATH=/bin", "TOKEN=" + string(value("1"))}; !slices.Equal(got, want) {
		t.Errorf("an exec's env: %q, want %q", got, want)
	}
	if got, want := s.ExecEnv([]string{"TOKEN=mine"}), []string{"TOKEN=mine"}; !slices.Equal(got, want) {
		t.Errorf("an exec setting TOKEN: %q, want %q", got, want)
	}
}
