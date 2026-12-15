# A custom domain's own Authenticated Origin Pulls

For a custom domain whose records Cloudflare proxies (`spec.behind_cloudflare`),
this ties the visitor's address the front door believes to the domain owner's
own Cloudflare zone: Cloudflare presents a client certificate of the owner's
on its way to Hangar, and Hangar checks it against the CA the owner names
(`docs/decisions/front-door.md`, `docs/decisions/custom-domains.md`). Without
it, any Cloudflare zone may send requests to the domain's hostnames as from
visitors it names. Nothing is refused either way: a request without the
certificate is served, as from Cloudflare's address.

Cloudflare's own shared AOP certificate (its "global" AOP) proves nothing of
the owner, as every zone may present it, and Hangar refuses it. This is the
zone-level setup, with a certificate of the owner's; per-hostname AOP works
the same, with the certificate uploaded for each hostname instead.

## 1. Make a CA and a client certificate

Cloudflare takes a leaf certificate, not a CA, and Hangar is given the CA
that issued it, so the leaf can be renewed without touching Hangar:

```sh
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout rootca.key -out rootca.crt -days 3650 -subj "/CN=example.com origin pull CA"
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout cert.key -out cert.csr -subj "/CN=example.com"
printf 'basicConstraints=CA:FALSE\nextendedKeyUsage=clientAuth\n' > cert.v3.ext
openssl x509 -req -in cert.csr -CA rootca.crt -CAkey rootca.key -CAcreateserial \
  -out cert.crt -days 730 -sha256 -extfile cert.v3.ext
```

Keep `rootca.key` offline. A leaf with an extended key usage must list
`clientAuth`; one with none is taken too.

## 2. Give Hangar the CA

In the console, the domain's page, Edit proxy: Behind Cloudflare, and paste
`rootca.crt` into Origin pull certificate. Or in the CustomDomain's spec:

```yaml
spec:
  behindCloudflare: true
  originPullCa: |
    -----BEGIN CERTIFICATE-----
    ...
```

The domain's Cloudflare proxy card, and `hangar get cdom <name> -o yaml`
under `status.originPullRoots`, then show its subject, SHA-256 and expiry.
Doing this before Cloudflare presents the certificate changes nothing yet:
answers say `none` until then.

## 3. Upload the client certificate to the zone and turn it on

In Cloudflare's dashboard: SSL/TLS, Origin Server, Authenticated Origin
Pulls, Zone-level: Upload certificate (`cert.crt` and `cert.key`), then switch
Zone-level on. The zone's SSL/TLS mode must be Full or Full (strict). By API,
the upload is `POST /zones/{zone_id}/origin_tls_client_auth` and turning it
on `PUT /zones/{zone_id}/origin_tls_client_auth/settings` with
`{"enabled": true}`; the zone's `tls_client_auth` setting is the global AOP
toggle, not this one.

## 4. Check

Through Cloudflare, to a hostname an endpoint serves under the domain:

```sh
curl -sI https://www.example.com | grep -i hangar-origin-pull
```

- `verified`: the zone presented a certificate the CA issued; the visitor
  is believed.
- `none`: no certificate; zone-level AOP is off for the zone. A connection
  Cloudflare opened before it was on may say so until Cloudflare opens a
  new one; Hangar never resumes a TLS session that presented no
  certificate, so every new connection is asked.
- `unverified`: another certificate, such as Cloudflare's shared one (global
  AOP on, zone-level off), or a leaf another CA issued.

No header at all: the request did not come through Cloudflare, or the
domain names no CA, or it is not Behind Cloudflare.

## Changing the certificate

A new leaf from the same CA needs nothing in Hangar. A new CA: add it to
`originPullCa` beside the old one first, switch the zone to a leaf it
issued and check for `verified`, then remove the old CA. Hangar takes up to
8 certificates.
