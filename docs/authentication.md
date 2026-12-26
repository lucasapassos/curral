# Authentication

How clients prove who they are, and how curral protects itself when exposed to a network.

## Methods

Three methods, chosen by the `Authorization` header:

| Header | Method | Where roles come from |
|---|---|---|
| `Basic base64(user:password)` | local user (bcrypt, cached) | `users[].roles` in the users file |
| `Bearer curral_...` | service API key | `api_keys[].roles` in the users file |
| `Bearer <JWT>` | OIDC token (Keycloak, Auth0, Entra, Google...) | the `--oidc-roles-claim` claim |

- **Local users**: `curral hash-password` produces the bcrypt hash for the users file. See `examples/users.yaml`.
- **API keys**: `curral gen-api-key etl-job etl` prints the key **once**, along with
  the entry for the users file. The file stores only the key's SHA-256.
  `expires` is optional. Like users, API keys reload on `SIGHUP`.
- **Delegation**: an API key with `delegation: true` belongs to a trusted
  service that queries on behalf of its own users, naming each one in
  `X-Curral-Execution-Context`. Its own roles are never used; the effective
  identity gets the roles `identities:` maps to its subject. See
  [Execution delegation](delegation.md).
- **JWT**:
  - **Startup:** curral runs OIDC discovery and downloads the JWKS. If the provider is unreachable, startup fails.
  - **Keys:** the JWKS is refreshed in the background.
  - **Validation:** signature, `iss`, `aud`, required `exp`, and `nbf` when present. Unsigned tokens (`alg: none`) or tokens signed by another key are rejected.
  - **Size:** curral rejects JWTs larger than 16 KiB before parsing or issuer routing. Set `--oidc-max-token-bytes` or `CURRAL_OIDC_MAX_TOKEN_BYTES` to adjust the limit in bytes. Use `0` to disable this check. HTTP and gRPC header limits still apply.
  - **Roles:** the claim may be a list or a space-separated string (e.g. `scope`).
- **Built-in chat agent**: with `--agent`, conversation tokens
  (`Bearer curral-agent....`) are accepted only on the agent's loopback
  listener, which accepts nothing else; the public listener refuses them.
  They are recorded as `agent`. A build without the agent (the default
  binary and image) has no such tokens: one is refused as an invalid JWT.
  See [Built-in chat agent](agent.md).
- **Tracking:** the audit log records `auth_method` (`basic`, `api_key`, `jwt`, `agent`). `curral_auth_failures_total{method}` splits failures by method, and the operational log carries the reason. The client always just gets 401.
- **Flight SQL:** send credentials in the gRPC `authorization` header. A password handshake returns a session token recorded as `basic`. The token expires 12 hours after that login. A bearer handshake keeps the original expiry. A restart, password change or user removal voids the token, and each new statement uses the roles currently in effect. Session tokens are refused over HTTP. See [API](api.md#flight-sql-dbeaver-datagrip-jdbc-adbc).

```sh
curral serve ... --oidc-issuer https://sso.example.com/realms/main --oidc-audience curral \
  --oidc-user-claim preferred_username --oidc-roles-claim realm_access.roles
```

### Multiple OIDC providers (`--oidc-providers`)

To accept JWTs from more than one identity provider at the same time (for example, Google Workspace for users and GitHub Actions or Kubernetes ServiceAccounts for pipelines), pass `--oidc-providers providers.yaml` instead of `--oidc-issuer`:

```yaml
providers:
  - issuer: https://accounts.google.com
    audience: <CLIENT_ID>.apps.googleusercontent.com
    user_claim: email
    require_email_verified: true
    hosted_domains: [example.com]
  - issuer: https://token.actions.githubusercontent.com
    audience: curral
    user_claim: sub
    roles_claim: job_workflow_ref
    role_prefix: "gh:"
```

Each incoming JWT is dispatched strictly by its `iss` claim to the matching provider and cryptographically verified only against that provider's JWKS, `iss`, `aud`, `exp`, and `nbf`. Unknown issuers are rejected immediately, and `role_prefix` isolates role namespaces between providers.

For a provider with `user_claim: email`, `require_email_verified` defaults to
`true`. Tokens with an absent or unverified `email_verified` claim receive
the usual 401, and the server log names the issuer and the setting. If your
provider omits this claim, as some Microsoft Entra ID configurations do,
use a different user claim or explicitly set `require_email_verified: false`
if you trust the provider's e-mail identities. curral warns at startup
when you disable the check for an e-mail identity. Multi-provider domain
patterns still require a verified e-mail address.
Set Google Workspace domain restrictions with each provider's `hosted_domains`.
The single-issuer `--oidc-hosted-domain` setting has no effect in this mode
and produces a warning.

### Roles by identity (`identities:`)

Some providers send no roles in the token (Google, for instance). The
`identities` section of the users file assigns roles per user or per e-mail
domain, and reloads on `SIGHUP`. It also gives roles to the subjects a
[delegating service](delegation.md) names:

```yaml
identities:
  - match: ana@example.com    # exact, case-insensitive
    roles: [analyst]
  - match: "*@example.com"    # any address in the domain (not subdomains)
    roles: [analyst]
```

Mapped roles are added to any roles the token already carries. An
authenticated user who matches no entry (and has no roles in the token) gets
access to nothing under the example policy.

Set `issuer` on an entry to the provider's exact configured issuer URL to
apply it only to JWTs from that provider. With several providers configured,
JWTs receive mapped roles only from entries with their issuer. Existing
entries without `issuer` still load and continue to apply with one OIDC
provider. For example, add `issuer: https://accounts.google.com` to the
entries above if those roles are for Google accounts in a multi-provider
deployment. An entry with `issuer` excludes built-in chat agent subjects and
delegated subjects. To grant roles to the same person through OIDC and chat,
give them a scoped OIDC entry and an unscoped entry for their chat subject:

```yaml
identities:
  - match: ana@example.com
    issuer: https://accounts.google.com
    roles: [analyst]
  - match: ana@example.com
    roles: [analyst]
```

With several providers, curral warns at startup, during `curral check`, and
after a successful users reload about entries with no issuer, entries with
an unknown issuer, and domain patterns scoped to a provider that uses a
claim other than `email`.

Domain patterns match a plain e-mail address. Case-insensitive role mapping
keeps non-ASCII letters distinct from ASCII letters.
With several providers configured, a JWT domain pattern also requires
`user_claim: email` and `email_verified: true` in the token.

### Google

```sh
curral serve ... \
  --oidc-issuer https://accounts.google.com \
  --oidc-audience <CLIENT_ID>.apps.googleusercontent.com \
  --oidc-user-claim email
  # optional, Google Workspace accounts: --oidc-hosted-domain example.com
```

- **Client ID:** create an OAuth Client in Google Cloud Console → APIs &
  Services → Credentials.
- **Token:** the client sends the **ID token** (JWT) in
  `Authorization: Bearer ...`. Google access tokens are not JWTs and do not work.
- **Who can log in:** with an "External" consent screen, any Google account
  can obtain a valid token for your client ID (e.g. `ana@gmail.com`). Access
  comes only from `identities`, and `email_verified` is required so that an
  account with an unverified e-mail cannot pose as a mapped address.
- **Local testing:** `gcloud auth print-identity-token` produces an ID token
  whose audience is gcloud's own client ID. Do not use that audience in
  production: every gcloud user would have their tokens accepted.

## Network exposure: TLS and brute force

### TLS

Without TLS, passwords, API keys and tokens travel in clear text, and curral
warns about it at startup. There are two options:

- **Native TLS:** `--tls-cert`/`--tls-key`. `SIGHUP` reloads the certificate
  without dropping connections, and an invalid file keeps the current
  certificate. It also covers the Flight SQL port (`--flight-listen`).
- **Proxy with automatic certificates:** `docker compose --profile tls up`
  starts Caddy on loopback by default, with a local CA for `localhost` and HSTS.
  Setting `CURRAL_DOMAIN` alone keeps ports 80 and 443 on loopback.
  It covers HTTP only: a Flight SQL port needs native TLS or a gRPC-capable
  proxy.

#### Publishing the repository's Compose stack

The example passwords and API key are public. Prepare a separate directory
with your own `users.yaml`, `catalog.r2.yaml`, `policy.rego` and `roles.r2.json`.
Generate fresh password hashes with `curral hash-password` and omit all example
accounts and keys. Compose checks that you specify a directory when overriding
the bind address. It cannot verify the credentials inside.

For a public domain pointing to this host, add these settings to the project's
`.env` alongside the R2 settings, substituting your path and domain.

```dotenv
CURRAL_CONFIG_DIR=/srv/curral/config
CURRAL_DOMAIN=curral.example.com
CURRAL_TLS_BIND=0.0.0.0
```

Run `docker compose --profile tls up -d --build` to apply the settings,
including when upgrading. Caddy now listens on all IPv4 interfaces and needs
ports 80 and 443 reachable for automatic certificates. Before reverting to the
examples, run `docker compose --profile tls down` while these settings are
still in place. Omitting the profile alone can leave Caddy running.

For a standalone deployment with its own Compose file, see
[deploy/README.md](../deploy/README.md).

### Brute force

- **Counting:** authentication failures are counted per IP and per user name.
  The per-user limit catches distributed attacks. Each limiter tracks up to
  100,000 keys. If all slots are locked or reserved, new keys are refused
  until capacity becomes available.
- **Lockout:** past the limit, requests get **429** with `Retry-After`,
  **even with the right credential**. In-flight credentials reserve space in
  both failure budgets and release it on success or cancellation. Requests
  wait for pending checks to settle if those checks use the remaining budget.
  Lockouts are checked again when a request obtains a bcrypt slot.
- **CPU:** bcrypt runs with concurrency capped at the number of CPUs, so a
  flood of wrong passwords cannot exhaust the machine. Credential checks and
  their waiters share a limit of 1,024. Adjust it with `--auth-max-pending`.
  Excess requests receive **429**, and waiting ends when the request is canceled.
- **Tracking:** `auth_blocked` audit events and the metrics
  `curral_auth_lockouts_total{scope}` and `curral_auth_blocked_total{scope}`.
  Refusals use `ip` and `user` for their respective lockout scopes and
  `queue` when the pending credential limit is reached.
- **Trade-off:** the per-user lockout lets someone temporarily lock another
  person's account by getting their password wrong. Tune
  `--auth-user-max-failures`, or set it to 0 to turn it off.

### Real client IP behind a proxy

curral only uses `X-Forwarded-For` when the connection comes from a
`--trusted-proxy`, and reads it right to left, stopping at the first untrusted
IP. The proxy must overwrite the header with the client address it observes,
or append that address as the rightmost entry: one that forwards the client's
header unchanged lets the client choose its own address. Trust
**only the proxy's IP**, never the whole Docker subnet: it includes the
gateway, through which any access to ports published on the host arrives, and
those could then forge the header. The compose file pins Caddy's IP
(`CURRAL_PROXY_IP`) for this reason.

See also: [Configuration](configuration.md) · [API](api.md) · [Authorization](authorization.md) · [Security](security.md) · [Operations](operations.md)
