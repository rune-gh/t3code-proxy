# Development

Use the Go version in [go.mod](../go.mod) and the Bun version in
[web/package.json](../web/package.json). Install ShellCheck for script linting and Docker
for container builds. Read the [contribution guide](../.github/CONTRIBUTING.md) before
opening a pull request.

## Repository layout

| Task | Start here |
| --- | --- |
| Change a command or startup behavior | [`cmd/server`](../cmd/server), [`internal/cmd`](../internal/cmd), [`internal/doctor`](../internal/doctor) |
| Add a management endpoint | [`internal/api`](../internal/api), [`internal/api/handlers/management`](../internal/api/handlers/management), [`web/src/services/api`](../web/src/services/api) |
| Trace a provider request | [`sdk/api/handlers`](../sdk/api/handlers), [`internal/translator`](../internal/translator), [`internal/thinking`](../internal/thinking), [`internal/runtime/executor`](../internal/runtime/executor) |
| Change sign-in or token storage | [`internal/auth`](../internal/auth), [`internal/store`](../internal/store), [`sdk/auth`](../sdk/auth) |
| Investigate routing or quota | [`sdk/cliproxy/auth`](../sdk/cliproxy/auth), [`internal/quotahistory`](../internal/quotahistory), [`web/src/features/quota`](../web/src/features/quota) |
| Update configuration or models | [`internal/config`](../internal/config), [`internal/watcher`](../internal/watcher), [`internal/registry`](../internal/registry), [`cmd`](../cmd) |
| Change the web panel | [`web/README.md`](../web/README.md), [`web/src/features`](../web/src/features), [`internal/managementasset`](../internal/managementasset) |
| Embed the hub or write a plugin | [`sdk/cliproxy`](../sdk/cliproxy), [`examples`](../examples), [`internal/pluginhost`](../internal/pluginhost) |
| Test a cross-package change | [`test`](../test), [`web/tests`](../web/tests). Keep Go unit tests beside their packages. |
| Change installation or packaging | [`scripts`](../scripts), [`deploy`](../deploy), [`Dockerfile`](../Dockerfile), [`.github/workflows`](../.github/workflows) |

Keep new scripts in `scripts/`, service definitions in `deploy/`, and guides in `docs/`.
GitHub reads the community policies from `.github/`. Keep the Compose files and config
templates at the root. Compose resolves relative paths there, and remote storage setup
reads `config.example.yaml` from the working directory.

## Makefile targets

Run `make help` for the full list. To build a hub with the current panel, run these
commands from the repository root.

```sh
make web
make build
```

Follow [first-run setup](setup.md#from-source) to create a private `config.yaml` and start
the binary. For a container build, run `make docker`. See [Docker setup](setup.md#docker)
to run the hub with Compose.

## Web panel

The panel is a Vite app in `web/`. The production build is a single `web/dist/index.html`.
`make web` copies it to `internal/managementasset/embedded/management.html`, which the Go build
embeds. That file is not committed; a binary built without it serves a placeholder page at
`/management.html`.

For panel work, run the Vite dev server:

```sh
cd web
bun install --frozen-lockfile
bun run dev
```

Open `http://localhost:5173/?fixture=quota-history#/quota` for a logged-in dev session backed by
sample data, with no hub running. The fixture works on the other routes too, such as
`#/auth-files`, `#/routing`, `#/ai-providers` and `#/config`. It is compiled out of production
builds.

To work against a real hub, open `http://localhost:5173/`, enter the hub's URL under **Hub
address**, and log in with its management secret. A local `make run` hub at
`http://127.0.0.1:8317` works well for this.

Before you push panel changes, run `make test-web`.

## Tests

Run a package or a named test while working. The Makefile sets `GOFLAGS=-trimpath` so
Go can reuse its build and test caches across worktrees.

```sh
make test PKG=./internal/repolint
make test PKG=./test RUN=TestT3CodeContract
```

The [T3 Code tests](../test/t3code_contract_test.go) check the request and response formats
for `GET /v0/management/auth-files`, `POST /v0/management/api-call`, and
`POST /v0/management/reset-quota`. The [route snapshot](../internal/api/testdata/v0_management_routes.txt)
covers all v0 management routes. Add new features under `/v8/management`.

Run `make verify` before submitting a change. It checks Go formatting, runs `go vet`,
runs ShellCheck when installed, tests the main Go module, builds the server, and runs the
panel tests, lint, and build. [CI](../.github/workflows/ci.yml) also checks the CLI, scripts,
Compose files, and Windows behavior.

### Quota forecast tests

From the repository root, run the rolling backtests and reset boundary tests with Bun.

```sh
cd web
bun test tests/quotaBurnBacktest.test.ts tests/quotaCycles.test.ts tests/quotaEarlyReset.test.ts tests/quotaResetsDst.test.ts
```

The [synthetic fixture](../web/tests/fixtures/quotaCycles.ts) generates three weeks of
ten-minute polls for two weighted accounts. It counts work separately so missing polls
and refills cannot change the expected usage. Each hourly forecast sees only readings
available at that hour. Tests score provisional estimates too and check coverage and
mean absolute error separately for busy hours. The thresholds detect regressions in this
workload. They do not predict accuracy for a particular account.

## Releases

Releases are cut from a version tag. The version comes from the exact `v*` tag on `HEAD`;
untagged builds report `dev`.

1. Update [CHANGELOG.md](../CHANGELOG.md): move the entries under `Unreleased` to a new version
   heading.
2. Commit, then tag and push:

   ```sh
   git tag v<version>
   git push origin v<version>
   ```

3. The `release` workflow runs the tests, builds the archives with `make release`, attests their
   provenance, and publishes a GitHub release with the archives and `checksums.txt`. A tag that
   contains `-`, such as `v0.2.0-rc.1`, is published as a prerelease.
4. The same workflow builds and pushes the multi-platform image to `ghcr.io/rune-gh/t3code-proxy`.

[The release script](../scripts/release.sh) lists the service definitions and adapter to ship.
Update that list when adding or moving a deployment file.

To build release archives locally, run `make release`. Set `TARGETS` to limit the platforms, for
example `make release TARGETS="linux/amd64 darwin/arm64"`. Cross-built Linux and macOS archives
are built without CGO and cannot load dynamic library plugins; the container image is built with
CGO and can.
