# 36 Compose policy check

Status: built 21/12/2026 on `v066/u3-policy-check`, unit U3 of the v0.66 plan (E4, H2
secrets, H5 egress). Adds `internal/policy` to the scaffold's ignore list; not part of the MCP
scaffold otherwise.

## Touches

- `api/openapi.yaml`
- `docs/api.md`
- `docs/build/36-compose-policy-check.md`
- `docs/mcp.md`
- `docs/projects-and-compose.md`
- `docs/security.md`
- `internal/agent/agent.go`
- `internal/agent/fake/fake.go`
- `internal/agent/local/compose.go`
- `internal/agent/local/compose_test.go`
- `internal/agent/local/composepolicy.go`
- `internal/agent/local/composepolicy_test.go`
- `internal/agent/local/gitlog.go`
- `internal/api/policy.go`
- `internal/api/projects.go`
- `internal/deploy/pipeline.go`
- `internal/deploy/policy.go`
- `internal/deploy/policy_integration_test.go`
- `internal/deploy/policy_test.go`
- `internal/mcp/mcp_test.go`
- `internal/mcp/policy_test.go`
- `internal/mcp/read_tools.go`
- `internal/mcp/tools.go`
- `internal/policy/policy.go`
- `internal/policy/policy_test.go`
- `internal/policy/secrets.go`
- `internal/projects/isolation.go`
- `internal/projects/policy.go`
- `internal/projects/policy_test.go`
- `internal/projects/service.go`
- `internal/server/policy_api_test.go`
- `scaffold.json`
- `web/src/api/policy.test.ts`
- `web/src/api/policy.ts`
- `web/src/api/recheck.test.ts`
- `web/src/api/recheck.ts`
- `web/src/components/DriftNotice.tsx`
- `web/src/components/OverviewTab.tsx`
- `web/src/components/PolicyCard.tsx`

## Fills

- `internal/policy`: pure functions. `Check(cfg, files)` returns findings for privileged,
  host network, pid, ipc and userns, risky `cap_add`, devices, binds outside the project, the
  Docker or Podman socket or a directory that holds it, unconfined seccomp or AppArmor, database ports on every
  interface, keys in build args and in the compose files as written, and an egress suggestion
  for a database on a network with a route out. `Apply(findings, allow)` silences by key or
  rule; `Report.Blocking()` answers "would a refusing check refuse".
- `internal/agent`: `ResolvedConfig.HostBind` is the bind-outside-the-project test, now used by
  both `projects/isolation.go` and the policy check. `ResolvedService` gains the fields the
  rules read; `ResolvedNetwork` gains `Internal`. `HostAgent.GitTracked` runs `git ls-files`
  in a Git project's checkout.
- `internal/agent/local`: `ResolvedConfig.Files` lists the compose files Compose loads
  (`projectComposeFiles`, `COMPOSE_FILE` included). A second, lenient pass over the `docker compose config` JSON reads
  the new fields, so a shape it does not expect costs that field and never fails Config.
- `internal/projects/policy.go`: reads the files in `ResolvedConfig.Files` (1 MiB each at
  most), the `.windlass.json` allow
  list (`Manifest.Policy`, so panel rewrites of the manifest keep it) and, for a Git project,
  tracked `.env` files, with its own 10 second timeout on `git ls-files` (deploys carry no
  deadline). It never fails: a file or Git call it cannot use becomes a line in
  `Report.Notes`, logged with the deploy and shown on the card.
- Deploy log: warnings as `warn` events at the preparing step, the suggestion as a plain line,
  a silenced count. Nothing fails the deploy.
- `GET /api/v1/projects/{name}/policy` for every role; MCP `get_project` adds
  `policy_findings` and `policy_notes` (scrubbed) or `policy_note`; Overview side card with reserved height.
  `useRecheckOnDeploy` (web/src/api/recheck.ts) rereads a project query when a deploy
  changes after it was first seen (not on mount, which would run the check twice), shared by
  the card and DriftNotice.

## Decisions

- `Check` takes the compose files as a list rather than one raw file and a directory; the
  directory comes from the resolved config.
- Read-only binds outside the project are reported, with read-only in the message, except paths
  under the time zone files, the CA certificate directories and `/etc/machine-id`. A socket, or `/`, `/var`, `/var/run` or `/run`, is
  the socket finding, read-only or not, since `:ro` does not stop a socket connect.
- Only `ALL`, `SYS_ADMIN`, `NET_ADMIN`, `SYS_PTRACE`, `SYS_MODULE` and `DAC_READ_SEARCH`
  count. Database images match by exact name only, so exporters and admin tools do not.
- Secrets are looked for in the compose files Compose loads and build args only; `include:`
  files and `.env` are not read. Each file is capped at 1 MiB, the panel editor's own write
  cap, as a real compose file is a few kilobytes. A key as a `${NAME:-key}` default counts.
  Slack legacy `xoxa-` tokens are not matched, having no published length.
- A key in a file is keyed `secret:<file>` and a tracked `.env` `env-in-git:<path>`, so
  allowing one does not silence the rest.
- Key placeholders (ending `EXAMPLE`, or under six distinct characters) are skipped.
- `Report.Blocking()` is true while a note stands as well as a warning. Previews in v0.69
  run code from forks and will refuse on it, so an incomplete check must fail closed; a
  separate `Complete()` would leave each future caller to remember a second call.
- Notes name the file relative to the project and the kind of failure; the raw error,
  which can hold host paths, goes to the server log only, since every role reads notes.
- The card and DriftNotice reread only when a deployment finishes, not on each status.
- `env-in-git` matches files named exactly `.env`, not `.env.example` or `.env.production`.
- A staging copy does not inherit the live project's allow list.

## Risk

Read only: the check reads files, runs `compose config` (already run by every deploy) and
`git ls-files`. What the check cannot read logs one line and the deploy goes on. False positives are the
cost to watch: each rule has negative cases for ordinary files.

## Done when

Each rule warns on its setting and not on the ordinary ones beside it, in short and long
syntax and through `${VAR}`; a privileged service deploys on real Docker with the warning in
its log; the allow list silences and survives `SetDomains`; the card holds its space.
`go vet`, `go test`, `make lint`, `npm run build`, web tests and `scaffold-check` pass.
