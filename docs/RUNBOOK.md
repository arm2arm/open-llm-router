# Operations runbook

Practical installation and upgrade commands for Docker Compose and Kubernetes/Helm
are in [INSTALL.md](INSTALL.md). The [Helm chart](../charts/open-llm-router) is the
packaged Kubernetes installation path; Kustomize remains available below.

Everything an operator needs to deploy and run the router. Behaviour in detail is in
[REFERENCE.md](REFERENCE.md); the portal API in [PORTAL_API.md](PORTAL_API.md); metrics and
traces in [OBSERVABILITY.md](OBSERVABILITY.md); the privacy notice in [PRIVACY.md](PRIVACY.md).
For a setup walkthrough and the current administrator capabilities, start with
[ADMIN_GUIDE.md](ADMIN_GUIDE.md). Missing local-login and Admin configuration features
are tracked in [ADMIN_FEATURE_PLAN.md](ADMIN_FEATURE_PLAN.md).

## Deployment

The router is one container image (`olr`, Debian slim with Bash and curl, non-root, port 8080) plus PostgreSQL 17
and an OIDC provider (Keycloak). The image carries no configuration: mount the site's config
file at `/etc/olr/config.yaml` and pass secrets in the environment. A private deployment file
holds the site's values for the keys of [config.example.yaml](../config.example.yaml); it does
not belong in this repository. Run one router instance (see [Known limitations](#known-limitations)).

The standalone [production Compose template](../deploy/compose/pilot.yml), private site
configuration examples, onboarding checks and two-week closure record are in
[PILOT.md](PILOT.md). Use that file for a production realm and real GPU pools; the root
Compose stack includes development Keycloak and mock backends.

Startup bounds database connection and ping to 10 seconds, then applies pending
migrations under a separate five-minute deadline. Each migration logs its start,
finish and duration; migrations commit together, and failures roll back the batch.
The router listens only after the database is ready.
OIDC discovery, token verification initialization and group-sync initialization run separately
and retry after failures; local authentication and API keys remain usable. `/portal/api/auth`
reports SSO availability. `/healthz` is liveness; `/readyz` checks database availability.
Backend checks run asynchronously: the portal, model catalog and management API stay
available with no models or no healthy replicas. Inference returns 503 for an unavailable
model and recovers after health checks succeed. View backend health in Admin or metrics.
A first `SIGTERM` gives streams 30 s (`-shutdown-grace`) to finish.
The router then flushes accounting for up to 5 s, content traces for up to 2 s and
OTLP spans for up to 5 s, in that order. A stalled collector cannot delay the accounting
flush. Compose, Helm and Kustomize allow 60 s before forced termination: more than the
42 s default drain/flush budget, with room for cleanup. If you raise `-shutdown-grace`,
raise the deployment termination budget by the same amount.

### Behind a TLS reverse proxy

Terminate TLS in a reverse proxy and keep the router's port internal. The proxy must stream:

- response buffering **off** (the router also sends `X-Accel-Buffering: no`);
- read/send timeouts **at least** the largest model `timeout_s` (default 900 s);
- request body limit **4 MiB**, the router's own limit;
- HTTP/1.1 to the router, keep-alive on; `/metrics` not exposed publicly, or only with its token;
- per-client connection and request-rate limits on `/v1`, `/portal` and
  `/api/admin/v1`, with a bounded upload timeout;
  the router does not trust `X-Forwarded-For`.

```nginx
# http context
limit_conn_zone $binary_remote_addr zone=olr_clients:10m;
limit_req_zone $binary_remote_addr zone=olr_requests:10m rate=10r/s;
server {
    listen 443 ssl;
    server_name llm.example.org;
    client_max_body_size 4m;
    client_body_timeout 120s;
    limit_conn olr_clients 20;
    limit_conn_status 429;
    limit_req zone=olr_requests burst=20 nodelay;
    limit_req_status 429;
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_read_timeout 960s;
        proxy_send_timeout 960s;
    }
    location = /metrics { deny all; }
}
```

The edge timeout bounds gaps between upload reads; the router additionally applies a
two-minute absolute upload deadline. Disable request buffering so that deadline covers
the client upload. Connection limits also count long streams; tune them and rate limits
for shared NATs and your workload. Configure real client IP restoration only from trusted
load balancers; otherwise limit the connecting address. Limits are per edge instance.

For the F5 NGINX controller, merge the data in
[`deploy/nginx/f5-controller-config.yaml`](../deploy/nginx/f5-controller-config.yaml) into
the ConfigMap referenced by its `-nginx-configmaps` argument, and use the chart
production ingress annotations. ConfigMap keys are documented in the
[F5 controller reference](https://docs.nginx.com/nginx-ingress-controller/configuration/global-configuration/configmap-resource/).
For community ingress-nginx, the base Ingress includes connection/rate limits; merge
[`deploy/nginx/ingress-nginx-controller-config.yaml`](../deploy/nginx/ingress-nginx-controller-config.yaml)
into its controller ConfigMap (this is a controller setting,
not an Ingress annotation). Verify the generated NGINX config before public exposure.

Authentication uses two complementary limits: the trusted edge limits the connecting
source, including rotating invalid credentials; the router hashes each presented API
key or token with SHA-256 and throttles repeated failures for that digest. Never use
raw Authorization or X-Api-Key values as proxy bucket keys or put them in access logs.
Keep the router inaccessible from the Internet except through the edge, and strip or
overwrite forwarding headers there. Neither the credential throttle nor the source
limits above use client-supplied forwarding headers. For a load balancer in front of
NGINX, trust only its explicit address ranges when configuring real-IP restoration.

Each router admits at most **eight** concurrent API credential cache misses, including
requests waiting for a shared API-key refresh. API-key and OIDC verification share that
budget. A full budget fails immediately with **503** and `Retry-After: 1`; cached valid
principals remain usable. Credential SQL uses a separate **four-connection** pool, so
invalid credentials cannot occupy the portal/accounting/readiness pool. Allow those
four connections per router in the database's connection budget, plus its dedicated
invalidation listener and the primary pool configured by `pool_max_conns` in
`OLR_DATABASE_URL`. Authentication writes open a temporary unpooled connection for
the transaction and invalidation acknowledgements; budget for simultaneous portal,
agent and operator mutations too. Portal/accounting/readiness, trace workers,
group-sync locks and settings operations otherwise share the primary pool.
Include backup/restore clients, migration/startup activity, operator SQL/CLI and
other applications using this PostgreSQL server. Reserve at least
`router_processes * (pool_max_conns + 4 + 1) + simultaneous_auth_writes + maintenance_headroom`
connections, then include the other applications' own pools. This is a capacity
budget, not an extra connection limit enforced by the router. These fixed authentication limits require no configuration.

Failed API keys and tokens occupy separate bounded caches of **4,096 SHA-256 digests**
for **five seconds**. Unknown, expired, revoked, disabled and otherwise invalid
credentials receive the same 401; after ten failures for a cached digest, further
attempts receive **429** with `Retry-After: 5`. Retries never extend the fixed expiry.
Database errors and cancelled work are not negatively cached. Admin invalidation
clears API-key denials and invalidates token denials by generation. A new random API
key is usable immediately; if its exact value was previously presented while absent,
the denial expires within five seconds even when invalidation is unavailable.

JWKS fetches have a **ten-second minimum interval per OIDC client** and at most one
active response, including failed fetches. Unknown `kid` values and bad signatures
cannot reset or extend the interval. Cached signing keys continue working during it;
a newly published signing key succeeds on a retry after the interval. A token tried
during the cooldown may additionally retain a five-second negative-cache entry, so
allow up to **15 seconds** and retry after a signing-key rotation. Publish overlapping
signing keys in advance where the IdP supports it. Portal login and API verification
have separate OIDC clients, so API-token floods cannot consume the portal's JWKS slot.
All in-memory budgets/caches are per router; multiply limits by replicas when sizing
the edge and database.

Run `python3 tests/security/check_edge.py` with Docker available to exercise the
NGINX example against rotating credentials and spoofed forwarding headers. This check
also runs in CI. The Go race/integration tests cover work limits, negative-cache
expiry/invalidation, signing-key rotation and portal access while credential SQL is
stalled. Validate equivalent limits against the actual deployed ingress controller.

Set `PORTAL_BASE_URL=https://llm.example.org` (secure cookies are the default and require
HTTPS). In the identity provider, register the confidential client `olr-portal` with redirect URI
`https://llm.example.org/portal/callback`, post-logout redirect `https://llm.example.org/`,
PKCE S256 and a groups mapper. Switching from the dev Keycloak to a production one is
configuration only: `OIDC_ISSUER`, client ID and secret (and remove `OIDC_BACKCHANNEL_URL`).

Uploads acquire both slots before any body read, including unknown-length/chunked uploads.
Excess user uploads receive 429; a full process upload budget returns 503. Both include
`Retry-After: 1`. Slots remain held until normal admission finishes and are released on all
errors and disconnects. The default pre-admission payload ceiling is 128 MiB globally and
16 MiB per user (4 MiB for concurrency one), plus buffer growth, JSON/tracing copies and
runtime overhead. Admitted requests and backend queues need additional memory headroom.
All three upload settings must be positive and require a restart to change. Increase the
body cap only for a measured workload, reducing reader counts to fit the memory budget.

### Configuration reference

The config file is YAML, read strictly: unknown keys, unset `${VAR}` references and invalid
values stop the start with a list of every problem. Limits of 0 are refused. Omitted group
limits mean unlimited; the process upload bounds above always have finite defaults.

| Key | Default | Meaning |
|---|---|---|
| `auth.default_key_lifetime_days` | 90 | default lifetime, at most the site maximum |
| `auth.max_key_lifetime_days` | 90 | maximum lifetime in every issuance path (1–36500) |
| `auth.max_active_keys_per_user` | 10 | active keys per user (1–1000), enforced atomically |
| `limits.timezone` | UTC | IANA zone of daily/monthly quotas and daily totals |
| `limits.max_body_bytes` | 4194304 (4 MiB) | maximum proxied body size; match the edge cap |
| `limits.max_body_readers` | 32 | simultaneous uploads, parsing and normal admission per process |
| `limits.max_body_readers_per_user` | 4 | upload slots shared across keys/classes, further capped by effective class concurrency |
| `retention.usage_days` / `usage_daily_days` / `run_at` | 90 / 400 / `03:00` | how long records and daily totals are kept; when the nightly job runs |
| `oidc.issuer`, `portal_client_id` | — / `olr-portal` | identity provider; leave `oidc` out for local portal authentication and API keys |
| `oidc.groups_claim`, `username_claim` | `groups`, `preferred_username` | claim names |
| `oidc.institution_claim` / `OIDC_INSTITUTION_CLAIM` | empty | optional top-level institution claim; empty tries `institution`, `organization`, `schacHomeOrganization` at portal sign-in |
| `oidc.default_sign_in` | `keycloak` | sign-in option selected by default: `keycloak` or `local` |
| `oidc.group_names` | `leaf` | normalize Keycloak groups as `leaf` or full `path`; use the same mode for sign-in, API tokens and sync |
| `oidc.audience` | — | enables access tokens on `/v1/*` with this `aud` |
| `oidc.sync_client_id`, `sync_interval_s` | `olr-sync`, 900 | group sync (runs when its secret is set) |
| `oidc.sync_max_disable` | 10 | maximum users a sync run may disable; 1–10000 |
| `oidc.required_claim` | — | `{name, value}` a portal login must carry |
| `models.<name>.protocols` | — | `openai`, `anthropic` or both |
| `models.<name>.upstream_model` | the name | model name sent to the backend |
| `models.<name>.context_length` | detected | positive integer up to 2147483647 reported in `/v1/models`; leave it out to report the smallest `max_model_len` the replicas' `/v1/models` catalogs give, or nothing if none does |
| `models.<name>.type` | `chat` | `chat` or `embedding`, reported in `/v1/models` |
| `models.<name>.timeout_s` | — | each wait for response headers and for the first body byte after headers |
| `models.<name>.idle_timeout_s` | 30 | silence allowed between chunks |
| `models.<name>.queue_timeout_s` | 0 | wait for a free replica when all are full |
| `models.<name>.session_affinity` | false | `X-Session-Id` keeps a session on one replica |
| `models.<name>.priority` | — | `{interactive, batch}` sent as vLLM `priority` |
| `models.<name>.pool[]` | — | replicas: `url` (origin), `weight`, `max_inflight`, `health_path` (`/health`), `bearer_token_env` |
| `groups.<name>.models` | — | allowed models, `"*"` for all |
| `groups.<name>.tokens_per_day`, `tokens_per_month`, `rpm`, `tpm` | unlimited | quotas and rates per user |
| `groups.<name>.max_concurrent`, `max_concurrent_batch` | unlimited | calls at once for interactive / batch keys |
| `groups.<name>.strict_quota` | false | reserve `max_tokens` + request size before a call |
| `groups.<name>.priority`, `admin` | 0, false | added to the class priority; portal admin pages |
| `aliases` | — | client model name → configured model |
| `forwarders.header_map`, `unknown_user` | `X-OLR-End-User: username`, `reject` | trusted forwarders |

| Environment variable | Meaning |
|---|---|
| `OLR_CONFIG` | config file path (image: `/etc/olr/config.yaml`) |
| `OLR_DATABASE_URL` | Postgres URL — **secret** |
| `OLR_SETTINGS_ENCRYPTION_KEY` | optional base64 32-byte AES key for stored managed-settings secrets — **secret**; keep stable and back up separately from PostgreSQL |
| `OLR_BOOTSTRAP_ADMIN_PASSWORD_FILE` | owner-only file for one-time protected local administrator bootstrap; preferred over environment password |
| `OLR_BOOTSTRAP_ADMIN_PASSWORD` | alternative bootstrap password — **secret**; configure only one source; ignored once initialized |
| `OIDC_ISSUER`, `OIDC_PORTAL_CLIENT_ID`, `OIDC_GROUPS_CLAIM`, `OIDC_USERNAME_CLAIM` | override the `oidc` keys; an issuer enables SSO; the portal is always mounted. After `olr admin settings import`, the database revision is authoritative and differing values are ignored with an error log |
| `OIDC_PORTAL_CLIENT_SECRET`, `OIDC_SYNC_CLIENT_SECRET` | client secrets — **secret** |
| `OIDC_AUDIENCE`, `OIDC_SYNC_CLIENT_ID`, `OIDC_REQUIRED_CLAIM=name=value` | override the `oidc` keys; empty required claim preserves YAML, `none` removes it; empty audience disables service tokens |
| `OIDC_BACKCHANNEL_URL` | reach the issuer at an internal URL; the issuer stays the public one |
| `PORTAL_BASE_URL`, `PORTAL_COOKIE_SECURE` | public origin; secure cookies (default true) |
| `OLR_METRICS_TOKEN` | bearer token for `/metrics` — **secret**; empty refuses scrapes |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_HEADERS` | OTLP/HTTP traces |
| `OLR_TRACE_USER_ID` | add the user ID to spans (default false) |
| `OLR_BACKEND_ALLOWED_CIDRS` | comma-separated private GPU networks allowed for new Admin endpoints; empty by default (dev Compose: `192.168.0.0/16`) |
| `OLR_BACKEND_TOKEN_ENVS` | comma-separated additional backend-token environment names; supply values and explicit origin bindings below |
| `OLR_BACKEND_TOKEN_ORIGINS` | JSON object mapping backend-token names to allowed HTTP(S) origin arrays, e.g. `{"GPU_TOKEN":["http://gpu:8000"]}`; YAML replicas bind their own credential origins automatically. No binding means no delivery |
| any name in `bearer_token_env` | a backend's API key — **secret** |

### Kubernetes

For new installations, use the [Helm walkthrough](INSTALL.md#kubernetes-with-helm).
Its Ingress is optional and controller annotations are configurable. The older base
and acceptance script below target community ingress-nginx, which
[retired in March 2026](https://kubernetes.io/blog/2026/03/30/kubernetes-v1-36-sneak-peek/);
translate their streaming settings to your maintained ingress controller.

[`deploy/k8s/base`](../deploy/k8s/base) is a kustomize base with the same image and
environment as Compose: a single-replica Deployment (`Recreate`, non-root, read-only root
file system, restricted Pod Security), a Service, and an ingress-nginx Ingress with buffering
off, 960 s read/send timeouts and a 4 MiB body limit. Postgres is external. In the site's
private overlay:

```sh
kubectl -n olr create secret generic olr-secrets \
  --from-literal=OLR_DATABASE_URL='postgres://…' \
  --from-literal=OIDC_PORTAL_CLIENT_SECRET='…' --from-literal=OLR_METRICS_TOKEN='…'
kubectl -n olr create secret tls olr-tls --cert=… --key=…
# overlay: replace config.yaml and router.env, set the host, then
kustomize edit set image olr=registry.example.org/olr:<tag>
kubectl apply -k <overlay>
```

The router migrates the database at startup and restarts until Postgres is reachable; run
`olr migrate` as a Job before upgrades that index or rewrite large `usage` tables.
Both `serve` and `olr migrate` allow up to five minutes for schema changes; plan
longer changes separately and set deployment probe/job deadlines accordingly. Keep `replicas: 1` until counters are shared
(see Known limitations). With another ingress controller or a Gateway, set the equivalent of
buffering off and timeouts of at least `timeout_s`. `/metrics` stays behind its token; scrape it
through the Service.

[`deploy/k8s/test`](../deploy/k8s/test) adds an in-cluster Postgres and the two mock backends.
`tests/k8s/acceptance.sh` deploys it into a disposable kind cluster behind ingress-nginx and
runs the Compose acceptance checks through the Ingress: both SDK suites with cancellation
evidence, the rate-limit checks, a 75-second stream with 3-second gaps, and first byte within a
second (no buffering). Portal login is not part of it: the overlay runs without OIDC.

## Everyday operations

### Manage endpoint revisions

Use [Admin → Endpoint configuration](ADMIN_GUIDE.md#configure-endpoints-in-admin)
for live edits to replicas and model parameters of existing logical models. The
active PostgreSQL revision overrides YAML for that model and survives restart.
Restore an older revision or current file configuration from the UI. Health and
metrics use the active pools; old streams drain without resetting user limits.
Keep one router process: there is no cross-process activation broadcast. Back up
`endpoint_revisions` and `endpoint_active` with the rest of the database.

Network allowlists and secret references are operator-owned. Recreate the process
after changing allowed CIDRs, adding a token reference or rotating its environment
value. File-defined destinations and token references remain trusted. Never use
unrelated database/OIDC secrets as backend credentials. Model names, aliases,
group policies, OIDC and other file settings still require recreation.

### Bootstrap, rotate or recover the protected local administrator

Follow [the administrator guide](ADMIN_GUIDE.md#bootstrap-the-protected-local-administrator)
for private secret files and the initial change. `olr admin bootstrap` runs without
Keycloak; `olr serve` also bootstraps when a secret source is configured. There is
no default password. An initialized account ignores bootstrap inputs, including
missing retired files, and preserves its UUID and password on restart/upgrade.

```sh
olr admin bootstrap -password-file /private/secrets/olr-bootstrap
olr admin password change -user USER_UUID \
  -current-password-file /private/secrets/olr-current \
  -password-file /private/secrets/olr-new
```

The first change is required before session/API-key access. Later rotations use
the same command and revoke existing sessions; they require the current password.

If the password is lost, reset it with only database access; Keycloak may be down.
The new password is temporary and must be replaced at the next local login. The
old password, every session and every API key of the account stop working; the
UUID and admin authority are kept. Bootstrap inputs are never read. Each attempt
writes a JSON `admin audit` line to stderr. Details, outputs and retry behaviour
are in [the guide](ADMIN_GUIDE.md#recover-the-protected-local-administrator).

```sh
olr admin recover -password-file /private/secrets/olr-recovery
docker compose exec -T router olr admin recover -password-stdin < /private/secrets/olr-recovery
kubectl -n olr exec -i deployment/olr-open-llm-router -- \
  olr admin recover -password-stdin < /private/secrets/olr-recovery
```

Changing the bootstrap secret after initialization has no effect; retire it after
the first change and use recovery if it was exposed before then. Local JSON login/password/logout
handlers work without Keycloak; [the guide](ADMIN_GUIDE.md#use-local-authentication-without-keycloak)
shows their use. Browser local sign-in is at `/portal/login/local`; the first login
requires a replacement password, and later rotation is under **Account**. The
reserved local administrator cannot be deleted, disabled, demoted or
converted to an SSO identity through ordinary application/SQL operations.

### Recover during a local-login throttle attack

Anonymous clients can fill the local-login username (10/minute), socket-address
(20/minute) and global (60/minute) budgets. A browser that has signed in locally
before keeps an HttpOnly `olr_device` cookie with its own ten-attempt budget;
anonymous attempts cannot fill that budget or its storage, or occupy both
password-work slots. The cookie is not a login credential: the current password
is still required. It lasts 30 days and survives sign-out/password rotation.

For a new browser or a lost device, use database-authorized recovery to create a
private header file as well as resetting the password. The file must not exist;
the command creates it with mode 0600 and never prints its contents. Run this on
the server/container where the database URL is available, using a private writable
path. The feature requires migration 0019 from this release.

```sh
olr admin recover -password-file /private/secrets/olr-recovery \
  -device-header-file /private/secrets/olr-recovery.headers
curl --fail-with-body \
  --header @/private/secrets/olr-recovery.headers \
  --header 'Content-Type: application/json' \
  --header 'Origin: https://llm.example.org' \
  --cookie-jar /private/secrets/olr-session.jar \
  --data-binary @/private/secrets/olr-login.json \
  https://llm.example.org/portal/login/local
```

Replace the origin/URL with the configured portal origin. Prepare the login JSON
in a private file with `username: admin` and the temporary `password`. The response
still requires the normal password change: send private JSON containing
`current_password` and `new_password` to `/portal/password` using the cookie jar,
then sign in with the replacement password. Follow the
[local cookie-jar workflow](ADMIN_GUIDE.md#use-local-authentication-without-keycloak).
Delete the private header and request files when finished. This does not clear or
weaken anonymous throttles; the attack can continue without blocking the recovery
device's budget. Protect these files even though the header alone cannot sign in.
If header creation fails after the password was reset, retry with the pending
temporary password and a new output file; recovery remains idempotent.

At the trusted edge, limit the exact `POST /portal/login/local` route per real
client, for example an NGINX `limit_req_zone $binary_remote_addr` at `5r/m` with
`burst=5 nodelay` on `location = /portal/login/local`. Configure the proxy's trusted
real-IP handling before using that address. Preserve the portal proxy headers
and TLS configuration from the main location. This is additional protection:
clients sharing a NAT may share an edge budget, and a server/DB-authorized
operator should retain a private administrative path through the ingress.

### Manage ordinary local users

Use **Admin → Create local user** for a password-enabled account and assign existing
configured groups. New users must replace their temporary password at first login.
Under **Manage**, edit local memberships, inspect effective models/limits and key
metadata, revoke individual keys, disable/re-enable, or reset the local password.
Resetting permanently revokes every key and ends all sessions; membership changes
end sessions and update existing keys' access. Disabling deletes sessions and blocks
keys; re-enabling requires fresh browser login but restores unrevoked keys.
Keycloak passwords/memberships remain IdP-managed. These actions cannot reset or
reassign the protected administrator. See the
[administrator guide](ADMIN_GUIDE.md#manage-local-users-in-admin) for the full workflow.

### Check a config file

```sh
olr config check -config /etc/olr/config.yaml   # or $OLR_CONFIG
docker compose exec -T router olr config check
```

It runs the router's strict parser (unknown keys, missing `${VAR}`/`bearer_token_env`
variables, invalid values) without starting, migrating or using the database or
network, and prints `{"valid":true,…}` or the problems with exit status 1.

### Add a model or a replica

Edit the config file — a new entry under `models` or a new `pool` replica with its `weight`
(relative throughput) and `max_inflight` — then restart the router. Restarts are graceful;
clients of streams still running after the grace period see an aborted stream. A replica is
used once it passes a successful health check; two failed checks mark it unhealthy.
Give access with `groups.<name>.models`, and add
aliases for the names clients send by default.

### Disable a user, revoke keys

```sh
olr admin user list -match alice
olr admin user disable -id <uuid>         # keys, sessions and forwarded calls stop at once
olr admin key list -user <uuid>
olr admin key revoke -id <key uuid>
```

The portal's **Admin** page can disable or re-enable users; operator key revocation
uses the CLI. Every router clears its API-key cache before the command returns.
Cached OIDC access-token principals are refused on their next request too.
A user disabled in Keycloak is disabled here by the group sync. Users can revoke their own keys.

### Change one user's limits

`olr admin override set -user <uuid> -field tokens_per_day -value 5000000 -reason "thesis"`
(`-value unlimited` lifts a limit), `override clear` and `override list`, or the **Admin** page.
Changes apply at the user's next request, for API keys and OIDC access tokens alike.

### Respond to a leaked inference or administration key

Do not paste a full key into a shell command, SQL transcript, issue or chat.
Using a trusted operator database connection, identify its owner by the stored
prefix: the first 12 characters for an inference key, or the first 18 for an
`olr-admin-` administration key. Enter only that prefix at the `psql` prompt:

```sh
python3 deploy/postgres/run_libpq.py psql
```

```sql
\prompt 'Key prefix only: ' olr_key_prefix
SELECT k.id AS key_id, k.user_id AS owner_id, k.prefix, u.issuer, u.sub, k.revoked, k.expires
FROM api_keys k JOIN users u ON u.id=k.user_id WHERE k.prefix=:'olr_key_prefix';
SELECT k.id AS key_id, k.owner_id, k.prefix, u.issuer, u.sub, k.revoked, k.expires
FROM admin_api_keys k JOIN users u ON u.id=k.owner_id WHERE k.prefix=:'olr_key_prefix';
```

A prefix is not guaranteed unique: inspect every candidate with the account owner
and issuance history, and revoke all plausible compromised candidates if needed.
For inference keys use `olr admin key revoke -id KEY_UUID`; list the owner's other
keys with `olr admin key list -user OWNER_UUID`. For administration keys, the owner
can revoke the key in Admin's agent-key controls or through the scoped revoke
operation; revocation includes descendants. If the owner cannot be trusted,
disable the ordinary account with `olr admin user disable -id OWNER_UUID`, which
also removes its administration access. The protected administrator cannot be
disabled; use operator recovery to revoke its keys/sessions and rotate its
password. Avoid direct SQL mutations that bypass invalidation and history.

Record revocations and affected UUIDs in the restricted incident record outside
the router database, inspect usage/history for unauthorized activity, and rotate
other exposed credentials. Re-enabling an ordinary account does not revive revoked
administration keys, but unrevoked inference keys can work again; revoke them
before re-enabling. Check all replicas and retain the record for later restores.

### Rotate secrets

| Secret | How |
|---|---|
| Postgres password | `ALTER ROLE olr PASSWORD '…'`, update `OLR_DATABASE_URL`, recreate the Compose container |
| `OIDC_PORTAL_CLIENT_SECRET`, `OIDC_SYNC_CLIENT_SECRET` | regenerate in Keycloak, update the environment, recreate the Compose container; logins in progress must start again, sessions stay. With managed settings, keep the old environment value while storing the new value with `olr admin settings draft -secret`; activate first, then remove the old environment value and recreate |
| `OLR_SETTINGS_ENCRYPTION_KEY` | use the coordinated maintenance procedure below; changing only this key makes earlier ciphertext unreadable |
| `OLR_METRICS_TOKEN` | set the new token in the router and in Prometheus's credentials file, recreate/restart the affected services so they read it |
| backend tokens (`bearer_token_env`) | configure the backend to accept old and new, update the router environment, recreate the Compose container, drop the old one |
| API keys | users create a new key and revoke the old one; keys expire after `auth.default_key_lifetime_days` |
| Local administrator password | `olr admin password change` with private current/new files; retire the bootstrap source after first change; if lost, `olr admin recover` |

### Rotate the settings encryption key

The cipher accepts one key, with no previous-key fallback. Secret rows and
revision documents are append-only; changing `OLR_SETTINGS_ENCRYPTION_KEY` does
not re-encrypt them. Old revisions remain readable only with their original key
and cannot be rollback targets under the new key. Retain old keys separately
from database backups when historical recovery is required.

1. Verify protected local administrator recovery, take a database backup, and
   export each managed domain's active document using `olr admin settings show`
   while the old key works. Obtain the plaintext of **every** stored client and
   backend secret from your secret manager; a masked reference is insufficient.
   Keep private secret files owner-only. Environment references are unaffected.
2. Schedule maintenance and stop router replicas. Configure the new base64
   32-byte key in every router and in the operator CLI environment. Never run
   processes with different keys against an active stored-secret revision.
3. For each managed domain containing stored secrets, use the exported document
   with `olr admin settings draft -domain DOMAIN -document FILE -expect-version N`
   and repeated `-secret NAME=PRIVATE_FILE` options to replace **all** stored
   references. Use the setting names shown in that revision's `secrets` list.
   Activate the valid new draft with the CLI using its new version and revision
   IDs. The CLI can recover this state without starting the portal or SSO.
4. Start all replicas with the new key. Verify local sign-in, SSO, synchronization
   and backend calls. Treat the new revisions as the rollback baseline; an old
   stored-secret revision requires its old key and a coordinated recovery.

If the old encryption key may have leaked, regenerate the actual portal, sync
and backend credentials at their providers as well, then store those new values
in step 3. Rotating only the encryption key does not revoke plaintext already
exposed: the old ciphertext remains in immutable rows and backups and can still
be decrypted with the leaked key. Expire backups under the site's retention
policy. Do not delete or rewrite history triggers to rotate a key.

### Backups and restore

The database holds users, API-key/password hashes, sessions, overrides and usage.
API keys cannot be recovered. Upgrading for OLR-SEC-04 drops historical ciphertext;
retire legacy API-key encryption secrets and expire old backups per site policy.
Protect dumps as secrets and back it up daily:

```sh
umask 077
# The wrapper reads OLR_DATABASE_URL, removes pgx-only pool_* options and
# preserves TLS parameters and passes the password through PGPASSWORD.
python3 deploy/postgres/run_libpq.py pg_dump --format=custom --file="olr-$(date +%F).dump"
# Stop all router processes and isolate the target before restoring:
python3 deploy/postgres/run_libpq.py pg_restore --clean --if-exists olr-YYYY-MM-DD.dump
```

`pg_restore` needs database mode; the wrapper supplies its sanitized connection
URL through an injected `--dbname` option. Do not pass a second database option.
Use the same wrapper for upgrade backups. Set `OLR_DATABASE_URL` to the isolated
restore target before running it; the URL may include `pool_max_conns` and other
pgx pool options. The wrapper strips those while keeping libpq TLS settings and
the database password out of command arguments.

Restoring an older backup **undoes subsequent key revocations, user disablements,
erasures, override reductions and administration-key revocations**, along with
later audit events and settings activations. A compromised key may work again.
Keep backup retention within the site's erasure/usage policy and maintain a
restricted external record of security actions independent of these backups.

Schedule `olr admin history -from START_RFC3339 -to END_RFC3339 -limit 200` exports
to encrypted, access-controlled storage outside this database. Fix the time window,
follow each returned `next_before` with `-before` until it is null, and retain every
page. Alert if exports fail. Record emergency revocations and disablements in the
incident system too, so a failure before the next export does not lose the action.

Before reopening traffic after restore:

1. Keep routers stopped and validate the restored schema, image compatibility,
   protected-admin UUID, local login and active settings in an isolated instance.
2. Compare the restore timestamp to the external history/incident record. Reapply
   all later revocations (including administration keys), disablements, erasures,
   override reductions and required policy changes through supported admin tools.
3. Rotate compromised credentials, including any restored local password or
   backend/SSO secret exposed during the incident; invalidate restored sessions
   and keys. If the restored protected password is unknown, run operator recovery.
4. Verify denied credentials remain denied, check database readiness and backend
   inference separately, then reopen traffic and resume history exports.

Managed settings (revisions, activations, encrypted secrets and the audit history)
are in the same database. A restore returns them to the backup's active revision;
stored secrets open only with the matching `OLR_SETTINGS_ENCRYPTION_KEY`. Without
it, routers start with SSO off and local login available.

A restore also returns the protected administrator's password, sessions and keys to
their state at backup time. If that password is unknown, run `olr admin recover`
after the restore.

Migration 0004 adds the credential table and protected-account constraints;
0005 adds credential revisions, scoped local sessions and login throttling. Back
up before upgrading. Downgrading to a binary that predates these invariants is
unsupported; restore a matching pre-upgrade backup if rollback is necessary.

### Connect Prometheus and a tracing backend

Set `OLR_METRICS_TOKEN` and scrape `/metrics` with it; set `OTEL_EXPORTER_OTLP_ENDPOINT` to a
collector or Jaeger (OTLP/HTTP). Scrape configuration, metric names, the Grafana dashboard and
span attributes are in [OBSERVABILITY.md](OBSERVABILITY.md); `make observability-up` shows the
whole setup locally.

### Log retention

The router logs one JSON line per request to stdout: request ID, user ID, 12-character key
prefix, model, replica, status, tokens and timing, never content. Keep these logs no longer
than the site's declared retention (normally no longer than `retention.usage_days`).
Docker `max-size`/`max-file` rotate by size and do **not** bound the age of low-volume
logs. Use age-based deletion in the shipping system (for example Loki's retention
compactor or an Elasticsearch ILM delete phase), or a managed host log policy with
an explicit maximum age. Include exported files and backups in that policy.

## Limits and their errors

Calls pass, in order: authentication, model allow-list, concurrency (`max_concurrent` or
`max_concurrent_batch` for the key's class), `rpm`, `tpm`, `tokens_per_day`, `tokens_per_month`.
A refused call gets **429** with `Retry-After` (seconds) and the protocol's error shape:

```json
{"error":{"code":"rate_limit_error","type":"rate_limit_error","param":null,"limit":"tpm",
           "message":"tpm exceeded; retry at 2026-11-11T12:00:21Z","reset_at":"2026-11-11T12:00:21.4Z"}}
```

OpenAI `error.code` is a string matching `error.type`; HTTP status remains in the status line.
Anthropic clients get `{"type":"error","error":{…}}` without `code` or `param`. `limit` names the gate;
`reset_at` is when it opens again (for concurrency an estimate of one second). Other answers:
401 bad or missing credentials; 403 model not allowed, or unknown/disabled forwarded user;
400 malformed body or, with `strict_quota`, a call without `max_tokens`; 408 a body not sent
within two minutes; 413 a body over the configured limit (4 MiB by default); 503 the body-reader
budget is full, no replica is free after `queue_timeout_s`, or the database is unreachable.
A backend connection failure returns 502; an upstream timeout before response bytes returns
504 `timeout_error`. After headers arrive, the first body byte has a separate `timeout_s`
budget; exceeding it does not cool the replica or replay the prompt. Subsequent silence is
bounded by `idle_timeout_s` and aborts an already started response. A successful SSE response
ending without its protocol terminator or an error event also aborts, so clients see a read
error and usage records `aborted`.

Backend inference 5xx responses pass through without cooldown or retry, even when the health
probe succeeds. A healthy endpoint badge means probe health, not successful inference.
Detect a broken model runner with `sum by (model, replica)
(rate(olr_requests_total{status_class="5xx"}[5m]))`; inspect the backend logs and model runner,
and remove or repair a replica that keeps failing inference. This is especially relevant to
Ollama's `/` health path, which can return a static banner while inference is broken.
Users see their own limits and use in the portal and at `/v1/me/usage`.

## Known limitations

- Use one router process. Concurrency, RPM/TPM counters, daily/monthly token-quota
  admission and reservations, queues and session affinity are process-local.
  With N processes the effective per-user allowance can reach N times the configured
  quota/limit. Persisted usage reporting does not make admission distributed.
- Managed endpoints, logical models/aliases, group policies and authentication
  settings can activate live on one router. File/environment-only changes require
  recreation. Runtime activation does not coordinate multiple router processes.
- Quotas use backend-reported token counts when available. A stream that ends without output usage is counted
  by its content events, a lower bound. Without `strict_quota`, calls already admitted can
  overshoot a quota.
- A call refused by `tpm` or a quota still counts against `rpm`.
- OpenAI streaming calls without an input count use a conservative input charge of
  one token per serialized forwarded request byte, including framing and router
  rewrites. This covers disconnects during prefill/generation, timeouts and streams
  that finish without usage. It may exceed actual tokenizer counts. Reported input
  counts (including zero) take precedence; local rejections and upstream HTTP
  errors do not receive this estimate. The identical charge reaches usage records,
  daily totals, quota and TPM, so canceling before the usage event cannot avoid the
  prompt charge. Ensure compatible backends honor `include_usage` for exact counts.
- Anthropic input includes uncached, cache-read and cache-creation tokens. Final
  delta components replace earlier components; output-only deltas retain input.
- Responses uses `input_tokens`/`output_tokens` in JSON or the terminal Responses
  SSE event. No `include_usage` option is injected. It shares the interrupted
  stream input estimate and output-event fallback. Configure Open WebUI with
  API Type **Responses**, OLR's `/v1` base URL and stateless mode; each selected
  backend must natively serve `/v1/responses`. Keep
  `ENABLE_RESPONSES_API_STATEFUL=false` (Open WebUI's default). A backend 404 on
  this path means that backend needs Responses support; changing OLR's protocol
  flag does not translate it. Stored/background/conversation requests receive a
  clear 400 until the router can own and account for their lifecycle.
- Per-request records are one table; monthly partitions are not used (see Usage retention).
- Exported traces and shipped logs are outside the router's erasure and retention.
- Users are re-enabled by an operator only, never by the group sync.


## Erase a user on request

For an access request or before an authorized erasure, export a private snapshot
on an operator host with `OLR_DATABASE_URL` configured:

```sh
olr admin user export -id <uuid> -output ./user-export.json
```

The destination must be new; the CLI creates it with mode 0600, refuses overwrites
and removes an incomplete file on failure. For a container-only installation,
stream to a private new host file:

```sh
(
  umask 077
  set -C
  docker compose exec -T router olr admin user export -id <uuid> > ./user-export.json
)
```

Check the exit status and remove a partial stdout export on failure. Transfer
it only through the approved data-access process and remove working copies.
The command uses a consistent read-only database snapshot and streams rows without a record
count cap. It includes identity, credential metadata (never credential hashes,
passwords or session/device tokens), overrides, attributed per-request records,
daily totals, personal traces with current default sanitization and related
administration events. A trusted forwarder's calls appear in the named end user's
export; the forwarder owner's export includes only their direct calls. Expired or
erased data cannot be recovered by export. Administration recipients and content
exports require the site's privacy procedures.

Disabled accounts are retained until an operator erases them, including after
departure or IdP removal. Review the site's chosen age threshold explicitly:

```sh
docker compose exec -T router olr admin user list -disabled -older-than 2160h
```

This lists accounts disabled for more than 90 days, including `disabled_at`; it
does not delete them. Review the IDs, then use the individual delete command below.
Repeated disabling preserves the original age; re-enabling clears it. Pre-0028
disabled accounts begin aging at upgrade because their actual disable date is
unknown. Changing groups or disabling alone does not start automatic erasure.

Find the user, then delete them. Deletion removes the account with its inference
and administration keys (active, revoked or expired), delegated descendants, their
preview rows, sessions, per-request records (including calls a trusted forwarder
made for the user) and daily totals
in one transaction, clears the API-key caches of every router before returning, and cannot
be undone. Unrelated owners' credentials remain. Administration audit events
remain under the site's audit retention policy:

```sh
docker compose exec -T router olr admin user list -match alice
docker compose exec -T router olr admin user delete -id <uuid>
```

If this account owned a trusted-forwarder key, calls it made **for other users** remain
in those users' history and usage totals. Their deleted key and service-owner references
become null. Deleting an end user still removes all calls attributed to them, including
forwarded calls. A call finishing after key deletion retains its usage without the key;
a call finishing after end-user erasure does not recreate erased records.

A user who signs in again afterwards gets a new, empty account. To block access instead, use
`olr admin user disable -id <uuid>`. Request log lines and exported spans are outside the
database; see [PRIVACY.md](PRIVACY.md).

## Queueing, session affinity and priority

Per model:

- `queue_timeout_s`: when every replica is at `max_inflight`, a call waits up to this long for
  a free slot instead of getting 503 at once. Waiting calls are served in priority order, first
  come first served within a priority; a call that does not get a slot in time gets
  503 with `Retry-After: 1`. `olr_queue_waiting{model}` shows the queue. Keep it well below the
  reverse proxy's read timeout.
- `session_affinity: true`: calls with the same `X-Session-Id` header go to the same replica
  (weighted rendezvous hashing) while it is healthy and below `max_inflight`, so the backend's
  prefix cache is reused; otherwise they go to the least-loaded replica. IDs over 256 bytes
  return 400. The HTTP server limits request headers to 64 KiB. Session assignments may change
  once on upgrading to the bounded digest implementation, then remain stable across replica removal.
- `priority: {interactive: 0, batch: 10}`: the router sets the request field `priority` to the
  key class's value plus the caller's group `priority` (the lowest of their groups), replacing
  any value the client sent. Start vLLM with `--scheduling-policy priority`; lower values are
  scheduled first. Verified on vLLM 0.33.0 for `/v1/chat/completions` and `/v1/messages`. Without
  this setting the field passes through unchanged.

The router's own queue orders calls the same way — interactive before batch — with or without
`priority`; batch keys rank 10 after interactive ones by default.

## Federated login and the required claim

Federated login (an institutional IdP, eduGAIN or a community AAI) is Keycloak configuration:
add the upstream as an identity provider of the realm and map its attributes. The router keeps
trusting only Keycloak. The dev stack simulates this with a second realm, `upstream-idp`
(users `fed-member` and `fed-guest`, passwords `<user>-dev-only`), brokered into `olr-dev`:

- an attribute importer stores the upstream `affiliation` claim on the `olr-dev` user;
- an *advanced claim to group* mapper puts `affiliation = member@example.org` into `students`;
- the `olr-portal` client emits `affiliation` in the ID token.

As defence in depth the router refuses portal logins whose ID token lacks a claim:
`OIDC_REQUIRED_CLAIM=affiliation=member@example.org` (or `oidc.required_claim: {name, value}`).
A string claim must equal the value; an array must contain it. A refused login gets 403 and
creates no router user. Compose sets this default; the local dev users carry the affiliation.
`make brokered-check` signs in `fed-member` through the broker, creates and uses a key, and
checks that `fed-guest` is refused.

## Service tokens and group sync (Keycloak)

**Access tokens on `/v1/*`.** With `oidc.audience` (`OIDC_AUDIENCE`, e.g. `olr-api`) set, a
bearer that is not an API key is checked as an access token of the issuer: signature against
the JWKS (refetched when a token names an unknown key), `iss`, `aud` containing the audience,
`exp`. The token's subject becomes a router user (issuer + `sub`) with the token's groups, so
quotas and usage apply as for any user. A service obtains tokens with client credentials:

```sh
curl -s "$OIDC_ISSUER/protocol/openid-connect/token" -d grant_type=client_credentials \
  -d client_id=olr-service -d client_secret=... | jq -r .access_token
```

In Keycloak create a client `olr-api` (no flows; it is only the audience) and give each service
client an *audience* mapper that adds `olr-api` to access tokens, plus the groups mapper. The
dev realm has `olr-service` as an example. A user disabled in the router is refused within a
minute (verified tokens are cached for at most a minute).

Access tokens require `iss`, `sub`, the configured `aud`, `exp` and a valid
signature. `iat` establishes whether present membership claims are newer than
stored identity state; absent `iat` cannot restore removed grants. Configure
`preferred_username`, `email`, `email_verified` and the configured groups claim
for complete identity updates. Omitted attributes retain the existing user's
stored values, including memberships and API-key access; explicit `groups: []`
removes memberships. A new subject without groups starts with no group access.
Use group sync or complete fresh claims to propagate removals; omitting a claim
is not a revocation signal. A changed email needs its own verification claim.
OIDC discovery, signing-key and token responses are limited to **1 MiB** each,
including chunked and decompressed bodies; oversized responses fail authentication
without buffering the complete download.

**Group sync.** A confidential client `olr-sync` with *service accounts* enabled, the
`realm-management` role `view-users`, and on Keycloak 26.8 or later the `kc-admin-api`
client scope (its tokens must carry the admin-API audience). Set its secret in
`OIDC_SYNC_CLIENT_SECRET`. At startup and every `oidc.sync_interval_s` (default 900) one
router checks every enabled user of the issuer: removed or disabled in Keycloak → disabled here
with their keys and sessions; changed groups → stored, effective for existing keys at once.
Users are not re-enabled automatically: use `olr admin user list` and the portal's admin page,
or `PUT /portal/api/admin/users/{id}/enabled`. Each run logs `msg="group sync"` with counts, or
`group sync failed`.

For an immediate run, choose **Admin → Users & groups → Sync now** (also available
beside the effective sync interval in **Admin → Keycloak**). It uses the existing
job and running configuration, reports progress counts, and refreshes the user and
group views. It does not import realm users or create OLR group policies. The button
is disabled when no sync client and secret are configured.

A working admin user-list route is required before checking individuals. A
realm-wide 404, bad service-account authorization or transport outage changes no
accounts. Remote state is staged before writes; if more than
`oidc.sync_max_disable` users would be disabled, **no accounts change**, including
group updates. Investigate the provider and routing first, then temporarily raise
the limit for a confirmed bulk departure. The SSO editor exposes the same limit.
An individual user's failed lookup is counted and does not prevent other users'
updates. Logs include `checked`, `updated`, `disabled`, `failed`, `remaining` and
a safe error cause. Deadline-limited scans reserve time to apply completed reads
and resume after the last attempted user on the next run; this cursor is local
to the running syncer and resets on restart.

The same read-only account lets an administration key with `user_keys:issue`
record a user who has never signed in before issuing them an inference key: it
reads that one user's username, email, groups and enabled state. Without the
account, issuance works only for users who have signed in. See
[Issue inference keys for SSO users](AGENT_ADMINISTRATION.md#issue-inference-keys-for-sso-users).

## Open WebUI and other trusted forwarders

An application that serves many users with one key can attribute each call to its user:

1. Create a service user and a forwarder key:
   `olr admin user add -username open-webui -groups staff`, then
   `olr admin key create -user <uuid> -label open-webui -trusted-forwarder`.
2. Map the header the application sends, in the config file:
   `forwarders: {header_map: {X-OpenWebUI-User-Email: email}, unknown_user: reject}`.
   `X-OLR-End-User` maps to a username by default.
3. In Open WebUI set `ENABLE_FORWARD_USER_INFO_HEADERS=true` and add the router as an OpenAI
   connection (`<router>/v1`) with the forwarder key.

Header names are case-insensitive. Configure each header once: mappings such as `X-User`
and `x-user` in the same file are rejected, with both keys named in the diagnostic.
A single explicit mapping may override the built-in `X-OLR-End-User: username` default.

Each call with the header is authorized against the end user's groups, counts against their
limits and quotas, and is recorded with `usage.forwarded_for` set to them, so it appears in
their portal and they can delete it. Users must exist in the router — they have signed in to
the portal once, or were added with `olr admin user add` — and the mapped value must identify
exactly one eligible account across all local and SSO issuers. The account must be
enabled and have no pending password change. Disabled and
password-change-pending accounts do not make an enabled match ambiguous. No match or several
enabled matches is refused with 403 (`unknown_user: reject`) or served as the forwarder's
own (`forwarder_policy`). If all matches are disabled, awaiting a password change, or
ineligible because their email is unverified, the request is always refused. The mapped headers are removed
before the call reaches a backend, and ignored from keys without the flag.

For `email` mapping, an SSO ID token or API access token must explicitly assert
`email_verified: true`; a missing or false claim is insufficient. The address remains
visible in the profile, but an unverified SSO match cannot receive forwarded calls or
make a verified match ambiguous. Local addresses assigned by an operator are trusted.
Email comparison ignores case; username comparison is exact. Two eligible local/SSO
accounts sharing a username or email are ambiguous, even if they represent the same
person. Prefer an `id` mapping when the application can send the router user's UUID.

Existing SSO records start unverified after this upgrade. Their users must sign in again
with a verified address, or use a newly issued verified access token, before email-based
forwarding can select them. Username and ID mapping continue to work without this claim.

The protected local administrator cannot be named as a forwarded end user by username,
email or ID. Such a request returns 403 under either `unknown_user` policy, including when
another identity header names an unknown user. The administrator's own API keys continue to
work normally. Forwarder fallback never overrides an explicit protected or disabled match.

## Usage retention

The router deletes per-request records older than `retention.usage_days` (default 90) and
daily totals older than `retention.usage_daily_days` (default 400, at least 62 so that quotas
keep the current month) once at startup and every night at `retention.run_at` in
`limits.timezone`. Deletion runs in batches of 10,000 rows; with several routers, one deletes
while the others skip. Each run logs `msg=retention` with the number of deleted rows, or
`retention job failed`. To run it by hand:

```sh
docker compose exec -T router olr admin retention run   # prints {"usage":N,"usage_daily":M}
```

`usage` is one table indexed by time. Monthly partitions are not needed at pilot volume
(roughly 3 GB with indexes per 10 million requests); they can be added by a later migration if the table
grows too large to prune by index.

## Database migrations

Migrations in `internal/db/migrations` run at startup inside one transaction under an advisory
lock, so concurrent routers are safe and a failed migration changes nothing. `olr migrate`
applies them and prints the schema version, for a job that runs before the routers start.
Take a backup before upgrading; a router refuses a database with a newer schema, so roll back
by restoring the backup together with the previous image.

## Streaming load test

`cmd/olr-loadtest` compares identical synthetic streaming workloads directly against
the backends and through the router, separately for OpenAI and Anthropic. It also
checks cancellation, accounting and idle runtime state.

### Reproduce with Compose

Docker Compose is the only host dependency:

```sh
make loadtest > loadtest.json
```

The script creates a unique `olr-loadtest-<uid>-<pid>` project with a private network,
a disposable Postgres database, two mocks, a router and the load generator. It
creates a dedicated user and key, then removes that project and its data on exit.
There are no published ports. An existing development stack remains running.
Public test credentials apply only to this isolated stack. Secrets are passed in
environment variables and are absent from reports and command-line arguments.

The benchmark config is [loadtest.config.yaml](../deploy/compose/loadtest.config.yaml),
separate from the pilot's much smaller limits. Replica weights are 2:1, with 5 ms
and 10 ms token delays. Each replica has 8,192 slots; the user has 16,384 concurrency
slots and no RPM or token quota. These capacities let the experiment reach the
router's runtime/accounting limit instead of the pilot's admission limits.

The router and generator each have a four-CPU quota and 1 GiB memory limit; each
mock and Postgres have two CPUs and 512 MiB. The script reduces CPU quotas on hosts
with fewer CPUs. `OLR_LOADTEST_CPUS` and `OLR_LOADTEST_AUX_CPUS` can select a smaller
budget; record the values with any published result. Run on an otherwise quiet
machine. Shared CI or Docker Desktop scheduling can affect timing.

The JSON report includes per-protocol/per-run measurements, error categories,
intentional disconnect counts, replica distribution, CPU cores used, peak
RSS/heap/goroutines, and idle snapshots. A nonzero exit status means a check failed
or the experiment could not complete. Successful HTTP responses alone do not prove
that accounting or cancellation worked.

### Measurement and checks

- Both paths are warmed at full concurrency before measurement. A synchronized
  worker pool maintains up to `-concurrency` active clients until `-requests` finish.
  The direct path uses the configured weights and least-outstanding selection;
  direct and router order alternates across runs.
- Time to first token stops at the first nonempty content delta, excluding role
  and message-start events. `AddedP95TTFTMS` is `p95(router) - p95(direct)`, the
  difference of two distributions, not a paired per-request measurement. Its
  default budget is below 5 ms.
- Per-stream tokens/s is `(output_tokens - 1) / (last_content - first_content)`;
  aggregate tokens/s is completed output tokens divided by batch wall time.
  Both the median per-stream ratio and aggregate router/direct ratio must be at
  least 0.98. A terminal event and token usage are required; truncated responses,
  SSE error events, non-SSE responses and HTTP failures are errors.
- A separate batch disconnects 10% of clients after four content deltas. These
  calls are excluded from performance statistics. Mock cancellation counters
  must increase by at least the number of intentional disconnects.
- Replica gauges, mock in-flight counters and `/v1/me/usage.in_flight` must return
  to zero after each run. The tool waits for asynchronous persistence and verifies
  one `usage` row per router request for the dedicated key, including warm-ups and
  disconnects. No writer failures or drops are allowed.
- Client keep-alives are closed before idle snapshots. The initial warmed state
  is recorded separately from the post-run snapshots, because the upstream idle
  connection pool can still grow during the first measured run. Across three
  post-run quiet windows, the spread of `IdleGoroutinesMin` is at most four
  (health checks and scrapes). Metrics requests are serialized, and each window
  uses its minimum goroutine count after all requests and accounting have drained
  to exclude transient observation work. Persistent goroutines remain counted;
  `Goroutines` also retains the final point sample.
  Across three runs, heap spread must be no more than the larger of 32 MiB or 25%; RSS
  spread no more than 64 MiB or 25%. Raw values remain visible: finite-run bounds
  detect regressions, not every possible leak.

Defaults are 256 clients, 128 output tokens, twice as many requests as clients,
three runs and two seconds of quiet time before each idle snapshot. For longer
generations and one simultaneous wave per batch:

```sh
make loadtest LOADTEST_ARGS='-requests 256 -tokens 256' > loadtest-long.json
```

CI runs the same 256-client functional, accounting and leak checks with 32 tokens
and `-check-performance=false`. It preserves the JSON artifact, including measured
performance. Shared-runner timing is recorded without making it a pass/fail gate;
all functional checks remain enforced.

### Find the capacity boundary

Raise concurrency and remove the mock's generation delay, keeping resource quotas
fixed. Disconnections are tested in the paced run; disable them for this maximum
token-rate experiment because a mock may finish before a client can disconnect.

```sh
for n in 64 128 256 512 1024; do
  make loadtest LOADTEST_ARGS="-concurrency $n -requests $((n * 4)) -tokens 128 -mock-delay 0s -abort-fraction 0 -runs 1 -settle 1s -check-performance=false" \
    > "loadtest-fast-$n.json" || true
done
```

Each iteration is isolated and retains failures. Compare direct and router
throughput, router CPU, errors, usage drops and persisted rows. A generation-rate
cap in the mocks or a configured pool/user limit is not router saturation.
A router CPU plateau with faster direct throughput, or a full accounting queue
with missing rows, identifies a router-side boundary. Keep the load generator and
mocks out of CPU throttling before assigning a CPU limit to the router. Results
are specific to the recorded resource budget and workload.

### Existing backends

`make build` also builds `bin/olr-loadtest`. Set `OLR_API_KEY`, a separate
`OLR_METRICS_TOKEN`, and optionally `OLR_DIRECT_API_KEY` in the environment. Set
`OLR_LOADTEST_DATABASE_URL` to verify usage with a read-only role that can read
`api_keys` and `usage`. Omit `-mock` so no mock control headers are sent:

```sh
bin/olr-loadtest -router https://router.example.org \
  -direct https://replica-a.example.org,https://replica-b.example.org \
  -weights 2,1 -model chat-model -direct-model backend-model \
  -concurrency 256 -tokens 512 > loadtest-real.json
```

Use a dedicated key and sufficient limits. The tool does not modify configuration
or erase existing records. Without database credentials, `AccountingVerified`
stays false and the report states that limitation. Fewer than three repetitions
leave `LeakStabilityVerified` false and skip stability assertions. Real GPU/backend
and client validation remains tracked in
[#8](https://github.com/arm2arm/open-llm-router/issues/8).

### Recorded results

Measurements for [#18](https://github.com/arm2arm/open-llm-router/issues/18), including
the capacity boundary, are recorded below. The development stack on port 8080 is
not part of these experiments.

Recorded on 11 November 2026 with Go 1.27.4, Linux/arm64 containers on Docker
Desktop (18 vCPUs and 64 GiB available to the VM). Resource quotas are the Compose
defaults above: router/generator four CPUs each, mocks/Postgres two CPUs each.
These are synthetic local measurements, not a real-GPU capacity claim.

Strict acceptance command: `make loadtest > loadtest.json`. All six measured
batches reached 256 overlapping clients and completed without errors. All checks
passed, including both performance ratios on every repetition.

| Protocol | Run | Added p95 TTFT (ms) | Median tokens/s ratio | Aggregate tokens/s ratio |
|---|---:|---:|---:|---:|
| openai | 1 | 3.990 | 0.9988 | 1.0171 |
| anthropic | 1 | -2.051 | 1.0095 | 1.0091 |
| openai | 2 | 0.283 | 0.9943 | 1.0215 |
| anthropic | 2 | -0.653 | 1.0080 | 1.0095 |
| openai | 3 | 1.993 | 0.9801 | 1.0024 |
| anthropic | 3 | -0.835 | 0.9894 | 1.0282 |

The worst added p95 TTFT was 3.990 ms; the worst median rate ratio was 0.9801
(1.99% loss). Aggregate throughput was at least 1.0024 times direct throughput.
The router persisted all 6,656 requests, including 150 intentional disconnects,
with zero writer failures or drops. Every post-run replica/user/mock in-flight
counter was zero. Replica A handled 4,090 requests and B 2,054 after the baseline
(66.6% / 33.4%, matching the configured 2:1 weights).

Idle goroutines were 484, 486 and 486 after the three runs (533 at the initial
warmed snapshot). Idle RSS was 35.2, 55.3 and 59.0 MiB; heap in use was 10.5, 13.3
and 34.8 MiB. Both remain within the stated finite-run bounds. Peak RSS was 59.5
MiB and sampled peak router CPU was 1.04 cores. The full measurements are in
[the acceptance report](benchmarks/2026-11-11-arm64-256.json).

A regression found during this work was the expired-key lookup burst: 256
simultaneous requests could issue 256 identical database lookups. Refreshes now
coalesce to one lookup while the invalidation listener is healthy. Regression
tests also cover owner/waiter cancellation, revocation during refresh, and the
existing fail-closed behavior when the listener is lost.

The zero-delay experiment used four requests per client, 128 tokens, one run,
no intentional disconnections and performance gates disabled. This profile
finds the accounting boundary; it does not establish multi-run leak stability.

| Clients | Router requests | Persisted rows | Dropped rows | HTTP/stream errors | Sampled peak CPU (cores) |
|---:|---:|---:|---:|---:|---:|
| 256 | 3,072 | 3,072 | 0 | 0 | 2.48 |
| 512 | 6,144 | 5,454 | 690 | 0 | 3.30 |

**Observed boundary: the 1,024-record accounting queue starts dropping records
between 256 and 512 simultaneous clients in this unpaced burst profile.** At 512
clients the inference path still completed every call, but 690 of 6,144 records
were dropped. This is a router accounting bottleneck, not a mock generation-rate
limit: the queue-drop counter increased while all inference streams completed.
A prior exploratory 1,024-client run also dropped records. This is not a universal
maximum client count: token rate, burst shape, Postgres latency, pool limits and
resource quotas change the boundary. Do not size a deployment from successful
HTTP responses alone. Alert on `olr_usage_dropped_total` and
`olr_usage_write_failures_total`; reduce admission or improve persistence capacity
before running an equivalent sustained workload.

Raw capacity reports: [256 clients](benchmarks/2026-11-11-arm64-fast-256.json),
[512 clients](benchmarks/2026-11-11-arm64-fast-512.json). The 512-client command
correctly exits nonzero for dropped accounting; it is not an acceptance pass.
No reachable real vLLM/GPU backend was configured for this session; repeat on the
deployment hardware before the pilot.

## API-key policy rollout and lifecycle

Configure the same auth policy on all router replicas and CLI config files; restart replicas
after changing it. CLI callers without a config use the secure defaults (90 days, 10 keys).
Operators with database access are trusted and can change policy; there is no portal/admin
bypass or per-user exception. A site exception requires an operator-reviewed config change.
Existing keys are not silently shortened or revoked: inventory them before rollout, issue
replacements, then revoke over-age/indefinite keys. Accounts already above the cap cannot
issue again until revocation or expiry frees capacity. Disabled users cannot issue keys.

`olr admin key list -user UUID` reports created, last_used, expires, revoked and expired
without secrets. Schedule a daily read-only inventory job using the query below, send
expiry reminders at seven days to the account owner through your approved notification
system, and open a rotation ticket for keys unused for 30 days. Never email raw keys.
Authentication rejects expired keys automatically; a scheduled operator job should call
`olr admin key revoke -id UUID` for approved inactive/legacy revocations so cache invalidation
reaches all replicas. Use the same command immediately during incident response.

```sql
SELECT user_id, id, label, created, last_used, expires,
       clock_timestamp()-created AS age,
       expires <= clock_timestamp()+interval '7 days' AS expires_soon
FROM api_keys
WHERE NOT revoked AND
 (expires IS NULL OR expires <= clock_timestamp()+interval '7 days'
  OR coalesce(last_used,created) < clock_timestamp()-interval '30 days');
```

## Kubernetes network and transport policy

Helm installs release-scoped default-deny ingress/egress and explicit router/dependency
allowances. Kustomize applies namespace-wide default deny: dedicate the namespace to the
router. DNS is allowed only to kube-system/kube-dns (UDP/TCP 53). Router ingress is allowed
from ingress-nginx controller pods and monitoring/Prometheus pods, using namespace AND
pod selectors. Bundled PostgreSQL and mock backends accept only router traffic; bundled
Keycloak additionally accepts the ingress controller. Supporting workloads have no egress.

Production uses external TLS services. Set `security.require_tls: true` (already enabled
in production Helm/Kustomize examples and the Compose pilot). Startup then rejects non-verifying PostgreSQL,
HTTP backends, HTTP OIDC issuer/backchannel, HTTP telemetry and insecure portal cookies.
Use `sslmode=verify-full&sslrootcert=/etc/olr/ca/ca.crt` in the database URL, a matching DNS
hostname, and the correct CA. `require` and `verify-ca` are insufficient. Set
`tls.caSecretName` in Helm to mount that CA Secret; private HTTPS CAs can use a mounted
PEM bundle through `SSL_CERT_FILE`. Kustomize sites must mount their CA Secret explicitly.
The Go HTTPS clients verify certificates and names; do not introduce TLS-skip overrides.

The default bundled Helm stack and `deploy/k8s/test` are explicitly disposable demos;
they use plaintext service links and cannot be enabled with production TLS mode. Keep
those namespaces isolated. Production must disable all bundled services. Add exact
PostgreSQL, IdP, inference and optional OTLP peers/ports to `networkPolicy.egress` or edit
`deploy/k8s/base/networkpolicy.yaml`. Replace documentation-only 192.0.2.x addresses.
Use namespace+pod selectors for in-cluster dependencies and maintain their ingress policy
in the owning namespace, including approved migration/backup jobs. Do not grant a whole
namespace to a backup job. NetworkPolicy cannot enforce DNS names: update approved IP
ranges when endpoints change, or use your CNI's reviewed FQDN policy. NodeLocal DNS needs
its own exact resolver allowance. Policy changes must track endpoints and CA rotation.

For Helm deployments where administrators manage backend destinations dynamically,
set `networkPolicy.egress: [{}]` to allow all router outbound destinations and ports.
This uses the standard Kubernetes allow-all egress rule and avoids per-backend IP
allowances. It preserves the configured router ingress and supporting-service policies.
The default `networkPolicy.egress: []` adds no external outbound allowances.

If backend model discovery fails, test from the router pod's network namespace.
A successful request from a workstation or an unrelated pod does not test the same
egress policy, source address or routing. For a Helm release named `olr` in namespace
`olr`, inspect the applied router policy and run curl in the router container:

```sh
olr_policy=olr-open-llm-router-router
kubectl -n olr get netpol "$olr_policy" \
  -o yaml
olr_label=app.kubernetes.io/name
olr_pod=$(kubectl -n olr get pods \
  -l "$olr_label=open-llm-router" \
  -o jsonpath='{.items[0].metadata.name}')
olr_url=http://BACKEND_HOST:PORT/v1/models
kubectl -n olr exec "$olr_pod" -c router -- \
  curl -sv --connect-timeout 5 \
  --max-time 15 "$olr_url"
```

Use the actual backend URL and supply its API key only if required. The standard
router image includes Bash, curl and CA certificates. Open an interactive shell with:

```sh
kubectl -n olr exec -it "$olr_pod" -c router -- /bin/bash
```

The shell runs as the router's non-root user (UID 65532); Helm retains its read-only
root filesystem and dropped capabilities. Rebuild and deploy the updated image to
get these tools. For an older image, attach a temporary diagnostic container instead:

```sh
kubectl -n olr debug "$olr_pod" \
  --image=curlimages/curl:latest \
  --profile=restricted --attach=true -- \
  curl -sv --connect-timeout 5 --max-time 15 "$olr_url"
```

Discovery reports connection refusal, unreachable networks, DNS failures,
TLS certificate failures and timeouts separately, without exposing raw transport errors.

NetworkPolicy filters ports, not HTTP paths. The public inference ingress must deny
`/portal` and `/metrics` unless intentionally published. Prefer a separate internal
portal hostname/ingress with an internal load balancer or source restrictions, matching
PORTAL_BASE_URL and OIDC redirects. Monitoring can reach the listener, so retain metrics
authentication and portal session/Origin checks. For stronger separation, place an
internal reverse proxy in front of the portal. Cluster administrators can change policy
or pod labels; RBAC must restrict that authority.

Validate on a policy-enforcing CNI. `tests/security/network_policy.sh` creates an isolated
kind+Calico cluster and tests both rendered formats: router→database/backend and DNS
succeed; unrelated pod→database/backend/router and ingress→private backend fail. It uses
its own kubeconfig and deletes the cluster. See [Calico on kind](https://docs.tigera.io/calico/latest/getting-started/kubernetes/kind).
Repeat these probes on the target cluster before production, including ingress/monitoring,
migration/backup and external endpoints. Test wrong CA and wrong hostname rejection for
PostgreSQL/OIDC/inference/OTLP. Rendering alone is not proof of network enforcement.


### Preserve administration history during backup and restore

Include `audit_events`, endpoint/settings revisions, activations and migration
metadata in every full database backup. They have no cascading actor foreign
keys: erasing an account does not erase its history. Store database backups with
encryption and restricted access: password hashes, sessions and encrypted managed
secrets are sensitive even though audit events exclude credential values. Keep
the managed-settings encryption key outside the dump and restore it through the
normal deployment secret source. Restore into an isolated database first; check
`olr admin history -limit 10`, protected administrator UUID/credential revision,
active settings revisions and local login before returning service to traffic.

The application does not prune audit history. Document the site's retention,
archive and legal-erasure policy before offline DBA maintenance; cover historical
exports and backup expiration too. Application users cannot rewrite, delete or
truncate events. Schema owners/superusers can defeat triggers and therefore need
separate, monitored operator access. Preserve a backup before upgrading; never
repair a failed event insert by disabling its protection and retrying mutations.
An audit-store outage fails sensitive changes; fix storage and retry. Following a
cache-invalidation timeout, inspect history because the state may already have
committed with its success event.


### Administration outage, upgrade and restore walkthrough

Practice first in an isolated environment. [Local administration acceptance](ADMIN_GUIDE.md#local-administration-acceptance)
links automated no-IdP, bundled/external-IdP, upgrade and full dump/restore checks.
The backup/restore browser test owns its database and router, compares protected
UUID/password hash/credential revision, active settings, audit events and usage,
and restarts with bootstrap inputs removed. Its dump stays in memory; credentials
and dumps are never CI artifacts.

1. Before an upgrade, record the protected UUID, credential revision, active
   authentication/routing revision IDs and latest `olr admin history` IDs through
   private operator access. Back up the full database and the matching settings
   encryption key separately. Preserve private configuration and image digest.
2. Stop all routers before restoring a full backup into the isolated target. Use
   the backup command above and the matching key/configuration; never selectively
   restore credentials without identities, revisions and history. Start the new
   image with retired bootstrap variables/mounts removed. Schema migrations are
   forward-only; the integration suite checks both legacy and existing managed
   installations. For a binary downgrade restore its matching pre-upgrade backup.
3. Verify the protected UUID and credential revision, active settings IDs, history
   and accounting against the backup. Sign in locally, run readiness and a streamed
   request with an ordinary user's key, then inspect usage and policy limits.
   A password/key created after the backup cannot be expected to survive restore.
   Before exposing it, reapply later revocations, disablements, erasures, override
   reductions and administration-key revocations from the external history/incident
   record described in [Backups and restore](#backups-and-restore). Rotate any
   compromised restored credentials and invalidate restored sessions/keys.
4. If the restored protected password is unknown, run `olr admin recover` with a
   private file or redirected stdin. It keeps the UUID, revokes existing keys and
   sessions, and requires a new password. Replace temporary recovery material,
   issue new keys as needed and confirm the successful recovery event. Retired
   bootstrap values cannot reset this account.
5. During an IdP outage, use `/portal/sign-in/local`. Discovery/sync failures must
   leave local login and API keys available. Restart and verify local access;
   restore provider connectivity or roll back authentication with a recent local
   administrator session. A previous issuer's SSO session ends when it is no
   longer active; account UUIDs are never linked by username/email.
6. For routing rollback, inspect affected users first, restore a previously active
   revision, and check model grants/aliases/limits on the next request. Requests
   already streaming retain their original routing snapshot; accounting remains
   attached to the user. Keep the audit events for activation and rollback.

These checks target one router and synthetic mock inference. Dedicated provider
adapters, multi-router live configuration/shared limits and production GPU/two-week
pilot evidence remain outside this acceptance and are tracked separately (#21).

### Group policies with managed routing

Once routing is managed, edit its group policies in the routing revision. File
group policies are ignored; the startup log and Admin conflict list name each
differing `groups.<name>`. Omitting `groups` in a CLI draft retains the committed
active policies, even when the running process has not applied them yet. Legacy
revisions without groups continue to use deployment policies.

### Institutional sign-in admission

Both public login start paths use the socket peer by default. When you set
`admin_api.trusted_proxy_cidrs`, ensure those exact proxies also replace
client-supplied forwarding headers on `/portal/login` and
`/portal/sign-in/keycloak` and send one valid `X-Forwarded-For` chain.
OLR walks from the right to the first untrusted address. A malformed or
missing chain from a trusted peer returns 400. Never trust arbitrary clients
or expand the administration trust list just to adjust login traffic.

IPv4 addresses and IPv6 /64 networks each share a pending-login budget.
Behind a shared NAT or unconfigured ingress, users can share that budget.
Rate-limit starts at the trusted edge, preserve callbacks and local recovery,
and monitor `olr_portal_login_admissions_total` by `outcome`. Check forwarding
on `invalid_peer`, local pressure on `busy` or `source_busy`, and unfinished
challenges on `full` or `source_full`. Allow retries with the original cookie.
Process-local rate buckets are capped at 4,096. Migration 0038 stores a
pseudonymous source hash on each new public challenge. Treat these hashes as
sensitive. Expired challenges are removed on subsequent starts. Admission
limits do not protect the identity provider itself or guarantee availability
against distributed traffic. See [the API limits](PORTAL_API.md).
