package metadata

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// valueCanary is a value no log line may hold.
const valueCanary = "metadata-CANARY-v4lue"

// secretStore is a SecretSource holding Secrets by project, machine and
// name, which counts what it is asked.
type secretStore struct {
	mu      sync.Mutex
	secrets map[string]map[string][]byte // by project/machine/name
	err     error
	asked   []string
}

func (s *secretStore) source(_ context.Context, project, machine, name string) (map[string][]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := project + "/" + machine + "/" + name
	s.asked = append(s.asked, k)
	if s.err != nil {
		return nil, false, s.err
	}
	d, ok := s.secrets[k]
	return d, ok, nil
}

func (s *secretStore) set(k string, d map[string][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d == nil {
		delete(s.secrets, k)
		return
	}
	s.secrets[k] = d
}

func (s *secretStore) askedFor() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.asked...)
}

// syncBuffer is a log its writers and readers may share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// secretWorld is a server whose network n1 has a VM of this node at
// 10.0.0.5 naming the Secrets db and api, of which only db exists; a VM of
// this node at 10.0.0.6 naming none; and at 10.0.0.7 a machine that is no
// VM of this node, such as a container or another node's VM.
func secretWorld(t *testing.T) (*Server, *secretStore, *syncBuffer) {
	t.Helper()
	log := &syncBuffer{}
	s := New(Config{Log: slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	s.Set("n1", secretWorldInstances())
	store := &secretStore{secrets: map[string]map[string][]byte{
		"web/vm-api/db": {"password": []byte(valueCanary), "user": []byte("app")},
	}}
	s.SetSecrets(store.source)
	return s, store, log
}

// secretWorldInstances are secretWorld's machines on n1.
func secretWorldInstances() map[netip.Addr]Instance {
	return map[netip.Addr]Instance{
		netip.MustParseAddr("10.0.0.5"): {UID: "uid-a", Hostname: "api", Project: "web", Machine: "vm-api", Secrets: JoinSecrets([]string{"db", "api"})},
		netip.MustParseAddr("10.0.0.6"): {UID: "uid-b", Hostname: "plain", Project: "web", Machine: "vm-plain"},
		netip.MustParseAddr("10.0.0.7"): {UID: "uid-c", Hostname: "other"},
	}
}

// ask is a request from, as a guest's curl with the header sends it, with
// the headers h on top.
func ask(t *testing.T, h http.Handler, method, from, path string, hdr http.Header) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "http://169.254.169.254"+path, nil)
	r.RemoteAddr = from
	r.Header.Set(FlavorHeader, Flavor)
	for k, v := range hdr {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// TestAVMReadsTheSecretsItNames: a VM reads each key of a Secret it names,
// as bytes, and the Secret's keys one per line; a new value is read at
// the next request, and a Secret gone is not found at once.
func TestAVMReadsTheSecretsItNames(t *testing.T) {
	s, store, log := secretWorld(t)
	h := s.Handler("n1")
	for path, want := range map[string]string{
		SecretsPrefix + "db/password": valueCanary,
		SecretsPrefix + "db/user":     "app",
		SecretsPrefix + "db/":         "password\nuser\n",
	} {
		w := ask(t, h, http.MethodGet, "10.0.0.5:40000", path, nil)
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", path, w.Code, w.Body.String(), want)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: Cache-Control %q", path, w.Header().Get("Cache-Control"))
		}
	}
	if ct := ask(t, h, http.MethodGet, "10.0.0.5:40000", SecretsPrefix+"db/password", nil).Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("a value's Content-Type %q", ct)
	}
	if w := ask(t, h, http.MethodHead, "10.0.0.5:40000", SecretsPrefix+"db/password", nil); w.Code != http.StatusOK {
		t.Errorf("HEAD: %d", w.Code)
	}
	store.set("web/vm-api/db", map[string][]byte{"password": []byte("rotated")})
	if w := ask(t, h, http.MethodGet, "10.0.0.5:40000", SecretsPrefix+"db/password", nil); w.Body.String() != "rotated" {
		t.Errorf("after a rotation: %d %q", w.Code, w.Body.String())
	}
	store.set("web/vm-api/db", nil)
	if w := ask(t, h, http.MethodGet, "10.0.0.5:40000", SecretsPrefix+"db/password", nil); w.Code != http.StatusNotFound {
		t.Errorf("after a delete: %d %q", w.Code, w.Body.String())
	}
	if l := log.String(); strings.Contains(l, "CANARY") || strings.Contains(l, "rotated") {
		t.Errorf("the log holds a value:\n%s", l)
	}
	if l := log.String(); !strings.Contains(l, "secret=db") || !strings.Contains(l, "key=password") {
		t.Errorf("the log does not name the secret and key:\n%s", l)
	}
}

// TestASecretRequestNeedsTheFlavorHeader: a request without
// Metadata-Flavor: Hangar, or relayed (X-Forwarded-For), is refused before
// anything is asked, whoever it comes from; NoCloud needs no header.
func TestASecretRequestNeedsTheFlavorHeader(t *testing.T) {
	s, store, _ := secretWorld(t)
	h := s.Handler("n1")
	for what, c := range map[string]struct {
		from string
		hdr  http.Header
	}{
		"no header":             {"10.0.0.5:40000", http.Header{FlavorHeader: nil}},
		"another flavor":        {"10.0.0.5:40000", http.Header{FlavorHeader: {"Google"}}},
		"the flavor in lower":   {"10.0.0.5:40000", http.Header{FlavorHeader: {"hangar"}}},
		"relayed":               {"10.0.0.5:40000", http.Header{"X-Forwarded-For": {"10.0.0.5"}}},
		"relayed, empty":        {"10.0.0.5:40000", http.Header{"X-Forwarded-For": {""}}},
		"no header, a stranger": {"10.0.0.9:40000", http.Header{FlavorHeader: nil}},
	} {
		w := ask(t, h, http.MethodGet, c.from, SecretsPrefix+"db/password", c.hdr)
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "CANARY") {
			t.Errorf("%s: %d %q, want 403", what, w.Code, w.Body.String())
		}
	}
	if w := ask(t, h, http.MethodPost, "10.0.0.5:40000", SecretsPrefix+"db/password", http.Header{FlavorHeader: nil}); w.Code != http.StatusForbidden {
		t.Errorf("a write without the header: %d, want 403", w.Code)
	}
	if got := store.askedFor(); len(got) != 0 {
		t.Errorf("refused requests asked for %v", got)
	}
	if w := ask(t, h, http.MethodGet, "10.0.0.5:40000", "/nocloud/meta-data", http.Header{FlavorHeader: nil}); w.Code != http.StatusOK {
		t.Errorf("NoCloud without the header: %d", w.Code)
	}
}

// TestWhatSecretIsNotServed: a Secret the machine does not name, a machine
// that is no VM of this node, an address that is no machine's, a Secret
// that is missing and a key it does not hold are all not found, alike;
// only a Secret the machine names is ever asked for.
func TestWhatSecretIsNotServed(t *testing.T) {
	s, store, _ := secretWorld(t)
	h := s.Handler("n1")
	want := ask(t, h, http.MethodGet, "10.0.0.5:40000", SecretsPrefix+"api/token", nil) // named, but missing
	if want.Code != http.StatusNotFound {
		t.Fatalf("a missing secret: %d", want.Code)
	}
	for what, c := range map[string]struct{ from, path string }{
		"a key it does not hold":    {"10.0.0.5:40000", SecretsPrefix + "db/token"},
		"a missing secret's keys":   {"10.0.0.5:40000", SecretsPrefix + "api/"},
		"a secret it does not name": {"10.0.0.5:40000", SecretsPrefix + "unnamed/password"},
		"a VM naming none":          {"10.0.0.6:40000", SecretsPrefix + "db/password"},
		"no VM of this node":        {"10.0.0.7:40000", SecretsPrefix + "db/password"},
		"no machine's address":      {"10.0.0.9:40000", SecretsPrefix + "db/password"},
		"no key or slash":           {"10.0.0.5:40000", SecretsPrefix + "db"},
		"a key with a slash":        {"10.0.0.5:40000", SecretsPrefix + "db/password/x"},
		"a name with a newline":     {"10.0.0.5:40000", SecretsPrefix + "db%0Aapi/password"},
		"no name":                   {"10.0.0.5:40000", SecretsPrefix + "/password"},
		"another hangar path":       {"10.0.0.5:40000", "/hangar/v1/other/db/password"},
		"up and out":                {"10.0.0.5:40000", SecretsPrefix + "../../nocloud/user-data"},
	} {
		w := ask(t, h, http.MethodGet, c.from, c.path, nil)
		if w.Code != want.Code || w.Body.String() != want.Body.String() {
			t.Errorf("%s: %d %q, want as a missing secret's: %d %q", what, w.Code, w.Body.String(), want.Code, want.Body.String())
		}
	}
	if got := s.Handler("n2"); ask(t, got, http.MethodGet, "10.0.0.5:40000", SecretsPrefix+"db/password", nil).Code != http.StatusNotFound {
		t.Error("the VM's address on another network was served")
	}
	got := store.askedFor()
	for _, k := range got {
		if k != "web/vm-api/db" && k != "web/vm-api/api" {
			t.Errorf("asked for %s, which no VM of this node names", k)
		}
	}
	if len(got) != 3 {
		t.Errorf("asked %v, want twice for api, a key and its keys, and once for db", got)
	}
	store.err = errors.New("the apiserver is away")
	if w := ask(t, h, http.MethodGet, "10.0.0.5:40000", SecretsPrefix+"db/password", nil); w.Code != http.StatusServiceUnavailable {
		t.Errorf("the source failing: %d", w.Code)
	}
	if w := ask(t, h, http.MethodPost, "10.0.0.5:40000", SecretsPrefix+"db/password", nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("a write: %d", w.Code)
	}
}

// TestNoSourceServesNothing: a server not given a source finds no Secret.
func TestNoSourceServesNothing(t *testing.T) {
	s, _, _ := secretWorld(t)
	s.SetSecrets(nil)
	if w := ask(t, s.Handler("n1"), http.MethodGet, "10.0.0.5:40000", SecretsPrefix+"db/password", nil); w.Code != http.StatusNotFound {
		t.Errorf("%d %q", w.Code, w.Body.String())
	}
}

// TestASourceAsksTooOftenIsLimited: past its burst a source is answered
// 429 and nothing is asked, while another source is still served; a second
// on, it may ask again at the rate.
func TestASourceAsksTooOftenIsLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, store, _ := secretWorld(t)
		h := s.Handler("n1")
		get := func(from string) int {
			return ask(t, h, http.MethodGet, from, SecretsPrefix+"db/password", nil).Code
		}
		for i := range secretBurst {
			if code := get("10.0.0.5:40000"); code != http.StatusOK {
				t.Fatalf("request %d within the burst: %d", i, code)
			}
		}
		asked := len(store.askedFor())
		if code := get("10.0.0.5:40001"); code != http.StatusTooManyRequests {
			t.Errorf("past the burst: %d, want 429", code)
		}
		if len(store.askedFor()) != asked {
			t.Error("a request past the limit was asked for")
		}
		if code := get("10.0.0.6:40000"); code != http.StatusNotFound {
			t.Errorf("another source, past the first's burst: %d, want its own 404", code)
		}
		time.Sleep(time.Second) //nolint:forbidigo // virtual time
		ok := 0
		for ok <= 2*secretBurst && get("10.0.0.5:40000") == http.StatusOK {
			ok++
		}
		if ok != secretRate {
			t.Errorf("a second on, %d requests served, want %d", ok, secretRate)
		}
	})
}

// TestTheLimitsAreBounded: a server keeps at most its bound of sources'
// limits; a new source past it has the least recently used forgotten, the
// others keeping theirs, or first one full again. A network forgotten has
// its sources' limits forgotten.
func TestTheLimitsAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := secretWorld(t)
		s.maxLimits = 2
		h := s.Handler("n1")
		get := func(from string) int {
			return ask(t, h, http.MethodGet, from, SecretsPrefix+"db/password", nil).Code
		}
		spend := func(from string) {
			t.Helper()
			for range secretBurst {
				get(from)
			}
			if code := get(from); code != http.StatusTooManyRequests {
				t.Fatalf("%s past its burst: %d", from, code)
			}
		}
		spend("10.0.0.5:40000")
		spend("10.0.0.6:40000")
		get("10.0.0.7:40000") // a third: 10.0.0.5's, the oldest, is forgotten
		if n := len(s.limits); n != 2 {
			t.Errorf("%d limits kept, want 2", n)
		}
		if code := get("10.0.0.6:40000"); code != http.StatusTooManyRequests {
			t.Errorf("the source used more recently lost its limit: %d", code)
		}
		if code := get("10.0.0.5:40000"); code != http.StatusOK {
			t.Errorf("the least recently used kept its limit: %d", code)
		}
		s.Forget("n1")
		if n := len(s.limits); n != 0 {
			t.Errorf("a network forgotten left %d limits", n)
		}

		// A limit full again goes first, though used more recently: 10.0.0.6
		// spent its burst, then 10.0.0.5 asked once and is full again.
		s.Set("n1", secretWorldInstances())
		spend("10.0.0.6:40000")
		time.Sleep(time.Second) //nolint:forbidigo // virtual time
		get("10.0.0.5:40000")
		time.Sleep(200 * time.Millisecond) //nolint:forbidigo // virtual time
		get("10.0.0.9:40000")
		if _, kept := s.limits[source{"n1", netip.MustParseAddr("10.0.0.5")}]; kept {
			t.Error("a limit full again was kept over one in use")
		}
		if _, kept := s.limits[source{"n1", netip.MustParseAddr("10.0.0.6")}]; !kept {
			t.Error("a limit in use was forgotten while one was full again")
		}
	})
}
