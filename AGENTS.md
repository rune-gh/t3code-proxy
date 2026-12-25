# AGENTS.md

t3code-proxy is a Go hub that pools subscription and API-key logins and serves
OpenAI/Claude/Gemini/Codex-compatible APIs. The React panel in `web/` is embedded into the binary.
GitHub: `rune-gh/t3code-proxy` (a fork; pass `-R rune-gh/t3code-proxy` to `gh`). The Go module path
is `github.com/rune-oai/t3code-proxy`.

Run `make help` to list targets. Run `make fmt` after Go changes and `make verify` (what CI runs)
before handoff. Test with `make test PKG=./path RUN=TestName`, not bare `go test`: it shares cached
results between worktrees. `internal/repolint` and `internal/api` tests enforce the mechanical rules: banned
imports, `log.Fatal`, English comments, executor package layout, the frozen `/v0/management`
surface, raw ojson writes, post-connect timeouts and sleeps in tests. `web/tests/repoRules.test.ts`
does the same for the panel: the v8-only API boundary, untranslated copy and design tokens. Their
failure messages explain the fix.

Rules no check catches:

- Reasoning effort goes through `internal/thinking`: build a canonical `ThinkingConfig`, then a
  per-provider `ProviderApplier` turns it into provider fields. Do not parse it anywhere else.
- In every executor request path, finish all built-in translation, normalization and injection
  first. Then apply user payload rules exactly once, last. This covers HTTP, streaming,
  WebSocket, continuation, retry/fallback, image and token-count paths. Later code may only frame,
  serialize, sign or validate. When you add a Codex request path, add a case to
  `internal/runtime/executor/codex_payload_rules_every_path_test.go`.
- `internal/translator/` is synced from upstream. Do not change it on its own. If a task needs only
  translator changes and `gh repo view --json viewerPermission -q .viewerPermission` is not WRITE,
  MAINTAIN or ADMIN, file an issue with the proposed code and stop.
- A change to `internal/home/` may need a matching change in the CLIProxyAPIHome repository.
- HTTP handlers must not panic. Return a meaningful status code instead. Never log secrets or
  tokens.
- Name a shadowed error after its call (`errStart := server.Start()`), and log errors from a
  deferred `Close`.
- In the panel, nothing moves when data arrives or after a click: skeletons and placeholders take
  the loaded content's size, and live text that changes length gets a fixed box.
