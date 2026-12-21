# 33 Update repository pinned by ID

Status: built 21/12/2026 on `v066/u7c-update-repo-id`, part c of U7 in the v0.66 plan, the
`WINDLASS_UPDATE_REPO` item of #193 (#114). Not part of the MCP scaffold.

## Touches

- `internal/update/update.go`
- `internal/update/provenance.go`
- `internal/update/provenance_test.go`
- `internal/config/config.go`
- `internal/config/config_test.go`
- `cmd/windlass/main.go`
- `docs/security.md`
- `docs/configuration.md`
- `docs/install.md`
- `docs/build/33-update-repo-id.md`

## Fills

- `internal/update/update.go`: `DefaultRepo`, `DefaultRepoID` (`1299760684`, from
  `gh api repos/Sulaiman-Dauda/windlass --jq .id` on 21/12/2026), `movedRepo`
  (`windlass-dev/windlass`), `RepoID`, and `pinnedRepoID`, which returns the ID a release must
  carry or refuses. `Check` calls it before any request, so `Apply` and the Needs you list
  refuse with it too.
- `internal/update/provenance.go`: `verifyProvenance` refuses early through `pinnedRepoID`,
  and its certificate subject pattern accepts the configured name or `movedRepo`.
  `checkBuild` requires the certificate's source repository identifier to equal the pinned
  ID, the source repository to be the configured name or `movedRepo`, and the signing
  workflow (the certificate's subject) to sit in that same source repository.
- `internal/config/config.go`, `cmd/windlass/main.go`: `WINDLASS_UPDATE_REPO_ID` read and
  passed to `update.RepoID`.

The extension is `SourceRepositoryIdentifier` in sigstore-go v1.4.1 (the version in `go.mod`),
Fulcio OID `1.3.6.1.4.1.57264.1.15`: `pkg/fulcio/certificate/extensions.go:52` defines
`OIDSourceRepositoryIdentifier`, `:117` the `Extensions` field, `:188` parses it. The real
v0.60 certificate in `testdata` carries `1299760684` there.

## Decisions

- **The ID is the authority.** GitHub keeps a repository's ID when it is transferred, and
  Fulcio takes the extension from GitHub's OIDC token, so the ID is the one thing a name
  takeover cannot copy. Decided by the maintainer's assistant for the plan's open question
  (accept a redirect, or release before the move).
- **The planned name is accepted only with the ID.** The name check stays for the configured
  name and also lets `windlass-dev/windlass` through, the planned organisation that matches
  the Go module path. The ID check runs first and always, so that name alone trusts nothing.
  An install configured for a fork with its own ID still never accepts a `windlass-dev` build,
  since that repository's ID is not the fork's.
- **The workflow must sit in the source repository.** With two names accepted, the
  certificate's subject (the workflow file) and its source repository could otherwise name
  different ones. Fulcio makes them differ only for a reusable workflow, which `release.yaml`
  is not, so this refuses nothing genuine.
- **A changed repository without an ID refuses the check.** "Changed" compares without case,
  as GitHub does. It refuses in `Check`, before any request; the panel itself starts as
  usual and logs the refusal as a warning at startup, because the Software updates card is
  hidden while a check fails (unchanged; showing the reason there is left for later).
  A configured ID is parsed as a number, so leading zeros or a trailing space still match. Setting `windlass-dev/windlass`
  without an ID is refused too, as the rule says. A non-numeric ID is refused the same way.
- **API requests still use the name.** Releases and attestations are fetched by
  `WINDLASS_UPDATE_REPO`. After a transfer GitHub redirects the old name's API paths and Go's
  client follows them. Not tested here; see Not done.

## Risk

Updates only, in the code that replaces a binary running as root. Every change narrows what
is accepted except `movedRepo`, which widens the name check under the ID check. A wrong
`DefaultRepoID` would refuse every update from v0.66; the real v0.60 attestation passes with
it in `TestProvenanceDefaultIDMatchesTheRelease`. Installs with a custom
`WINDLASS_UPDATE_REPO` stop seeing updates until they set the ID; release notes must say so.

## Done when

`go test ./internal/update/` shows: the real v0.60 bundle with the right name and another ID
refused; in `checkBuild` the right ID under `windlass-dev/windlass` passes, the right ID
under any other name fails, the new name with another ID fails, a missing ID fails, a
workflow from the other accepted name fails; a changed repository without its ID refused by
`Check` before any request and by `verifyProvenance`; a fork held to its own ID. Removing
each check fails a test. `go vet`, `go test ./...`, `make lint` pass.

## Not done

- No real bundle from `windlass-dev/windlass` exists, so the new name passing is tested on a
  certificate summary in `checkBuild`, not through signature verification. Removing
  `movedRepo` from the subject pattern in `verifyProvenance` fails no test.
- The redirect after a transfer is not exercised. Updating across the move should be checked
  on a scratch install once the repository has moved.
- The one-line wiring in `cmd/windlass/main.go` has no test.
