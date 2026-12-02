# Travigo developer API and portal design

The Travigo WebUI and customer integrations will call the same transport endpoints at `https://api.travigo.app/core`. Customers sign in at `travigo.app/developers`, create apps, issue keys and see how each app uses its quota. The WebUI keeps guest access through a short-lived, first-party browser credential. Each shared operation has one route, handler and documented response schema.

The [implementation guide](developer-api-implementation.md) specifies the repository changes, storage and request contracts, work packages, and release checks.

## Integration with Travigo

The Fiber API currently serves transport reads alongside Auth0-protected account features under `/core`. The API ingress allows the two WebUI origins. In production, the WebUI already uses `api.travigo.app`. Its local `/api` proxy forwards to the same Go routes. Keep that routing and extend the shared WebUI client to send the browser credential. Use the existing Auth0 issuer and audience for human access, MongoDB for developer records and usage, and Travigo’s existing Redis deployment and Go client for shared quota counters. [Fiber API](../pkg/api/server.go) · [API ingress and Redis configuration](../deploy/charts/travigo-web-api/values.yaml) · [WebUI API client](https://github.com/Travigo/webui/blob/main/src/API.js) · [Go Redis setup](../pkg/redis_client/redis.go)

```mermaid
flowchart LR
    Customer[Customer server] -->|App key| Transport[Shared transport routes under /core]
    WebUI[Travigo WebUI] -->|Browser cookie| Transport
    WebUI --> Session[Browser session endpoint]
    Portal[Developer portal] --> Mgmt[Developer management routes]
    Portal --> Docs[Public OpenAPI reference]
    Auth0[Existing Auth0] --> Mgmt
    Auth0 --> Session
    Session -->|Issues cookie| WebUI
    Mgmt --> Mongo[(MongoDB)]
    Transport --> Mongo
    Transport --> Limits[(Redis)]
    Transport --> Queries[Travigo transport queries]
    Transport --> Meter[Customer usage aggregation]
    Meter --> Mongo
```

| Entry point | Credential | Behavior |
| --- | --- | --- |
| Shared reads at `api.travigo.app/core/*` | Customer app key in `Authorization: Bearer …` or first-party browser session cookie | The same transport URL and response schema, with scopes, quotas and eligible data resolved per caller. |
| `POST` or `DELETE api.travigo.app/core/browser/session` | Approved WebUI origin and optional Auth0 access token | Issues or clears a short-lived guest or signed-in browser credential. |
| Personal and staff routes at their existing paths | Auth0 user access token and applicable permissions | WebUI account settings, saved data and administrative operations. An app key receives `401`. |
| `api.travigo.app/core/developers/*` | Auth0 user access token | Portal operations for apps, keys, plans and usage. An app key receives `401`. |
| `travigo.app/developers/docs` | Public | Quickstart, OpenAPI reference, coverage and data attribution. |

Register browser session and developer management routes under the existing Fiber `/core` group. Put credential policy on each transport operation so both callers reach the same handler. Keep the backend private to trusted ingress and internal callers, strip client-supplied routing and identity headers at the edge, and derive the rate-limiting IP from the trusted proxy chain. The stats service, importer and `/departure-graph/stats` retain their existing routing. Keep their CORS configuration independent of the shared `/core` policy. [Stats API](../pkg/stats/web_api/server.go) · [Graph stats ingress](../deploy/charts/travigo-web-api/templates/departure-graph-stats-ingress.yaml)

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

After loading the Vue app, the shared API client obtains a signed browser credential with `POST /core/browser/session` on `api.travigo.app`. The API sets a host-only `__Host-` cookie with `Secure`, `HttpOnly`, `SameSite=Strict` and `Path=/`. The two HTTPS WebUI origins and the API are same-site, and the WebUI opts in to credentials for session and transport requests using Axios `withCredentials`. Sign the credential with a browser-specific key held in the deployment secret store. Validate its signature, audience, expiry and browser purpose on each read. Start with a 30-minute lifetime and renew before expiry, retaining the guest’s random session ID across routine renewals. A validated Auth0 access token at issuance can bind the session to a stable, pseudonymous user ID for the signed-in consumer quota. Reissue as needed on login and clear it through the session endpoint on logout. The client coalesces parallel bootstrap attempts, retries a read once after a session-expired response, and follows `Retry-After` on throttling. On personal and portal routes, the server authorizes the Auth0 token and ignores browser session cookies. [Set-Cookie](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Set-Cookie)

Allow credentialed CORS for exactly `https://travigo.app` and `https://www.travigo.app`. Use one CORS header owner for `/core`, return the matched origin and `Vary: Origin`, and expose the response headers the WebUI uses, including `Retry-After`. Handle preflight before authentication and limit allowed methods and headers by route. Require an exact allowed `Origin` and the WebUI’s custom request header for the browser session endpoint and cookie-authenticated reads. When `Sec-Fetch-Site` is present, accept `same-site` or `same-origin`, with exact-origin validation still required in production. Configure the local HTTPS Vite proxy with an explicit development origin. Portal mutations also check the WebUI origin and require the user bearer token. [CORS](https://developer.mozilla.org/en-US/docs/Web/HTTP/Guides/CORS) · [Sec-Fetch-Site](https://developer.mozilla.org/en-US/docs/Web/HTTP/Reference/Headers/Sec-Fetch-Site)

On shared reads, an explicit bearer credential uses the customer key checks and quota. Reject an invalid bearer credential even if a browser cookie is present. In the absence of a bearer credential, require an approved browser request and a valid session cookie. Server-to-server customer calls work without an `Origin` header. Disable shared HTTP caching for protected reads and quota headers so cache hits cannot skip admission or serve a response to the wrong caller. Any internal data cache runs after credential and quota checks and respects data eligibility. Keep credential issuance and personal data out of the service worker cache, and keep secrets out of bundles, URLs and referrers.

CORS constrains browsers. A publicly accessible guest session can still be requested by automated clients, so the server also limits session issuance and expensive reads by trusted client IP, caps active request work, and applies edge traffic controls. Guest limits combine session and IP budgets so new sessions cannot replenish the IP budget. Signed-in limits use the stable user subject across sessions plus a looser shared-IP ceiling. Calibrate IP ceilings against shared networks and apply extra verification only where observed abuse warrants it. Browser sessions authorize first-party transport reads only. [OWASP CORS security](https://cheatsheetseries.owasp.org/cheatsheets/CORS_Security_Cheat_Sheet.html)

## Public API contract

Allow app keys only on explicitly listed transport operations. Keep every existing login-protected operation Auth0-only, including read-only requests. This covers `/core/account/*` (fare profiles, fare cards and notification tokens), `/core/saved`, `/core/commutes`, `/core/notification_subscriptions`, `/core/redis/*` and staff APIs such as the importer. New portal management routes are also Auth0-only. On these routes, reject an app key with `401` before the handler runs, regardless of the key’s tier, scopes or owner. Continue to check user ownership and staff permissions for valid Auth0 tokens. [Core route registration](../pkg/api/server.go) · [Account routes](../pkg/api/routes/account.go) · [Importer authorization](../pkg/batchrunner/auth.go)

Register each allowlisted operation once with its method, existing route, operation ID, required scope, validation and assigned quota group. Use the same transport query and response schema for both clients. Keep compatible response shapes that the WebUI already consumes, and document supported `view` values that are safe to expose. Publish pagination, coverage and freshness semantics where they apply. Keep privileged options such as forced refresh and internal planner search controls behind explicit authorization. Audit `isllm` and other existing projections before including them in the public contract. Keep raw import reports and operational stats outside the contract. [Planner route](../pkg/api/routes/planner.go) · [Stop routes](../pkg/api/routes/stops.go)

| Public operation family | Initial routes | Scope | Quota group |
| --- | --- | --- | --- |
| Stops | `/core/stops/search`, `/core/stops/{id}` | `stops:read` | `lookups` |
| Service and operator details | `/core/services/{id}`, `/core/operators/{id}` | `services:read` | `lookups` |
| Boards | `/core/stops/{id}/departures`, `/core/stops/{id}/arrivals` | `boards:read` | `boards` |
| Journey details | `/core/journeys/{id}` | `journeys:read` | `lookups` |
| Realtime journey details | `/core/realtime_journeys/{id}` | `journeys:read` | `realtime` |
| Alerts | `/core/service_alerts/stop/{id}`, `/core/service_alerts/matching/{identifiers}` | `alerts:read` | `lookups` |
| Planner | `/core/planner/{origin}/{destination}` | `planner:read` | `planner` |

Launch with an approved set of datasets and fields for each operation. Travigo’s source catalog already flags providers with attribution and redistribution constraints. Add a public distribution policy keyed by dataset and response family and publish the applicable source, licence and attribution. Enforce it before composing results, including mixed-source boards, journey enrichment and planner paths. Where terms permit consumer display only, customer coverage can differ while the URL and schema stay shared. Where a handler cannot establish provenance or exclude unapproved contributions, keep that operation or coverage area out of the published offering until it can. All customer plan tiers operate within the same data rights. [Travigo data sources](data-sources/README.md) · [Example provider restriction](../data/datasources/us-septa.yaml)

## Quotas and capacity

Assign each metered route to a named, configurable quota group. Routes in the same group share one request budget per account across all apps and keys. Set rates and bursts per group and tier. A route can have its own group when it needs a dedicated budget. For example, stop and service lookups share `lookups`, departures and arrivals share `boards`, and journey planning uses `planner`. The group assignment is independent of the route URL and app-key scope.

Resolve policy from caller type, plan tier and the route’s quota group. Each call also counts toward the account-wide safety cap in cost units. Exhausting `boards` leaves `lookups` and `planner` available while the account-wide cap has room. Browser guest and signed-in policies use the same grouping with their own limits. Trusted ingress applies coarse IP limits before credential checks. Apply per-pod in-flight ceilings, deadlines, maximum result sizes and bounded filter inputs to resource-intensive operations. Shed overload with `503` before admission where possible. Customer and browser quotas are independent, but both draw from the same backend capacity, so validate a mixed workload when setting limits.

These are proposed replenishment rates for an internal trial. Each quota group column is a shared request rate for all routes assigned to that group. Each bucket also has a burst capacity set by the policy. Start with 10% of one minute’s replenishment, rounded up and with a minimum of one request or one maximum-cost request for the total bucket. All listed calls are subject to both the total bucket and their quota group bucket.

| Tier | Total units/min | Lookups requests/min | Boards requests/min | Realtime requests/min | Planner requests/min |
| --- | ---: | ---: | ---: | ---: | ---: |
| Browser guest | 90 | 60 | 24 | 24 | 6 |
| Browser signed-in | 180 | 120 | 48 | 48 | 12 |
| API Free | 120 | 90 | 24 | 30 | 6 |
| API Pro | 1,200 | 900 | 240 | 300 | 60 |
| API Partner | 6,000 | 4,500 | 1,200 | 1,500 | 300 |

Charge one unit for lookups and alerts, two for boards and realtime detail, and five for planner. Admit a request only when every applicable bucket can pay. Use a bounded Redis Lua script per logical principal, using server time, to check and debit the total and selected group buckets atomically across API replicas. If Redis Cluster is used, place related keys in one hash slot. Treat the browser IP guard as a separate check and track it independently. Cap tokens at the new burst on a policy change without resetting the balance. Namespace the quota keys and expire idle buckets after they would have refilled. [Redis Lua scripting](https://redis.io/docs/latest/develop/programmability/eval-intro/) · [Redis Cluster scaling](https://redis.io/docs/latest/operate/oss_and_stack/management/scaling/)

Before enforcing quotas, verify the current Redis eviction policy and measure memory headroom, command latency, and the effect on realtime queues and caches under mixed load. Use the existing instance where live quota keys are protected from eviction and it has capacity. If its eviction policy or measured load requires isolation, use a dedicated Redis instance with `noeviction` so quota buckets cannot silently reset under memory pressure. [Redis eviction policies](https://redis.io/docs/latest/develop/reference/eviction/)

Apply the debit after credential and scope checks and before handler execution, including when serving a cached result. Admitted calls consume units even if the handler returns an error or the caller cancels. Throttled calls consume no units and are visible in usage. Reply with `429` and `Retry-After` as whole seconds until all blocking buckets can admit the same operation. Return `401` for missing, invalid or revoked credentials, `403` for insufficient scope, and `503` if quota enforcement is unavailable. During a quota-store outage use a conservative, time-bounded per-replica fallback budget only for browser reads with an already verifiable session. Otherwise return `503`, including for new sessions. Apply the local budget immediately and avoid a fail-open path for expensive requests. [HTTP 429](https://www.rfc-editor.org/rfc/rfc6585#section-4)

Publish the group assignments, enforced rates and burst sizes in the authenticated plan view. Send `Travigo-RateLimit-Limit` and `Travigo-RateLimit-Remaining` on shared reads as the burst capacity and post-decision balance for that caller and operation in whole requests. Calculate the minimum allowed by the route’s group bucket and total units at the operation’s cost. For example, 13 remaining account units and 4 planner tokens leave room for 2 planner calls. Treat these headers as a snapshot, and give throttled clients the explicit `Retry-After` value. Use `application/problem+json` for new authentication and quota errors and document existing handler errors in the shared contract. [Problem Details for HTTP APIs](https://www.rfc-editor.org/rfc/rfc9457)

## Usage and observability

Record customer calls by request time, account, app, public key ID, operation ID, units and outcome. Distinguish admitted requests by response status class, quota rejects and admission failures. Record the most recent admitted request time for approximate key activity. Report invalid credentials and unauthenticated edge rejects through operational metrics. Keep customer paths, coordinates, request bodies, secrets and IP addresses out of customer usage data.

Batch per-pod counts in memory and flush to MongoDB at short intervals. Store immutable hourly fragments keyed by the pod process ID, flush ID and usage dimensions so retries can upsert the same counts idempotently. Index time by account, with app filters on common queries, and expire the records after a proposed 90-day retention period. Bound the flush queue and pin a usage query to the authenticated account with maximum date span and row limits. Keep admission independent of usage writes. Show the latest completed time and surface delayed or known incomplete periods. A process crash can lose an unflushed batch. Treat these counters as operational reporting, and require a durable usage ledger before adopting metered billing.

The portal shows admitted requests, units consumed, throttles and error rates in an hourly or daily chart with a table and CSV export. Default to the last seven days and let customers drill into the operation behind a spike. Read the live quota balance without debiting it. Use MongoDB for historical usage and approximate last-used time. Target one minute of normal reporting lag. Send low-cardinality metrics to existing telemetry for requests, latency, throttle reason, quota-store errors, and dropped or delayed usage batches. Track per-customer questions in account-scoped usage queries. Monitor browser failures and planner and departure board latency during rollout.

## Documentation and open components

Publish a downloadable OpenAPI 3.1 contract containing only the app-key transport allowlist and render it in the WebUI with self-hosted Scalar (MIT). Use the same contract for SDK generation. Exclude user, staff, browser session and portal management endpoints from the public reference and downloads. Explain actions such as key rotation through the portal screens. Include a quickstart, sample responses, app-key authentication, parameter bounds, rate and burst semantics, time zones and realtime freshness, service coverage, source attribution and a changelog. Track revisions in the specification and keep `/core` compatible. If a future change requires a breaking contract, give clients an explicit opt-in or a version at that point. Configure the hosted reference for examples and downloads, with live production calls made through the customer’s own client so developer keys stay out of the docs runtime. [OpenAPI 3.1](https://spec.openapis.org/oas/v3.1.1.html) · [Scalar](https://github.com/scalar/scalar)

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
2. Add browser session issuance and quota observation to the existing `/core` routes. Deploy the Vue client change while temporarily accepting and measuring missing credentials, so cached frontends can update. Confirm both WebUI origins and the local HTTPS proxy. Review guest issuance, shared-IP traffic, retries and polling of boards and maps.
3. Once existing callers have migrated, require a valid credential on every covered transport operation and remove the temporary anonymous mode. Verify identical authentication and metering on every alias. Pilot developer enrollment, keys, docs and quotas on those same `/core` routes with cleared coverage and calibrate limits under concurrent browser and customer load before general enrollment. Use account suspension, tier changes and operation policy to control exposure. Keep any emergency relaxation of browser enforcement time-bounded and subject to edge traffic limits.

| Release check | Evidence required |
| --- | --- |
| Customer onboarding | An account creates two apps, issues keys, calls a documented route from a terminal, rotates a key and sees the corresponding usage. Another account cannot list, read or mutate those resources. |
| Credential and origin isolation | The same production transport URL accepts a valid customer key or a valid first-party browser session. Exercise both site origins, disallowed preflights, missing and expired sessions, revoked keys, invalid bearer plus a valid cookie, and protected user and staff routes. Confirm alternate paths and direct backends cannot bypass admission. |
| Login-only operations | A valid app key with every transport scope receives `401` for login-protected reads and writes, including fare profiles, saved items, commutes, notifications, staff and portal operations. Verify that rejection returns no account data and causes no writes. Verify the normal Auth0 flows and confirm those operations are absent from OpenAPI, Scalar and generated SDKs. |
| Consumer parity | Guest stop search, map, boards and planner work through the existing API host. Signed-in saved items, commutes, fare profiles and notifications work from both WebUI origins. Stats and importer calls still reach their intended services. Verify service worker upgrades and a cold browser session. |
| Quota enforcement | Multi-replica tests show shared budgets across apps, rotated keys and routes in the same group. With total capacity remaining, exhausting the boards group leaves lookups and planner available. Verify different rates across tiers, a correct `Retry-After`, and controlled behavior during Redis failover. Mixed load measures Redis headroom and impact on realtime workloads and interactive WebUI reads. |
| Usage and data contract | Portal totals match a known test workload, including throttles and duplicate flush retries. Docs and runtime agree about supported operations, credentials and response shapes. Public responses contain only eligible data and the required attribution, including mixed-source fixtures. |

Confirm launch quotas and burst sizes using measured traffic, eligible regional and feed coverage using provider terms, and the commercial terms for any higher tier before public availability. The example tiers, 90-day defaults and single-owner launch model are design choices for review.
