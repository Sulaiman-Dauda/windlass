# 37 API tokens that never expire

Status: built 21/12/2026 on `v066/u8-tokens-never-expire`, unit U8 of the v0.66 plan (#227).
Not part of the MCP scaffold.

## Touches

- `api/openapi.yaml`
- `docs/api.md`
- `docs/build/37-tokens-never-expire.md`
- `docs/security.md`
- `internal/api/tokens.go`
- `internal/auth/apitoken.go`
- `internal/auth/apitoken_test.go`
- `internal/server/tokens_api_test.go`
- `internal/store/db/`
- `internal/store/migrate_test.go`
- `internal/store/queries/api_tokens.sql`
- `migrations/0019_token_never_expires.sql`
- `web/e2e/token-expiry.spec.ts`
- `web/src/api/tokens.test.ts`
- `web/src/api/tokens.ts`
- `web/src/components/TokenExpiry.tsx`
- `web/src/pages/Agents.tsx`
- `web/src/pages/Settings.tsx`

## Fills

- `POST /auth/tokens` takes `never_expires: true`. Sending it with `expires_in_days` is a 400,
  and no number of days means never.
- `GET` and `PUT /auth/tokens/settings`, admins in a browser session only, hold
  `allow_never_expires`, on by default. Off, the create route answers 403 `never_expires_off`.
- The Settings form gains **Never expires** with a warning, the token lists show the label, and
  a Token expiry card holds the setting.

## Decisions

- **A flag, not a nullable `expires_at`.** Dropping the `NOT NULL` needs a table rebuild, which
  would fire `ON DELETE SET NULL` on `audit_log.token_id` (see 03). A flagged row stores an empty
  `expires_at`, so an older binary cannot parse it and refuses the token.
- **Only the flag means never.** A token without it whose expiry cannot be read is expired.
- **Turning the setting off leaves existing tokens alone.** Cutting them off would stop jobs that
  an admin may not know about; they are marked in the list and can be revoked there.
- **The setting fails closed.** If it cannot be read, or holds anything but `on`, the token is refused.
- **The Agents page keeps its fixed length.** It already points to Settings for other expiries.
- A number of days large enough to overflow a duration could wrap round to a valid length, so
  213505 days made a token lasting about one. It is now a 400.

## Risk

A client that reads `expires_at` as a string gets `null` for these tokens only.

## Done when

A token created with the choice still works 20 years on and stops when revoked; the setting
refuses new ones and spares old ones; existing tokens keep their expiry and their audit entries
through the migration. `go vet`, `go test`, `make lint`, the web build and tests pass.
