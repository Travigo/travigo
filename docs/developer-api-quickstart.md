# Developer API backend quickstart

This checkout contains a Go backend for developer accounts, apps, app keys, browser transport rate limits, quotas and usage. WebUI transport requests are public reads rate limited by session ID and IP. The current product assumption is that all transport data held by Travigo can be exported to a customer. App-key calls use the published operation allowlist, key scopes and account quotas, then use the existing transport handlers.

## Configure and prepare the service

The Web API deployment reads these values from the existing Helm chart:

- `auth.allowedClientID`: the Auth0 SPA client ID allowed to manage developer accounts. Management is denied until it is set and the Auth0 access token contains the matching `azp` claim.
- `developerAPI.keyPepperVersion`: the active version under `developerAPI.keyPeppers` in `secrets.sops.yaml`. Each value must contain at least 32 random bytes; keep previous versions in the map while keys issued with them remain valid.
- `developerAPI.trustedProxyCIDRs`: only configure CIDRs for proxies that overwrite `X-Forwarded-For`. With no trusted proxy configured, the API uses the direct peer address and ignores forwarded values.

Developer API indexes are created by the existing data importer index setup on its next normal schedule import. Normal `web-api run` startup does not create indexes. MongoDB transactions are used to enforce concurrent app and key caps, so the target MongoDB deployment must support transactions.

For local development, install the SOPS age identity as described in [SOPS secrets](sops-secrets.md), then set `AUTH0_ALLOWED_CLIENT_ID`, `TRAVIGO_DEVELOPER_API_KEY_PEPPER_VERSION`, `TRAVIGO_WEB_DEV_ORIGIN`, `AUTH0_DOMAIN` and `AUTH0_AUDIENCE`, and configure the existing MongoDB and Redis variables. The pepper is read from `secrets.sops.yaml`; browser transport does not require a signing key.

## Enroll and create a key

Use a verified Auth0 user access token from the configured SPA client:

```sh
export TRAVIGO_ACCESS_TOKEN='your Auth0 user access token'
curl --fail-with-body -X POST \
  -H "Authorization: Bearer ${TRAVIGO_ACCESS_TOKEN}" \
  https://api.travigo.app/core/developers/account

curl --fail-with-body -X POST \
  -H "Authorization: Bearer ${TRAVIGO_ACCESS_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"name":"Example integration","scopes":["stops:read","boards:read"]}' \
  https://api.travigo.app/core/developers/apps
```

Create a key for the returned app ID. Save `secret` when it is returned; it is not included in later key-list responses.

```sh
curl --fail-with-body -X POST \
  -H "Authorization: Bearer ${TRAVIGO_ACCESS_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"label":"Example key","scopes":["stops:read"],"expires_in_days":90}' \
  "https://api.travigo.app/core/developers/apps/${APP_ID}/keys"
```

Call a documented operation with the returned credential:

```sh
curl --fail-with-body \
  -H "Authorization: Bearer ${TRAVIGO_API_KEY}" \
  --get --data-urlencode 'name=London' \
  https://api.travigo.app/core/stops/search
```

The current Free tier is shared by all apps and keys on the account. Responses include `Travigo-RateLimit-Limit` and `Travigo-RateLimit-Remaining`; throttled requests return `429` with `Retry-After`. Usage is an operational estimate. The API aggregates counts in memory and flushes every 30 seconds. A crash or sustained storage outage can cause gaps.

The OpenAPI artifact is served from `GET /core/openapi.json`. App keys are accepted only on the documented transport operations; the data export assumption does not expose other `/core` routes to developer keys.
