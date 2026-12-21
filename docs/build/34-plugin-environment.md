# 34 Plugins stop inheriting the panel's environment

Status: built 21/12/2026 on `v066/u4-plugin-env`, unit U4 of the v0.66 host hardening plan
approved by Pablo on 09/12/2026. Not part of the MCP scaffold. This changes the plugin SDK
contract (AGENTS.md rule 5) and says so in the SDK README and the release notes.

## Touches

- `internal/plugins/service.go`
- `internal/plugins/service_test.go`
- `internal/config/config.go` (comment only)
- `internal/config/config_test.go` (comment only)
- `plugins-sdk/README.md`
- `docs/security.md`
- `docs/upgrading.md`
- `docs/build/34-plugin-environment.md`

## Fills

- `internal/plugins/service.go`: `pluginEnv` builds the whole environment of a plugin
  process: `PATH`, `HOME`, `LANG`, `TZ` and `TMPDIR` copied from the panel when set
  (`pluginEnvKeys`), then `WINDLASS_PLUGIN_ADDR`. `start` uses it in place of
  `os.Environ()`. `start` is the only place a plugin process is launched.
- `plugins-sdk/README.md`: the contract lists the environment; the security section no longer
  says a plugin inherits the panel's environment and still says it is not sandboxed.
- `docs/security.md`, `docs/upgrading.md`: the same change, and a v0.66 upgrade note.

Checked before choosing the list: the only variable the repo's plugins read is
`WINDLASS_PLUGIN_ADDR` (`plugins-sdk/example/main.go`); the SDK has no other code. The plugin
starts with its directory as the working directory, as before, so its own config file is
found by a relative path.

Decision: the plan's list is used as written. `LC_*`, `USER` and `SHELL` are not passed; a
plugin that needs a locale beyond `LANG` sets it itself.

## Release notes sentence for plugin authors

Plugins no longer inherit the panel's environment: a plugin now starts with
`WINDLASS_PLUGIN_ADDR` plus `PATH`, `HOME`, `LANG`, `TZ` and `TMPDIR` only, so it no longer
sees `DOCKER_HOST`, the other `WINDLASS_*` settings or any variable added to the panel's
service, and a plugin that needs a value like an API key should read it from its own
configuration file in its plugin directory.

## Risk

A third-party plugin that read a variable from the panel's environment, `DOCKER_HOST` or one
added to the service file for it, stops seeing it after the upgrade. That is the point of the
change, and the release notes and SDK README say it. The plugin still runs as the `windlass`
user and can reach what that user can, the socket proxy's loopback port included; this removes
the addresses it was handed, not the access.

## Done when

`TestPluginGetsOnlyItsOwnEnvironment` starts a real plugin process through `Enable` with
`DOCKER_HOST` and `WINDLASS_TEST_SECRET` set in the panel, and the process sees neither, no
`WINDLASS_*` but its address, the panel's `PATH` and `TZ`, and `WINDLASS_PLUGIN_ADDR` equal to
its loopback address. It fails on the old code. `make test`, `make lint`, `go vet` and CI pass.
