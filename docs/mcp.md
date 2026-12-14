# Travigo MCP design

Run `travigo mcp run` as an independent Helm release using the existing image.
Terminate TLS at the ingress for `mcp.travigo.app`. The canonical Streamable
HTTP endpoint and OAuth resource are both `https://mcp.travigo.app`.
Use the official Go SDK in stateless JSON mode so replicas need no affinity.
Only health checks and OAuth protected resource metadata are public.
Require authentication before initialization, discovery and every tool call.

Use the existing Travigo Auth0 tenant for interactive login and consent.
Require an RS256 access token with that issuer, the dedicated resource
audience, expiry, human subject and `transport:read` scope. Never forward it.
No developer enrollment, API key, SPA token or single-user override applies.
Advertise the issuer via RFC 9728 and point bearer challenges at discovery.

Expose the 11 documented developer transport GET operations as read-only
tools. Use typed inputs and a fixed mapping to the same Go handlers in a
private Fiber app without a listener. No caller-supplied URLs, headers,
account data, staff actions or arbitrary route dispatch. Bound results and
return safe errors. Apply the existing free-tier Redis bucket policy per
hashed user in a separate MCP namespace, failing closed on admission errors.
Use the same data dependencies as web-api. Deploy and roll back independently.

Validate with Go tests for authentication, protocol, tool mapping and limits,
Helm rendering, then a real login and stop search after tenant and DNS setup.

## Connecting a client

Set the remote MCP URL to `https://mcp.travigo.app` and choose OAuth.
A request without credentials returns HTTP 401 with a bearer challenge.
The client reads `/.well-known/oauth-protected-resource`, discovers Auth0
and starts authorization code login with PKCE S256. The user signs in with
their existing Travigo identity. The client sends the resulting access token
in the Authorization header on each POST to `/`. There is no token exchange
through the web API. A missing scope returns HTTP 403.

| Tools | Use |
| --- | --- |
| `stops_search`, `stop_get` | Find stops by name, optionally filter by transport type and inspect an ID |
| `stop_departures`, `stop_arrivals` | Check a board for a stop, optionally at an RFC 3339 time |
| `service_get`, `operator_get` | Inspect a service or operator |
| `journey_get`, `realtime_journey_get` | Inspect scheduled and live journey details |
| `stop_service_alerts`, `matching_service_alerts` | Check disruptions at a stop or across identifiers |
| `journey_plan` | Plan between stop IDs or longitude,latitude pairs with optional fares |

For example, `stops_search` accepts `{"name":"Cambridge","transport_type":["rail"]}`.
Modes are case-insensitive and surrounding whitespace is ignored. Supported
values are Bus, Coach, Tram, Taxi, TaxiBus, Rail, Metro, Ferry, Airport,
CableCar, Funicular and UNKNOWN. Both train and railway map to Rail.
Omit the filter to search all modes. A blank or unsupported entry returns
a tool error listing the supported modes.

The server limits requests to 64 KiB and transport results to 512 KiB.
Oversized results return a tool error. Use a narrower query or compact board.
Board counts are capped at 100 and plans at 20. Planner inputs allow up to
8 changes, 10 km transfers and 24 hours per journey. Redis applies the
free-tier total and group limits across replicas. Each replica also enforces
the existing per-group concurrency limits. No MCP usage consumes developer
app quotas. The service keeps no conversation history.

## Provisioning and rollout

1. Create an RS256 API in `travigo.uk.auth0.com` with identifier
   `https://mcp.travigo.app` exactly, without a trailing slash. Add
   `transport:read` and permit signed-in users to grant it. Configure
   [Auth0 resource parameter compatibility](https://support.auth0.com/center/s/article/mcp-audience-error-with-auth0)
   so OAuth resource requests target this API. Review the tenant-wide
   effect before enabling the setting.
2. Use a dedicated pre-registered OAuth application for each client. Enable
   authorization code with PKCE S256 and the Travigo login connections.
   Register the exact callback URL supplied by the client and configure its
   client ID and token endpoint authentication method in the MCP client.
   Keep client credentials out of Travigo. The tenant's
   [OIDC discovery document](https://travigo.uk.auth0.com/.well-known/openid-configuration)
   advertised S256 but no registration endpoint when checked. For automatic
   registration, configure a supported registration method and verify its
   discovery metadata per the [OpenAI authentication guide](https://developers.openai.com/plugins/build/auth).
3. Point DNS at the cluster ingress and provision HTTPS for the hostname.
   The chart assumes the existing edge handles TLS unless `ingress.tls` is
   configured. Forward Authorization and WWW-Authenticate unchanged.
4. The main branch workflow deploys the separate `travigo-mcp` release.
   It uses the same MongoDB, Elasticsearch, Redis, SOPS age key and departure
   graph service as the web API. Override `departureGraphAddress` when using
   another release name or namespace. The command reads `AUTH0_DOMAIN` and
   `MCP_RESOURCE_URL` from the chart. For local runs set both variables,
   configure the same dependencies and run `travigo mcp run --listen 127.0.0.1:8080`.
5. Verify DNS and TLS, then run the checks below. Expect HTTP 200 for
   metadata and HTTP 401 with a resource metadata challenge for the POST.
   Connect from a fresh OAuth client, verify consent, list 11 tools, search
   for Waterloo and request departures using a returned stop ID. Check
   journey planning against a known route. Health only checks the HTTP process.
   Roll back the MCP Helm release independently if these checks fail.

```sh
curl -i https://mcp.travigo.app/.well-known/oauth-protected-resource
curl -i -X POST https://mcp.travigo.app/
```

## Public distribution and usage

The public package lives in `plugins/travigo`. Run
`python3 scripts/package-travigo-plugin.py dist/travigo.zip` from the repository
root. The package workflow generates a downloadable ZIP on changes to this
source. It does not submit a release. Add the reviewed, accessible video URL
under `extensions.com.openai.review.demo_recording_url`, then build with
`--require-demo`. Credentials must stay in the portal's private reviewer form.

The deployment serves public HTML at `/about`, `/support`, `/privacy` and
`/terms`. Put the exact public domain proof supplied by the portal in Helm
value `openAIChallenge` for this release and retain it across upgrades.
The challenge path returns 404 until configured. Register the portal's
specific OAuth redirect alongside the development redirect, then rescan
and test the imported tools. Never use a wildcard callback.

Run `kubectl -n default exec deploy/travigo-mcp -- /travigo mcp usage --days 7`
to get one JSON object per UTC day. Counts use the API operation names.
Approximate distinct users include authenticated attempts, including rate
limits. Do not sum them for a multi-day unique count. Calls are grouped by
operation and outcome. Outcomes include success, invalid input returned by
the handler, not found, too large, throttled, unavailable and other errors.
Requests rejected before tool dispatch are excluded. Redis retains the
current UTC day and the previous 29 days. Metrics are best effort and can
have gaps during outages. No user-level query history is recorded in analytics.

Search ranks exact names and IDs, includes rail station suffix variants and
can prefer the ISO country prefix on a primary or alternative identifier.
The preference is not a filter. Default MCP stop searches include coordinates
and omit service lists. Use the web view for service information. Boards default
to five compact entries. Explicit limits still take precedence.
