// Package front is hangar-edge's front door: the only listener on the
// host's :443 and :80, with nothing in front of it. It ends TLS with
// certificates it gets itself over ACME DNS-01 (certs.go), keeps every
// client within its limits (limits.go), holds slow request bodies
// (bodyrate.go) and responses a client stops taking (writes.go), and
// routes each request by Host:
// api.<cp-domain> to the apiserver, console.<cp-domain> to the console's
// files and its API paths to the apiserver, and <label>.<user-domain> and
// the custom hostnames the endpoints serve to the public endpoints
// (internal/edge). :80 only redirects to https. See
// docs/decisions/front-door.md and docs/decisions/custom-domains.md.
package front

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/YukinaMochizuki/hangar/internal/auth"
	"github.com/YukinaMochizuki/hangar/internal/edge"
	"github.com/YukinaMochizuki/hangar/internal/uploadwire"
)

// Config configures a Front.
type Config struct {
	// CPDomain is the control plane's domain: the API is api.<CPDomain>,
	// the console console.<CPDomain>.
	CPDomain string
	// UserDomain holds the public endpoints, one label below it.
	UserDomain string
	// DialAPI connects to the apiserver's public socket, the one it takes
	// from hangar-edge alone.
	DialAPI func(ctx context.Context) (net.Conn, error)
	// Endpoints serves the public endpoints.
	Endpoints http.Handler
	// CustomHost, if set, reports whether a hostname outside the front
	// door's domains is one an endpoint serves now under a custom domain.
	CustomHost func(host string) bool
	// BehindCloudflare, if set, reports whether a custom hostname is under a
	// domain whose traffic comes through Cloudflare's proxy, from which the
	// front door then takes the visitor's address (fromCloudflare), and the
	// roots of the client certificate the domain's own zone presents, nil
	// when it names none.
	BehindCloudflare func(host string) (*x509.CertPool, bool)
	// OriginPullFor, if set, is the roots of the client certificate a
	// handshake for a server name asks for, nil for none: those of the
	// domain behind Cloudflare that serves the name.
	OriginPullFor func(serverName string) *x509.CertPool
	// ConsoleDir holds the console's files, index.html at its top; empty,
	// or without index.html, the console is not installed.
	ConsoleDir string
	Limits     Limits
	Log        *slog.Logger
}

// Front routes the requests the front door takes. Create it with New and
// serve it with Serve.
type Front struct {
	cfg     Config
	counts  *counts
	metrics *frontMetrics
	api     *httputil.ReverseProxy
	// refusalEvery is how often the refused connections are summed up in
	// the log.
	refusalEvery time.Duration
}

// New returns a front door for cfg.
func New(cfg Config) (*Front, error) {
	if cfg.CPDomain == "" || cfg.UserDomain == "" {
		return nil, errors.New("the front door needs the control plane's domain and the endpoints' domain")
	}
	if err := cfg.Limits.Validate(); err != nil {
		return nil, err
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	cfg.CPDomain, cfg.UserDomain = strings.ToLower(cfg.CPDomain), strings.ToLower(cfg.UserDomain)
	f := &Front{cfg: cfg, counts: newCounts(cfg.Limits), metrics: newFrontMetrics(), refusalEvery: refusalSummaryEvery}
	f.api = &httputil.ReverseProxy{
		Rewrite: f.rewriteAPI,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return cfg.DialAPI(ctx)
			},
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  true,
		},
		// Connect's server streams and Watch reach the client as they
		// come.
		FlushInterval: -1,
		BufferPool:    edge.ProxyBuffers,
		ErrorHandler:  f.apiError,
	}
	return f, nil
}

// Names are the hostnames the front door needs certificates for.
func (f *Front) Names() []string {
	return []string{"api." + f.cfg.CPDomain, "console." + f.cfg.CPDomain, "*." + f.cfg.UserDomain}
}

// site is which of the front door's sites a hostname is.
type site int

const (
	noSite site = iota
	apiSite
	consoleSite
	endpointSite
)

// siteOf says which site host, a request's Host or a TLS server name, is.
func (f *Front) siteOf(host string) site {
	host = edge.Hostname(host)
	switch host {
	case "api." + f.cfg.CPDomain:
		return apiSite
	case "console." + f.cfg.CPDomain:
		return consoleSite
	}
	if l, ok := strings.CutSuffix(host, "."+f.cfg.UserDomain); ok {
		if l != "" && !strings.Contains(l, ".") {
			return endpointSite
		}
		return noSite
	}
	if f.cfg.CustomHost != nil && !strings.HasSuffix(host, "."+f.cfg.CPDomain) && f.cfg.CustomHost(host) {
		return endpointSite
	}
	return noSite
}

// spoofable are the headers that say who the client is or how it came,
// which only the front door may set: whatever the client sent of them is
// dropped. X-Forwarded-* are dropped and set again by the proxies.
var spoofable = []string{auth.ClientIPHeader, "Forwarded", "X-Real-Ip", cloudflareClientHeader, "True-Client-Ip"}

// cloudflareClientHeader is where Cloudflare's proxy names the visitor it
// took a request from.
const cloudflareClientHeader = "Cf-Connecting-Ip"

// fromCloudflare makes the address cloudflareClientHeader names a request's
// client, for the limits and the endpoint, when cloudflareVisitor believes
// it; any other request it passes on as it came, and ServeHTTP drops the
// header. Its answer carries originPullHeader where cloudflareVisitor says
// what the connection presented, and never otherwise.
func (f *Front) fromCloudflare(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
			ip, pulled, ok := f.cloudflareVisitor(ap.Addr().Unmap(), r)
			if ok {
				r.RemoteAddr = netip.AddrPortFrom(ip, ap.Port()).String()
			}
			set := &headerSetter{ResponseWriter: w, name: originPullHeader, value: pulled}
			defer set.setHeader()
			w = set
		}
		next.ServeHTTP(w, r)
	})
}

// originPullHeader says, in an answer through Cloudflare to a hostname of a
// domain that names its zone's client certificate roots, what the
// connection presented: one of the originPull values. Only the front door
// says it: no other answer carries it, whatever its endpoint sent.
const originPullHeader = "Hangar-Origin-Pull"

// What a connection presented of the client certificate a domain's own
// Cloudflare zone presents with Authenticated Origin Pulls.
const (
	originPullVerified   = "verified"
	originPullUnverified = "unverified"
	originPullNone       = "none"
)

// cloudflareVisitor is the visitor r names, if r came from peer, one of
// Cloudflare's addresses, for a custom hostname behind Cloudflare, over a
// connection that presented a client certificate the domain's roots issued
// when it names any, and names one address. pulled is what the connection
// presented, for a domain that names roots; "" for any other request.
func (f *Front) cloudflareVisitor(peer netip.Addr, r *http.Request) (visitor netip.Addr, pulled string, ok bool) {
	if f.cfg.BehindCloudflare == nil || !f.cfg.Limits.cloudflare(peer) {
		return netip.Addr{}, "", false
	}
	host := edge.Hostname(r.Host)
	if f.siteOf(host) != endpointSite || strings.HasSuffix(host, "."+f.cfg.UserDomain) {
		return netip.Addr{}, "", false
	}
	roots, behind := f.cfg.BehindCloudflare(host)
	if !behind {
		return netip.Addr{}, "", false
	}
	// The roots of the Host's own domain, as they are now: a connection
	// carries the requests of any custom hostname, whatever its server name.
	if roots != nil {
		if pulled = originPull(r.TLS, roots); pulled != originPullVerified {
			return netip.Addr{}, pulled, false
		}
	}
	values := r.Header.Values(cloudflareClientHeader)
	if len(values) != 1 {
		return netip.Addr{}, pulled, false
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(values[0]))
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, pulled, false
	}
	return ip.Unmap(), pulled, true
}

// originPull is what a connection presented of a client certificate roots
// issue: none, one they issued, valid now and for client authentication,
// or another.
func originPull(cs *tls.ConnectionState, roots *x509.CertPool) string {
	if cs == nil || len(cs.PeerCertificates) == 0 {
		return originPullNone
	}
	intermediates := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		intermediates.AddCert(c)
	}
	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return originPullUnverified
	}
	return originPullVerified
}

// originPullConfig is base for a handshake for a server name whose domain
// names the roots of its zone's client certificate: it asks for one, naming
// them, and leaves verifying it to each request (originPull), so a
// connection without one, or with another, is still served. It resumes
// only a session that presented a certificate: one without, such as one
// made before the domain named roots, would otherwise be resumed and
// renewed without ever being asked. Any other handshake is base's.
func (f *Front) originPullConfig(base *tls.Config) func(*tls.ClientHelloInfo) (*tls.Config, error) {
	// The tickets of these sessions are this config's alone to seal and
	// open, so the mark below is one this door wrote.
	tickets := base.Clone()
	wrap := func(cs tls.ConnectionState, ss *tls.SessionState) ([]byte, error) {
		if len(cs.PeerCertificates) > 0 {
			ss.Extra = append(ss.Extra, presentedMark)
		}
		return tickets.EncryptTicket(cs, ss)
	}
	unwrap := func(identity []byte, cs tls.ConnectionState) (*tls.SessionState, error) {
		ss, err := tickets.DecryptTicket(identity, cs)
		if err != nil {
			return nil, nil //nolint:nilerr // a ticket that does not open is resumed by none: a full handshake instead
		}
		if ss == nil || !slices.ContainsFunc(ss.Extra, func(e []byte) bool { return bytes.Equal(e, presentedMark) }) {
			// A full handshake instead, which asks for the certificate.
			return nil, nil
		}
		return ss, nil
	}
	return func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		roots := f.cfg.OriginPullFor(hello.ServerName)
		if roots == nil {
			return nil, nil
		}
		c := base.Clone()
		c.ClientAuth, c.ClientCAs = tls.RequestClientCert, roots
		c.WrapSession, c.UnwrapSession = wrap, unwrap
		return c, nil
	}
}

// presentedMark marks, in a session ticket originPullConfig sealed, a
// session whose client presented a certificate.
var presentedMark = []byte("hangar-edge: client certificate presented")

// headerSetter sets a header of the response as it goes, over any value the
// handler gave it; with no value, it takes the handler's away.
type headerSetter struct {
	http.ResponseWriter
	name, value string
	set         bool
}

func (h *headerSetter) setHeader() {
	if h.set {
		return
	}
	h.set = true
	if h.value == "" {
		h.ResponseWriter.Header().Del(h.name)
	} else {
		h.ResponseWriter.Header().Set(h.name, h.value)
	}
}

// Flush is how a streamed answer's header goes before its body.
func (h *headerSetter) Flush() {
	h.setHeader()
	_ = http.NewResponseController(h.ResponseWriter).Flush()
}

func (h *headerSetter) WriteHeader(code int) {
	if code >= 200 {
		h.setHeader()
	}
	h.ResponseWriter.WriteHeader(code)
}

func (h *headerSetter) Write(p []byte) (int, error) {
	h.setHeader()
	return h.ResponseWriter.Write(p)
}

// Hijack is how an upgrade's proxy takes the connection, writing the
// switch on it itself.
func (h *headerSetter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(h.ResponseWriter).Hijack()
}

func (h *headerSetter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// ServeHTTP routes a request that came in over TLS.
func (f *Front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := f.siteOf(r.Host)
	if s == noSite {
		page(w, http.StatusNotFound, pageNoSuchHost)
		return
	}
	// A connection opened for one site's certificate carries only that
	// site's requests: browsers reuse a connection for any name its
	// certificate covers, and nothing else.
	if r.TLS != nil && f.siteOf(r.TLS.ServerName) != s {
		page(w, http.StatusMisdirectedRequest, pageMisdirected)
		return
	}
	for _, h := range spoofable {
		r.Header.Del(h)
	}
	// The control plane's sites are HTTPS alone. Not with
	// includeSubDomains, nor on the endpoints: each answers for its own.
	if s == apiSite || s == consoleSite {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
	}
	switch s {
	case apiSite:
		f.serveAPI(w, r)
	case consoleSite:
		if isAPIPath(r.URL.Path) {
			f.serveAPI(w, r)
			return
		}
		f.serveConsole(w, r)
	case endpointSite:
		if !f.limitBody(w, r, f.cfg.Limits.EndpointBodyBytes) {
			return
		}
		f.cfg.Endpoints.ServeHTTP(w, r)
	}
}

// apiPaths are the console's paths that are the API's, not its files:
// Connect's (/<package>.<Service>/<Method>), the WebSocket routes', and
// sign-in's (internal/auth/login), whose provider returns to the console's
// origin.
var apiPaths = []string{"/hangar.", "/v1/", "/auth/"}

func isAPIPath(p string) bool {
	for _, prefix := range apiPaths {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// isUpload says r sends a chunk of a CustomImage's file, to its :upload
// path (uploadwire.Path): /v1/projects/PROJECT/customimages/NAME:upload,
// each of PROJECT and NAME one segment, not empty, as the apiserver routes
// it.
func isUpload(r *http.Request) bool {
	if r.Method != http.MethodPut {
		return false
	}
	seg := strings.Split(r.URL.EscapedPath(), "/")
	if len(seg) != 6 || seg[0] != "" || seg[1] != "v1" || seg[2] != "projects" || seg[3] == "" || seg[4] != "customimages" {
		return false
	}
	name, ok := strings.CutSuffix(seg[5], ":"+uploadwire.Action)
	return ok && name != ""
}

// limitBody caps r's body at n bytes, answering 413 at once when it says
// it is longer. It reports whether the request may go on.
func (f *Front) limitBody(w http.ResponseWriter, r *http.Request, n int64) bool {
	if r.ContentLength > n {
		page(w, http.StatusRequestEntityTooLarge, pageBodyTooLarge)
		return false
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, n)
	}
	return true
}

func (f *Front) serveAPI(w http.ResponseWriter, r *http.Request) {
	limit := f.cfg.Limits.APIBodyBytes
	if isUpload(r) {
		limit = f.cfg.Limits.UploadBodyBytes
	}
	if !f.limitBody(w, r, limit) {
		return
	}
	f.api.ServeHTTP(w, r)
}

// apiHost is the URL host requests to the apiserver go to; it is never
// resolved, DialAPI connects to the socket.
const apiHost = "hangar-apiserver"

func (f *Front) rewriteAPI(pr *httputil.ProxyRequest) {
	pr.SetURL(&url.URL{Scheme: "http", Host: apiHost})
	// The apiserver checks a WebSocket's Origin against the Host the
	// client asked for.
	pr.Out.Host = pr.In.Host
	pr.SetXForwarded()
	pr.Out.Header.Set("X-Forwarded-Proto", "https")
	if addr, ok := addrOf(pr.In.RemoteAddr); ok {
		pr.Out.Header.Set(auth.ClientIPHeader, addr.String())
	}
}

func (f *Front) apiError(w http.ResponseWriter, r *http.Request, err error) {
	if edge.BodyCut(r.Context(), err) {
		page(w, http.StatusRequestTimeout, pageBodyTooSlow)
		return
	}
	if errors.Is(err, context.Canceled) {
		return // the client went away
	}
	if mbe := (*http.MaxBytesError)(nil); errors.As(err, &mbe) {
		page(w, http.StatusRequestEntityTooLarge, pageBodyTooLarge)
		return
	}
	f.cfg.Log.Warn("the apiserver did not answer", "path", r.URL.Path, "error", err)
	edge.UpstreamFailed(r.Context())
	page(w, http.StatusBadGateway, pageAPIDown)
}

// redirectHandler is :80's: a request for one of the front door's sites is
// sent to https, anything else is not found. ACME is DNS-01 only, so
// nothing is served here.
func (f *Front) redirectHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.siteOf(r.Host) == noSite {
			page(w, http.StatusNotFound, pageNoSuchHost)
			return
		}
		redirect(w, edge.Hostname(r.Host), r.URL.RequestURI())
	})
}

// Listeners are the front door's sockets: :443 and :80.
type Listeners struct {
	HTTPS, HTTP net.Listener
}

// Serve serves the front door on ls until ctx is done, with TLS from
// tlsConfig, then lets the requests in flight finish for a while. What it
// serves over TLS is counted in its Collectors.
func (f *Front) Serve(ctx context.Context, ls Listeners, tlsConfig *tls.Config) error {
	l := f.cfg.Limits
	summary := newRefusals()
	refused := func(addr netip.Addr, why string) {
		f.cfg.Log.Debug("refused a connection", "client", addr.String(), "reason", why)
		summary.note(why)
	}
	// One line every refusalEvery at most, with the counts by reason since
	// the last, and none while nothing is refused.
	summed := make(chan struct{})
	defer close(summed)
	go func() {
		tick := time.NewTicker(f.refusalEvery)
		defer tick.Stop()
		for {
			select {
			case <-summed:
				return
			case <-tick.C:
				if by := summary.take(); by != nil {
					f.cfg.Log.Warn("refused connections past the limits", "by_reason", by)
				}
			}
		}
	}()
	errorLog := slog.NewLogLogger(f.cfg.Log.Handler(), slog.LevelDebug)
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	tc := tlsConfig.Clone()
	tc.MinVersion = tls.VersionTLS12
	tc.NextProtos = []string{"h2", "http/1.1"}
	if f.cfg.OriginPullFor != nil {
		tc.GetConfigForClient = f.originPullConfig(tc.Clone())
	}
	https := &http.Server{
		Handler:           f.measure(l.boundWrites(l.limitBodyRate(f.fromCloudflare(f.counts.limitRequests(f))))),
		ConnState:         f.counts.connState,
		TLSConfig:         tc,
		Protocols:         protocols,
		ReadHeaderTimeout: l.ReadHeaderTimeout,
		IdleTimeout:       l.IdleTimeout,
		MaxHeaderBytes:    l.MaxHeaderBytes,
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams:          l.HTTP2MaxStreams,
			MaxReceiveBufferPerConnection: l.HTTP2ConnWindow,
			MaxReceiveBufferPerStream:     l.HTTP2StreamWindow,
			MaxReadFrameSize:              l.HTTP2MaxFrame,
			SendPingTimeout:               l.HTTP2SendPingTimeout,
			PingTimeout:                   l.HTTP2PingTimeout,
			WriteByteTimeout:              l.HTTP2WriteByteTimeout,
		},
		ErrorLog: errorLog,
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}
	plain := &http.Server{
		Handler:           l.boundWrites(l.limitBodyRate(f.fromCloudflare(f.counts.limitRequests(f.redirectHandler())))),
		ConnState:         f.counts.connState,
		ReadHeaderTimeout: l.ReadHeaderTimeout,
		IdleTimeout:       l.IdleTimeout,
		MaxHeaderBytes:    l.MaxHeaderBytes,
		ErrorLog:          errorLog,
	}
	errc := make(chan error, 2)
	f.cfg.Log.Info("serving the front door", "https", ls.HTTPS.Addr().String(), "http", ls.HTTP.Addr().String(),
		"api", "api."+f.cfg.CPDomain, "console", "console."+f.cfg.CPDomain, "endpoints", "*."+f.cfg.UserDomain)
	go func() {
		errc <- https.ServeTLS(&listener{Listener: ls.HTTPS, counts: f.counts, refused: refused}, "", "")
	}()
	go func() {
		errc <- plain.Serve(&listener{Listener: ls.HTTP, counts: f.counts, refused: refused})
	}()
	var err error
	select {
	case err = <-errc:
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range []*http.Server{https, plain} {
		if serr := s.Shutdown(shutdown); serr != nil {
			_ = s.Close()
		}
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
