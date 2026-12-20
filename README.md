# Mailgun Mock API

A mock Mailgun service for local development and testing. Accepts real Mailgun API calls, stores data for inspection, and simulates events — without sending real email.

Point your Mailgun client at this service instead of `api.mailgun.net` and everything Just Works, except no emails actually leave your machine.

## Why

- **Local development** — no Mailgun account needed, no accidental sends
- **CI/CD testing** — assert on email content, recipients, and events without network calls
- **Drop-in replacement** — uses the same API shape as real Mailgun, compatible with official SDKs

## Quick Start

### Docker

```bash
docker run -p 8025:8025 ghcr.io/bethmaloney/mailgun-mock-api:latest
```

The web UI is at `http://localhost:8025` and the API is available at the same address. Point your Mailgun SDK at `http://localhost:8025` and use any string as the API key.

### Pre-built binaries

Download from [GitHub Releases](https://github.com/bethmaloney/mailgun-mock-api/releases) for Linux (x64), macOS (Apple Silicon), or Windows (x64).

```bash
./mailgun-mock-api
```

### Data persistence

By default the Docker image stores its SQLite database at `/data/mailgun-mock.db`. Without a volume mount, data is ephemeral — it's discarded when the container is removed. This is fine for CI or throwaway dev sessions.

To persist data across container restarts, mount a volume:

```bash
docker run -p 8025:8025 -v mailgun-data:/data ghcr.io/bethmaloney/mailgun-mock-api:latest
```

Or bind-mount a host directory:

```bash
docker run -p 8025:8025 -v ./data:/data ghcr.io/bethmaloney/mailgun-mock-api:latest
```

### Configuration

All settings are configured via environment variables.

| Variable | Default | Description |
|---|---|---|
| `PORT` | `8025` | HTTP listen port |
| `DATABASE_URL` | `file:mailgun-mock.db` | SQLite connection string (or Postgres URL) |
| `DB_DRIVER` | `sqlite` | Database driver: `sqlite` or `postgres` |
| `AUTH_MODE` | `disabled` | Authentication mode: `disabled` or `entra` |

Example with Docker:

```bash
docker run -p 9090:9090 -e PORT=9090 -v mailgun-data:/data ghcr.io/bethmaloney/mailgun-mock-api:latest
```

## Features

| Area | Description |
|------|-------------|
| Messages | Accept messages via API, validate payload, store for inspection |
| Domains | Domain CRUD, controllable verification status, DNS records |
| Events & Logs | Generate realistic events for sent messages, event polling |
| Webhooks | Register webhooks; POST signed event payloads to them with Mailgun's retry rules; simulate events |
| Suppressions | Bounces, complaints, unsubscribes, allowlist — full CRUD |
| Templates | Template CRUD, versioning, variable rendering |
| Tags | Store tags on messages, return alongside stats |
| Mailing Lists | List and member CRUD, bulk operations |
| Routes | Inbound route management |
| Web UI | Inspect messages, view events, manage suppressions |

## Mailgun behaviour the mock reproduces

### Webhooks are really sent

Every event the mock stores (on send, and from the `/mock/events/{domain}/{deliver|fail|open|click|unsubscribe|complain}/{message_id}` triggers) is POSTed as JSON to each matching domain-level (`/v3` or `/v4` domain webhooks) and account-level (`/v1/webhooks`) URL. A URL registered at both levels is called once. The body has Mailgun's shape:

```json
{
  "signature": { "timestamp": "1770920772", "token": "<50 random hex chars>", "signature": "<hex HMAC-SHA256 of timestamp+token>" },
  "event-data": { "event": "failed", "severity": "permanent", "id": "2kFItcrLQuKTdp-Ia2Xr7w", "recipient": "ruth@example.test", ... }
}
```

The signature is keyed with the HTTP webhook signing key from `GET /v5/accounts/http_signing_key`, so Mailgun SDK helpers such as mailgun-go's `VerifyWebhookSignature` accept it. Webhook names map to events as on Mailgun: `permanent_fail` and `temporary_fail` receive `"event": "failed"` with `"severity": "permanent"` or `"temporary"`.

Retries follow Mailgun's rules: a 200 is success, a 406 stops delivery, and anything else (including other 2xx codes and connection errors) is retried up to 6 more times. Redirects are not followed: a 3xx is recorded and retried like any other status. `delivered` webhooks are never retried, as Mailgun documents. `webhook_delivery.webhook_retry_mode` in `/mock/config` picks the timing:

| Mode | Retries |
|---|---|
| `immediate` (default) | straight away, so tests can exercise retries without waiting |
| `realistic` | after 5 m, 10 m, 15 m, 1 h, 2 h and 4 h, like Mailgun (pending retries are lost on restart and cancelled by `/mock/reset`) |

`webhook_delivery.webhook_timeout_ms` sets the per-request timeout. Every attempt, with its real status code (0 when there was no response), response body, error and response time, is listed at `GET /mock/webhooks/deliveries`.

`POST /mock/webhooks/trigger` sends one webhook without storing an event:

```bash
curl -X POST http://localhost:8025/mock/webhooks/trigger -H 'Content-Type: application/json' \
  -d '{"domain":"mg.example.com","event_type":"permanent_fail","message_id":"<20260101.abc@mg.example.com>"}'
```

`event_type` is a webhook name. `message_id` may be the Message-Id with or without angle brackets, or the storage key; an unknown one is a 404. Without `message_id`, the trigger sends a sample message, like the test button on Mailgun's webhook page. Optional fields are `recipient` (defaults to the message's first recipient), `reason` and `url` (for `clicked`). The payload is built exactly like the stored events, including the message's `v:` variables in `user-variables`.

The mock triggers (`/mock/webhooks/trigger` and `/mock/events/...`) answer only after the first POST to each webhook URL, so a test can check its webhook handler as soon as the trigger returns; `/mock/webhooks/trigger` also returns each URL's first `status_code`. Retries continue in the background. Events from sending mail are delivered in the background, as on Mailgun. The `/mock/events/...` triggers take the same optional `recipient`, plus `severity` and `reason` for `fail`.

### Event payloads

- `recipient`, `recipient-domain`, `envelope.targets` and `message.recipients` hold the bare address. `message.headers.to` keeps the full `To` header, display names included. A `to` with several recipients gives one event per recipient.
- Event `id`s are 22-character URL-safe base64 strings, like Mailgun's.
- Payloads include `domain.name` and `account.id`, which Mailgun added in February 2026. `account.id` is the owning subaccount's ID, or the mock's primary account ID `5f0c7a2e9b1d4c3a8e6f1b2d`.

### Domain sending keys

With `authentication.auth_mode` set to `managed_keys`, the mock accepts keys issued on the API Keys page and keys created with `POST /v1/keys` (unless disabled or expired). A domain sending key (`role=sending` with `domain_name`) can only `POST /v3/{its domain}/messages` and `/messages.mime`; every other call gets 401, as on Mailgun.

### Simulating API errors

Set `api_errors` in `/mock/config` (or use **Settings → API Error Simulation** in the UI) to make `/messages` and `/messages.mime` answer an error instead of accepting mail:

```bash
curl -X PUT http://localhost:8025/mock/config -H 'Content-Type: application/json' \
  -d '{"api_errors": {"messages_status_code": 429, "retry_after_seconds": 30, "fail_count": 2}}'
```

| Field | Meaning |
|---|---|
| `messages_status_code` | Status to answer, 400 to 599, such as 429, 500 or 503. `0` turns simulation off. |
| `retry_after_seconds` | Adds a `Retry-After` header when greater than 0. |
| `fail_count` | Number of requests to fail before sending works again. `0` fails every request until you turn it off. |

## Development

Commands are run via [`just`](https://github.com/casey/just). Run `just` with no args to list all recipes.

### Testing

| Task | Command |
|---|---|
| Go tests (unit + integration) | `just test` |
| Integration tests only (with optional filter) | `just integration` / `just integration Credentials` |
| Playwright frontend e2e tests | `just test-e2e` |

`just test` runs everything under `./...`, which covers both unit tests in `internal/` and the integration suite in `tests/integration/`. `just test-e2e` builds the SPA, starts the server, and runs Playwright against it.

## Authentication

### Local development (default)

Auth is disabled by default. `just dev` works without any Entra ID setup.

### Enabling Entra ID for deployed instances

1. Create app registration in Azure portal.
2. Add the **SPA platform** and configure redirect URIs:
   - For a deployed instance, add your public URL (must match `ENTRA_REDIRECT_URI`).
   - For local Entra testing, add *both* `http://localhost:5173` (Vite dev server via `just dev-ui`) and `http://localhost:8025` (Go binary direct via `just dev` / `just run`). The SPA is served from a different port depending on which command you use.
3. Under the SPA platform, register a **logout URL** matching the SPA root (same as `ENTRA_REDIRECT_URI` for deployed instances; for local use the Vite and/or Go URLs from step 2).
4. Expose an API with scope `access_as_user` (or whatever you set `ENTRA_API_SCOPE` to — the scope name must match).
5. **Set `accessTokenAcceptedVersion: 2` in the app manifest.** Without this, tokens use the v1 issuer and validation fails.
6. Optional: for future group-based authorization, set `"groupMembershipClaims": "SecurityGroup"` in the app manifest and re-consent. Not used yet, but makes future work easier.
7. Copy Tenant ID and Client ID.

| Variable | Description |
|---|---|
| `AUTH_MODE` | `disabled` (default) or `entra` |
| `ENTRA_TENANT_ID` | Azure AD tenant (directory) ID |
| `ENTRA_CLIENT_ID` | App registration client ID |
| `ENTRA_API_SCOPE` | API scope name, e.g. `access_as_user` |
| `ENTRA_REDIRECT_URI` | Public URL of this deployment |

With Docker:

```bash
docker run -p 8025:8025 \
  -v mailgun-data:/data \
  -e AUTH_MODE=entra \
  -e ENTRA_TENANT_ID=your-tenant-id \
  -e ENTRA_CLIENT_ID=your-client-id \
  -e ENTRA_API_SCOPE=access_as_user \
  -e ENTRA_REDIRECT_URI=https://mailgun-mock.example.com \
  ghcr.io/bethmaloney/mailgun-mock-api:latest
```

After deploying, sign in to the UI, navigate to Config → API Keys, and create your first key. Give the key to your test apps — they use it as the Basic Auth password (`api:<key>`), exactly like a real Mailgun key.

### Troubleshooting

**Test apps get 401s** — Check that an API key has been created in the UI. Verify the Basic Auth format is `api:<key>`.

**Issuer mismatch during token validation** — `accessTokenAcceptedVersion` is not set to `2` in the app registration manifest.

**Redirect loop on sign-in** — The redirect URI in the Entra app registration doesn't match `ENTRA_REDIRECT_URI`, or (for local dev) you're hitting a port that isn't in the SPA redirect URI list.

**Token valid but 401 with scope error** — The user's token doesn't carry the required scope. Re-consent, or confirm the token is requested with the right scope.

**503 Service Unavailable on requests** — The server couldn't reach Microsoft's JWKS endpoint. Check egress firewall rules for `login.microsoftonline.com`.

## License

MIT
