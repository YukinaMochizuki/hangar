package metadata

import (
	"context"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// hangarPrefix is where the platform's own documents are, which only a
// request carrying FlavorHeader is answered.
const hangarPrefix = "/hangar/"

// SecretsPrefix is where a VM reads the Secrets its spec names:
// SecretsPrefix + "<name>/<key>" is a key's value, SecretsPrefix +
// "<name>/" the Secret's keys, one per line.
const SecretsPrefix = "/hangar/v1/secrets/"

// FlavorHeader and Flavor are the header a request for SecretsPrefix must
// carry, as GCE's metadata server asks for Metadata-Flavor: Google: a
// request forged by the guest's application through its URL alone does
// not carry it.
const (
	FlavorHeader = "Metadata-Flavor"
	Flavor       = "Hangar"
)

// SecretTimeout bounds asking for a Secret, which an answer waits on:
// under the server's write timeout, so the guest is answered at all.
const SecretTimeout = 5 * time.Second

// Each source may ask for secretRate Secrets a second, secretBurst at
// once; past them it is answered 429. A guest polling in a loop would
// otherwise have the apiserver open and log a Secret at each request.
const (
	secretRate  = 10
	secretBurst = 20
	// maxLimits bounds the sources a server keeps a limit for. A new
	// source past it has those whose limit is full again forgotten, or, if
	// none is, the one least recently used.
	maxLimits = 4096
)

// serveHangar answers a request under hangarPrefix. The header checks
// come first, before the source is looked up or anything is asked, so a
// refused request learns nothing.
func (s *Server) serveHangar(w http.ResponseWriter, r *http.Request, networkUID string) {
	if r.Header.Get(FlavorHeader) != Flavor || len(r.Header.Values("X-Forwarded-For")) > 0 {
		s.cfg.Log.Debug("a metadata request refused for its headers", "network_uid", networkUID, "from", r.RemoteAddr, "path", r.URL.Path)
		http.Error(w, "forbidden: a request needs the header "+FlavorHeader+": "+Flavor+", and none relayed (X-Forwarded-For)", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !s.allow(source{networkUID, ap.Addr().Unmap()}) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	inst, ok := s.instance(networkUID, r.RemoteAddr)
	if !ok {
		http.NotFound(w, r)
		return
	}
	name, key, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, SecretsPrefix), "/")
	if !ok || !strings.HasPrefix(r.URL.Path, SecretsPrefix) || strings.Contains(key, "/") {
		http.NotFound(w, r)
		return
	}
	log := s.cfg.Log.With("network_uid", networkUID, "project", inst.Project, "machine", inst.Machine, "secret", name, "key", key)
	if !inst.names(name) {
		log.Debug("a secret not named by the machine asked for")
		http.NotFound(w, r)
		return
	}
	src := s.secretSource()
	if src == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), SecretTimeout)
	data, ok, err := src(ctx, inst.Project, inst.Machine, name)
	cancel()
	if err != nil {
		log.Warn("asking for a secret a machine's guest reads", "error", err)
		http.Error(w, "the secret cannot be read now", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		log.Debug("a secret asked for has nothing to give")
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if key == "" {
		var b strings.Builder
		for _, k := range slices.Sorted(maps.Keys(data)) {
			b.WriteString(k + "\n")
		}
		log.Debug("a secret's keys given")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(b.String()))
		return
	}
	v, ok := data[key]
	if !ok {
		log.Debug("a secret asked for holds no such key")
		http.NotFound(w, r)
		return
	}
	log.Debug("a secret's key given")
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(v)
}

// allow takes one of src's secret requests from its limit, and reports
// whether there was one to take.
func (s *Server) allow(src source) bool {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	l, ok := s.limits[src]
	if !ok {
		if len(s.limits) >= s.maxLimits {
			s.evictLimits()
		}
		l = &limit{Limiter: rate.NewLimiter(secretRate, secretBurst)}
		s.limits[src] = l
	}
	s.uses++
	l.used = s.uses
	return l.Allow()
}

// evictLimits makes room for one more source's limit: it forgets those
// full again, which a source starting anew would have as they are, or else
// the least recently used.
func (s *Server) evictLimits() {
	var oldest source
	var oldestUse uint64
	first := true
	for k, l := range s.limits {
		if l.Tokens() >= secretBurst {
			delete(s.limits, k)
			continue
		}
		if first || l.used < oldestUse {
			oldest, oldestUse, first = k, l.used, false
		}
	}
	if len(s.limits) >= s.maxLimits {
		delete(s.limits, oldest)
	}
}

// limit is one source's limit, and when it was last used.
type limit struct {
	*rate.Limiter
	used uint64
}
