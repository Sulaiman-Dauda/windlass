# 21 Token spelling

Status: built 29/11/2026 on `fix/token-canonical`. Not part of the MCP scaffold. Not tied
to a release.

## Goal

`VerifyToken` accepts only the exact text `SignToken` wrote, and `TestTamperedCookieRejected`
stops failing about once in 1,000 runs.

## Fills

- `internal/auth/token.go`: `VerifyToken` encodes the expected MAC and compares it as text
  with `hmac.Equal`. Decoding first accepted other spellings: the unused low bits of the
  last character, and CR or LF anywhere in the signature.
- `internal/auth/token_test.go`: `TestTokenHasOneSpelling` respells a signature four ways
  that decode to the same bytes, and each is refused.
- `internal/server/server_test.go`: the tamper changes a character in the middle of the
  signature, not the last two.

## Touches

- `internal/auth/`, `internal/server/` (test only)

## Leaves alone

`SignToken`, the token format, session lookup by `sid`, the TOTP ticket. Issued cookies keep
working.

## Done means

On main's code all four respellings verify; here none do. Of 200,000 tokens tampered the old
way, 195 verified on main and 0 here. `make test` and `make lint` pass, and the auth and
server token tests pass 300 runs in a row.
