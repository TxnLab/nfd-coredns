# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

nfd-coredns is a CoreDNS plugin that resolves DNS queries for Algorand NFDs (Non-Fungible Domains) by querying blockchain data. It bridges blockchain-based naming to standard DNS, allowing domains like `patrick.algo.xyz` to resolve via any resolver.

## Companion docs — keep these in sync

This file is deliberately lean. Two other docs carry the prose, and they are the ones that
go stale:

| Doc | Covers | Update it when... |
|-----|--------|-------------------|
| `README.md` | Architecture diagram, request flow, V2/V3 contract handling, the full Corefile options table, project structure | Config directives, defaults, plugin wiring, or contract-version behavior change |
| `docs/NFD_DNS_USER_GUIDE.md` | End-user guide for authoring DNS records on an NFD: record format, supported types, name/`@` scoping rules, TTL bounds, segments, Bluesky, IPFS DNSLink | Record handling, name scoping, TTL rules, supported qtypes, segment behavior, or any user-visible response code changes |

**Do not duplicate the Corefile options table here** — point at README instead. That
duplication is what caused the last round of drift.

`docs/psl_update_docs.md` is an untracked internal runbook for the Public Suffix List
submission for `algo.xyz` (see the `_psl` TXT record in `internal/zones/algo.xyz`).

## Build & Test Commands

Requires **Go 1.27.5+** (`go.mod` floor). All builds track the latest 1.27.x: setup-go uses
`1.27.x` + `check-latest`, go-release-action's bare `1.27` resolves the newest patch, and the
Dockerfile's floating `golang:1.27-alpine` is pulled fresh (`--pull`). Bump the `go.mod`
floor when a security patch lands so a stale toolchain fails instead of building.

JSON v2 is in the Go 1.27 default experiment baseline, so `encoding/json` runs on the v2
implementation (with v1 semantics) and no `goexperiment.jsonv2` build tag is needed. The code
deliberately stays on the v1 `encoding/json` API: the `dns` property is user-authored on-chain
JSON, and v2-API semantics (case-sensitive field names, duplicate-key and invalid-UTF-8
rejection) would turn records that parse today into SERVFAILs.

```bash
# Build
go build -v ./...

# Run all tests
go test -v ./...

# Run tests in specific package
go test -v ./internal/nfd

# Run a specific test
go test -v -run TestGetNfdRRs ./internal/nfd

# Production build (same flags as the Dockerfile)
go build -v -o out/ \
  -ldflags="-s -w -X github.com/coredns/coredns/coremain.GitCommit=$(git describe --dirty --always)" .

# Docker build
docker buildx build --platform linux/amd64 -t nfddns:latest .
```

CI (`.github/workflows/go.yml`) runs only `go build -v ./...` and `go test -v ./...` — no
lint or vet step, so don't assume a linter will catch anything.

## Architecture

### Request Flow

1. DNS query arrives (e.g., `patrick.algo.xyz`)
2. CoreDNS `rewrite` plugin strips the `.xyz` suffix → `patrick.algo`
3. NFD plugin checks its LRU caches for NFD properties / DNS records
4. On cache miss, fetches NFD data from the Algorand blockchain via the algod client
5. Converts NFD JSON DNS properties to standard DNS RR format
6. Returns the response, or falls through to the `file` plugin (root zones) / forwarder (external names)

### Plugin wiring (easy to get wrong)

`nfd` is the **last** entry in `dnsserver.Directives` (`main.go:26-42`). The chain is not a
flat list:

- `NfdPlugin.Next` **is** the `file` plugin, holding the embedded zones (`setup.go:112-117`).
- `NfdPlugin.Forwarder` is a **separate** `forward` handler pointed at `1.1.1.1:53`
  (`setup.go:121-123`), invoked selectively through a `nonwriter` in `LookupViaForwarder`
  (`nfd.go:434-448`) — it is *not* chained after `file`.

### Key Files

| File | Purpose |
|------|---------|
| `main.go` | CoreDNS plugin imports and `dnsserver.Directives` order |
| `setup.go` | Plugin registration, Corefile parsing, `//go:embed internal/zones`, handler wiring |
| `nfd.go` | `NfdPlugin` — `ServeDNS`/`Lookup`/`Query`; the supported-qtype allow-list lives here |
| `Corefile` | Example config: **two** server blocks, `algo.xyz` (mainnet) and `dotalgo.io` (testnet, registry `84366825`) |
| `internal/nfd/nfdrr.go` | `NfdRRHandler` — root/segment resolution, merge-vs-delegate, two-tier LRU cache |
| `internal/nfd/fetch.go` | `NfdFetcher` — algod queries, registry box/LSIG lookup, TEAL state decode, expiry/ownership/version checks |
| `internal/nfd/guardedfetch.go` | `guardedFetcher` — singleflight, concurrency budget, per-fetch timeout around `NfdFetcher`; `NewAlgodTransport` |
| `internal/nfd/knownnames.go` | `KnownNames` — set of existing NFD names (registry boxes via algod + V1 LSIG accounts from the embedded `v1names/` snapshot, or the indexer) used to route lookups |
| `internal/nfd/dnsjson.go` | `JsonRr` ⇄ `dns.RR` conversion, `ConvertOriginRefs` scope enforcement, `MergeJsonRrrs` |
| `internal/nfd/misc.go` | `isValidNFDName` — `a-z0-9` only, 1-27 chars/label, max one segment level |
| `internal/zones/` | **Two** embedded zone files: `algo.xyz` and `dotalgo.io` |

### Key Interfaces

These are the only three interfaces in the repo.

```go
// NfdRRHandler - manages lookup and caching of NFD DNS records
type NfdRRHandler interface {
    GetNfdRRs(ctx context.Context, log clog.P, qname string) ([]JsonRr, error)
}

// NfdFetcher - fetches NFD properties from Algorand blockchain
// (wrapped by guardedFetcher, which implements it too)
type NfdFetcher interface {
    FetchNfdDnsVals(ctx context.Context, names []string) (map[string]Properties, error)
}

// nameSet (unexported, knownnames.go) - routes lookups; implemented by *KnownNames
type nameSet interface {
    Known(name string) bool
    Add(name string)
}
```

## Configuration (Corefile)

Directives: `node` (required), `token`, `indexer`, `registryid`, `algoxyzip`, `cachemins`. Parsed in
`nfdParse` (`setup.go:154-255`); each rejects zero or multiple values, and `algoxyzip` is
validated as IPv4.

Defaults are `setup.go:35-40` — **not** the values in the example `Corefile`:

```go
defRegId        = 760937186
defAlgoXyzIp    = "34.8.101.7"   // Corefile example uses 34.111.170.195
defCacheMinutes = 1              // minutes, not 5
```

See README.md for the full options table with descriptions.

## Invariants & Gotchas

Behavior that is easy to break and not obvious from a single file:

1. **The supported-qtype allow-list is in `nfd.go`, not `dnsjson.go`.** There are two
   mirrored `switch qtype` fallthrough chains — the admission gate in `Lookup`
   (`nfd.go:179-203`) and the dispatch in `Query` (`nfd.go:406-431`). **Edit both together.**
   `DnsRRsFromJsonRRs` is entirely type-agnostic: it composes a zone-file line and calls
   `dns.NewRR`. Current set: SOA, NS, CAA, CNAME, TXT, MX, SRV, CERT, A, AAAA. Anything
   else returns **NOTIMP** (`nfd.go:140-141`), including HTTPS/SVCB. ANY never reaches
   `nfd`: the CoreDNS `any` plugin (in `directives` and both Corefile blocks) answers it with
   the RFC 8482 HINFO. If a Corefile omits `any`, ANY falls back to NOTIMP here — keep it out
   of the allow-list so the full record set is never returned.

2. **NS is intercepted before record matching** (`nfd.go:254-265`). NFD subdomains are not
   delegated zones, so a user-stored NS record is never servable — it only counts toward
   the name-exists check. NS returns NODATA/NXDOMAIN with the zone SOA per RFC 2308.

3. **NXDOMAIN vs NODATA** hinges on `NameExistsInJsonRRs` (`nfd.go:341-351`,
   `dnsjson.go:70-77`): name has records of *another* type → NODATA (NOERROR); name has no
   records at all → NXDOMAIN. Both carry the SOA from `zoneSOA`, extracted from the server
   block's own embedded zone at `setup.go:105-109`.

4. **`_`-prefixed labels in the NFD-name position are never NFD lookups.** `nfd.go:229-231`
   returns `Result.Delegation` for names like `_psl.algo` / `_acme-challenge.algo`, which
   `ServeDNS` (`nfd.go:98-111`) rewrites back to the zone origin and hands to the `file`
   plugin. This is *not* a DNS NS referral. Note `_dnslink.patrick.algo` is unaffected —
   the check looks at the second-to-last label.
   That `file` plugin is hand-built from `file.Parse`, so each zone's `Upstream` must be set
   explicitly (`upstream.New()`, as the file plugin's own setup does). The zone's
   out-of-zone CNAME (`_acme-challenge` → `certificatemanager.goog`, which renews the
   `algo.xyz` cert) is resolved through it, and since CoreDNS 1.15 a nil `Upstream` turns
   every non-CNAME query there into SERVFAIL. That expired the cert once. Regression test:
   `TestEmbeddedZoneOutOfZoneCNAME` (`server_test.go`), which runs a real in-process server
   because `upstream.Lookup` needs one.

5. **"Delegated segment" means NFD ownership, not DNS delegation.** `nfdrr.go:137-170`: a
   segment owned by a different account serves *only* its own records; a same-owner segment
   merges with the root, root winning on name+type conflict (`MergeJsonRrrs`,
   `dnsjson.go:200-218`). Either way a flat `[]JsonRr` is returned and no NS referral is
   ever emitted.

6. **`ConvertOriginRefs` rewrites `Name` only — never `RrData`** (`dnsjson.go:155-198`).
   Consequences: (a) every record is force-rooted under the owning NFD's FQDN, so
   out-of-scope and cross-root names get re-rooted rather than served; (b) `@` in *rdata*
   is **not** an origin reference — it reaches `dns.NewRR` verbatim and resolves against
   origin `.`, so `"rrData": ["@"]` silently becomes a CNAME to the DNS root. rdata must be
   a fully-qualified name.

7. **Name matching is exact — there is no wildcard support.** `dnsjson.go:102` uses
   `strings.EqualFold` on the full name, so a stored `*.@` matches only the literal name
   `*.<nfd>.`, never arbitrary subdomains.

8. **The synthetic-placeholder rule is broader than "expired."** `applyDnsPlaceholder`
   (`fetch.go:135-155`) overwrites `UserDefined["dns"]` with a single apex A record pointing at
   `algoxyzip` whenever the NFD is expired, **is listed for sale** (`sellamt != 0`,
   `fetch.go:511-521`), is owned by its own app account, or has no `dns` records. An empty
   list (`"[]"`/`null`, which the dashboard saves for a cleared editor) is the same as an absent
   property everywhere, segments included (`hasDnsRecords`). Treating `"[]"` as "has records"
   used to make such NFDs answer NXDOMAIN. So any existing NFD
   always answers A at its apex — and listing an NFD for sale silently disables all of its
   DNS records.

9. **Segment depth violations return SERVFAIL, not NXDOMAIN.** `ErrNfdTooManySegments`
   (`nfdrr.go:97-101`) is not `ErrNfdNotFound`, so it falls into the generic error branch at
   `nfd.go:245-252`. The depth budget is 4 labels after discounting the *leading contiguous
   run* of `_`-prefixed labels (`nfdrr.go:93-97`).

10. **CNAME handling splits on whether the name holds anything else** (`nfd.go:267-330`).
    - *CNAME-only name:* the CNAME is chased for every qtype, internally for `*.algo` targets
      and via the 1.1.1.1 forwarder otherwise, with both the CNAME and the resolved answer
      placed in ANSWER. A side effect is that apex CNAMEs work, unlike in normal DNS.
    - *CNAME plus other records* (`NameHasOtherThanCNAME`, e.g. apex CNAME + MX/TXT): the
      CNAME is **never emitted**, because a resolver that cached it would follow it for MX/TXT
      and never ask us. A/AAAA are flattened ALIAS-style from the target by `flattenCNAME`
      (stored A/AAAA win; TTL = min of CNAME and target). Other qtypes are answered from
      stored records only. A CNAME query gets NODATA. A failed target lookup is SERVFAIL,
      never NODATA, so a transient blip isn't negatively cached (same reasoning as gotcha 13).
    - Internal chasing tracks the visited chain in the context (`nextCNAMEHop`). A revisited
      name or a chain past `maxCNAMEHops` is SERVFAIL at that hop rather than recursing
      until the stack overflows. In the CNAME-only path the parent's existing
      "target failed → return CNAME only" branch then applies, so a→b→a answers `a→b`
      and a self-loop answers SERVFAIL.

11. **One unparseable rdata takes down the whole name.** `DnsRRsFromJsonRRs` returns on the
    first `dns.NewRR` failure (`dnsjson.go:126-129`) → SERVFAIL (`nfd.go:333-339`). Because
    of the unconditional CNAME pre-query, a malformed CNAME breaks *every* qtype at that name.

12. **Negative results are cached too.** Not-found NFDs are stored as an empty `Properties{}`
    (`nfdrr.go:226-233`), so a newly minted NFD stays NXDOMAIN for up to one `cachemins`
    period on top of the CoreDNS `cache` plugin and downstream resolvers.

13. **Only definitive not-found results may be negatively cached.** `fetchNFDs` bails out
    before the negative-cache loop when the fetch failed with anything other than
    `ErrNfdNotFound` (`nfdrr.go:215-225`). Caching a transient algod failure as not-found used
    to convert a momentary blip into sustained SERVFAILs for a whole `cachemins` period —
    including for healthy delegated segments whose root happened to share the failed batch.
    Keep that guard ahead of the loop when touching this function.
    The same rule applies one level down: `FindNFDAppIDByName` (`fetch.go`) falls back
    from the V2 registry box to the V1 LSIG account **only on a 404** (`isNotFound`, the
    SDK's `common.NotFound`). Falling back on any error once turned a 429/5xx for a V2 name
    into the V1 lookup's genuine 404, so a real NFD was cached as NXDOMAIN. Regression test:
    `TestFindNFDAppIDByName_FallbackOnlyOn404`.

14. **A missing root in the fetch result means NXDOMAIN, not SERVFAIL.** `GetNfdRRs` returns
    `ErrNfdNotFound` when the root NFD is absent from `nfdData` (`nfdrr.go:117-128`), because
    a negatively-cached root makes `fetchNFDs` return `(results-without-the-root, nil)` — no
    error. Returning a generic error there would surface as SERVFAIL and make a non-existent
    NFD answer NXDOMAIN on the first query but SERVFAIL on every cached repeat. The separate
    name-mismatch check below it is a real data-integrity error and *should* stay generic.
    Note both checks guard the root *fetch result*, not the root's RRs — commit `2a65b83`'s
    "skip building and validating the root's RRs" for delegated segments is accurate and
    unrelated; these checks simply run earlier. Regression tests:
    `TestGetNfdRRs_NotFoundIsStableAcrossCacheHits` and
    `TestGetNfdRRs_TransientFetchErrorIsNotNegativelyCached`.

15. **Algod fetches are bounded by `guardedFetcher`** (`internal/nfd/guardedfetch.go`), which
    wraps the real fetcher in `NewNfdRRHandler`. Each name is fetched on its own,
    deduplicated with singleflight, under a 3s timeout detached from the caller's context,
    and at most 64 run at once. A fetch waits up to 200ms for a slot, then fails with
    `ErrFetchOverloaded` → SERVFAIL, never cached (gotcha 13). The wait absorbs ordinary
    bursts (many cache entries expiring together) while keeping waiters bounded during a
    flood. Before this, a wordlist flood of non-existent names (each costing two sequential
    algod 404s) queued unbounded work, and mainnet pods were OOMKilled at 512Mi.
    - **Nothing that fires per query in a flood is logged above Debug.** The overload and
      presumed-absent counts go through `rateLog.note` (`g.overloaded`, `g.presumed`), at
      most once every 10s. The per-query log sites skip `ErrFetchOverloaded`, and the
      `Lookup: qname` and `not found` lines are Debug (the `log` plugin already records
      every query). For the same reason `ServeDNS` logs its generic ServFail line at Debug,
      so **every `ServerFailure` return in `Lookup` must log its own cause.**
    - **The transport is sized to every user of the client.** The algod client is built
      with `nfd.NewAlgodTransport()` (`setup.go`), not `algod.MakeClient`. Without it the
      SDK uses `http.DefaultTransport`, which keeps only 2 idle connections per host, so
      every call past the second would open a new TCP connection. Each fetch makes its
      algod calls sequentially and so holds one connection at a time. Idle and maximum
      connections per host both equal main lane + probe lane + the registry listing
      (64 + 4 + 1), so no fetch waits for a connection while holding a slot. Adding
      parallel algod calls inside one fetch, or another user of the client, means resizing it.
    - **Box values come with the listing.** `GetApplicationBoxes` (`fetch.go`) reads names
      and values in one call (`include=values`), not a listing plus one call per box. That
      endpoint pages its results: follow `next-token` and pin `round` to the first page.
      A found V2 NFD costs three algod calls (registry box, app global state, boxes); a
      V1-only NFD costs four (registry box 404, V1 account, app, boxes).

16. **The known-names set routes lookups; it must never answer them by itself.**
    `KnownNames` (`internal/nfd/knownnames.go`) holds 8-byte prefixes of every registry
    name box (`sha256("name/"+name)`, 32-byte boxes only; segments have them too) and every
    LSIG account opted into the registry (V1-only names, about a quarter of real traffic,
    have no box). It is enabled when the registry has an embedded V1 snapshot
    (`internal/nfd/v1names/<registryID>.bin`; mainnet and testnet ship one) or when
    `indexer` is set. A snapshot takes precedence, and the indexer is then never called. `guardedFetcher` sends
    names outside the set to a 4-slot probe lane, and only when that lane is full presumes
    them absent (`ErrNfdNotFound`, so NXDOMAIN and negatively cached). Invariants:
    - **Fail open.** Until *both* halves load, `Known` is true for everything. A V2-only
      set would route every V1 name as unknown.
    - **V1 never needs reloading.** V1 minting is permanently closed, so the snapshot is
      complete forever. A V1 NFD that upgrades to V2/V3 gains a registry box, so the V2
      listing covers it. One that disappears is a harmless extra entry (routed as known,
      then fetched). Before the snapshot, the V1 load from the Nodely indexer took 7–15s.
      All that time the set failed open and sent every flood name to algod, which
      CPU-starved a pod into failing liveness. Never make the snapshot path wait on the
      network. `go generate ./internal/nfd` (`tools/genv1names`) regenerates it, and the
      `NFD_LIVE` test fails if live V1 accounts are missing from it. Only the V2 listing
      reloads (every 5 minutes, keeping the previous set on failure). A name
      found **through the probe lane** is `Add`ed at once. Main-lane finds are not added:
      they are already in the set, and re-adding them would copy the whole V2 set into
      `extra` under a write lock.
    - **Known names never fall into the probe lane, and the reverse.** A full main lane
      is still `ErrFetchOverloaded` (SERVFAIL) for known names.
    - **The loader starts on the first `Known` call, never from `OnStartup`,** and
      `OnShutdown` calls `Stop`. caddy runs `OnStartup` *before* binding the new servers on
      a reload, and if binding fails it drops that instance without running its
      `OnShutdown`: a loader started there would leak. An instance that never serves a
      query never starts one. Tests: `TestKnownNames_LoaderLifecycle`,
      `TestKnownNames_StopBeforeFirstUseNeverLoads`, `TestKnownNamesWiring` (`server_test.go`).
    The opt-in live check is `NFD_LIVE=1 go test -run LiveMainnet ./internal/nfd`.

## Supported DNS Record Types

A, AAAA, CNAME, MX, TXT, SRV, CERT, CAA, NS, SOA — but see gotchas 1 and 2: NS is never
servable from NFD data, and SOA is accepted as a qtype and *can* be matched from user
records, which is an oddity rather than a feature.

TTL is clamped to 60-86400s, defaulting to 300 (`dnsjson.go:22-26`). A zero, absent, or
**negative** TTL yields 300 — negatives bypass the clamp rather than being raised to 60.

## Rewrite Rule and NS Records

The Corefile uses a `rewrite` rule to convert external queries:
- External: `patrick.algo.xyz.` → Internal: `patrick.algo.`
- Responses are converted back automatically

`rewriteToZoneOrigin` (`nfd.go:157-176`) does the reverse for fall-through: it maps the
internal `*.algo` form back to the server block's `zoneOrigin` so the `file` plugin can
match its embedded zone and produce a proper NXDOMAIN+SOA.

## Errors

| Error | Where | Notes |
|-------|-------|-------|
| `ErrNfdNotFound` | `fetch.go:38` | Mapped to NoData → fall-through → NXDOMAIN from the zone file. Also returned without fetching for a name outside the known-names set when the probe lane is full (gotcha 16) |
| `ErrNFdIncompatible` | `fetch.go:39` | Pre-v3 contract carrying `dns`/`blueskydid` → SERVFAIL (note the capital-F typo in the name) |
| `ErrNfdExpired` | `fetch.go:40` | **Declared but never referenced** — expiry is handled via the `IsNFdExpired` boolean |
| `ErrNfdNotOwned` | `fetch.go:41` | **Declared but never referenced** — same, via `IsNfdOwned` |
| `ErrNfdTooManySegments` | `nfdrr.go:25` | Depth limit → SERVFAIL |
| `ErrFetchOverloaded` | `guardedfetch.go` | No fetch slot within 200ms → SERVFAIL; never negatively cached, never logged per query (gotcha 15) |
| `context.DeadlineExceeded` | `guardedfetch.go` | 3s per-name fetch timeout → SERVFAIL; never negatively cached |
| `ErrInvalidDNSJson` | `dnsjson.go:19` | Unmarshal failure of the on-chain `dns` property |
| `errNotImplemented` | `nfd.go:64` | Unexported, package `main`; unsupported qtype → NOTIMP |

## Tests

Nine test files, all table-driven with `t.Run`, using testify (`assert`/`require`) except
`misc_test.go`. `server_test.go` is the only file that starts a real CoreDNS server (via
`caddy.Start` on port 0) to exercise the full plugin chain. Mocks are hand-written locally — `mockNfdRRHandler`, `mockForwarder`,
`mockNextPlugin`, `testResponseWriter` in `nfd_test.go`; `mockNfdFetcher` in
`nfdrr_test.go`. Code that talks to algod or the indexer (box pagination, the V2→V1
fallback, the known-names loader) is tested against `httptest` servers through the real SDK
clients. `server_test.go` holds three real-server tests (embedded-zone CNAME, apex MX, known-names wiring).
`TestKnownNames_LiveMainnet` hits the public Nodely endpoints and runs only with `NFD_LIVE=1`.
It also checks that the embedded V1 snapshot covers every live V1 account.
No testdata dirs, no golden files, no mock framework. The only `go:generate` is the V1
snapshot (`internal/nfd/knownnames.go` → `tools/genv1names`), which needs network access.
