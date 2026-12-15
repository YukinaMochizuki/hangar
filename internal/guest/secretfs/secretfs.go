// Package secretfs keeps what a container's guest holds of the Secrets its
// boot disk names: their files, under /run/secrets, and the values of its
// secret env, as the node gives them over the guest agent
// (docs/decisions/workload-secrets.md).
//
// A delivery of values may come in several parts, which it keeps in memory
// until the last. For each delivery it writes every file into a directory
// of its own, ..1, ..2 and on, then swaps the symlink ..data to it in one
// rename and removes the directory before, by the name it gave it; each
// target is a symlink into ..data, made once. So a reader sees the files
// of one delivery or of the next, never a mix, as the kubelet's atomic
// writer does. It writes through a directory it is handed open, so the
// directory can be mounted read-only for the container over the writable
// one this writes to.
package secretfs

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	guestv1 "github.com/YukinaMochizuki/hangar/gen/go/hangar/guest/v1"
)

// Data is the symlink to the directory of the current delivery.
const Data = "..data"

// dirMode is the mode of the directory a Secret read whole is, and
// defaultMode a file's where its SecretFile gives none.
const (
	dirMode     = 0o500
	defaultMode = 0o400
)

// ErrRefused is values the store takes nothing of: of a Secret or key the
// boot disk does not name, or a key no file may be named.
var ErrRefused = errors.New("refused")

// Store is what a guest holds of its Secrets.
type Store struct {
	dir   *os.File
	files []*guestv1.SecretFile
	env   []*guestv1.SecretEnv
	// names are the Secrets named, in the order first named; keys the keys
	// read of each, nil for one a file reads whole.
	names []string
	keys  map[string][]string

	mu sync.Mutex
	// values are each Secret's values as last taken: before release, as
	// they come; after, as the files hold them.
	values map[string]*guestv1.SecretData
	// staged are the values of a delivery's parts before its last.
	staged map[string]*guestv1.SecretData
	// gen numbers the directories written, and cur names the one Data
	// points to, empty before the first.
	gen      int
	cur      string
	released chan struct{}
	// envHMAC is each Secret's content HMAC as the env took it, and env
	// the env's NAME=VALUE pairs, both set at release.
	envHMAC map[string]string
	envVals []string
}

// New returns the store of the Secrets files and env name, written in
// dir, an empty directory the store keeps open. It refuses a target or key
// no file under dir may be named, or one the store's own names start
// with.
func New(dir *os.File, files []*guestv1.SecretFile, env []*guestv1.SecretEnv) (*Store, error) {
	s := &Store{
		dir: dir, files: files, env: env, keys: map[string][]string{},
		values: map[string]*guestv1.SecretData{}, released: make(chan struct{}),
	}
	whole := map[string]bool{}
	targets := map[string]bool{}
	add := func(name, key string) {
		if !slices.Contains(s.names, name) {
			s.names = append(s.names, name)
		}
		if key != "" && !slices.Contains(s.keys[name], key) {
			s.keys[name] = append(s.keys[name], key)
		}
	}
	for _, f := range files {
		if err := checkName(f.GetTarget()); err != nil {
			return nil, fmt.Errorf("secret %q: target: %w", f.GetSource(), err)
		}
		if targets[f.GetTarget()] {
			return nil, fmt.Errorf("secret %q: target %q is named twice", f.GetSource(), f.GetTarget())
		}
		targets[f.GetTarget()] = true
		if f.GetMode() > 0o777 {
			return nil, fmt.Errorf("secret %q: mode %#o is not permission bits", f.GetSource(), f.GetMode())
		}
		if f.GetKey() == "" {
			whole[f.GetSource()] = true
		} else if err := checkKey(f.GetKey()); err != nil {
			return nil, fmt.Errorf("secret %q: key: %w", f.GetSource(), err)
		}
		add(f.GetSource(), f.GetKey())
	}
	for _, e := range env {
		if e.GetName() == "" || strings.ContainsAny(e.GetName(), "=\x00") {
			return nil, fmt.Errorf("secret env %q is no variable's name", e.GetName())
		}
		if err := checkKey(e.GetKey()); err != nil {
			return nil, fmt.Errorf("secret env %s: key: %w", e.GetName(), err)
		}
		add(e.GetSecret(), e.GetKey())
	}
	for n := range whole {
		s.keys[n] = nil
	}
	if len(s.names) == 0 {
		close(s.released)
	}
	return s, nil
}

// checkName refuses what cannot be a file's name of its own in a
// directory, and what the store's own names start with.
func checkName(n string) error {
	switch {
	case n == "", n == ".", n == "..", strings.ContainsAny(n, "/\x00"):
		return fmt.Errorf("%q is not a single path segment", n)
	case strings.HasPrefix(n, ".."):
		return fmt.Errorf("%q starts with .., as the platform's own names under /run/secrets do", n)
	}
	return nil
}

// checkKey refuses what cannot be a file's name in a Secret's directory.
func checkKey(k string) error {
	if k == "" || k == "." || k == ".." || strings.ContainsAny(k, "/\x00") {
		return fmt.Errorf("%q is not a single path segment", k)
	}
	return nil
}

// Released is closed once the store has had every Secret and key it
// names, and written them: the process may start.
func (s *Store) Released() <-chan struct{} { return s.released }

func (s *Store) isReleased() bool {
	select {
	case <-s.released:
		return true
	default:
		return false
	}
}

// Give takes the values of the Secrets given, a part of a delivery that
// more parts follow, or its last. It keeps the parts before the last in
// memory alone. With the last, before release it keeps the values until it
// has all it names, then writes the files and releases; after, it writes
// the files anew with the Secrets the delivery gives replaced, at once, and
// leaves the env as it was. It takes nothing of a delivery one of whose
// parts gives a Secret or key it does not name, or lacks a key it reads;
// no error holds a value.
func (s *Store) Give(secrets []*guestv1.SecretData, more bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	staged := map[string]*guestv1.SecretData{}
	for n, v := range s.staged {
		staged[n] = v
	}
	s.staged = nil
	for _, d := range secrets {
		if err := s.check(d); err != nil {
			return err
		}
		staged[d.GetName()] = d
	}
	if more {
		s.staged = staged
		return nil
	}
	next := map[string]*guestv1.SecretData{}
	for n, v := range s.values {
		next[n] = v
	}
	for n, v := range staged {
		next[n] = v
	}
	released := s.isReleased()
	if !released && len(next) < len(s.names) {
		s.values = next
		return nil
	}
	if err := s.write(next); err != nil {
		return err
	}
	s.values = next
	if !released {
		s.envHMAC = map[string]string{}
		for _, e := range s.env {
			v := next[e.GetSecret()]
			s.envVals = append(s.envVals, e.GetName()+"="+string(v.GetData()[e.GetKey()]))
			s.envHMAC[e.GetSecret()] = v.GetContentHmac()
		}
		close(s.released)
	}
	return nil
}

// check refuses values of a Secret or key the boot disk does not name, a
// key no file may be named, or a Secret lacking a key it reads.
func (s *Store) check(d *guestv1.SecretData) error {
	n := d.GetName()
	keys, named := s.keys[n]
	if !named {
		return fmt.Errorf("%w: secret %q is not one the boot disk names", ErrRefused, n)
	}
	for k := range d.GetData() {
		if err := checkKey(k); err != nil {
			return fmt.Errorf("%w: secret %q: key: %w", ErrRefused, n, err)
		}
		if keys != nil && !slices.Contains(keys, k) {
			return fmt.Errorf("%w: secret %q: key %q is not one the boot disk reads", ErrRefused, n, k)
		}
	}
	for _, k := range keys {
		if _, ok := d.GetData()[k]; !ok {
			return fmt.Errorf("%w: secret %q holds no key %q", ErrRefused, n, k)
		}
	}
	if keys == nil && len(d.GetData()) == 0 {
		return fmt.Errorf("%w: secret %q holds no key", ErrRefused, n)
	}
	return nil
}

// write writes the files of values into a new directory, swaps Data to
// it, and removes the one before, by the name the store gave it: never one
// read back from the directory, which a root process of the container can
// change.
func (s *Store) write(values map[string]*guestv1.SecretData) error {
	dir := int(s.dir.Fd())
	s.gen++
	gen := fmt.Sprintf("..%d", s.gen)
	if err := unix.Mkdirat(dir, gen, 0o755); err != nil {
		return fmt.Errorf("making %s: %w", gen, err)
	}
	if err := s.fill(dir, gen, values); err != nil {
		_ = removeAt(dir, gen)
		return err
	}
	old := s.cur
	tmp := Data + "_tmp"
	_ = unix.Unlinkat(dir, tmp, 0)
	if err := unix.Symlinkat(gen, dir, tmp); err != nil {
		_ = removeAt(dir, gen)
		return fmt.Errorf("linking %s: %w", gen, err)
	}
	if err := unix.Renameat(dir, tmp, dir, Data); err != nil {
		_ = removeAt(dir, gen)
		return fmt.Errorf("swapping %s to %s: %w", Data, gen, err)
	}
	s.cur = gen
	for _, f := range s.files {
		err := unix.Symlinkat(Data+"/"+f.GetTarget(), dir, f.GetTarget())
		if err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("linking %s: %w", f.GetTarget(), err)
		}
	}
	if old != "" && old != gen {
		if err := removeAt(dir, old); err != nil {
			return fmt.Errorf("removing %s: %w", old, err)
		}
	}
	return nil
}

// fill writes the files of values into gen, a new directory of dir.
func (s *Store) fill(dir int, gen string, values map[string]*guestv1.SecretData) error {
	g, err := unix.Openat(dir, gen, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(g) }()
	for _, f := range s.files {
		data := values[f.GetSource()].GetData()
		if f.GetKey() != "" {
			if err := writeFile(g, f.GetTarget(), data[f.GetKey()], f); err != nil {
				return fmt.Errorf("/run/secrets/%s: %w", f.GetTarget(), err)
			}
			continue
		}
		if err := writeDir(g, f, data); err != nil {
			return fmt.Errorf("/run/secrets/%s: %w", f.GetTarget(), err)
		}
	}
	return nil
}

// writeDir writes a Secret read whole as directory f.target of dir, a file
// per key, then gives the directory its owner and mode.
func writeDir(dir int, f *guestv1.SecretFile, data map[string][]byte) error {
	if err := unix.Mkdirat(dir, f.GetTarget(), 0o700); err != nil {
		return err
	}
	d, err := unix.Openat(dir, f.GetTarget(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(d) }()
	for k, v := range data {
		if err := writeFile(d, k, v, f); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	if err := unix.Fchown(d, int(f.GetUid()), int(f.GetGid())); err != nil {
		return err
	}
	return unix.Fchmod(d, dirMode)
}

// writeFile writes a new file name of dir holding v, with f's owner and
// mode.
func writeFile(dir int, name string, v []byte, f *guestv1.SecretFile) error {
	fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() { _ = file.Close() }()
	if _, err := file.Write(v); err != nil {
		return err
	}
	if err := unix.Fchown(fd, int(f.GetUid()), int(f.GetGid())); err != nil {
		return err
	}
	return unix.Fchmod(fd, cmp.Or(f.GetMode(), defaultMode))
}

// removeAt removes name of dir and all it holds.
func removeAt(dir int, name string) error {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return unix.Unlinkat(dir, name, 0)
	}
	if err != nil {
		return err
	}
	d := os.NewFile(uintptr(fd), name)
	// A Secret's directory is 0500, which only root's writes pass.
	_ = unix.Fchmod(fd, 0o700)
	entries, err := d.ReadDir(-1)
	if err == nil {
		for _, e := range entries {
			if err = removeAt(fd, e.Name()); err != nil {
				break
			}
		}
	}
	_ = d.Close()
	if err != nil {
		return err
	}
	return unix.Unlinkat(dir, name, unix.AT_REMOVEDIR)
}

// Status says what the store holds: whether it has released the process,
// and each Secret's content HMAC as its files hold it and as the env took
// it, empty before release.
func (s *Store) Status() *guestv1.SecretsStatusResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &guestv1.SecretsStatusResponse{Released: s.isReleased()}
	for _, n := range s.names {
		h := &guestv1.HeldSecret{Name: n}
		if out.Released {
			h.ContentHmac = s.values[n].GetContentHmac()
			h.EnvHmac = s.envHMAC[n]
		}
		out.Secrets = append(out.Secrets, h)
	}
	return out
}

// Env is env, NAME=VALUE pairs, with each secret env var set over it, as
// the store took them at release; env as it is before.
func (s *Store) Env(env []string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(env)
	for _, kv := range s.envVals {
		name, _, _ := strings.Cut(kv, "=")
		out = slices.DeleteFunc(out, func(o string) bool { return strings.HasPrefix(o, name+"=") })
		out = append(out, kv)
	}
	return out
}

// ExecEnv is the env of an exec, env, with each secret env var it does not
// set itself, as the store took them at release.
func (s *Store) ExecEnv(env []string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(env)
	for _, kv := range s.envVals {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.ContainsFunc(out, func(o string) bool { return strings.HasPrefix(o, name+"=") }) {
			out = append(out, kv)
		}
	}
	return out
}
