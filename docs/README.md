# Windlass documentation

A Compose control plane that does not own your containers.

## Start here

- [Getting started](./getting-started.md), install, claim, deploy and route a first
  project on a real server
- [Install](./install.md), the installation methods in detail
- [Upgrading](./upgrading.md), what to check when you move to a new version

## Using it

- [Projects and Compose](./projects-and-compose.md), how project directories, `.env`,
  limits and health labels work
- [Deployments](./deployments.md), the state machine, health gating, rollback and Git
  deployments
- [Domains and HTTPS](./domains-and-https.md), Caddy routes, certificates, and exactly
  what Windlass will and will not touch
- [Staging](./staging.md), a copy of a project that pushes reach first, promotion, and what
  a staging copy does and does not keep away from live
- [Backups and restore](./backups-and-restore.md), archives, named volumes, database dumps and
  the check that a dump restores, encryption with age, S3, and what a restore does not do
- [Alerts](./alerts.md), webhook, ntfy, Discord, Slack and email channels, retries, and the
  addresses Windlass will not send to
- [Users and access](./users-and-access.md), roles, TOTP, OAuth sign-in and the privilege
  boundary

## Reference

- [Configuration](./configuration.md), every `WINDLASS_*` variable and its default
- [API](./api.md), the versioned HTTP API the panel itself uses
- [AI agents (MCP)](./mcp.md), connecting Claude Code, Cursor, VS Code or Codex, and what
  an agent can and cannot do
- [Security](./security.md), what runs as root, what the panel can reach, token and agent
  limits, and how to verify a release before installing it
- [Architecture](./architecture.md), how it is put together and why it shells out to
  `docker compose`
- [Troubleshooting](./troubleshooting.md), the failures that are most often misread

## The part that matters

- [Life without the panel](./life-without-the-panel.md), what happens to your containers
  if Windlass stops, is removed, or was never there
