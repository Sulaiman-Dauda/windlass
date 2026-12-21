# 31 Socket proxy pinned by digest

Status: built 21/12/2026 on `v066/u1-proxy-digest`, unit U1 (H1) of the v0.66 host hardening
plan approved by Pablo on 09/12/2026. Not part of the MCP scaffold.

## Touches

- `install/install.sh`
- `install/docker-compose.install.yaml`
- `install/proxy_test.go`
- `docs/security.md`
- `docs/upgrading.md`
- `docs/build/31-proxy-digest.md`

## Fills

- `install/install.sh`: one variable, `PROXY_IMAGE`, near the top holds the proxy reference
  `ghcr.io/tecnativa/docker-socket-proxy:v0.4.2@sha256:1f3a6f303320723d199d2316a3e82b2e2685d86c275d5e3deeaf182573b47476`.
  The proxy unit's heredoc is now unquoted so the reference is written into the unit; its body
  has no other `$`, backtick or backslash. The `ExecStartPre` that pulled the tag on every start
  becomes `docker image inspect REF || docker pull REF` through `/bin/sh -c`, keeping the `-`
  prefix so a failed pull still leaves `docker run` to try, as before.
- `install/docker-compose.install.yaml`: the same reference for the `docker-proxy` service.
- `install/proxy_test.go`: `TestProxyImagePinnedByDigest` checks `PROXY_IMAGE` is a tag plus
  a sha256 digest, the compose file uses the same reference, and the unit the installer writes
  names the image only with the digest and pulls only when it is missing. The script-building
  part of `TestRerunRestartsChangedProxy` moved into helpers both tests share.

The digest is the multi-arch OCI index, looked up read-only on 21/12/2026 and agreed by four
methods: `skopeo inspect` (Digest), `sha256sum` of `skopeo inspect --raw`,
`docker buildx imagetools inspect`, and the registry's `Docker-Content-Digest` header for
`GET /v2/tecnativa/docker-socket-proxy/manifests/v0.4.2`.

## Risk

The installer runs as root, so the change is two lines of the unit and one variable. Docker
Engine 29.10.2 was checked in a throwaway Docker-in-Docker, with both the containerd image
store and the classic overlay2 store: `docker image inspect` fails before the pull, the pull by
`tag@digest` works, inspect then succeeds, and `docker run --pull=never` starts from that
reference. Existing systemd installs keep the old unit until the installer is rerun, because
the updater swaps only the binary; `docs/upgrading.md` says so, and U2 adds the Needs you row.
Bumping the proxy means changing `PROXY_IMAGE` and the compose image together; the test fails
if they differ.

## Done when

`TestProxyImagePinnedByDigest` fails on the old installer and passes on the new one,
`TestRerunRestartsChangedProxy` still passes, `bash -n` and shellcheck pass on `install.sh`,
and `go vet`, `go test ./...` and `make lint` pass. The CI installer smoke test starts the
proxy from the digest on a real runner.
