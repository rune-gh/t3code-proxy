# Working on t3code-proxy

This Go hub routes requests across provider accounts and embeds a React panel.
Use `-R rune-gh/t3code-proxy` with `gh`. The Go module is `github.com/rune-oai/t3code-proxy`.

[Find code by task](docs/development.md#repository-layout) · [Contribute](.github/CONTRIBUTING.md) · [Set up a hub](docs/agents.md)

## Build and test

- Run `make help` for targets. Use `make test PKG=./test RUN=TestT3CodeContract`
  for focused tests. Make shares Go's cache across worktrees.
- Run `make fmt` after Go edits and `make verify` before handoff.
  To embed the current panel, run `make web` before `make build`.
- Use synthetic fixtures. Never commit credentials or private traces.
  Update [Go](internal/repolint/repolint_test.go) and [panel](web/tests/repoRules.test.ts)
  baselines only for lower counts or reviewed exceptions.

## Preserve these contracts

- Add management features under `/v8/management`. Keep the [v0 routes](internal/api/server_management_v0_freeze_test.go)
  and [T3 Code request and response formats](test/t3code_contract_test.go) stable.
- Use `web/src/services/api/` for panel requests and `web/src/i18n/locales/en.json` for copy.
  Reserve space for loading states and changing values to prevent layout shifts.
- In `internal/thinking`, `ApplyThinking` gives suffixes precedence over body settings.
  Validate one canonical `ThinkingConfig` before translating it with a `ProviderApplier`.
- Put executor helpers in `internal/runtime/executor/helps/`. Use `ojson` and `base64`
  from `github.com/MoeForge/moego`. Mutate one `*ojson.Doc` and serialize once.
- Apply user payload rules exactly once, after all built-in translation, normalization,
  injection, and cleanup. Only framing, serialization, signing, and read-only validation
  may follow. Test every changed path, including streams, WebSockets, continuations,
  retries, fallbacks, images, and token counts. Extend the [Codex path tests](internal/runtime/executor/codex_payload_rules_every_path_test.go)
  for new Codex paths.
- Limit network timeouts to credential acquisition and the exceptions in the Go rules.
  Use controllable clocks or synchronization in timing tests.

## Check before editing

- For translator-only changes to `internal/translator/`, run
  `gh repo view rune-gh/t3code-proxy --json viewerPermission -q .viewerPermission`.
  Proceed with WRITE, MAINTAIN, or ADMIN. Otherwise file an issue with the goal,
  rationale, and proposed code, then stop.
- Check whether `internal/home/` changes need a matching CLIProxyAPIHome update.
- Return meaningful HTTP errors. Never panic in handlers, call `log.Fatal`, or log secrets.
  Use structured logrus fields, name shadowed errors after the call (`errStart`),
  and log deferred close errors.
