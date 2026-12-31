# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Changed

- Run the Docker Compose helpers with `sh scripts/docker-build.sh` or
  `.\scripts\docker-build.ps1`. For CLIProxyAPIHome nodes, see `HOME_JWT` in
  `.env.example`. Existing `.env` files and Compose commands still work.

### Fixed

- OpenAI-compatible requests honor rate limits reported inside successful HTTP
  responses. Truncated streams no longer restart when an interceptor hides the
  first chunk.
- Management commands reject trailing data and ambiguous authentication headers.
  API calls now limit request and response sizes. Panic reports omit request
  headers and panic values.

- Overview shows early quota refills and revised reset times, including the allowance left
  before a refill. Hourly drain and forecasts account for usage after resets and exclude
  long gaps in polling. Codex reset labels and countdowns use the same timestamp.
- Quota history preserves readings around resets in dense ranges and rejects oversized
  provider replies and incomplete Claude or Codex usage documents.

## [0.2.2] - 2026-12-27

### Security

- Updated Go to 1.26.12, Pion DTLS to 3.1.14, and Go networking packages to patched versions.
  Rebuild with a patched Go toolchain or install the new binaries.
- Updated Axios in the web panel and Vite, cross-spawn, and semver in the development tools.
  Run `bun install --frozen-lockfile` in `web/` before starting the demo.
- Excluded local hub data, quota history, live panel captures, and local environment files
  from Git and Docker build contexts. Use synthetic identities in test fixtures.

## [0.2.1] - 2026-12-27

### Fixed

- A background metadata save preserves newer sign-in requirements and credential versions.
- In Home mode, a late update can no longer restore a removed account in a shared session.
- SDK token-count callbacks can change translators without deadlocking the registry.

## [0.2.0] - 2026-12-27

### Added

- **Overview → Charts** compares provider forecasts, remaining quota, and hourly drain.
  Each provider has its own window selector. Try the [sample panel](README.md#try-the-panel-with-sample-data).
- `deploy/t3code/agy-acp`: runs the standalone Antigravity CLI as T3 Code's Antigravity runtime,
  so T3 Code shows the hub's whole Antigravity catalogue. Setup in `docs/t3code.md`.
- **Capacity by provider** on the Overview compares what each provider has left, weighted by plan.
  Cmd+K or Ctrl+K finds a page, and the account status filters show how many accounts they match.
- Claude routes accept gzip and zstd request bodies, and the OpenAI routes accept gzip besides zstd.
  With header passthrough on, a Claude 429 carries the `anthropic-ratelimit-*` headers.
- Requests to an OpenAI-compatible upstream on opencode.ai name their conversation in
  `x-opencode-session`, which OpenCode Go requires. See [providers](docs/providers.md#opencode-go).
- `websockets_http_clients: true` in a ChatGPT login file uploads only what is new in each turn for
  clients that speak HTTP, such as Claude Code and OpenCode. Off by default. See
  [providers](docs/providers.md#codex-over-websockets).
- **Reuse connections** in the settings of a Codex account (`proxy_connection_pool` in the login
  file, off by default) keeps the connection to ChatGPT open between HTTP requests, so replies
  start sooner. Each request first checks with a ping that the connection still works, and opens a
  new one if it does not.
- The Overview shows banked resets for Claude, Grok and Antigravity accounts as well as Codex, in
  the accounts tables and on the Resets calendar, each with **Use reset**. `/requests/api-call`
  returns `body_base64` beside `body` when an upstream answers with bytes that are not UTF-8.
- Claude and Grok models now appear as soon as your accounts can use them, before the
  community catalog lists them. Each Claude and xAI OAuth login reads its account's model list
  (`api.anthropic.com/v1/models` as Claude Code's own model discovery requests it,
  `cli-chat-proxy.grok.com/v1/models` for logins that chat through it) when it registers and about hourly after that, one read per provider at a time, backing off
  and honoring `Retry-After` on failure. Models the catalog lacks are listed for that login only,
  with the capabilities of their closest catalog sibling and the upstream's own name, context,
  output limit, effort levels and (for Claude) thinking type. Catalog entries keep precedence,
  excluded-models settings still apply, a failed read keeps the last list, a successful read
  drops models the account lost, and signing a credential in to another account discards its
  old list. Discovery is off with `--local-model` and in Home mode. The hub logs the first time
  it lists such a model, and `GET /v8/management/models/discovered` lists them, together with
  Antigravity models an account is entitled to that the hub leaves unlisted and why.
- `discover-models: true` on an OpenAI-compatible upstream lists the chat models its
  `GET {base-url}/models` reports, so a new Mistral model reaches clients, OpenCode's catalog
  included, without editing `config.yaml`. The hub reads the list with the upstream's first key
  (moving on to the next key when the upstream refuses one with 401 or 403) at startup and about
  hourly after, on the same schedule, backoff and fencing as account discovery. Each
  `openai-compatibility` entry keeps its own list, also when entries share a name. Models the payload marks as non-chat (`capabilities.completion_chat: false`) or
  deprecated with a past date are skipped. A discovered model gets alias = name = its ID,
  Mistral's display name, context window, image input and reasoning levels; prefix,
  `force-model-prefix` and `reserved-for` apply as to configured models, and a `models:` entry
  of the same name always wins. A failed read keeps the last list, and a model the upstream
  drops disappears at the next successful read. The hub logs each newly listed model, and
  `GET /v8/management/models/discovered` reports them with the upstream's name as provider.
- `reserved-for: opencode` on an OpenAI-compatible upstream gives its credentials to OpenCode
  alone, for example to spend Mistral's Vibe Code budget from OpenCode instead of Mistral Vibe.
  Other clients neither list nor reach its models (`403 ... available only through OpenCode`).
  The hub recognizes OpenCode by its `opencode/...` User-Agent or `x-opencode-client` header,
  and OpenCode's catalog (`/opencode/<key>/api.json`) includes the reserved models.
- `/provider/<name>/v1` serves the Responses WebSocket, `/responses/compact` and `/alpha/search`,
  so Codex can use `/provider/codex/v1` as its base URL. With `model_catalog_url` pointed at
  `/provider/codex/v1/models`, Codex signed in with a hub access key reads its model list live
  from the hub, so new models appear without a fixed catalog file.
- Codex models now appear as soon as your ChatGPT accounts can use them, before the community
  catalog lists them (GPT-6.2-Sol and GPT-6.2-Astra were missing from T3 Code and Codex model
  pickers). Each Codex login reads its own model list from ChatGPT when it registers and every
  15 minutes, and models the catalog lacks are added for that account's plan with the capabilities
  of their closest catalog sibling. Catalog entries keep precedence. Discovery is off with
  `--local-model` and in Home mode.
- Models newer than the catalog now route instead of failing with `unknown provider for model`.
  A request for a model no credential lists is adopted on the provider it belongs to: the
  request's `/provider/<name>` scope, a credential prefix or ID namespace (`vibe/...`,
  `devin/...`), or otherwise the provider serving the most models of its family (`claude`,
  `gpt`, `gemini`, `grok`, `mistral`, `devstral`, ...). This covers every provider, including
  Antigravity, plugins and OpenAI-compatible upstreams. The model copies the capabilities of
  its closest sibling, survives catalog and token refreshes, and reaches credentials added
  later. Excluded-models settings still apply and there is no cap; the provider's own error
  answers names it does not know. Claude Mythos 5.1 and 5.2 are also built-in Claude models.
- `GET /opencode/<access key>/api.json` serves the hub's models as a models.dev catalog for
  OpenCode's `OPENCODE_MODELS_URL`, so OpenCode lists models available to that client. The key in the path
  is masked in logs. The catalog also carries OpenCode's own `opencode` provider, copied from
  models.dev and refreshed hourly, so OpenCode's free models (`opencode/big-pickle` and others)
  stay listed. OpenCode calls opencode.ai for those itself; the hub does not proxy them.

- Provider-scoped client endpoints under `/provider/<name>` with filtered OpenAI, Anthropic and
  Gemini model catalogs, provider-pinned text execution and isolated session affinity. Named
  OpenAI-compatible upstreams such as `mistral` are supported. Antigravity CLI setup now uses
  its enterprise model gateway environment variables.

- Mistral monthly API and Vibe Code budget history for API-key upstreams on `api.mistral.ai`,
  with cached subscription plans and optional `budget` and `currency` window fields. These
  usage-only windows use account weight 1.
- Plan-aware routing and pooling. Each account's plan is resolved (Claude Pro, Max 5x, Max 20x;
  Codex Plus, Pro, and so on) and given a capacity weight, overridable under
  `routing.plan-weights` and readable at `GET /v8/management/routing/plan-weights`.
  `soonest-reset-first` spreads new conversations by plan weight where accounts are otherwise
  equal, and `routing.plan-headroom-reserve` keeps new conversations off accounts whose 5-hour
  window is nearly used while another account has room.
- Quota history and `soonest-reset-first` ranking for xAI, Antigravity, Kimi, Meta, Devin and
  quota plugins, next to Claude and Codex. With `quota-history.enabled: true`, an upgraded hub now
  polls the usage endpoints of all of these providers by default; `quota-history.providers`
  limits which ones.
- Web panel: the same pool card for every provider that reports renewing limits (from recorded
  history, or from the latest live read when the recorder does not sample that provider), with
  pooled figures in percent of the heaviest plan in the pool ("38% of 120%" for Max 5x + Pro),
  plan weights saved on the hub, a group picker for providers with many windows such as
  Antigravity, and Connect snippets for OpenAI-compatible tools, OpenCode, Gemini clients and
  Muse Code.
- Web panel Overview: a **Pools** / **Resets** switch. Resets is a calendar of every account
  window across providers (current, upcoming and elapsed windows with what was left unspent at
  each reset, banked Codex reset expiries with **Use reset**, monthly windows on the calendar
  month), with a **Next resets** list of the soonest resets and their unspent allowance, a window
  filter, and the Pools view's span controls. It replaces the old "Quota windows" timeline.
- Web panel: Mistral, read by the hub with an API key and present only in the quota history, gets
  a tab, a pool and calendar lanes; windows with a budget read in money beside percent.
- `scripts/migrate-windows.ps1`, which replaces a running CLIProxyAPI Scheduled Task with
  t3code-proxy: verified backup, detached switch, authenticated checks, automatic rollback, and a
  named-backup rollback. `t3code-proxy doctor -check-config` validates a config without starting
  a server.
- Guides for every provider, for T3 Code environments over Tailscale (including Windows with
  WSL 2), and an agent-readable box-setup checklist.

### Changed

- New installs leave full request logging off, limit log storage to 100 MB, and keep up to
  10 error logs. Upgrades preserve existing settings. [Review retention](docs/configuration.md#logs-and-usage-statistics).

- The hub logs one line when ChatGPT logins upload the whole conversation in every Codex turn only
  because `routing.session-affinity` is off, at start and when a config or login change makes it so.
- ChatGPT logins need no setting for fast Codex turns anymore. With `routing.session-affinity` and the
  official Codex client on a WebSocket, a login without a `websockets` field now works as with
  `websockets: true`: only what is new in each turn is uploaded. Set it to `false`, or use the panel's
  switch, to stay on HTTP. A network that lets a WebSocket open but passes nothing on, or that cuts it
  during turns, now leads to HTTP. A turn sent just as the connection dies ends after about 15 seconds,
  not up to five minutes.
- The Overview downloads only new quota samples when it polls, instead of seven days of history
  every minute. The hub sends a digest of the whole range along, and the panel reads everything
  again when its samples do not match it.
- Web panel Overview: Mistral's API usage and Vibe Code each have their own row, capacity, reset
  and place in the pool, weighted by the money they allow. An empty limit no longer marks the other
  one exhausted. Opening a row shows its spending.
- The Overview opens, redraws and shows account lines faster with dozens of accounts or more, and
  needs far less memory. It used to store a point for every account at every step of the pool
  forecast, and to work the forecast out again on every redraw.
- Web panel Overview: pool cards no longer show **First empty** and **Burn**. The recent burn rate
  is in the tooltip of the pool-empty estimate.
- The embedded model catalogs (used with `-local-model` and until the first remote refresh) match
  the community catalogs of 2026-12-11: GPT-6.2-Sol and GPT-6.2-Astra for Codex plans, Gemini Nano
  Banana 3, Gemini 4 Neon on Vertex, Muse Ember 1.1, and new Devin models (SWE-2.1, GPT-6.2,
  Gemini 4 Hydrogen and Neon, and Lightning variants). GPT-6.1 Terra leaves the Codex free tier.
  Antigravity's Gemini 4 Carbon, Hydrogen and Neon keep their 262144-token output limit.
- `/provider/<name>/v1/models` lists chat models newest first, then image, video and speech models,
  instead of alphabetically by ID, so the Grok CLI's picker no longer opens on Grok 3 Mini. A scoped
  `auto` model follows that order and resolves to the provider's newest chat model.
- The standalone hub reserves its Claude subscription credentials for Claude Code. OpenCode and other hub clients
  list and use models supplied by their eligible credentials, including Anthropic API keys.
- Long chats can reuse cached input on Mistral, Kimi and xAI. These providers find a conversation's
  cache by its `prompt_cache_key` (xAI also by `x-grok-conv-id`), and the hub sent none for clients
  that name their own session, such as OpenCode, Claude Code and Vibe. It now sends an opaque key
  that stays the same for a conversation and differs between conversations, sub-agents and hub
  access keys. A key the client sent is kept, Grok Build's own `x-grok-conv-id` reaches xAI as it
  was sent, and payload rules can still change or remove the key.
  `support-prompt-cache-key` on an OpenAI-compatible upstream now has three states: omitted means
  on for Mistral's own API and off elsewhere, `false` means the hub never adds a key. The panel
  offers the same choice.
- Google Antigravity logins are reserved for the standalone Antigravity CLI (`antigravity/cli/…`) the same
  way. OpenCode, Claude Code and other clients no longer list Antigravity's Gemini, Claude or GPT-OSS
  models, and a request for one gets `403` unless an API key or another account also supplies it.

- Web panel Overview: account cards are gone. Each row of an accounts table opens that account's
  full read in place (windows and resets, plan details, Claude extra usage, Codex banked resets
  and credit overage, xAI usage breakdown and pay-as-you-go, Antigravity groups, errors, and the
  per-account actions); accounts without a renewing window list in the same table form. The plan
  shares caption under the pool headline is removed (the weight editor stays behind the card's
  sliders button), and account emails are shown by default with a **Hide emails** toggle.

- A conversation bound by session affinity moves to another account before sending when the hub
  already knows a window governing that model is spent on the bound account.
- `soonest-reset-first` skips an account when any window governing the model is spent, and
  response headers newer than a recorded reading overrule it.
- Behavior change for hubs already on `soonest-reset-first`: the 5-hour headroom guard is on by
  default (`routing.plan-headroom-reserve: 10`; `0` turns it off), and tied accounts are spread
  by plan weight instead of evenly.
- New logo: a fox head in profile, white and silver on the black tile.
- Web panel Overview: an opened account is one line per fact, on the same columns as the table
  around it. Limits the table already shows are not repeated: opening a row adds each one's reset
  time under its meter. Banked resets show before the first live read, a refresh or a failed read
  moves nothing, and extra usage that is off takes one word. "Use reset" is the one way to spend a
  Claude or Codex reset; for Claude it turns into "Retry" when the answer was lost. On a phone the details fit the
  screen while the table scrolls.
- Requests of ChatGPT logins to the Codex backend are now zstd-compressed by default, as the
  official Codex client does. Long chats upload about 3.5 times fewer bytes. Requests under 8 KB
  and requests that are mostly images are sent as they are. If ChatGPT refuses a compressed request
  and accepts it uncompressed, the hub warns and stops compressing for an hour. Set
  `upstream.codex.upstream-request-compression: false` to switch it off. A configuration copied from
  an older `config.example.yaml` may contain that `false`; remove the line to get the default.

### Fixed

- A failed remote save no longer counts as a successful Codex renewal. Reauthorization can
  reuse the issued client ID. The panel writes credentials atomically and preserves explicit
  false settings when saving configuration.
- The hub honors explicit Claude account holds and Antigravity suspensions. Request preparation
  handles canceled waits and accounts that change during renewal.
- An interrupted Meta stream reports a failure. A terminal event carrying the response
  preserves its output.

- Codex switches accounts when a shared ChatGPT subscription reaches its limit
  (`subscription_sharing_usage_limit_exceeded`), which looked like an invalid request.
- An account's limit is remembered when the client cancels while it arrives. A canceled stream closes
  even when the provider has stalled.
- Gemini and Vertex: an error inside a stream gets its real status, a 429 rests the account as long as
  Google asks, and a broken stream no longer passes on a cut-off event.
- Kimi: a stream that is cut off or carries an error is reported as an error, not as a finished reply.
  Events over 1 MB pass.
- Codex models through other APIs: tool results that follow another user message are kept, audio input
  has the right shape, and Gemini clients get cached and reasoning token counts.
- The panel, the quota recorder and requests share one renewal of a Grok login. A refresh no longer
  drops an account's active cooldown.
- Plugins: streams that send several events at once are timed, and a canceled callback stops the model
  stream it was opening. A model an account lists twice is registered once.
- Logs: reading on no longer skips lines, and the Logs page keeps its place. Event streams sent without
  an explicit status reach the request log.
- A provider that breaks off a reply without a status, such as a reset HTTP/2 stream, no longer takes
  the account out for a minute. The hub asks again after 2 seconds, as after a 5xx.
- Codex with `model_catalog_url` on the hub, and no `model_catalog_json`, no longer downloads the model list again in every model
  call, and no longer waits for it. The hub passed on the version of ChatGPT's list, which never
  matches the hub's own.
- One HTTP 402, 403 or 404 response that does not say why no longer rests an account for 30 minutes
  or 12 hours. The rest starts at 2 seconds and grows while the refusals repeat. Answers that name a
  reason or a model keep the long rest. The hub now logs `account on hold` once per rest. See
  [Retries](docs/routing.md#retries).
- Windows: `t3code-proxy -stop -config <file>` stops the running hub cleanly. Task Scheduler can only
  kill it, which could lose a login that was being renewed. The installer uses it for updates and
  removal; the hub that runs during the first update to this version is still killed.
- Windows: updating with `install.ps1` no longer fails with "being used by another process", which
  left the machine without the hub's scheduled task. The installer waits until the old hub is gone.
- A Codex login with `websockets: true` no longer hangs or fails with its WebSocket. A turn that
  arrives on a connection that died more than 1.5 seconds ago is moved to a new one within about
  three seconds; it hung for up to five minutes. The hub sends pings for 30 seconds after each
  answer and before a later turn to know this. When no connection can be opened, turns run over
  HTTP for five minutes; before, every turn failed. Home mode only changes with response steering.
- Logins no longer stay locked out for five minutes when the hub starts before the
  network. A login whose access token has expired is tried again after 5 seconds, then at growing
  intervals up to the old five minutes, as long as its refresh token cannot have left the hub.
- Antigravity lists a model Google has released before the model catalog includes it. When an
  account's model list declares a thinking group the catalog lacks, such as `gemini-helium` on
  2026-12-18, the hub lists it as `gemini-helium-xhigh` with its effort levels, using the closest
  catalog model's limits. Exclusions still apply, and the catalog's own entry wins once it exists.
- A hub with thousands of accounts lists its models and goes quiet much sooner after a start or a
  config change. Registering each account's executor went over the whole account pool, and so did
  the Antigravity model refresh for every account that changed; it now looks at most once a second.
- Antigravity accounts' model lists refresh every 30 minutes (spread by ±20% per account)
  instead of every 3 hours, so a model Google enables reaches the hub sooner. A read that finds
  the same models, thinking groups and web search support changes nothing: it is not saved to
  the credential file and the account's models are not republished. Retry backoff still
  remembers failures for 6 hours. When the 32-entry `agy` model list leaves out models or effort
  levels, the hub logs which ones, once per distinct set.
- The hub starts answering sooner when quota history is on. It used to read every stored sample
  before its first answer; now it reads back only until each account's last successful reading is
  found. A damaged page among older samples is now logged instead of stopping the hub at start.
- Failed or rejected model catalog refreshes log each source and its error instead of a bare
  warning, and failed Codex account model reads log a warning instead of a debug line.
- Deleting many accounts no longer blocks the auth directory watcher. It waited about 128 ms for each
  removed file in turn, so an account added right after deleting 500 others took a minute to load. The
  waits now overlap. A deleted account no longer comes back when a request it was serving ends, or stays
  when its file was re-created just before.
- A model that every account's upstream rejects as unknown (Anthropic `not_found_error`, for
  example `claude-mythos-5-2`) now keeps answering `404 model_not_found`. Before, only the first
  request got the 404. Later requests got `503 auth_unavailable: no auth available`, which Claude
  Code shows as a temporary server problem and retries, including during context compaction.
  If only some accounts reject the model, the hub still answers with the retryable error.

- Multi-turn conversations with reasoning models on Mistral (GLM, DeepSeek, Magistral) no
  longer fail on their second turn with `422 extra_forbidden`. OpenAI-compatible clients such as
  OpenCode echo earlier reasoning back as `reasoning_content` and similar fields, and the hub adds
  a `reasoning_content` placeholder to Claude tool calls; Mistral rejects any of them. Requests to
  a `mistral.ai` upstream now drop those fields before payload rules run.
- A plain 403 from the hub, such as a model reserved for another client, now reports error code
  `permission_denied` instead of `insufficient_quota`, so clients no longer mistake an access
  refusal for an exhausted usage limit.

- T3 Code's Antigravity threads no longer fail with `403 ... available only through the Antigravity
  CLI`. Signed in with a Gemini API key, `agy acp` (1.5.18) sends its generate requests through
  Google's Go genai SDK, whose User-Agent is `google-genai-sdk/… gl-go/… cl/…` rather than
  `antigravity/cli/…`. The hub now recognizes that internal-build User-Agent as the Antigravity CLI.
- The OpenCode and Claude Code model catalogs give aliases with shared display names distinct labels
  and omit image, video, audio and embedding models that cannot handle chat.
- Claude Code's model picker (and T3 Code's Claude picker, which follows it) no longer lists every
  GPT, Gemini, Grok and Mistral model under cloaked `claude-fable-5-dd-…` IDs. Gateway model
  discovery made that cloaking visible. `claude-code.disable-cloaking-model-list` now defaults to
  `true`; set it to `false` to cloak again.
- Without cloaking, the Anthropic model list (`GET /v1/models` with `Anthropic-Version` or a
  Claude Code User-Agent) holds Claude models only, as documented. It used to list every other
  provider's model under its real ID and rely on Claude Code to drop them. T3 Code keeps every
  model Claude Code has ever reported, so a picker that saw the cloaked list before this release
  keeps those entries until T3 Code's provider cache is cleared (see `docs/t3code.md`).
- Antigravity logins are reserved for the Antigravity CLI on a standalone hub too. Their catalog
  was published through a path that skipped the reservation, so every client listed and could
  use Antigravity's Gemini, Claude and GPT-OSS models.
- Mistral reasoning models (Magistral, GLM 5.3 on Mistral) no longer break OpenAI-compatible
  clients such as OpenCode with "Invalid stream event". Mistral sends reasoning as an array of
  content parts; the hub now turns it into `reasoning_content` and plain-text `content`.
- Claude Code's gateway model discovery (`CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY`) sees the
  Claude subscription models again, so Claude Mythos 5.1 and 5.2 reach T3 Code's Claude model
  picker. Discovery sends `User-Agent: claude-code/<version>`, which the Claude Code check that
  reserves subscriptions for Claude Code did not recognize, so the hub left every subscription
  model out of its list. The discovery agent only lists models; sending a message still needs a
  full Claude Code request. `docs/t3code.md` shows how to turn discovery on.
- `deploy/t3code/agy-acp`: preserve `yolo` (Full access) when `agy` reports `accept-edits` back to
  T3 Code instead of unconditionally rewriting it to `auto_edit` (Accept edits), and clamp
  out-of-range `thought_level` updates to the active model's offered levels.
- Antigravity CLI `/v1beta/models` catalog: deduplicate effort-suffixed/aliased models and expand
  thinking-capable models into `agy`-supported effort levels (within `agy`'s 32-entry cap) so T3
  Code shows thinking levels under **Effort** instead of separate models.
- Config hot reload keeps working after the config file is saved by renaming a temp file over
  it, as many editors and tools do. The watcher used to watch the file itself, so after one
  such save every later change was ignored until the hub restarted. It now watches the config
  file's directory and filters events down to the config path.
- Two Mistral keys of one customer (a console key and a Vibe key) are recorded as one account,
  so the monthly API and Vibe Code budgets are not counted twice.

- `soonest-reset-first` no longer sends new work to an account it knows is spent while the
  account with allowance left is only on a short hold. Seen on a live hub: one "overloaded"
  answer put the usable Codex account on a five-minute hold and the next conversations were
  refused by the spent account with "usage limit reached", valid for two days. The hub now
  answers with a cooldown error and the short wait.
- Web panel Overview: **Refresh quota** on an account now updates its row and its pool too. The row
  kept the recorder's last sample, so one limit could read 65% in the row and 64% below it.

## 0.1.0

First release as t3code-proxy. The code base starts from CLIProxyAPI v8.0.72; see
[NOTICE](NOTICE).

### Added

- `soonest-reset-first` routing strategy: new conversations go to the account whose weekly limit
  resets first. Accounts without a recent reading are probed first, priority tiers still apply,
  and weights are ignored.
- Model-scoped weekly caps in `soonest-reset-first`: Claude accounts whose cap for the requested
  model family is spent are skipped while another account is available, and the scoped reset is
  used for ranking.
- Quota-history recorder (`quota-history.*`) that polls each Claude and Codex account's usage and
  stores it in a local database, with `GET /v8/management/quota-history` and
  `POST /v8/management/quota-history/refresh` (mirrored under `/v0/management`).
- `t3code-proxy doctor`, which checks the network, sleep settings, Tailscale, `tailscale serve`,
  the port, the config, the accounts, the service and linger.
- Installers for Linux and macOS (`scripts/install.sh`) and Windows (`scripts/install.ps1`) that
  verify the release checksum, generate the access key and management secret, and install a
  systemd user unit, a launchd agent or a Scheduled Task.
- `config.hub.example.yaml`, a minimal hub configuration.
- A new web panel compiled into the binary and served at `/management.html`, with Overview
  (pooled limits, quota charts and banked Codex reset credits), Accounts, Add account, Routing,
  Connect (ready-to-paste client config), Activity, Providers, Logs, Settings and System pages.
- Contract tests that pin the `/v0/management` endpoints T3 Code uses.
- Makefile, reproducible build and release scripts, CI and release workflows, and a container
  image at `ghcr.io/rune-oai/t3code-proxy` that runs as a non-root user.

### Changed

- The product, binary and container image are named `t3code-proxy`. The Go module is
  `github.com/rune-oai/t3code-proxy`.
- New installs store account logins in `~/.t3code-proxy`. An existing `~/.cli-proxy-api` is used
  when the new directory does not exist.
- The panel is served from the binary by default instead of being downloaded from a GitHub
  release. `management.panel-github-repository` still selects a downloaded panel when set.
- The web panel is English only.

### Removed

- Sponsor content, translated READMEs and the upstream provider logo set.

[Unreleased]: https://github.com/rune-gh/t3code-proxy/compare/v0.2.2...main
[0.2.2]: https://github.com/rune-gh/t3code-proxy/releases/tag/v0.2.2
[0.2.1]: https://github.com/rune-gh/t3code-proxy/releases/tag/v0.2.1
[0.2.0]: https://github.com/rune-gh/t3code-proxy/releases/tag/v0.2.0
