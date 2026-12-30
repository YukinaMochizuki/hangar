# The front door: hangar-edge on :443, with certificates of its own

Status: accepted, 2026-10; Cloudflare's proxy for a custom domain behind
it, and Authenticated Origin Pulls with the domain owner's own
certificate, 2026-12.

## Context

From the region the platform is used from, traffic through Cloudflare's
proxy took a long detour that added latency to every request, so
Cloudflare is out of the traffic path. Everything now
connects straight to the host: the API, the console and the public
endpoints. Cloudflare stays only as DNS-only (grey-cloud) DNS, and its DNS
API answers ACME's DNS-01 challenges. The host has one IPv4 address and an
IPv6 prefix, and something on it must take :443 on both, end TLS, and
stand in front of the internet with nothing else in front of it.

## Decision

- **hangar-edge is the only listener on :443 and :80**. It is never root and holds no capability. systemd binds both ports
  in two socket units, `hangar-edge-https.socket` and
  `hangar-edge-http.socket`, each one `[::]` socket with
  `BindIPv6Only=both`, so IPv4 and IPv6 come in on it. systemd passes the
  sockets to the edge by name (`FileDescriptorName=https`, `http`;
  `internal/sdsocket`). The socket units are `PartOf=` the edge's
  service. So a restart that systemd does on its own after a crash
  (`Restart=always`) keeps the listening sockets: new connections wait
  in their backlog for the edge to come back. An explicit restart
  (`systemctl restart hangar-edge`, or the `edge` step after a unit or
  binary changed) restarts the sockets too: for that moment :443 and :80
  are closed, and new connections are refused. The edge is the front door
  when it is given `--cp-domain`, and on a host it runs only as the front
  door: public endpoints are served nowhere else. Its plain-HTTP listener
  on loopback (`--listen`) is for tests alone, off unless given.
- **TLS with certificates it gets itself** (`internal/edge/front/certs.go`):
  certmagic, over ACME DNS-01 only, with libdns/cloudflare and a Cloudflare
  token that may edit DNS in the two zones and nothing else.
  - The certificates are `api.<cp-domain>`, `console.<cp-domain>` and
    `*.<user-domain>`, one each, and for each verified custom domain, the
    domain's and its wildcard's, whose challenges the domain delegates by
    a CNAME into the user domain's zone (`custom-domains.md`).
  - DNS-01 needs no traffic to the host, so certificates come before DNS
    points at it.
  - They are kept in the edge's state directory (`/var/lib/hangar-edge`,
    0700, keys 0600), so a restart serves them at once and asks the CA for
    nothing. Renewal is certmagic's; `verify.sh` fails a name whose
    certificate in storage has 14 days left or fewer.
  - The token is a root-owned 0600 file that systemd hands the edge as a
    credential (`LoadCredential=`). It is not `hangar-cloudflare`'s.
  - `--acme-ca` names the CA: Let's Encrypt by default, its staging
    directory or pebble for tests. `--acme-ca-root` trusts a test CA's
    directory.
  - `--acme-email` is required with `--cp-domain`. Without an email,
    certmagic takes one it discovers for the whole process: when one name
    looks in storage while another is saving the new account, it can
    discover `default`, and register the account as `mailto:default`,
    which the CA refuses. The front door's names are obtained at once, so a
    first start can hit this; an email set is never replaced.
  - `--cp-domain` and `--domain` must not share a registrable domain (a
    public suffix plus one label, by the Public Suffix List that
    `golang.org/x/net/publicsuffix` carries): the edge refuses to start
    when they do, the same, one under the other or siblings such as
    `cp.example.com` and `user.example.com`, or when one is a public
    suffix itself, since user content must not share a registrable domain
    with the console and the API (`public-endpoints.md`). `hangar-edge
    check-flags` runs the edge's checks of its flags, this one and the
    ACME email among them, and nothing else, on the flags it is given.
    `deploy/host/bootstrap.sh` runs it, with the edge step's other
    refusals, before any step, on the flags the unit would get and with
    the hangar-edge the unit would run after the run (the release's when
    the release step installs one), so a refused run changes nothing: not
    the binary, not the unit, not the running edge.
  - Until a certificate exists, a handshake for its name fails, and nothing
    else does. A server name the front door has no certificate for, or
    none, fails the handshake: there is no default certificate and no
    self-signed fallback.
- **Routing by Host** (`internal/edge/front/front.go`):
  - `api.<cp-domain>` goes to the apiserver.
  - `console.<cp-domain>` sends Connect's paths (`/hangar.`), the
    WebSocket routes (`/v1/`) and sign-in's (`/auth/`, where the provider
    returns, `authentication.md`) to the apiserver. Everything else is the
    console's files from a directory (`--console-dir`), with every path
    that is neither a file nor has an extension served `index.html`. The
    files are opened inside the directory alone (`os.Root`), and served
    with the console's `Content-Security-Policy` and `Referrer-Policy`
    (`console-design.md`).
  - `<label>.<user-domain>` goes to the public endpoints
    (`public-endpoints.md`), whose callers the edge signs in itself.
  - A hostname outside both domains goes to the public endpoints while a
    PUBLIC one asks for it under a verified custom domain
    (`custom-domains.md`); no such name is under `<cp-domain>`.
  - Responses of `api.` and `console.` on :443 carry
    `Strict-Transport-Security: max-age=31536000`, without
    `includeSubDomains` or preload; the endpoints' carry none, as each
    endpoint answers for its own.
  - Any other Host is 404. A Host of another site than the certificate the
    connection was opened for is 421. :80 only redirects a known Host to
    https (308) and serves nothing else, ACME included.
- **The API from the front door reaches the apiserver over a unix socket of
  its own**, `/run/hangar/public.sock` (root's and the edge group's,
  0660, made by systemd), never TCP.
  - The apiserver serves only the edge's uid there (`SO_PEERCRED`).
  - It is the public listener's handler and chain (`authentication.md`),
    sign-in and its tokens included: the edge vouches for the client's
    address, never for the caller.
  - It refuses the socket in dev auth, which trusts a header.
  - The edge proxies over HTTP/1.1 and flushes at once. Server streams flow,
    WebSocket upgrades pass through, and `Host`, `Origin` and the cookies
    are passed on unchanged, as sign-in's exact-origin check, its
    `__Host-` cookies and the WebSocket `Origin` check need
    (`streaming-transport.md`). The edge ends TLS, so the browser's origin
    is https.
  - The apiserver's loopback TCP listener stays, for the host itself;
    the firewall keeps it from everyone else.
- **The client's address is `Hangar-Client-Ip`, and only the edge says it.**
  - The edge drops whatever the client sent of `Hangar-Client-Ip`,
    `Forwarded`, `X-Real-Ip`, `Cf-Connecting-Ip` and `True-Client-Ip`, and
    sets `X-Forwarded-For`, `-Host` and `-Proto` afresh. The one exception
    is Cloudflare's proxy, for a custom domain behind it (below): there the
    client is the visitor `Cf-Connecting-Ip` names, and the header is then
    dropped too.
  - To the apiserver it sets `Hangar-Client-Ip` to the address of its own
    TCP peer.
  - The apiserver believes the header only on the public socket from the
    edge's uid (`auth.TrustClientIPFrom`). On its TCP listener it drops the
    header and takes the connection's address (`auth.ClientIPFromConn`).
    Its audit lines, sign-in's included, carry it as `client_ip`.
- **Cloudflare's proxy is believed for a custom domain that says it is
  behind it** (`internal/edge/front/cloudflare.go`). DNS only stays the
  supported setup and needs nothing; a tenant whose domain's records are
  proxied by Cloudflare (the orange cloud) sets the domain's
  `spec.behind_cloudflare` (`custom-domains.md`). Without it, every
  visitor through one Cloudflare address is one client, and an ordinary
  load from a few of them meets the limits: connections closed at accept,
  which Cloudflare shows its visitors as its own 5xx, and 429s.
  - **Cloudflare's addresses.** The edge starts from the list in its
    binary, or the one it last read, kept in its state directory
    (`--cloudflare-ips-cache`), and reads Cloudflare's published list
    (`--cloudflare-ips-url`, `api.cloudflare.com/client/v4/ips`, no
    credential) at start and every 24 hours, an hour after a read that
    failed. A list is taken only when it has both families, at most 256
    networks, each in canonical form, no IPv4 wider than a /12 or IPv6
    than a /24 (Cloudflare's widest are a /13 and a /29), and none
    reaching into private, local, documentation, multicast or other
    special-use space or the host's transit range: every address in it
    gets the higher limits, so a wrong one is kept out rather than
    believed. A failed read keeps the list the edge has. Whatever the
    list says, the host's own sources (`--own-prefix`, the transit range)
    are never Cloudflare's.
  - **At accept**, before the host is known, for every domain: one of
    Cloudflare's addresses is a client by itself (an IPv6 one too, not
    its /64), with its own caps, 512 connections and 100 a second, burst
    500 (`--max-cloudflare-conns-per-client`, `--cloudflare-conn-rate`,
    `--cloudflare-conn-burst`). The network caps do not count it; all of
    Cloudflare's addresses together are capped at half the door, 768
    (`--max-cloudflare-conns`), and are one network to fair eviction, so
    traffic through Cloudflare, which any Cloudflare customer can send,
    never keeps direct clients out. Cloudflare reaches an origin from a
    few addresses of one data centre, over HTTP/1.1 unless the zone turns
    on HTTP/2 to origin; at worst one connection to a request in flight,
    so 512 holds the in-flight requests of four visitors at their cap.
    Refusals of these limits say Cloudflare in the edge's log.
  - **Per request**, `Cf-Connecting-Ip` is believed only when the
    connection comes from one of Cloudflare's addresses, the Host is a
    custom hostname an endpoint serves under a verified domain with
    `behind_cloudflare` set (never `api.`, `console.` or the endpoint
    domain's names), the domain's own client certificate was presented
    when it names one (below), and the header is one address. Then that
    address is the request's client before the request limits: they count
    the visitor, and the endpoint's `X-Forwarded-For` carries it. Any other
    request is the connection's, and the header is dropped.
  - **The owner's own zone, with Authenticated Origin Pulls.** A domain
    behind Cloudflare may name the roots of the client certificate its
    own Cloudflare zone presents (`spec.origin_pull_ca`, PEM; the CA that
    issued the certificate uploaded to the zone for zone-level or
    per-hostname AOP). A handshake whose server name a verified domain
    behind Cloudflare with roots serves (`Edge.OriginPullFor`) asks for a
    client certificate, naming those roots in its CertificateRequest so a
    browser connecting directly is not prompted to pick one; every other
    handshake asks for none. Such a handshake resumes only a session that
    presented a certificate (a mark in the ticket it sealed): a session
    without one, made before the domain named roots or not, is never
    resumed into it, so the next connection is asked. The handshake never
    verifies it and never fails for it: each request verifies the
    connection's certificate,
    for client authentication, against the roots of the domain its Host is
    under, as they are then (`originPull` in
    `internal/edge/front/front.go`). Per request, because one connection
    carries the requests of any custom hostname whatever its server name,
    and so a changed or removed root counts on connections already open.
    Verified, `Cf-Connecting-Ip` is believed as above; with no
    certificate, or one the roots did not issue, the request is still
    served, as from Cloudflare's address. Every answer to such a request
    through Cloudflare carries `Hangar-Origin-Pull: verified`,
    `unverified` or `none`, set over whatever the endpoint sent, which is
    how the owner checks the zone's setup (the console's Cloudflare proxy
    card shows the command); no other answer carries it. The apiserver
    refuses Cloudflare's shared AOP certificate, which any zone may
    present, one it issued, and any root that chains to the host's public
    roots (`customdomain.CheckOriginPullCA`); the edge treats a stored
    value it could not take as roots that verify nothing.
  - **What remains.** For a domain behind Cloudflare that names no
    roots, the trust is in Cloudflare, not in the domain's owner: any
    Cloudflare customer can have Cloudflare send requests to
    the host with a hostname behind Cloudflare as their Host (a zone
    whose origin is the host, a Worker's fetch), and the door takes the
    `Cf-Connecting-Ip` Cloudflare sends with them. Cloudflare sets that
    header itself on what it proxies, so a visitor cannot name another.
    If a customer's own Worker or rules ever could, it could spread its
    requests to that hostname over made-up visitors, past the request
    limits, or name a real visitor and spend that visitor's request
    budget at the hostname. Connections stay within Cloudflare's own
    caps either way. Naming the roots of the zone's own certificate,
    above, binds the trust to the owner's zone and closes this for the
    domain; naming them is the owner's choice, so it stays open for a
    domain that names none. With roots, what the owner's zone sends
    without its certificate (Cloudflare presents none for a Durable
    Object's requests) is served as from Cloudflare's address.
- **Limits** (`internal/edge/front/limits.go`; each is a flag of
  hangar-edge). A client is an IPv4 address or an IPv6 /64, but in the
  host's own /64 (`--own-prefix`): every machine on the host has an
  address of it, so there each address is a client, and the /56 and /48
  caps do not count it. A machine's IPv4, NATed, arrives as its network's
  transit address on the host's side (`networking.md`), so the machines of
  one network are one client over IPv4. The transit addresses, in
  100.64.0.0/10, are packed 128 networks to a /24, so the /24 cap does not
  count them. The exemption is by source address alone, and holds while
  the uplink never delivers a source in that range, shared address space
  (RFC 6598) that is never one from the internet. Each transit address is
  still a client and held to a client's cap, but the host's networks
  together can fill the door, as they could before the /24 cap; fair
  eviction (below) trims them as any other holder. The IPv4 /24 is capped
  as the IPv6 /48 is. Cloudflare's addresses have limits of their own
  (above).

  The caps: 1536 connections, 64 a client, a quarter of the door (384) a
  /24 or /48 and a sixteenth (96) a /56, the shares they first had. A
  client's 64 leaves room for the users behind one carrier's or office's
  NAT address, as its cap is weighed before fair eviction is; filling the
  door takes at least four networks and 24 clients. The door's cap is what
  the edge can hold with every connection as busy as it may be. What a
  connection costs it, measured by `TestMemoryPerConnection`
  (`HANGAR_MEASURE_CONNS=1`, 2000 connections of each kind, 62 of the
  HTTP/2 ones with 32 streams each, the clients and the apiserver in a
  process of their own), in heap and stacks:

  | Connection | KiB |
  |---|---|
  | past its TLS handshake, no request yet | 37 |
  | idle HTTP/1.1 keep-alive | 27 |
  | idle HTTP/2 | 38 |
  | HTTP/1.1 sending a header of 60 KiB, unended | 128 |
  | HTTP/1.1 sending a body its handler does not read | 30 |
  | HTTP/2 sending bodies their handlers do not read | 360 |
  | HTTP/1.1 with a request proxied to the apiserver, its connection there included | 59 |
  | HTTP/2 with 32 streams proxied, the apiserver yet to answer | 1036 (32 a stream) |
  | HTTP/2 with 32 streams proxied, each answer stalled mid-body | 1295 (40 a stream) |

  The last is the worst: 1536 connections of it are about 1.9 GiB, under
  2 GiB, besides the collector's headroom and the kernel's socket
  buffers. That is the edge's alone: the apiserver's side of the streams
  proxied to it is bounded by the requests a client may have in flight
  (128), and is not measured. A stream proxied costs its handler's
  goroutine and a connection of its own to the apiserver, with two
  goroutines and two
  4 KiB buffers; one mid-body holds a copy buffer besides, 8 KiB from a
  pool (`edge.ProxyBuffers`) where httputil's own is 32 KiB. A large
  download through the proxies so comes to about 0.5 GB/s a stream on
  loopback, against 1.2 GB/s with 32 KiB (`BenchmarkProxyDownload`):
  above any uplink the host has, at about twice the CPU a byte. HTTP/2
  carries 32 streams a connection: the console's busiest page, a
  machine's, has about 14 in flight at once, its log stream and its
  polled queries, so two of its tabs share one connection. Each tab keeps
  its log stream open, so about 30 of them open on one connection fill
  its 32 streams, and further requests wait.

  The HTTP/2 windows bound what a client sends ahead of its handlers: 256
  KiB a connection and a stream, where net/http's defaults of 1 MiB held
  about 1.2 MiB a connection; and no frame over 16 KiB is read, so no
  frame buffer of 1 MiB is held. The cost is an upload's speed over
  HTTP/2, one window a round trip: about 8 MiB/s at 30 ms, 2.5 MiB/s at
  100 ms, 1.3 MiB/s at 200 ms, for a single stream or all of a
  connection's together. HTTP/1.1 uploads are the kernel's to pace. The
  edge's unit allows it 65536 descriptors (`LimitNOFILE`), for its client
  connections and one to a backend for each request.

  | Limit | Default | Past it |
  |---|---|---|
  | open connections, everyone | 1536 | another is closed for the new one by fair eviction (below); refused at accept when none may be |
  | open connections, one client | 64 | closed at accept |
  | open connections, every client in one IPv6 /56 | 96 | closed at accept |
  | open connections, every client in one IPv6 /48 | 384 | closed at accept |
  | open connections, every address in one IPv4 /24 | 384 | closed at accept |
  | new connections, one client | 10/s, burst 50 | closed at accept |
  | open connections, one of Cloudflare's addresses (in place of a client's, and of the network caps) | 512 | closed at accept |
  | open connections, all of Cloudflare's addresses | 768 | closed at accept |
  | new connections, one of Cloudflare's addresses | 100/s, burst 500 | closed at accept |
  | requests, one client (each HTTP/2 stream one) | 20/s, burst 100 | 429 with `Retry-After` |
  | requests in flight, one client (streams and WebSockets included) | 128 | 429 |
  | request header | 64 KiB (net/http reads 4 KiB past it) | 431 |
  | request body to the API | 8 MiB | 413 |
  | request body of a `PUT` to a CustomImage's `:upload` path, one chunk of its file (`--max-upload-body-bytes`) | 65 MiB, a 64 MiB chunk and room | 413 |
  | request body to an endpoint | 100 MiB | 413 |
  | request body's rate, on average over the time spent waiting for it | 1 KiB/s, no one wait past 30 s | 408; over HTTP/2 on the stream, the connection kept; over HTTP/1 the connection closed |
  | what net/http reads of a body left unread (HTTP/1) | 30 s | closed |
  | one write of a response to a client that does not take it | 30 s | over HTTP/2 the stream reset; over HTTP/1 the connection closed |
  | TLS handshake, then each request header | 10 s | closed |
  | idle connection | 2 min | closed |
  | an endpoint's response header | 100 s | 502 |
  | one console file | 1 min | closed |
  | HTTP/2 streams on a connection | 32 | refused |
  | HTTP/2 bodies sent ahead of their handlers, a connection and a stream | 256 KiB, 256 KiB | the client waits |
  | an HTTP/2 frame | 16 KiB | connection closed |
  | HTTP/2 ping when idle, answer, a write | 30 s, 15 s, 30 s | closed |

  There is no overall read or write timeout: Watch, server streams and
  WebSockets stay open for as long as they are used. What holds a slow
  client instead:
  - A request's body must keep up with the rate, on average, counted only
    over the time the front door waits in a read for it, so a backend slow
    to take it costs the client nothing (`internal/edge/front/bodyrate.go`).
    Each wait has a read deadline: the first timeout plus what the bytes so
    far earned at the rate, less the time already waited, and never more
    than the timeout. A body sent ahead of the rate banks stalls, each up
    to the timeout, for as long as the average holds. So a client that
    keeps to the rate holds a connection for as long as its body lasts:
    8 MiB to the API is about 2 h 17 min, 100 MiB to an endpoint about
    28 h, each at a cost to it of 1 KiB/s; a chunk of an upload, the one
    larger body the API takes, is held to the same rule. Past the deadline
    the body is cut (`edge.ErrBodyTooSlow`) and the request answered 408,
    by the API's proxy and by the endpoints'. Over HTTP/2 that ends the
    stream alone; over HTTP/1 the connection is closed.
  - Only the body is held. A server stream's request ends at once, so its
    response flows for as long as it lasts. A WebSocket opens with a GET
    without a body and its frames are read from the hijacked connection,
    which the limit never touches: exec and SSH sessions stay open idle.
    A request that asks to upgrade and has a body is answered 400.
  - Over HTTP/1 net/http reads up to 256 KiB of a body the handler left
    unread, to keep the connection, with no deadline of its own. The front
    door turns that off before the answer (full duplex), and bounds it with
    the timeout where it happens, as the proxy closes the body and after
    the handler.
  - There are no long-lived request bodies to hold back: bidirectional
    streams are WebSockets (`streaming-transport.md`), and the endpoints
    are proxied over HTTP/1.1. A request body that pauses longer than the
    timeout, as a streaming upload with gaps would, is cut.
  - Each write of a response, to the API, the console or an endpoint, has a
    write deadline of the stalled-write timeout, taken away once it is done
    (`internal/edge/front/writes.go`); over HTTP/2 the deadline is the
    stream's. A client that stops taking the answer, by an HTTP/2 window it
    never opens or a connection it never reads, is cut, while a stream with
    nothing to send has no deadline. A write is up to 32 KiB, so an answer
    must flow at about 1 KiB/s at least. What net/http sends after the
    handler, the answer's buffered end, has one timeout too.
  - A hijacked connection, a WebSocket's, has no write deadline of the
    door's. Exec's own liveness counts no silence while a write is pending
    (`internal/execws`), so a client that stops reading an exec is dropped
    only by the door socket's TCP user timeout, 60 s without progress,
    which Linux applies to a zero window from 5.11 on. An upgraded
    connection to an endpoint, PUBLIC or PRIVATE, ends after 10 minutes
    with no byte either way (`--upgrade-idle-timeout`,
    `public-endpoints.md`). That ends only a WebSocket silent both ways:
    one whose app or client sends a heartbeat is never idle to it, and is
    bounded by fair eviction alone. Exec and SSH WebSockets are the API's, which
    the door proxies to the apiserver, never through the endpoints' edge:
    their own messages, every 30 s, keep them, and fair eviction may still
    close one of a client holding more than its share.
  - A client that sends no request on a connection is closed by the
    handshake and header timeout, then by the idle timeout; over HTTP/2,
    by the idle timeout and the pings.
  - **Fair eviction.** With the door full, a new connection from client C
    takes a place from whoever holds more than C's side would with it, so
    no holder can keep a newcomer out by holding many, busy or not
    (`internal/edge/front/fairness.go`). In order:
    1. The network holding most, the IPv4 /24 or IPv6 /48 (a host's own
       source, a transit or own-prefix address, being one by itself, and
       all of Cloudflare's addresses together one), if
       it holds more than C's network would with C's connection: its
       client holding most gives one up.
    2. Else the client holding most, if it holds more than C would: it
       gives one up.
    3. Else the keep-alive idle longest, whoever's, of those that have
       served a request and carry none now: idle connections never keep
       anyone out. Never one still in its handshake or before its first
       request: a connection counts as idle from accept, and a holder just
       trimmed would otherwise redial and take the newcomer's place back
       before it asked anything.
    4. Else C is refused.

    A holder gives up, of its connections older than the header timeout
    (all of them if it has none older), the one idle longest, else its
    newest, busy or a WebSocket, the one that has had least of its time.
    Of networks or clients holding as many, the one that reached that
    count first gives way. So a newcomer gets in unless every network and
    every client already holds no more than its own would, and every
    connection is busy or yet to serve; a client with a few connections
    loses none while another holds more.
  - Why two levels: weighed by client alone, an attacker holding one
    connection from each of Conns addresses would keep everyone out,
    no client of it holding more than a newcomer. Many addresses in one
    network are cheap, a /48 holds 65536 clients and a provider's /24 256;
    weighed by network first, the attacker's network gives way to any
    newcomer from another, and must spread over as many networks as it
    holds places. A newcomer inside the attacker's own network still gets
    in by the second step. A large network of real clients, a carrier's
    NAT, is held to the same share as any other while the door is full.
  - What fairness costs: it weighs how much a network and a client hold,
    not what for. A heavier network gives up a connection even when it is
    busy, a Watch, a log followed or an exec, while an idle keep-alive of a
    lighter network is kept; within a holder, its idle connections go
    before its busy ones. An IPv6 /48 is far cheaper to come by than an
    IPv4 /24, so an attacker spread over many /48s, each holding little,
    trims a busy IPv4 network, a carrier's NAT or an office, more cheaply
    than it could from IPv4.
  - What remains: an attacker with more networks than there are places,
    each holding no more than a newcomer's, crowds the door: as many
    networks as Conns, each holding one busy connection, keep a newcomer
    from a network of its own out. At the defaults that is about one
    network a place: some 1536 IPv6 /48s, a /37's worth, or 1536 IPv4
    /24s. The /48s are the cheap way in: one LIR's /32 holds 65536 of
    them. If that ever matters, the lever is a coarser IPv6 tier above
    the /48, a bucket of a /40 or a /32 weighed first. Volumetric
    attacks at layers 3 and 4 are for the provider's mitigation (OVH's
    VAC) before traffic reaches the host; the front door answers for
    layer 7 alone.
- **The host's firewall opens 22, 80 and 443 alone**
  (`deploy/host/steps/45-firewall.sh`).
  - It is one nft table of its own, `inet hangar-host`. Its input chain
    drops everything, IPv4 and IPv6, but loopback, replies, ICMP and ICMPv6
    (neighbour discovery, the proxy NDP guests' IPv6 needs, path MTU), the
    uplink's DHCPv4 replies, and TCP 22, 80 and 443.
  - It has no forward chain: the guests' traffic is the node agent's tables'
    alone (`networking.md`).
  - Machines on the host reach the front door at the host's public
    addresses, TCP 80 and 443 alone, as the internet does: the node
    agent's input rule lets those in from its networks and drops the rest
    (`networking.md`). A machine calling the platform by its public names,
    `api.` or an endpoint, so gets through without leaving the host.
  - A unit of its own loads it before the network comes up. It is never
    loaded by `nftables.service`, whose stock config flushes every table.
- **The pages the front door answers with itself are plain-text
  placeholders**, all in `internal/edge/front/pages.go`. What a person sees
  in a browser is a design of its own, still to come.

## Consequences

- Cloudflare no longer sees the platform's traffic, and nothing filters it
  before the host: the limits and the firewall are all there is.
  Cloudflare is DNS alone for the platform's zones
  (`cloudflare-setup.md`); a tenant's custom domain may still be behind
  Cloudflare's proxy, which the front door then trusts as above.
- The cutover from the tunnel is one switch: deploy, the certificates,
  then DNS, with the tunnel removed afterwards; between the deploy and DNS
  only the admin socket works (`docs/runbook/cloudflare.md`).
- Tests: `internal/edge/front` issues real certificates from pebble, in the
  test process, with a DNS server of its own (`acmetest`). On a testbed,
  `test/testbed/host-bootstrap.sh` runs the deploy, the socket activation,
  the firewall and pebble against a hangar-edge built with the `testbed`
  tag, which can answer DNS-01 itself (`--acme-dns testbed:<addr>`). A
  release is never built with that tag. The L4 flow
  (`test/testbed/flow`, `TestTheDirectPath`) runs the whole direct path
  with real machines: a sign-in against a fake provider through the front
  door, the API through it, a private endpoint's handoff and a public
  endpoint.
