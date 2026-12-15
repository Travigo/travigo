# Auth0 custom domain rollout

Travigo uses the same Auth0 tenant and subjects on both login hosts. The
JWT issuer does change: `https://travigo.uk.auth0.com/` and
`https://auth.travigo.app/` are distinct issuer strings. For the Travigo
deployment, the API, batch runner and MCP accept only these two configured
tenant aliases. Each issuer has its own pinned discovery origin, RS256
validation, audience checks and key cache. Other installations still trust
only their configured issuer.

For an already validated token, the developer portal's account namespace and
the MCP usage bucket still use the original issuer. This keeps the developer
owner ID, apps and keys accessible without rewriting MongoDB; personal MCP and
WebUI records still use the unchanged subject. No Auth0 IDs, permissions or
audiences change.

## Release order

1. Confirm that `https://auth.travigo.app/.well-known/openid-configuration`
   advertises the branded issuer and Auth0's authorization, token and JWKS
   endpoints. Keep the existing SPA app, redirect/logout URLs, MCP app and
   ChatGPT callback. If external identity providers are in use, verify their
   allowed callback configuration for the branded host as well.
2. Deploy the backend first. Ensure Web API, the data-importer batch runner
   and MCP have rolled out before deploying WebUI. Test an existing developer
   account, a staff-only batch runner action (read-only for smoke testing), and
   one saved item using a test account. Do not create a replacement developer
   account if its apps aren't visible.
3. Deploy WebUI and test a fresh login and logout on the new host. The built
   WebUI defaults to the branded hostname (override via `VITE_AUTH0_DOMAIN`).
   Old valid credentials can still be accepted during transition, but legacy
   Auth0 browser sessions do not carry over to the branded host.
4. Repackage the MCP plugin with the new OAuth URLs and update the configured
   plugin version in ChatGPT. Test a fresh authorization, `tools/list`, and
   optional personal read access against the same test account. The OAuth
   resource stays `https://mcp.travigo.app`; the API audience stays
   `https://api.travigo.app`.

If clients need to roll back, keep the dual-issuer backend while reverting the
WebUI/manifest or changing the MCP chart's primary hostname back. Do not roll
back to an old single-issuer backend while branded clients are still active.
