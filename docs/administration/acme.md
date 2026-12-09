# ACME client

DistroFace obtains certificates from an external ACME directory such as Let's Encrypt for the primary hostname, portal hostnames, and registered domains. Issued certificates are stored in the database. They are ordered and renewed automatically when automatic issuance is on, and by hand at any time, see [manual and automatic issuance](#manual-and-automatic-issuance).

The client is configured under Admin > Network security > ACME client. Settings can be seeded with the `settings:` block or `DISTROFACE_SETTINGS_JSON` and pinned with `overrides:` or `DISTROFACE_OVERRIDES_JSON`, see [configuration](../getting-started/configuration.md).

## Settings

| Setting | Default | Description |
| --- | --- | --- |
| `acme.enabled` | `false` | Automatic issuance on handshakes and by the renewal sweep. Off still allows manual orders. System scope only |
| `acme.email` | empty | ACME account email, required before enabling |
| `acme.directory_url` | empty | URL of the CA's directory document, empty means Let's Encrypt production. Never the URL of an account |
| `acme.challenge_port` | `80` | Cleartext port for http-01, empty disables http-01. System scope only |
| `acme.redirect_http` | `true` | Challenge listener redirects other requests to https in HTTPS only mode. System scope only |
| `acme.renew_interval_minutes` | `10` | Minutes between renewal sweeps, at least 1. System scope only |
| `acme.inheritable` | `false` | Organizations and portals with no ACME settings of their own use the system's account, challenge and DNS provider. System scope only |
| `acme.modifiable` | `false` | With `acme.inheritable` on, organizations and portals may set single values over the inherited ones. System scope only |
| `acme.challenge` | unset | Unset lets the CA pick http-01 or tls-alpn-01. `ACME_CHALLENGE_TYPE_HTTP_01`, `ACME_CHALLENGE_TYPE_TLS_ALPN_01` or `ACME_CHALLENGE_TYPE_DNS_01` pins one |
| `acme.dns.provider` | unset | `DNS_PROVIDER_RFC2136`, `DNS_PROVIDER_CLOUDFLARE` or `DNS_PROVIDER_ROUTE53` |
| `acme.dns.server` | empty | RFC 2136 nameserver that accepts dynamic updates, host or host:port, port 53 when omitted |
| `acme.dns.tsig_key_name` | empty | RFC 2136 TSIG key name |
| `acme.dns.tsig_algorithm` | empty | RFC 2136 TSIG algorithm, empty means `hmac-sha256` |
| `acme.dns.tsig_secret` | empty | RFC 2136 TSIG secret, base64. Write only |
| `acme.dns.api_token` | empty | Cloudflare API token with DNS edit on the zone. Write only |
| `acme.dns.access_key_id` | empty | Route53 IAM access key id. Empty together with the secret uses the AWS environment of the instance |
| `acme.dns.secret_access_key` | empty | Route53 IAM secret access key. Write only |
| `acme.dns.hosted_zone_id` | empty | Route53 hosted zone id such as `Z0123456789ABCDEFGHIJ`, empty finds the zone by name |
| `acme.dns.region` | empty | AWS region requests are signed for, empty uses the AWS environment and then `us-east-1` |
| `acme.dns.resolvers` | empty | Nameservers that confirm the record before the CA is told to look, empty uses system DNS |
| `acme.dns.propagation_timeout_seconds` | `120` | Longest wait for the record to appear, zero skips the wait |
| `acme.account_key` | empty | Private key of an account already registered at the directory as PEM, base64 DER or JWK. Write only |
| `acme.eab_key_id`, `acme.eab_hmac_key` | empty | External account binding issued by the CA, both or neither. The HMAC key is write only |
| `acme.ca_bundle` | empty | PEM roots trusted for the directory's own certificate, empty uses the system roots |

Write only fields never come back from the API, reads report `account_key_set`, `eab_hmac_key_set`, `dns.tsig_secret_set`, `dns.api_token_set` and `dns.secret_access_key_set` instead.

Organizations and portals may set their own `acme.email`, `acme.directory_url`, `acme.challenge`, `acme.dns.*`, `acme.account_key`, `acme.eab_*` and `acme.ca_bundle`. A hostname uses the portal values, then the owning organization's. Whether the system's values come after those is the instance's choice, see [sharing the instance configuration](#sharing-the-instance-configuration).

Two groups of fields travel together so credentials are never sent somewhere they were not issued for.

- A tier that sets `acme.directory_url` owns `acme.account_key`, `acme.eab_key_id`, `acme.eab_hmac_key` and `acme.ca_bundle`. Values from higher tiers do not apply to its directory.
- A tier that sets `acme.dns.provider` owns the whole `acme.dns` block. Nothing in it is inherited.

## Sharing the instance configuration

Two system scope switches decide what organizations and portals receive from the system's `acme.email`, `acme.directory_url`, `acme.challenge`, `acme.dns.*`, `acme.account_key`, `acme.eab_*` and `acme.ca_bundle`. Both are off by default.

| `acme.inheritable` | `acme.modifiable` | Organizations and portals |
| --- | --- | --- |
| off | either | Receive nothing from the system. Their hostnames order only with values stored at the portal or its organization |
| on | off | Use the system configuration as it stands while the portal and its organization store no ACME value. One stored value makes the configuration their own and the system's no longer applies to them |
| on | on | Inherit field by field. Their values win and every field they leave empty comes from the system, DNS credentials included |

- A scope that neither stores ACME values nor receives the system's cannot issue. Its certificate status says so and names `acme.inheritable`.
- A portal always inherits from its own organization.
- `acme.enabled`, `acme.challenge_port`, `acme.redirect_http` and `acme.renew_interval_minutes` stay instance wide whatever the switches say.
- Values pinned with `overrides:` apply at every scope whatever the switches say.
- The switches apply live. Turning one off takes the system's values away from scopes that were using them.

An instance whose organizations already order with the system account needs both switches on to keep the behavior of versions that had none.

## Challenge types

`acme.challenge` picks how the CA confirms control of a hostname. Left unset, the CA chooses between http-01 and tls-alpn-01. Setting it pins exactly one type.

### http-01 and tls-alpn-01

The CA validates on port 80 (http-01) and port 443 (tls-alpn-01), nothing else. Both ports must reach this instance from wherever the CA runs, whatever port clients use.

- tls-alpn-01 is offered unless `acme.challenge` pins http-01. The main listener and every portal listener advertise the `acme-tls/1` protocol, so port 443 must reach the listener serving the hostname.
- http-01 is offered when `acme.challenge_port` is set and `acme.challenge` does not pin tls-alpn-01. A cleartext listener on that port answers `/.well-known/acme-challenge/`. Any other request on that port gets a 403, or a 302 to `https://<host><path>` when `acme.redirect_http` is on and `tls.mode` is `TLS_MODE_HTTPS_ONLY`.

Validation for a portal hostname hits the portal hostname on 80 or 443. A portal on another port therefore relies on the http-01 listener.

### dns-01

The instance publishes a TXT record at `_acme-challenge.<hostname>` through the DNS provider, waits until the resolvers see it, and removes it after validation. The CA never connects to the instance, so this works behind a firewall, on a network with no inbound path, and for hostnames that do not resolve to the instance at all. It is the only challenge a CA accepts for wildcard certificates.

RFC 2136 is the standard dynamic update protocol and needs no vendor API. BIND, Knot, PowerDNS and Windows DNS accept it with a TSIG key.

```yaml
settings:
  acme:
    enabled: true
    email: "ops@example.com"
    challenge: "ACME_CHALLENGE_TYPE_DNS_01"
    dns:
      provider: "DNS_PROVIDER_RFC2136"
      server: "ns1.corp.example:53"
      tsig_key_name: "distroface"
      tsig_secret: "bXkgdHNpZyBzZWNyZXQ="
      resolvers: ["10.0.0.2:53"]
```

Set `acme.dns.resolvers` to nameservers that can see the zone when the system resolver cannot, for example a split horizon zone or an isolated network.

### Route53

Route53 publishes the record through the AWS API. This is the setup that replaces a Traefik resolver using `dnsChallenge.provider: route53`.

```yaml
settings:
  acme:
    enabled: true
    email: "ops@example.com"
    challenge: "ACME_CHALLENGE_TYPE_DNS_01"
    dns:
      provider: "DNS_PROVIDER_ROUTE53"
      access_key_id: "AKIAIOSFODNN7EXAMPLE"
      secret_access_key: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
      hosted_zone_id: "Z0123456789ABCDEFGHIJ"
```

Credentials come from one of two places.

- `acme.dns.access_key_id` and `acme.dns.secret_access_key`, both or neither. Stored keys always win over the environment.
- With both empty, the AWS environment of the instance. That is the standard AWS credential chain, which covers `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`, a shared profile named by `AWS_PROFILE`, a web identity token such as EKS IRSA, the ECS task role and the EC2 instance role. These are the same variables Traefik reads, so an existing Traefik deployment needs only `provider: "DNS_PROVIDER_ROUTE53"`.

Organizations and portals reach the AWS environment of the instance through the [sharing switches](#sharing-the-instance-configuration) and no other way.

- With `acme.inheritable` on, a scope that stores no ACME value uses the system's Route53 block as it stands, environment credentials included.
- With `acme.modifiable` on as well, a scope may set `acme.dns.hosted_zone_id`, `acme.dns.region` or other values over that block, or pick Route53 itself and leave the keys empty.
- In every other case a Route53 block at org or portal scope needs its own key pair. A keyless block saved while both switches were on stops issuing when either goes off, with a status that names them.

`acme.dns.hosted_zone_id` is optional. Without it the zone is found by name. When one public and any number of private zones share that name the public one is used, since that is the one a public CA reads. Two public zones, or several private ones with no public one, fail the order with a message asking for the id. Setting the id also keeps the IAM policy on one zone. With the id set, every record of that scope goes to that zone. A value with the `/hostedzone/` prefix is accepted.

`acme.dns.region` matters only outside the standard AWS partition. Set it to a region of the partition, for example `us-gov-west-1` for GovCloud or `cn-north-1` for China. The region of an instance role is not detected, `AWS_REGION` or this setting names it.

The key or role needs this IAM policy. The last statement is not needed when `acme.dns.hosted_zone_id` is set.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["route53:ListResourceRecordSets", "route53:ChangeResourceRecordSets"],
      "Resource": "arn:aws:route53:::hostedzone/Z0123456789ABCDEFGHIJ"
    },
    { "Effect": "Allow", "Action": "route53:GetChange", "Resource": "arn:aws:route53:::change/*" },
    { "Effect": "Allow", "Action": "route53:ListHostedZonesByName", "Resource": "*" }
  ]
}
```

After publishing, the instance waits until Route53 reports the change in sync on all of its nameservers. That wait gives up after two minutes, or after `acme.dns.propagation_timeout_seconds` when that is longer. Only then does the resolver check run. An instance inside a VPC that sees a private copy of the zone never sees the public record, so that check times out. Set `acme.dns.resolvers` to public resolvers such as `1.1.1.1:53`, or set `acme.dns.propagation_timeout_seconds` to `0` and rely on the Route53 sync.

A container on EC2 reaches the instance role only when the metadata hop limit is 2 or more.

### Moving from Traefik

An `acme.json` written by Traefik carries the account and the certificates of one resolver.

- Account. Set `acme.email` to `Account.Email` and `acme.account_key` to `Account.PrivateKey` as it stands, the value is base64 DER and is accepted without conversion. Leave `acme.directory_url` empty for Let's Encrypt production. Orders then use the same account instead of registering a second one.
- Wildcard. Register `Certificates[].domain.main`, for example `*.eng.example.com`, as a certificate domain, see [wildcard certificates](#wildcard-certificates).
- Apex. Traefik puts the apex from `domain.sans` on the wildcard certificate. Here every certificate carries one name, so register `eng.example.com` as its own certificate domain when the instance serves it. It orders its own certificate over dns-01.
- Scopes. Traefik serves every router from the one resolver. Here organization and portal hostnames use the system's account and Route53 setup only with `acme.inheritable` on, see [sharing the instance configuration](#sharing-the-instance-configuration).
- Account URL. `Account.Registration.uri`, for example `https://acme-v02.api.letsencrypt.org/acme/acct/123`, goes nowhere. It is not the directory, the account is found by its key.
- Certificates. The stored certificates are not imported. Request certificate orders fresh ones into the store while Traefik still serves, and a still valid certificate can be uploaded as a manual certificate to bridge the gap.

## Wildcard certificates

Register a wildcard such as `*.eng.example.com` as a certificate domain, under Admin > Certificate authority or with `CertificateService.AddCertificateDomain`. With dns-01 in effect, every ACME hostname one label under it is served from that single wildcard certificate instead of ordering its own. That covers the primary hostname, portal hostnames and registered domains.

- A system scoped wildcard covers hostnames of every organization and the instance.
- An org scoped wildcard covers only that organization's hostnames.
- With `portals.require_hostname_approval` on, the wildcard must be approved first.
- A wildcard covers one label, `*.eng.example.com` serves `a.eng.example.com` and not `b.a.eng.example.com`.

A hostname follows the ACME configuration of its own scope, so a wildcard serves an organization or portal hostname only when dns-01 is in effect there. With the system's dns-01 setup that takes `acme.inheritable`, see [sharing the instance configuration](#sharing-the-instance-configuration).

Under http-01 and tls-alpn-01 a wildcard registration is ignored and each hostname orders its own certificate. Ordering the wildcard itself is refused with a message naming dns-01.

## Accounts

Each distinct directory and email gets its own ACME account, registered on first use with a generated key.

To order with an account that already exists, for example one created by another ACME client, set `acme.account_key` to its private key and `acme.directory_url` to the same directory. The key may be PEM, bare base64 DER or a JWK, the forms other clients keep in their state files, and is converted on use. The account is looked up by that key and never registered again. A key the directory does not know fails with `accountDoesNotExist`.

For a CA that requires external account binding, set `acme.eab_key_id` and `acme.eab_hmac_key` to the pair it issued.

The directory URL is the CA's directory document, for example `https://acme-v02.api.letsencrypt.org/directory`. An account URL such as `https://acme-v02.api.letsencrypt.org/acme/acct/123` is not a directory. A CA answers a plain request for it with `HTTP 405 urn:ietf:params:acme:error:malformed - Method not allowed`, which is what the log showed when one was stored as the directory. Saving an account URL as `acme.directory_url` is refused. One stored by an earlier version or seeded from config is reported by the certificate status and by Verify configuration, and no order dials it.

## Private and isolated directories

Any ACME directory works, including one that is only reachable inside the network. Set `acme.directory_url` to it and, when its certificate is signed by a private root, put that root in `acme.ca_bundle`.

```yaml
settings:
  acme:
    enabled: true
    email: "ops@corp.example"
    directory_url: "https://ca.corp.example/acme/acme/directory"
    ca_bundle: |
      -----BEGIN CERTIFICATE-----
      ...
      -----END CERTIFICATE-----
```

Every challenge type works against a private directory. http-01 and tls-alpn-01 need the CA host to reach the instance on 80 or 443, dns-01 needs the instance to reach the nameserver.

## Issuing a certificate from Let's Encrypt

Publish the main port as 443 and the challenge port as 80, keep 8080 for the cleartext setup session.

```bash
docker run -p 80:80 -p 443:8080 -p 8080:8080 -v distroface:/app/data nickheyer/distroface:latest
```

1. Point DNS at the host, open `http://registry.example.com:8080` and sign in as the admin.
2. Admin > Network security: set the public hostname to `registry.example.com`, no port when clients use 443.
3. ACME client: set the account email, leave the directory empty, keep the challenge port at 80.
4. ACME certificate: press Verify configuration, then Request certificate. The certificate lands in the store while the current source keeps serving.
5. Certificate source: pick ACME. The stored certificate serves from the next handshake.
6. ACME client: turn on automatic issuance to have it renewed without a hand. Left off, Reissue certificate renews it.
7. Listener mode: HTTPS only once the status reads ready. Redirects start when the certificate is ready, see [TLS](tls.md).

The same deployment as config:

```yaml
settings:
  server: { public_hostname: "registry.example.com" }
  tls: { mode: "TLS_MODE_HTTPS_ONLY", primary_source: "CERT_SOURCE_ACME" }
  acme: { enabled: true, email: "ops@example.com", challenge_port: "80" }
```

A public hostname with a port such as `registry.example.com:8443` works for clients, the CA still needs 80 or 443 to reach the instance.

## Using staging or another directory

Set `acme.directory_url` to any absolute http or https URL. Use `https://acme-staging-v02.api.letsencrypt.org/directory` while wiring ports, failed validations count against the production rate limits. A directory whose hostname equals the public hostname is refused, an instance cannot enroll with its own CA. Serve from the instance CA or an org CA instead, see [certificate authority](certificate-authority.md).

## Refused settings

Saves that cannot work are rejected with the fix in the message.

- `acme.enabled` on without an `acme.email`, or clearing the email while issuance is on.
- `acme.email` that is not an email address.
- `acme.directory_url` that is not an absolute http or https URL, points at this instance, or is the URL of an account such as `.../acme/acct/123`.
- `acme.challenge` set to dns-01 without a provider, RFC 2136 without a nameserver or a base64 TSIG key, Cloudflare without an API token, Route53 with one half of the key pair.
- Route53 at org or portal scope with no key pair of its own, unless `acme.inheritable` and `acme.modifiable` are both on.
- `acme.inheritable` or `acme.modifiable` at org or portal scope.
- `acme.dns.hosted_zone_id` or `acme.dns.region` with characters an id or region never has.
- `acme.challenge` set to http-01 while `acme.challenge_port` is empty.
- `acme.renew_interval_minutes` below 1.
- `acme.account_key` that is not a PEM, base64 DER or JWK private key, an `acme.ca_bundle` with no certificate, one half of the external account binding without the other.
- `tls.primary_source` set to ACME while the public hostname is `localhost`, an ip, or has no dot.
- `acme.challenge_port` equal to the main listener port, the git ssh port, or the port of an enabled portal.

## Certificate domains and approval

Issuance is limited to hostnames the instance knows about. Random SNI probes never reach the CA.

- The primary hostname, when it is a public DNS name.
- The hostname of a portal whose certificate source is ACME. Saving such a portal registers the hostname as an org scoped domain.
- Domains registered with `CertificateService.AddCertificateDomain`. System admins register system scoped domains, which are always approved. Org admins register org scoped domains for their organization.

With `portals.require_hostname_approval` on, org scoped domains wait for a system admin. The status reads pending with the hint to approve under Admin > Portals, which lists waiting hostnames with Approve and Deny. `CertificateService.ApproveCertificateDomain` does the same. A domain registered by a system admin is approved on creation. Hostnames matching `portals.hostname_blacklist` cannot be registered, and a hostname registered to one organization is refused for another. See [portals](portals.md).

```bash
curl -X POST https://registry.example.com/distroface.v1.CertificateService/AddCertificateDomain \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"domain":"mirror.example.com","orgId":"org_123"}'
```

`CertificateService.ListCertificateDomains` lists registrations with the live certificate details, `pendingOnly` narrows to unapproved ones. Deleting a portal or changing its hostname releases the org's registration when no other portal of the org serves it.

## Manual and automatic issuance

`acme.enabled` is the automatic issuance switch and nothing else. The account, the challenge and the DNS provider work without it, and so does ACME as a certificate source.

| | Automatic issuance on | Automatic issuance off |
| --- | --- | --- |
| First certificate | Ordered by the first handshake, the sweep, or by hand | Ordered by hand only |
| Renewal | Handshakes and the sweep renew inside the renewal window | Reissue certificate or `IssueCertificate` with `force` |
| Handshake with a stored certificate | Served | Served until it expires |
| Handshake with none stored | Orders one | Refused, nothing is ordered |
| Cleartext http-01 listener | Runs on `acme.challenge_port` | Stopped, an order binds the port while it runs |

- Ordering never depends on the certificate source. Request certificate under Admin > Network security > ACME certificate puts a real certificate for the primary hostname in the store while the config file pair, an uploaded certificate or the instance CA keeps serving. Switching the source to ACME serves the stored certificate from the next handshake, with no new order.
- With automatic issuance off nothing renews. The status reads error once the stored certificate expires, and the source option says so beforehand.
- With automatic issuance off an instance rereads the store once a minute, so a certificate ordered on another instance serves there within a minute.
- With automatic issuance off only system admins order or verify. Org admins get a message naming the switch, the same reach the switch had before.
- Behind several instances a manual http-01 order is answered only by the instance that runs it. Use tls-alpn-01 or dns-01 there, or turn automatic issuance on so every instance runs the challenge listener.

## Verifying the configuration

Verify configuration under Admin > Network security > ACME certificate, or `CertificateService.VerifyACME`, checks the saved setup of a target and orders nothing. It needs neither automatic issuance nor ACME as the source. The target is the same as for `IssueCertificate`.

| Step | What runs |
| --- | --- |
| Settings | The stored values are able to order. Catches an account URL stored as the directory, dns-01 without a provider, a wildcard without dns-01 and a hostname nothing configures |
| Directory | Fetches `acme.directory_url` with `acme.ca_bundle` trusted and expects a directory document. Reports when the CA requires external account binding |
| Account | With `acme.account_key` set, asks the directory for the account of that key and never registers one. Without a key the step is not checked, the first order registers the account |
| Challenge | Under dns-01, publishes a throwaway TXT record at `_acme-challenge.<name>` through the DNS provider, waits for it the way an order does, and removes it. Under http-01 and tls-alpn-01 it reports what answers and where the CA connects, and fails when the challenge port cannot be bound |

Each step reports passed, failed or not checked with a line of detail, and `ok` is true when none failed. Reachability of ports 80 and 443 from the CA is confirmed only by a real order, so those steps read not checked rather than passed. The dns-01 step exercises the provider credentials, the hosted zone lookup and the propagation wait, which is everything dns-01 needs short of the CA. Org targets are limited to twenty verifications per organization per hour.

```bash
curl -X POST https://registry.example.com/distroface.v1.CertificateService/VerifyACME \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d '{}'
```

## Issuing on demand

`CertificateService.IssueCertificate` orders a certificate into the store and blocks until the CA answers, at most five minutes. It works whatever the certificate source is and whether or not automatic issuance is on. A hostname covered by a wildcard orders the wildcard. The target is a `domainId`, a `portalId` for the portal's current hostname, or empty for the primary hostname. Org targets are limited to five issuances per organization per hour. The UI buttons Request certificate, Reissue certificate, Issue certificate and Provision now call this RPC.

A stored certificate that is still outside its renewal window is kept and the response says `ordered: false`. `force: true` orders a replacement anyway, which is what Reissue certificate sends. Every forced order counts against the rate limits of the CA.

```bash
curl -X POST https://registry.example.com/distroface.v1.CertificateService/IssueCertificate \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"portalId":"prt_123"}'
```

The response carries the issuer, validity window, and SANs. A failed order returns the CA's error and the status line keeps it as `issuance failed <age> ago: <reason>` until the next success. Under http-01 and tls-alpn-01 the status adds reachability hints, for example when the http-01 listener could not bind, when the challenge port is not 80, or when the public hostname carries a port other than 443. Under dns-01 it names the TXT record or the wildcard that serves the hostname. Settings that cannot issue at all, such as dns-01 with no provider, are reported before any order is tried.

## Renewal

With automatic issuance on, certificates renew in two ways. With it off neither runs, see [manual and automatic issuance](#manual-and-automatic-issuance).

- A handshake for a hostname whose certificate is inside its renewal window triggers a new order.
- A background sweep runs at startup, after every settings change, and then every `acme.renew_interval_minutes`. It covers the primary hostname when its source is ACME, every enabled portal with the ACME source, and every approved domain. A hostname with a current certificate costs one storage read and no order. A hostname whose order failed is retried at most once an hour, which stays inside the failed validation limits of public CAs. With a shared cache configured one instance holds the `cert-renewal` lease at a time, see [cache](../getting-started/cache.md).

The default of 10 minutes is the check interval of the ACME client library and suits certificates of any lifetime, including ones that live a day or less.

The renewal window follows the certificate rather than a fixed number of days. It opens when the CA's renewal information says so, and otherwise in the last third of the certificate's lifetime. A 90 day certificate renews with about 30 days left and a 24 hour certificate from a private CA renews with about 8 hours left.

Deferred renewals are logged with the reason. The ACME client's own log lines, including orders, challenges and handshakes refused for hostnames nothing configures, go to the application log at info level and above. An expired certificate reads as pending with `renewal happens on the next handshake`, or as an error when the last attempt failed or automatic issuance is off.

Certificates issued before this storage layout are carried over on the first sweep and keep serving without a new order.
