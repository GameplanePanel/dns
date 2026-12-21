# dns — specification

> The contract for spec 046 (DNS record managers) lives in the Gameplane repository under `specs/046-dns-record-managers/`. This file describes how the code in this repository behaves today and must stay in step with behaviour changes.

## Overview

Gameplane publishes the DNS records of its GameServers: the address record of each server and the SRV records its template declares. The `dns` component does the publishing. It has two binaries, both built from this repository:

- **hub** (`cmd/hub`): runs in the cluster next to the operator and the API. It watches `DNSZone` and `DNSRecordSet` objects, picks the zone each record belongs to, and asks the right manager to create, replace or remove each record. It has no access to Secrets.
- **manager** (`cmd/manager`): one process per provider type. `--provider cloudflare`, `ovh`, `hetzner` and `rfc2136` write records in a zone held at that provider. `--provider zone` is the hidden-primary zone manager that holds hosted zones itself.

The hub and the managers speak an mTLS HTTP/JSON protocol. Only the hub's client certificate is accepted (`--tls-ca`, `--hub-cn`). Managers read their `DNSZone` objects through a cached client and their credentials Secrets through an uncached reader, so they never list or watch Secrets. RBAC: provider managers need `get` and `delete` on Secrets in the credentials namespace (the delete serves a removed zone's credentials cleanup, see Provider managers); the hub needs no Secret access at all. The hub never sees credential values, and no manager response or log line contains one (FR-012).

## Hub

Entry point: `cmd/hub/main.go`. Flags: `--cluster-id` (required; goes into ownership markers), `--namespace` (release namespace, where Admin record sets live), `--manager-url provider=https://host:8443` (repeatable; providers cloudflare, ovh, hetzner, rfc2136 and zone), `--tls-cert`, `--tls-key`, `--tls-ca`, plus the controller-runtime leader election and probe flags. Each manager call has a 30 second limit, with 10 seconds for the TLS handshake; idle connections to a manager are closed after 90 seconds. Metrics are served over HTTPS only (`--metrics-bind-address`, default `:8443`, TLS 1.3, with the hub's own certificate); plain HTTP is never served. The health probes on `:8081` are the kubelet's plain HTTP probes and carry no data.

Reconcilers (`internal/hub`):

- **Routing** (`route.go`): a record name goes to the zone with the longest suffix that matches on label boundaries (`play.example.com` matches `example.com`, not `ample.com`). Paused zones still match; nothing is changed in them. With no zone, the record is `NotPublished` with the reason `Not published: no connected zone for <name>`.
- **Record sets** (`reconciler.go`, `apply.go`): every `DNSRecordSet` gets the finalizer `gameplane.local/dns-withdraw`. For each record in a provider zone the hub reads the current records at that name and type and the marker TXT record, then:
  - a marker naming this cluster and this server, with different values or TTL: replaced → `Published`;
  - no record: created with its marker → `Published`;
  - an unowned A or AAAA record whose values all equal the desired ones: left alone, no marker written → `Present`; the SRV records under that name are still published;
  - an unowned record with any other value → `NotPublished`, the reason names the conflict;
  - a marker naming another server of this cluster at the same address: the shared-hostname and hand-over rules of the contract apply;
  - a failed read: nothing changes, the record is `Pending` (FR-010).
  
  The hub never deletes or overwrites a record without a matching marker (FR-007). An `Admin` record set is valid only in a Hosted zone.
- **Withdrawal**: on deletion of a record set, every record it owns is deleted through the manager and the finalizer is removed. While the manager is unreachable the finalizer stays and the set is requeued (FR-005, FR-013). Records removed from the spec are withdrawn the same way. A hosted zone that a record left, because it was removed or now routes to another zone, is rebuilt in the same reconcile.
- **Queue** (`queue.go`): work is serialised per zone. Failures back off exponentially up to 5 minutes; a `retryAfterSeconds` from the manager is honoured. Nothing is deleted while a manager is unreachable, and every PUT is idempotent (FR-013, FR-014).
- **Zones** (`zones.go`): on create, on update, and when the annotation `gameplane.local/dns-test` changes, the hub calls `CheckZone` and maps the outcome to `DNSZone.status.state`: `credentials_rejected` → `CredentialsRejected`, `zone_not_found` → `ZoneNotFound`, `no_write_permission` → `NoWritePermission`, transport failure → `ManagerUnreachable`, success → `Connected`; other codes → `Pending`. A zone deleted and created again under the same name is a new object (new UID) and is checked again, and the hub forgets the check of a removed zone. A zone finalizer withdraws every owned record (`Owned(zone, cluster)`) on deletion, unless `spec.paused` is true, in which case the records are kept. After that, for a provider zone that carries the annotation `gameplane.local/dns-delete-credentials: "true"` (set by the Gameplane API on zones whose credentials Secret it created) and names a credentials Secret, the hub calls `DELETE /v1/zones/{zone}/credentials` on the zone's provider manager, which deletes that Secret, so reconnecting the zone later starts clean. A `not_supported` answer (an older manager) is ignored and the Secret stays; any other failure keeps the finalizer and the removal is retried. Zones without the annotation keep their Secret. The hub never reads, writes or deletes Secrets itself (FR-012): a Kubernetes DELETE returns the deleted object, so a hub-side delete would hand it the credentials.
- **Hosted zones** (`hosted.go`): the hub builds the full content of a Hosted zone from `spec.hosted` (SOA, nameservers) and every record of every record set routed to it. The serial is `YYYYMMDDnn`, strictly greater than `status.serial` and than the serial the hub last sent, even when the date did not change or the clock went back; the previous serial and journal come from the content the hub last sent when the status read from the cache is older. A sync holds the zone's lock from its first read to its last write, so two syncs of one zone never build on the same serial. The hub appends a journal entry (added and removed records against the previous content), keeps the last 20, sends the whole content with `PUT /v1/hosted/{zone}`, and then stores serial and journal in `DNSZone.status` (FR-018). Inside a hosted zone an `Admin` record wins over a GameServer record of the same name and type. When the answer to a PUT is lost, the zone manager may or may not hold that content: the hub sends the same content again with the same serial, and gives any other content a higher serial and an empty journal, so secondaries fall back to AXFR. Lost answers are not remembered across a hub restart, so the first sync after a start skips the one serial that a lost PUT may have used. The last content of a removed zone stays in memory, so a zone connected again continues its serial.
- **Status** (`status.go`): `DNSRecordSet.status.records` and `observedGeneration`, and `DNSZone.status` (`state`, `message`, `ownedRecords`, `lastSyncTime`, `serial`, `journal`) are written with status patches. A provider zone gets `ownedRecords` and `lastSyncTime` from its zone check (a count that cannot be read leaves `ownedRecords` as it was) and again after every reconcile that wrote a record to it or deleted one from it: the hub then counts the zone's owned records with `Owned(zone, cluster)`. A count that fails is logged, opens a backoff window of its own for the count, which does not hold back record writes, and does not fail the reconcile; it is retried after the window by a later reconcile or by a loop that runs every 30 seconds. A reconcile that changes nothing in the zone leaves its status alone, so the zone status patch, which requeues the zone's record sets, does not loop. A hosted zone gets both on every content change.
- **Health** (`health.go`): `Health()` is called every 30 seconds on every configured manager at once, each call limited to 10 seconds, so a manager that hangs does not delay the checks of the others. When a manager has not answered for 2 minutes, counted from its last successful answer, its zones become `ManagerUnreachable`; the check marks it once 1 minute 45 seconds have passed, so the check that falls 2 minutes after the last answer always marks it and a stopped manager is shown within 2 minutes (spec 046 US5). Until a manager first answers, the time counts from its first failure. When it answers again the zones return to `Connected`, the hub resends the last hosted content of a zone managed by `zone` (with the same serial, so a restarted zone manager serves it again), and it requeues every record set that is not `Published` or `Present`. While the answer to a PUT is lost, the hub syncs the zone again instead, or for a paused zone resends the content whose answer was lost. Every manager also reports a process `instance` that changes on each start; when it differs from the last one seen, the hub runs the same recovery even if the manager was never down long enough to be marked, so a quick zone manager restart does not leave a hosted zone empty. A recovery that fails (for example the hosted resend is refused) runs again on every later answer until it succeeds; one zone that fails does not stop the recovery of the others or the record set requeue. Marking zones `ManagerUnreachable` tries every zone, and a failed write is retried on every later failing check.

## Managers

Both manager kinds share one process shape (`cmd/manager/main.go`): a controller-runtime cache for `DNSZone` objects, the hub protocol on `--listen` (default `:8443`) over mTLS (a request must be read within one minute; idle connections close after two minutes), and for `zone` also the DNS listener on `--dns-listen` (default `:53`).

**Provider managers** (`internal/providers`): a provider implements the `Provider` interface (get, put and delete record sets for one zone, with no notion of ownership). The generic adapter `ManagerFor` adds the ownership rules: `Owned` lists the marker TXT records and resolves them; `PutRecord` writes the record and its marker, merging the marker with the values of other types and refusing to replace another cluster's record; `DeleteRecord` re-reads the marker and returns `not_owned` unless it equals the one sent, then removes the record and this type's marker value; `CheckZone` creates and deletes the TXT record `_gameplane-check.<zone>`, then reads the zone once, so credentials that may write but not read the zone fail the check.

Zones are opened by `providers.Zones`: it reads the `DNSZone` (it must be of kind Provider and of this manager's provider type), then the credentials Secret named in `spec.credentialsSecretRef` from the manager's credentials namespace (`--namespace`; the chart passes the provider's own DNS credentials namespace). A Secret without the label `gameplane.io/dns-credentials=<provider>` is refused with `credentials_rejected`.

Provider managers cache what they open (`providers.Cache`, set up in `cmd/manager`), because one hub reconcile makes several calls for one record. A zone's provider, and so its credentials, is reused for one minute while the `DNSZone` object (its UID, so a zone deleted and created again with the same spec is not served by the old provider), its spec generation, credentials Secret name and `gameplane.local/dns-test` annotation stay the same. A zone test or a `credentials_rejected` answer therefore loads the Secret again at once, and a Secret edited in place is picked up within a minute. A provider built while its zone was evicted is used for that call only and not cached, so it cannot bring back rejected credentials. Entries older than a minute are dropped whenever a provider is stored, and evictions keep one counter for the whole cache (it only stops a provider built before an eviction from being cached; it does not drop other zones' providers), so zones that come and go do not leave state behind for longer than that. The zone's record list is reused for 5 seconds by the read calls (`records`, `owned`). Every write drops it, and `PUT` and `DELETE` on records read the zone fresh before their ownership check, so a cached list never decides what is written; answers to the hub's read calls (which only decide whether a write is needed) may be up to 5 seconds old. A record publish costs two zone downloads (the reads, then the write's check) instead of three, and a check that finds the record already in place costs one instead of two.

On the hub's `DELETE /v1/zones/{zone}/credentials`, `providers.Zones.DeleteCredentials` deletes the zone's credentials Secret. It acts only while the `DNSZone` is being deleted (otherwise `invalid_request` "zone is not being removed"), is of kind Provider for this manager's provider type, carries `gameplane.local/dns-delete-credentials: "true"` and names a Secret; the Secret must be in the credentials namespace and carry this provider's label, or it is left alone. The delete carries a UID precondition, so a Secret recreated in between is kept. A zone or Secret that is already gone answers `204`. Provider managers therefore need `get` and `delete` on Secrets in the credentials namespace (still no `list` or `watch`). The zone manager does not serve this call and answers `not_supported`.

**RFC 2136** (`internal/providers/rfc2136`): built on `github.com/libdns/rfc2136`. The Secret keys are `server` (host:port), `tsigName`, `tsigAlgorithm` and `tsigSecret`. Protocol errors map to the contract codes. Reads are a zone transfer (AXFR), so the TSIG key must be allowed to transfer the zone as well as update it; a refused transfer is `no_write_permission` with a message that says so.

**Cloudflare** (`internal/providers/cloudflare`): built on `github.com/libdns/cloudflare`. The Secret key is `apiToken` (Zone.DNS edit and Zone read on the zone). A set is replaced by removing it and adding the new values. The old record is removed before its old marker, so a failure during the swap never leaves that record without a marker. TTLs are clamped to what Cloudflare accepts: 0 becomes automatic, below 60 becomes 60, above 86400 becomes 86400.

**OVH** (`internal/providers/ovh`): built on `github.com/libdns/ovh`. The Secret keys are `endpoint` (a named OVH endpoint such as `ovh-eu`, never a URL), `applicationKey`, `applicationSecret` and `consumerKey`. The zone is refreshed after every change, so removals are published too. The ownership marker is written in its own call before the record. A put that changes only the TTL updates the stored records in place. TTLs below 60 are raised to 60. SRV targets are returned with their trailing dot, whichever way OVH stores them.

**Hetzner** (`internal/providers/hetzner`): a direct client for the Hetzner Cloud API (`https://api.hetzner.cloud/v1`, zone rrsets), because `libdns/hetzner` targets the retired DNS Console API. The Secret key is `apiToken`. Changes that return a running action are polled until they finish.

All three write the ownership marker before the record, so a failure between the two never leaves a record without a marker. They, and RFC 2136, accept only names inside the zone: a name outside it is `invalid_request`. HTTP 401 maps to `credentials_rejected`, 403 to `no_write_permission`, 404 on the zone to `zone_not_found` and 429 to `rate_limited`.

**Zone manager**: see [Zone manager](#zone-manager).

## Protocol

HTTP/JSON over mTLS, port 8443 (`contracts/manager-api.md` in the Gameplane repository is the contract). Records are `{"name": "play.example.com", "type": "A", "ttl": 300, "values": ["198.51.100.7"]}`, with FQDNs without a trailing dot. SRV values have the form `priority weight port target.`.

| Call | Notes |
|---|---|
| `GET /v1/health` | `{"provider", "version", "instance"}`; the hub's liveness check; `instance` changes on every manager start |
| `POST /v1/zones/{zone}/check` | `{"ok": true}` or an error; the write test |
| `GET /v1/zones/{zone}/records?name=&type=` | records of one name and type, owned or not |
| `GET /v1/zones/{zone}/owned?cluster=` | records whose marker names the cluster, with the marker values |
| `PUT /v1/zones/{zone}/records` | `{"record", "marker"}`: create or replace one name and type with its marker; idempotent |
| `DELETE /v1/zones/{zone}/records` | `{"name", "type", "marker"}`: removed only while the marker at the provider equals the one sent; `204` |
| `DELETE /v1/zones/{zone}/credentials` | provider managers only: delete the Gameplane-created credentials Secret of a zone being removed (see Provider managers); `204`; a manager without the call answers `not_supported` (404) |
| `PUT /v1/hosted/{zone}` | zone manager only: `{"serial", "soa", "ns", "records", "journal"}`; `{"serial": n}` |

Errors are `{"code", "message", "retryAfterSeconds"}` with the codes `credentials_rejected`, `zone_not_found`, `no_write_permission`, `rate_limited`, `not_owned` and `provider_error`. The handler adds `invalid_request` (malformed body), `body_too_large` and `not_supported` (HTTP 404, an optional call the manager does not implement). Record calls on a Hosted zone return `provider_error` with the message "hosted zones are managed through PutHosted".

An error without a protocol code is logged by the manager and answered as `provider_error` with the message "provider request failed".

## Ownership marker

Every record Gameplane creates has a companion TXT record at `_gameplane-owner.<record name>` (`internal/owner`, research R6). A record counts as Gameplane's only when its marker exists and names the cluster and the server.

- **Format**: `v=1;cluster=<id>;ref=<namespace>/<name>;type=<type>`. Exactly four fields in this order; version `1`; identifiers use letters, digits, `.`, `-` and `_`; `ref` has one namespace and one name; `type` is `A`, `AAAA` or `SRV`.
- **Several types per name**: a name can hold an A and an AAAA record at once, so the marker TXT record carries one value per owned type. Each value is parsed on its own: after a hand-over within the cluster, the A and the AAAA record of one name can belong to different servers.

**Rules**

1. The manager writes a marker with each record it publishes and merges, never replaces, the values of other types.
2. A delete removes a record only while its marker matches the one sent (FR-007). The marker value of that type is removed with it, and the marker TXT record goes when no value is left.
3. A record without a marker, or with a marker naming another cluster, is never changed. Such a record shows as `NotPublished` (or `Present` for matching A/AAAA values, see Hub).
4. Within one cluster, a marker of another server is taken over only through the hub's hand-over rules. The manager checks the cluster; the hub decides the hand-over.

## Zone manager

The zone manager is the hidden primary of a Hosted zone (spec 046, FR-015..FR-019). It is `cmd/manager --provider zone`. It holds the whole zone, answers zone transfers to the zone's allowed secondaries only, and never answers public queries. The Gameplane repository's `specs/046-dns-record-managers/research.md` (R4) records the choice of `github.com/miekg/dns`.

**Content** (`internal/zone/store.go`, `build.go`). `PUT /v1/hosted/{zone}` carries the whole zone. The content is validated (SOA names and positive timers; every record name inside the zone; supported types; no SOA record; no CNAME at the apex; no control characters in values; at least one value) before anything is stored, and a refused content leaves the previous one in place. Supported record types are A, AAAA, CNAME, MX, TXT, SRV, CAA and NS. TXT values are served byte for byte as entered (a backslash is not an escape) and split into 255-byte strings. The apex NS records use TTL 3600, because the hub does not send one.

**Serial rules**: a higher serial replaces the content and triggers NOTIFY. A lower serial is refused. The same serial with the same records is accepted without a change, which covers the hub resending content after a restart. The same serial with different records is refused.

**Restart**: the store is in memory. After a restart the zone manager serves nothing for a zone until the hub sends it again. The hub resends the zone when the manager answers again (see Hub, Health), so the serial and journal, which live in `DNSZone.status`, survive the restart (FR-018).

**Who is allowed** (`server.go`). A request is answered only when all of these hold:

1. The question is SOA, AXFR or IXFR. Anything else is refused.
2. The request carries a TSIG signature that verifies against a key loaded from a Secret (hmac-sha256 only).
3. The name is the apex of a Hosted `DNSZone` in this cluster, and the zone has content.
4. The source address is inside a `secondaries[].address` CIDR of that zone, and that secondary's `tsigSecretRef` key has the name the request was signed with.

Everything else is answered REFUSED and logged with the source, the name, the type and the reason. DNS responses (QR bit set) are ignored without a reply or a log line. A reply to a request with a valid TSIG, including REFUSED, is signed. AXFR over UDP is refused. IXFR over UDP is answered with a signed reply with the TC bit so the client retries over TCP.

**Keys** (`keyring.go`). Each TSIG Secret must be in the zone manager's `--namespace` (the chart passes its DNS namespace), carry the label `gameplane.io/dns-credentials=zone`, and hold `name` (the key name), `algorithm` (`hmac-sha256`) and `secret` (base64). The keyring loads once the object cache has started and reloads every 30 seconds. A Secret that fails is skipped and reported by name only.

**Transfers** (`server.go`, `build.go`). AXFR sends the SOA, the apex NS records, every record and the SOA again. IXFR (RFC 1995) is built from the journal the hub sends with the content: the current SOA, then for each change the old SOA, the removed records, the new SOA and the added records, then the current SOA. When the journal does not hold the client's serial, or does not end at the current serial, the answer falls back to AXFR. A client at the current serial gets only the SOA. Messages carry at most 100 RRs each.

**NOTIFY** (`notify.go`). When the serial increases, the manager sends a TSIG-signed NOTIFY to every allowed secondary: the host address of its CIDR, on UDP port 53, signed with that secondary's key. Each secondary gets up to 8 attempts, with the wait starting at 2 seconds and doubling (2 to 128 seconds, about 4 minutes of waiting in all). A secondary without a usable key is skipped and logged.

**Health and check**: `Health` reports provider `zone`. `CheckZone` succeeds when the zone is a Hosted zone of this cluster and its SOA data is valid. Otherwise it returns `zone_not_found`, or `provider_error` with the reason, which the hub shows as `Pending`.

**Tests** (`internal/zone/*_test.go`): an in-process server on loopback with a fake cluster client. They cover AXFR with a valid key, without a key, with a wrong key and from outside the CIDR; SOA queries; REFUSED for A queries; IXFR from the journal, its AXFR fallback and the up-to-date answer; NOTIFY on a serial increase only; the serial rules; and the record validation.

## Adding a provider

1. **Implement `providers.Provider`** in `internal/providers/<name>/`: get, put and delete one record set in one zone, with no ownership logic. Load the zone's credentials from the `map[string][]byte` the factory passes in; never log them. A provider built on a libdns library groups its per-record list with `rrset.Group` (`internal/providers/rrset`), and returns `providers.CredentialsError` for an incomplete Secret. `rrset.Group` checks the TTL of every record and refuses one that does not fit in an int32, which fails the whole read. Names are compared in the form `dnsname.Canonical` returns (lowercase, no trailing dot, no surrounding space).
2. **Map the provider's errors** to the contract codes (`managerapi.Code*`): bad credentials → `credentials_rejected`, unknown zone → `zone_not_found`, no write access → `no_write_permission`, throttling → `rate_limited` with `RetryAfterSeconds`. Everything else is `provider_error`.
3. **Add the name and a command case**: add the name to `providerTypes` in `internal/managerapi/manager.go` (both `cmd/manager`'s `parseFlags` and the hub's `--manager-url` check use it), and its constructor to `buildProvider` in `cmd/manager/main.go`; `serveProvider` does the rest.
4. **Deploy it**: the hub's `--manager-url <name>=https://…` must reach the manager, and the `DNSZone` CRD enum (`spec.provider`) must list the name in the Gameplane operator (its `contracts/crds.md`).
5. **Test it**: unit tests against recorded HTTP fixtures or an in-process server for the provider's library, covering the ownership rules through `ManagerFor` with an in-memory `Provider`, and an entry in the e2e `dns` bucket that skips when the provider's CI credentials are absent.
