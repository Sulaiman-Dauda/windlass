# Windlass plugin SDK

A plugin is an optional external process installed under
`$WINDLASS_DATA/plugins/<name>`. Disabled plugins do not run.

## Manifest and process contract

`plugin.json` and the executable named by `command` must be in the plugin directory:

```json
{
  "name": "hello",
  "version": "0.1.0",
  "description": "Example plugin",
  "command": "hello",
  "ui": true
}
```

- `name` must equal the directory name.
- `command` must be a relative path inside the plugin directory.
- When enabled, Windlass chooses a loopback address and provides it in
  `WINDLASS_PLUGIN_ADDR`. The process must serve HTTP on exactly that address.
- The process starts in the plugin directory with a small environment: `WINDLASS_PLUGIN_ADDR`,
  and `PATH`, `HOME`, `LANG`, `TZ` and `TMPDIR` copied from Windlass when Windlass has them
  set. Nothing else is passed, so a plugin does not see `DOCKER_HOST`, any other `WINDLASS_*`
  setting, or anything else in the panel's service environment. This changed in v0.66:
  before it, a plugin inherited the whole of the panel's environment. A value a plugin needs,
  such as an API key or an address, belongs in its own configuration file under the plugin
  directory, read relative to the working directory.
- Requests under `/api/v1/plugins/<name>/proxy/*` are authenticated by Windlass, forwarded to
  the plugin, and have that prefix stripped.
- Any signed-in user or API token can send `GET`, `HEAD` and `OPTIONS` requests through the
  proxy. Every other method needs the `member` role, or a token with Deploy and edit
  access, and so does opening a WebSocket, because once open it carries writes too.
  Anything less gets `403` from Windlass before the plugin sees it. This changed in v0.57:
  before it, a viewer could send any method and open a WebSocket.
- From v0.61, each of those writes, and each WebSocket when it opens, leaves one
  `plugin.request` entry in the audit log with the method and path. The query string is
  left out, and reads are not recorded.
- From v0.61, Windlass sets `X-Forwarded-For` to the one client address it settled on and
  `X-Forwarded-Proto` to `http` or `https`. It removes what the client sent in `Forwarded`,
  `X-Forwarded`, every `X-Forwarded-*` header, and 39 other names that proxies and CDNs use
  for the client's address (`X-Real-IP`, `True-Client-IP`, `CF-Connecting-IP` and the like),
  the scheme (`X-Scheme`, `Front-End-Https`, `CF-Visitor`), the host (`X-Original-Host`,
  `X-Host`) and the requested URL (`X-Original-URL`, `X-Rewrite-URL`), in hyphen or
  underscore spelling. `isForwardingHeader` in `internal/plugins/service.go` has the whole
  list. It is a list of known names, not every name a framework might read, so read the
  client's address and scheme from the two headers Windlass sets and from nowhere else.
  Before v0.61, whatever the client sent in these headers reached the plugin unchanged.
- A request trailer reaches the plugin as a name with no value, as it always has.
- The query string reaches the plugin exactly as the caller sent it, as it always has.
- Windlass does not tell the plugin who the caller is. A plugin that needs to tell users
  apart, or to allow some writes to members and not others, has to run its own sign-in.
- Windlass starts enabled plugins when it starts, and starts a plugin when it is enabled.
  It does not restart one that exits; until it is enabled again or Windlass restarts, the
  proxy answers `503 plugin_unavailable`. A plugin that is running but not listening on
  `WINDLASS_PLUGIN_ADDR` gets `502 plugin_unreachable` after two seconds.
- Disabling a plugin or stopping Windlass terminates the process. Persist required state under
  the plugin directory; do not depend on in-memory state surviving.

The `ui` field describes a plugin that serves HTML at its root. Windlass currently exposes the
proxy API but does not automatically add a navigation item or dedicated Settings screen.

## Build and install the example

```sh
cd plugins-sdk/example
CGO_ENABLED=0 GOOS=linux go build -o hello .
sudo mkdir -p /var/lib/windlass/plugins/hello
sudo cp hello plugin.json /var/lib/windlass/plugins/hello/
```

Enable it through the admin API:

```sh
curl -X POST -b <session-cookie-file> \
  https://windlass.example.com/api/v1/plugins/hello/enable

curl -b <session-cookie-file> \
  https://windlass.example.com/api/v1/plugins/hello/proxy/
```

Disable it with `POST /api/v1/plugins/hello/disable`.

## Security and resource guidance

Install only plugins you trust as much as Windlass itself. A plugin runs as the same system
user as the panel, so it can read what Windlass can read: the database, the encryption key,
project files including `.env`, and the Docker socket proxy on its loopback port. From v0.66
it no longer inherits the panel's environment, so it is not handed `DOCKER_HOST` or the
panel's settings, but that removes the addresses, not the access. Windlass gives it no API of
its own for any of these, and it does not sandbox it.

Requests reach the plugin's server without the caller's credentials. The proxy removes the
`Authorization` header and the `windlass_session` cookie, so the plugin process cannot
replay them against the Windlass API. Other cookies pass through. This changed in v0.57:
a plugin that read either of them will no longer see them.

That does not stop a plugin's own pages. They are served from the panel's origin, so a
script on them runs as whoever is viewing it and can call the API with their session.

Log to stdout/stderr, keep dependencies minimal, validate all plugin input, and never
assume the panel process will stay running.
