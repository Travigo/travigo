# Travigo developer API and portal design

The Travigo WebUI and customer integrations will call the same transport endpoints at `https://api.travigo.app/core`. Customers sign in at `travigo.app/developers`, create apps, issue keys and see how each app uses its quota. Browser transport remains public read access and is shaped by a browser session ID and client IP rate limit. Each shared operation has one route, handler and documented response schema.

The [implementation guide](developer-api-implementation.md) specifies the repository changes, storage and request contracts, work packages, and release checks.

## Integration with Travigo

The Fiber API currently serves transport reads alongside Auth0-protected account features under `/core`. The API ingress allows the two WebUI origins. In production, the WebUI already uses `api.travigo.app`. Its local `/api` proxy forwards to the same Go routes. Keep that routing and extend the shared WebUI client to send a session ID for rate limiting. Use the existing Auth0 issuer and audience for human access, MongoDB for developer records and usage, and Travigo’s existing Redis deployment and Go client for shared quota counters. [Fiber API](../pkg/api/server.go) · [API ingress and Redis configuration](../deploy/charts/travigo-web-api/values.yaml) · [WebUI API client](https://github.com/Travigo/webui/blob/main/src/API.js) · [Go Redis setup](../pkg/redis_client/redis.go)

```mermaid
flowchart LR
    Customer[Customer server] -->|App key| Transport[Shared transport routes under /core]
    WebUI[Travigo WebUI] -->|Session ID and IP rate limits| Transport
    Portal[Developer portal] --> Mgmt[Developer management routes]
    Portal --> Docs[Public OpenAPI reference]
    Auth0[Existing Auth0] --> Mgmt
    Mgmt --> Mongo[(MongoDB)]
    Transport --> Mongo
    Transport --> Limits[(Redis)]
    Transport --> Queries[Travigo transport queries]
    Transport --> Meter[Customer usage aggregation]
    Meter --> Mongo
```

| Entry point | Credential | Behavior |
| --- | --- | --- |
| Shared reads at `api.travigo.app/core/*` | Customer app key in `Authorization: Bearer …` or no credential for public browser reads | The same transport URL and response schema; app keys use account scopes and quotas, while browsers use a session ID and IP rate limit. |
| Personal and staff routes at their existing paths | Auth0 user access token and applicable permissions | WebUI account settings, saved data and administrative operations. An app key receives `401`. |
| `api.travigo.app/core/developers/*` | Auth0 user access token | Portal operations for apps, keys, plans and usage. An app key receives `401`. |
| `travigo.app/developers/docs` | Public | Quickstart, OpenAPI reference, coverage and data attribution. |

Register developer management routes under the existing Fiber `/core` group. Put credential policy on each transport operation so customer app keys and public browser reads reach the same handler. Keep the backend private to trusted ingress and internal callers, strip client-supplied routing and identity headers at the edge, and derive the rate-limiting IP from the trusted proxy chain. The stats service, importer and `/departure-graph/stats` retain their existing routing. Keep their CORS configuration independent of the shared `/core` policy. [Stats API](../pkg/stats/web_api/server.go) · [Graph stats ingress](../deploy/charts/travigo-web-api/templates/departure-graph-stats-ingress.yaml)

## Developer portal and key lifecycle

Put a **Developers** link in the existing site and account navigation. A developer can land directly on the public docs, follow **Create an app**, sign in through the existing Auth0 flow, and return to app creation. The first app flow shows the selected scopes, expiry and a copyable example. It opens the app’s usage page after key creation. Guest transport browsing and signed-in personal features keep their existing entry points.

| Area | What the customer can do |
| --- | --- |
| Apps | Create, rename and disable a named app, such as a production or development integration. View its scopes, status and recent activity. |
| Keys | Choose a label, scopes and expiry. Copy the secret once. List masked keys with their creation, expiry and last-used time. Rotate with overlapping validity, or revoke immediately. |
| Usage | See account-wide usage and current limits, then filter by app, masked key, endpoint and date. See allowed requests, throttled requests, errors and freshness. |
| Docs | Start with a copyable `curl` example, browse the live contract, and find authentication, endpoint limits, coverage, attribution, error handling and changelog. |

Create one developer account per verified Auth0 issuer and user subject at first enrollment, with an internal account ID and one owner. An API-only customer needs this sign-in for management. Its integration authenticates independently of the owner’s login session. Start self-serve accounts on Free. Staff assign plan changes and time-bounded overrides through the existing operator access path, gated by an explicit developer-management permission and recorded in an audit trail. Keep the issuer and subject mapping behind the ownership check so future team membership can be added to the developer account without reissuing app keys. [Auth0 access-token validation](https://auth0.com/docs/secure/tokens/access-tokens/validate-access-tokens)

Store `developer_accounts` (owner identity, tier, status), `developer_apps` (account ID, label, allowed scopes, status) and `developer_api_keys` (public key ID, app ID, secret digest, scope subset, timestamps, status). Index the owner identity and public key ID uniquely, and index account-to-app and app-to-key listings. Preserve disabled app and revoked key metadata for historical usage. Capture actor, action, target ID and time for credential and plan changes. Portal requests derive account ownership from the verified user and resolve every app, key and usage filter within that account. Staff access uses its own permission and audit path.

Generate each key from a public lookup ID and a 256-bit random secret with a recognizable `trv_live_` prefix. Persist a versioned HMAC-SHA-256 digest using a pepper held in the existing deployment secret store, and compare digests in constant time. Return the plaintext only on issuance with `Cache-Control: no-store`. Redact credentials, sensitive query values and key-creation bodies from logs, traces and analytics. Reject keys supplied in URLs. Validate the key, app and account against indexed primary reads initially, including current scopes, expiry and status. A storage error returns `503`. With primary reads and no process cache, revocation takes effect for subsequent credential checks after acknowledgement. Already admitted requests may finish. Test this across replicas before launch.

Use a proposed 90-day default expiry and configurable maximum. Rotation issues a second secret with the same or narrower permissions and gives the customer a bounded overlap to deploy it. Show both keys during the overlap so the customer can revoke the old key after verification. If the one-time reveal is lost, list the newly issued key by its label and let the customer revoke and replace it. Enforce active app and key counts when creating resources, with atomic writes for concurrent creates. One key’s scope is the intersection of its selected scopes, its app’s grants and the account’s current access for operations that accept app keys. Fix the existing JWT middleware’s unchecked bearer slice before adding management endpoints. Verify issuer, audience, expiry, approved WebUI client and a human user subject. Disable the local single-user bypass on public deployments. [Current JWT middleware](../pkg/api/jwt.go)

Paginate app and key lists and cap page sizes on the server.

| Management operation | Proposed route under `/core/developers` |
| --- | --- |
| Enroll and read current account and quota policy | `POST /account` and `GET /account` |
| List, create, read, edit and disable apps | `GET /apps`, `POST /apps`, `GET /apps/{appId}`, `PATCH /apps/{appId}`, `DELETE /apps/{appId}` |
| List, issue, rotate and revoke keys | `GET /apps/{appId}/keys`, `POST /apps/{appId}/keys`, `POST /apps/{appId}/keys/{keyId}/rotate`, `DELETE /apps/{appId}/keys/{keyId}` |
| Query usage and export the current selection | `GET /usage` with bounded date range, filters, and a JSON or CSV response |

## Browser access

Browser transport serves public GET operations, so it does not use a browser credential or cookie. The WebUI sends a random per-tab session ID in `X-Travigo-Session-ID`; it is only a rate-limit key, not proof of identity. Requests without that header remain available for older WebUI releases and are limited by IP. Apply a shared per-session budget and a separate IP ceiling. A caller can change its session ID, so the IP budget remains in force. Developer portal operations continue to require an Auth0 user token.

Use one Fiber CORS handler for `/core`, allow only `https://travigo.app` and `https://www.travigo.app` in production, return the matched origin and `Vary: Origin`, and expose response headers used by the WebUI, including `Retry-After`. Handle preflight before authentication and limit methods and request headers by route. Browser transport uses no cookies; CORS limits which web origins can read responses but is not an authorization boundary. Configure the local HTTPS Vite origin explicitly. Portal mutations require both an allowed WebUI origin and the user bearer token.

On shared reads, an explicit bearer credential uses the customer key checks and quota; an invalid bearer gets `401`. Without a bearer, the transport read is public and admission uses the optional `X-Travigo-Session-ID` plus the trusted client IP. A session ID is only a rate-limit key and can be changed by the caller, so the IP budget remains effective. Requests without a session ID remain available during the WebUI rollout and use the IP budget alone. Server-to-server customer calls work without an `Origin` header. Disable shared HTTP caching so cache hits cannot skip admission or return another caller’s rate headers. Any internal data cache runs after admission. Keep personal data and key management responses out of service worker caches, and keep customer secrets out of bundles, URLs and referrers.

CORS constrains browsers but does not stop automated clients. The server applies per-session and trusted-IP budgets, caps active request work, and relies on edge traffic controls for broader abuse. The per-IP budget prevents session-ID rotation from replenishing the shared limit. Calibrate the IP ceiling against shared networks and adjust it using observed traffic. Browser session IDs affect admission only; transport data remains public.

## Public API contract

Allow app keys only on explicitly listed transport operations. Keep every existing login-protected operation Auth0-only, including read-only requests. This covers `/core/account/*` (fare profiles, fare cards and notification tokens), `/core/saved`, `/core/commutes`, `/core/notification_subscriptions`, `/core/redis/*` and staff APIs such as the importer. New portal management routes are also Auth0-only. On these routes, reject an app key with `401` before the handler runs, regardless of the key’s tier, scopes or owner. Continue to check user ownership and staff permissions for valid Auth0 tokens. [Core route registration](../pkg/api/server.go) · [Account routes](../pkg/api/routes/account.go) · [Importer authorization](../pkg/batchrunner/auth.go)

Register each allowlisted operation once with its method, existing route, operation ID, required scope, cost and quota group. Use the same transport query and response schema for both clients. Keep compatible response shapes that the WebUI already consumes, and document supported `view` values that are safe to expose. Publish pagination, coverage and freshness semantics where they apply. Public reads cannot select the special LLM projection or force an OSM refresh; planner work ceilings are fixed in the API middleware. Keep raw import reports and operational stats outside the contract. [Planner route](../pkg/api/routes/planner.go) · [Stop routes](../pkg/api/routes/stops.go)

| Public operation family | Initial routes | Scope | Quota group |
| --- | --- | --- | --- |
| Stops | `/core/stops/search`, `/core/stops/{id}` | `stops:read` | `lookups` |
| Service and operator details | `/core/services/{id}`, `/core/operators/{id}` | `services:read` | `lookups` |
| Boards | `/core/stops/{id}/departures`, `/core/stops/{id}/arrivals` | `boards:read` | `boards` |
| Journey details | `/core/journeys/{id}` | `journeys:read` | `lookups` |
| Realtime journey details | `/core/realtime_journeys/{id}` | `journeys:read` | `realtime` |
| Alerts | `/core/service_alerts/stop/{id}`, `/core/service_alerts/matching/{identifiers}` | `alerts:read` | `lookups` |
| Planner | `/core/planner/{origin}/{destination}` | `planner:read` | `planner` |

For the initial developer API, assume all transport data currently held by Travigo can be exported to a customer. Keep the API operation allowlist and existing response projections, but do not exclude or filter results based on dataset provenance. Preserve source attribution in response fields where the existing public projection provides it. Revisit the assumption if data rights change. All customer plan tiers operate within the same access policy. [Travigo data sources](data-sources/README.md)

## Quotas and capacity

Assign each metered route to a named, configurable quota group. Routes in the same group share one request budget per account across all apps and keys. Set rates and bursts per group and tier. A route can have its own group when it needs a dedicated budget. For example, stop and service lookups share `lookups`, departures and arrivals share `boards`, and journey planning uses `planner`. The group assignment is independent of the route URL and app-key scope.

Resolve app-key policy from plan tier and the route’s quota group. Each call also counts toward the account-wide safety cap in cost units. Exhausting `boards` leaves `lookups` and `planner` available while the account-wide cap has room. Browser reads use only one cost-weighted session bucket and one cost-weighted IP bucket. Trusted ingress applies the IP limit before handler work. Keep the existing handler timeouts and result limits, with a fixed planner work ceiling and per-pod in-flight ceilings for expensive routes. Do not duplicate handler parameter parsing in the admission middleware. Customer and browser quotas are independent, but both draw from the same backend capacity, so validate a mixed workload when setting limits.

These are proposed replenishment rates for an internal trial. For API tiers, each quota group column is a shared request rate for all routes assigned to that group. Each bucket also has a burst capacity set by the policy. Start with 10% of one minute’s replenishment, rounded up and with a minimum of one request or one maximum-cost request for the total bucket. App-key calls are subject to both the account total and their quota group bucket. The Browser session row shows only its total unit rate; its per-IP bucket is described below.

| Tier | Total units/min | Lookups requests/min | Boards requests/min | Realtime requests/min | Planner requests/min |
| --- | ---: | ---: | ---: | ---: | ---: |
| Browser session | 120 | — | — | — | — |
| API Free | 120 | 90 | 24 | 30 | 6 |
| API Pro | 1,200 | 900 | 240 | 300 | 60 |
| API Partner | 6,000 | 4,500 | 1,200 | 1,500 | 300 |

Charge one unit for lookups and alerts, two for boards and realtime detail, and five for planner. For app keys, debit the account total and selected group buckets atomically across API replicas. For browser requests, debit the session and IP buckets in the same admission check. Use Redis server time and a bounded Lua script. If Redis Cluster is used, place related keys in one hash slot. Cap tokens at the new burst on a policy change without resetting the balance. Namespace the quota keys and expire idle buckets after they would have refilled. [Redis Lua scripting](https://redis.io/docs/latest/develop/programmability/eval-intro/) · [Redis Cluster scaling](https://redis.io/docs/latest/operate/oss_and_stack/management/scaling/)

Browser requests use the same operation costs against a 120-unit-per-minute session bucket and a separate 360-unit-per-minute IP bucket, each with a burst of 12 and 36 units. There are no additional browser per-operation buckets. App-key requests use both the account total and the selected route group.

Before enforcing quotas, verify the current Redis eviction policy and measure memory headroom, command latency, and the effect on realtime queues and caches under mixed load. Use the existing instance where live quota keys are protected from eviction and it has capacity. If its eviction policy or measured load requires isolation, use a dedicated Redis instance with `noeviction` so quota buckets cannot silently reset under memory pressure. [Redis eviction policies](https://redis.io/docs/latest/develop/reference/eviction/)

Apply the debit after credential and scope checks and before handler execution, including when serving a cached result. Admitted calls consume units even if the handler returns an error or the caller cancels. Throttled calls consume no units and are visible in usage. Reply with `429` and `Retry-After` as whole seconds until all blocking buckets can admit the same operation. Return `401` for invalid or revoked app keys, `403` for insufficient scope, and `503` if quota enforcement is unavailable. During a Redis outage, accept only cheap browser lookups that include a session ID, with a conservative per-process fixed-window budget of 10 requests per session and 30 per IP. Other browser operations and customer-key calls return `503`. [HTTP 429](https://www.rfc-editor.org/rfc/rfc6585#section-4)

Publish the group assignments, enforced rates and burst sizes in the authenticated plan view. Send `Travigo-RateLimit-Limit` and `Travigo-RateLimit-Remaining` on shared reads as the burst capacity and post-decision balance for that caller and operation in whole requests. Calculate the minimum allowed by the route’s group bucket and total units at the operation’s cost. For example, 13 remaining account units and 4 planner tokens leave room for 2 planner calls. Treat these headers as a snapshot, and give throttled clients the explicit `Retry-After` value. Use `application/problem+json` for new authentication and quota errors and document existing handler errors in the shared contract. [Problem Details for HTTP APIs](https://www.rfc-editor.org/rfc/rfc9457)

## Usage and observability

Record customer calls by request time, account, app, public key ID, operation ID, units and outcome. Distinguish admitted requests by response status class, quota rejects and admission failures. Record the most recent admitted request time for approximate key activity. Report invalid credentials and unauthenticated edge rejects through operational metrics. Keep customer paths, coordinates, request bodies, secrets and IP addresses out of customer usage data.

Batch per-pod counts in memory and flush to MongoDB at short intervals. Store immutable hourly fragments keyed by the pod process ID, flush ID and usage dimensions so retries can upsert the same counts idempotently. Index time by account, with app filters on common queries, and expire the records after a proposed 90-day retention period. Bound the flush queue and pin a usage query to the authenticated account with maximum date span and row limits. Keep admission independent of usage writes. Show the latest completed time and surface delayed or known incomplete periods. A process crash can lose an unflushed batch. Treat these counters as operational reporting, and require a durable usage ledger before adopting metered billing.

The portal shows admitted requests, units consumed, throttles and error rates in an hourly or daily chart with a table and CSV export. Default to the last seven days and let customers drill into the operation behind a spike. Read the live quota balance without debiting it. Use MongoDB for historical usage and approximate last-used time. Target one minute of normal reporting lag. Send low-cardinality metrics to existing telemetry for requests, latency, throttle reason, quota-store errors, and dropped or delayed usage batches. Track per-customer questions in account-scoped usage queries. Monitor browser failures and planner and departure board latency during rollout.

## Documentation and open components

Publish a downloadable OpenAPI 3.1 contract containing only the app-key transport allowlist and render it in the WebUI with self-hosted Scalar (MIT). Use the same contract for SDK generation. Exclude user, staff, browser session and portal management endpoints from the public reference and downloads. Explain actions such as key rotation through the portal screens. Include a quickstart, sample responses, app-key authentication, existing handler parameter behavior, rate and burst semantics, time zones and realtime freshness, service coverage, source attribution and a changelog. Track revisions in the specification and keep `/core` compatible. If a future change requires a breaking contract, give clients an explicit opt-in or a version at that point. Configure the hosted reference for examples and downloads, with live production calls made through the customer’s own client so developer keys stay out of the docs runtime. [OpenAPI 3.1](https://spec.openapis.org/oas/v3.1.1.html) · [Scalar](https://github.com/scalar/scalar)

The quickstart can use stop search as its first request, with `${TRAVIGO_API_KEY}` set from the one-time key reveal.

```sh
curl --fail-with-body \
  --header "Authorization: Bearer ${TRAVIGO_API_KEY}" \
  --get --data-urlencode 'name=London' \
  https://api.travigo.app/core/stops/search
```

Keep the specification in the Go repo. Lint it with Spectral (Apache-2.0) and check backward compatibility with oasdiff. Fail CI if the HTTP method and path pairs in the public specification differ from the runtime app-key allowlist, or if a documented operation has a different scope, error model or limit. Check representative response fixtures against the public schema. Build the reference from that same spec and read the numeric limits from the deployed plan policy so examples and enforcement stay aligned. Keep the WebUI, Go service and infrastructure on their existing release workflows, using Auth0 only for human identity. [Spectral](https://github.com/stoplightio/spectral) · [oasdiff](https://github.com/oasdiff/oasdiff)

## Rollout and verification

1. Inventory observed `/core` consumers and collect baseline request mix, latency and pressure on planner and departure board backends. The sibling `assistant` repository has `/core` calls using `isllm`. Verify whether it is active and update it to use a suitable credential on the same URLs before enforcement. Identify any native, offline or automated consumers from real traffic, and migrate their authentication where needed.
2. Add shared quota admission and browser IP/session-ID limits to the existing `/core` routes. Deploy the Vue client change while continuing to allow requests without a session ID under the IP limit, so cached frontends can update. Confirm both WebUI origins and the local HTTPS proxy. Review shared-IP traffic, retries and polling of boards and maps.
3. Verify app-key authentication and metering on every allowlisted route. Browser reads remain public under the IP/session-ID limits. Pilot developer enrollment, keys, docs and quotas on the same `/core` routes, and calibrate limits under concurrent browser and customer load before general enrollment. Use account suspension, tier changes and operation policy to control customer access. Keep the browser’s public read path bounded by its IP limits and edge traffic controls.

| Release check | Evidence required |
| --- | --- |
| Customer onboarding | An account creates two apps, issues keys, calls a documented route from a terminal, rotates a key and sees the corresponding usage. Another account cannot list, read or mutate those resources. |
| Credential and origin isolation | The same production transport URL accepts a valid customer key or a public browser GET. Exercise both site origins, disallowed preflights, missing session IDs, revoked keys, invalid bearer credentials and protected user and staff routes. Confirm alternate paths and direct backends cannot bypass admission. |
| Login-only operations | A valid app key with every transport scope receives `401` for login-protected reads and writes, including fare profiles, saved items, commutes, notifications, staff and portal operations. Verify that rejection returns no account data and causes no writes. Verify the normal Auth0 flows and confirm those operations are absent from OpenAPI, Scalar and generated SDKs. |
| Consumer parity | Stop search, map, boards and planner work through the existing API host with session-ID and IP limits. Signed-in saved items, commutes, fare profiles and notifications work from both WebUI origins. Stats and importer calls still reach their intended services. Verify service worker upgrades and a cold browser session. |
| Quota enforcement | Multi-replica tests show shared budgets across apps, rotated keys and routes in the same group. With total capacity remaining, exhausting the boards group leaves lookups and planner available. Verify different rates across tiers, a correct `Retry-After`, and controlled behavior during Redis failover. Mixed load measures Redis headroom and impact on realtime workloads and interactive WebUI reads. |
| Usage and data contract | Portal totals match a known workload, including throttles and duplicate flush retries. Docs and runtime agree about supported operations, credentials and response shapes. Public responses preserve source attribution where the existing projection provides it. |

Confirm launch quotas and burst sizes using measured traffic and the commercial terms for any higher tier before public availability. The example tiers, 90-day defaults and single-owner launch model are design choices for review. Coverage is not filtered by dataset provenance under the current data-export assumption.
