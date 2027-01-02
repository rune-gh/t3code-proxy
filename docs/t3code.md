# T3 Code

After this page, T3 Code sends its configured providers' requests through your hub, and
**Usage → Limits** shows pooled limits for the accounts its usage reader supports. You need a
working hub from the [setup guide](setup.md). [Providers](providers.md) lists every subscription
and API-key upstream, its login flow and its client API surface.

Read [provider terms and data handling](provider-terms.md) before connecting an account.
Use an Anthropic API key for Claude. A client restriction does not grant permission to proxy
a subscription. The hub also checks the client for two account types. For these accounts, Claude subscriptions serve only Claude Code (including the Claude Code instance T3
Code runs), and Google Antigravity logins serve only the standalone Antigravity CLI. The hub
recognizes `agy` by its `antigravity/cli/…` User-Agent, and its ACP server's generate requests by
the `google-genai-sdk/… gl-go/… cl/…` User-Agent of the Go genai SDK built into it. Other clients
neither list nor reach those models unless an API key or another account supplies them.

T3 Code needs no plugin and no change on the hub. Requests go through the clients' own config
files, and limits come from the hub's management API.

## Where providers run

T3 Code runs a provider on the machine of the environment that owns the thread, with that
machine's Claude Code and Codex configuration. Configure the hub on that machine. Phones and other
devices that only view the thread do not matter here.

[Environments](environments.md) covers the verified `t3 serve`, `t3 connect`, service and pairing
commands, including Windows and WSL 2 on one PC. [Box setup](box-setup.md) gives an ordered SSH
checklist. Once you select a remote environment, its terminals and agents run on that box.

## Claude

Pick one of these on the environment's machine:

- Point that machine's Claude Code at the hub as in the setup guide (`ANTHROPIC_BASE_URL` and
  `ANTHROPIC_AUTH_TOKEN` in `~/.claude/settings.json`). Claude in T3 Code then uses the hub too.
- Add a separate Claude instance under **Settings → Providers** with its own config directory that
  holds the hub settings, such as `~/.claude-hub`.
- Set `ANTHROPIC_BASE_URL` and `ANTHROPIC_AUTH_TOKEN` as environment variables on a Claude
  instance in **Settings → Providers**, and mark the token as sensitive.

T3 Code's Claude model picker has a built-in list. It adds a model it lacks, such as Claude Mythos
5.1 and 5.2, only when Claude Code reports it, and Claude Code behind the hub learns models from
the hub only with gateway model discovery. Turn it on next to the hub settings:

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "https://<hub>.<tailnet>.ts.net:8317",
    "ANTHROPIC_AUTH_TOKEN": "<hub access key>",
    "CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1"
  }
}
```

Claude Code then reads `GET /v1/models` from the hub in the background and keeps the list in
`~/.claude/cache/gateway-models.json`, so the new models appear from the next Claude Code start.
It keeps only IDs that contain `claude`, and the hub lists only Claude models there, so the Claude
picker shows Claude models only. To pick other providers' models in Claude Code as well, set
`claude-code.disable-cloaking-model-list: false` on the hub: its Anthropic model list then also
gives them cloaked `claude-fable-5-dd-…` IDs (never models reserved for another client, such as
Antigravity's).

T3 Code never drops a model from its Claude picker once Claude Code has reported it. If the hub
ever served cloaked IDs (before `disable-cloaking-model-list` defaulted to `true`, or while it was
`false`), the picker keeps listing GPT, Gemini, Grok and Mistral entries after the hub stops serving
them. To clear them, stop T3 Code, remove the `claude-fable-5-dd-…` entries from
`~/.t3/caches/claudeAgent.json` (or delete the file; T3 Code probes Claude again on start), then
start T3 Code.

## Codex

Point the machine's Codex at the hub in `~/.codex/config.toml` as in the setup guide. In T3 Code,
choose **Use existing CLI** for Codex. That option reads `config.toml`. **Continue with ChatGPT**
signs in directly and does not go through the hub.

Codex signed in with a hub access key downloads a model list only when its provider names one
with `model_catalog_url`. Without it Codex offers only its built-in list, so models the hub gains
later (a new GPT release) never appear. Point `model_catalog_url` at the hub:

```toml
model_provider = "hub"

[model_providers.hub]
name = "t3code-proxy hub"
base_url = "https://<hub>.<tailnet>.ts.net:8317/provider/codex/v1"
model_catalog_url = "https://<hub>.<tailnet>.ts.net:8317/provider/codex/v1/models"
wire_api = "responses"
requires_openai_auth = true
supports_websockets = true
```

Codex then reads the catalog from the hub with the same access key, keeps it for five minutes and
refreshes it on its own, so nothing has to run on a timer. Do not also set `model_catalog_json`:
a fixed catalog file replaces the live one. `/provider/codex/v1` lists only the Codex accounts'
models and serves everything Codex calls (Responses over HTTP and WebSocket, compaction, search).
Keep `supports_websockets = true`: with it and session affinity, only what is new in each turn is uploaded.
The Codex account itself needs no setting ([details](providers.md#codex-over-websockets)).

## Antigravity (Gemini)

The hub can serve a Google account's whole Antigravity catalogue (Gemini, and the Claude and
GPT-OSS models Google offers) to T3 Code's Antigravity provider. Two pieces make that work.

- **The Antigravity-only endpoint.** The Antigravity CLI's gateway mode takes its model list from
  the endpoint it is pointed at. `https://<hub>/provider/antigravity` lists only the hub's
  Antigravity accounts, so the CLI never offers your Claude or Codex subscription models. For
  `antigravity/cli/` requests it expands each thinking-capable model into its supported effort
  variants and deduplicates aliased base/suffixed IDs so T3 Code shows one entry per model with
  its effort levels under **Effort**.
- **The standalone CLI.** T3 Code's bundled Antigravity runtime ignores gateway mode and always
  offers its own fixed Gemini list. The standalone `agy` CLI (1.5.9 or later) honours it.
  [`deploy/t3code/agy-acp`](../deploy/t3code/agy-acp) starts `agy acp` for T3 Code, renames
  the session modes between the two runtimes (`auto_edit` and `yolo` both map to `accept-edits`
  for `agy`, while preserving `yolo` in responses back to T3 Code so Full access is not downgraded
  to Accept edits), and clamps out-of-range `thought_level` updates to the active model's offered
  levels; everything else passes through unchanged.

Setup on the machine running T3 Code:

1. Install the standalone CLI so `~/.local/bin/agy` exists.
2. Copy `deploy/t3code/agy-acp` to a folder of its own, for example `~/.local/share/t3-hub/`,
   and link T3 Code's `localharness_external` next to it (T3 Code checks for it before it accepts
   a custom runtime):

   ```sh
   ln -s ~/.t3/tools/antigravity-acp/<platform>/versions/<version>/localharness_external \
     ~/.local/share/t3-hub/localharness_external
   ```

3. In **Settings → Providers → Antigravity**: sign-in method **Gemini API key** with a hub access
   key, **Binary path** set to the copied `agy-acp`, and these environment variables (mark the
   key as sensitive):

   ```text
   AGY_LLM_GATEWAY_URL=https://<hub>/provider/antigravity
   AGY_LLM_GATEWAY_API_KEY=<hub access key>
   GOOGLE_GEMINI_BASE_URL=https://<hub>/provider/antigravity
   ```

4. Start one Antigravity thread. T3 Code fills the model picker from the first session.

Clearing the binary path returns to T3 Code's bundled runtime and its fixed Gemini list.

## Grok Build (Cursor)

T3 Code's Grok Build provider runs the Cursor SDK. Cursor runs the models on its own servers, so
the hub relays the SDK's calls with your Cursor API key and cannot send them to an xAI account.
The key stays on the hub.

1. On the hub, save the key as `cursor.json` in the auth directory:

   ```json
   {"type": "cursor", "api_key": "<Cursor API key>", "email": "<label>"}
   ```

2. Set `CURSOR_BACKEND_URL` to `https://<hub>/cursor` in the environment of the T3 Code
   server process. The SDK reads it there, and a provider's own environment does not reach it. The
   macOS app does not take it from your shell profile. Run
   `launchctl setenv CURSOR_BACKEND_URL https://<hub>/cursor` at each login, before T3 Code
   starts.
3. In T3 Code's Grok Build provider, set `CURSOR_API_KEY` to a hub access key, then restart T3 Code.

Set both values together. With only one of them, sign-in fails.

Give Grok Build its own hub access key. T3 Code's usage history always calls Cursor directly, so it
sends this key to Cursor, which refuses it. That history stays empty.

The hub relays only the calls Grok Build makes. It answers any other Cursor path with 404 and logs
`cursor relay: path is not relayed`, which is the first thing to check after a T3 Code update. An
agent run spans several calls on one account, so the hub uses the first enabled Cursor key and does
not rotate. Requests to this route are never written to the request log.

A frontend auth plugin that reads request bodies blocks agent runs, because a run keeps its
request open. Use hub access keys, or a plugin that omits the body.

## OpenCode

By default, OpenCode takes its model catalog from a models.dev-style URL. The hub serves its own catalog at
`https://<hub>/opencode/<access key>/api.json`: every model the hub serves, under one provider
called `t3code-proxy`, refreshed by OpenCode every few minutes. Claude models use the Anthropic
Messages API, Codex models the Responses API, and the rest OpenAI chat completions, all on the hub.
The catalog also includes OpenCode's own `opencode` provider, copied from models.dev every hour,
so OpenCode's free models (`opencode/big-pickle` and the other `-free` models) still show up.
OpenCode sends those requests to opencode.ai itself, under OpenCode's free-usage limits; they do
not pass through the hub, and other hub clients cannot use them.
OpenCode cannot send a header with that fetch, so the access key is in the path; the hub masks it
in its logs.

1. Enable OpenCode in **Settings → Providers** on the environment's machine. Its driver is off
   until you do.
2. Give the instance these environment variables, the first two marked sensitive:

   ```sh
   OPENCODE_MODELS_URL=https://<hub>.<tailnet>.ts.net:8317/opencode/<access key>
   T3CODE_PROXY_API_KEY=<access key>
   OPENCODE_AUTH_CONTENT={}
   ```

   `OPENCODE_AUTH_CONTENT={}` hides OpenCode's own saved logins from this instance. OpenCode
   1.18 fails to load its providers when a saved login names a provider the catalog lacks.

3. Pick a `t3code-proxy/<model>` or `opencode/<free model>` model in the thread. The instance
   lists only those; your own OpenCode setup outside T3 Code is unchanged.

To give OpenCode just the two Mistral budgets and OpenCode's free models, configure the hub:

```yaml
client:
  opencode:
    providers:
      mistral: Mistral $15
      mistral-vibe: Mistral $150
```

The keys match the names in `/provider/<name>/v1`. The catalog then lists each allowed
provider under its own short label (trailing parenthetical notes are stripped) and scoped URL,
and includes only explicitly free, zero-priced OpenCode offerings under the `OpenCode` provider
name (which T3 Code displays with no sub-provider label). An empty `providers: {}` allows only
those free offerings. The hub returns HTTP 403 when a recognized OpenCode client uses the
general API or another provider. It identifies the client by its OpenCode headers. A shared hub
key still grants its normal access to other clients.

For OpenCode profiles with locally configured providers, remove any general hub provider
and its `provider.use` allowance from each active config, including `OPENCODE_CONFIG_DIR`.
Check any scheduled catalog refresh for writes that could recreate it. Keep the two scoped
Mistral base URLs, set their provider names to `Mistral $15` and `Mistral $150` (without
parenthetical notes or redundant suffixes on model display names), leave the `opencode`
provider unlabelled, then run `opencode reload` and check `opencode models` in the same
profile as T3 Code.

The standalone hub reserves its Claude subscription credentials for Claude Code and its Google
Antigravity logins for the Antigravity CLI. OpenCode lists a model when an eligible credential
supplies it, such as an Anthropic or Gemini API key or an upstream with `reserved-for: opencode`.
Asking for a reserved model by ID returns `403` unless an eligible credential also supplies it.
See [Mistral](#mistral-opencode-and-vibe).

A fixed model list in `~/.config/opencode/opencode.json` is not updated by the hub. Remove
Antigravity and Claude subscription models from it by hand, or point OpenCode at the catalog
above instead. To add the hub's new models to a fixed list as they appear, run
`scripts/t3-model-sync.mjs` (see [New models](#new-models)).

## Mistral (OpenCode and Vibe)

Mistral has two monthly budgets on one account: API usage and Vibe Code. Which one a request
draws on depends on the key that sends it: a key made in the Mistral console draws on the API
budget, and the key Mistral Vibe gets when you sign in with Mistral draws on the Vibe Code budget.
To run both through the hub, give the hub both keys as two upstreams.

1. Keep the console key as the `mistral` upstream (`api-keys.openai-compatibility`, base URL
   `https://api.mistral.ai/v1`) with `discover-models: true`. OpenCode and other clients use it as
   `<model>`.
2. Add the Vibe key as a second upstream with the same base URL, `discover-models: true` and
   `prefix: vibe`, and set `force-model-prefix: true`. Its models are then reachable only as
   `vibe/<model>`, so nothing else spends the Vibe budget by accident. On macOS, Vibe keeps its key
   in the keychain under the service `ai.mistral.vibe`.
3. With `discover-models`, the hub reads Mistral's `GET /v1/models` with the upstream's first key
   (the next key if Mistral refuses it) at startup and about hourly after, and lists every chat model there, a new release included,
   with Mistral's display name, context window, image input and reasoning levels. Models are no
   longer listed by hand. List one under `models:` only to override it: the entry wins over what
   Mistral reports, for example `thinking: {levels: [high]}` to hide "thinking off". A model
   Mistral drops disappears from the hub at the next successful read; a failed read keeps the
   last list. `GET /v8/management/models/discovered` shows the models the hub found that `models:`
   does not declare, with the upstream's name as the provider.

   Mistral bills cached input at a fraction of the normal price, and its
   [prompt caching](https://docs.mistral.ai/inference/conversations/advanced/prompt-caching) looks
   for the `prompt_cache_key` of the conversation. The hub adds one to every request it sends to
   `api.mistral.ai`: the client's own key if it sent one, otherwise an opaque key made from the
   client's session. Nothing has to be configured. To check it, compare the cached input tokens of
   a long chat; `support-prompt-cache-key: false` on the upstream stops the hub from adding keys.
4. Choose the client that spends the Vibe budget:
   - **OpenCode.** Set `reserved-for: opencode` on the Vibe upstream. Only OpenCode lists and
     uses the `vibe/<model>` models, in its catalog as `t3code-proxy/vibe/<model>`. Every other
     client, Mistral Vibe included, neither lists them nor reaches them: asking for one returns
     `403 ... available only through OpenCode`. The hub recognizes OpenCode by its
     `opencode/...` User-Agent or its `x-opencode-client` header. Point Vibe at the console
     key's models (`name = "<model>"`) if it should keep working on the API budget.
   - **Mistral Vibe.** Leave `reserved-for` unset and point Vibe at the hub in
     `~/.vibe/config.toml`: a `mistral` provider with
     `api_base = "https://<hub>.<tailnet>.ts.net:8317/v1"`, `backend = "mistral"`,
     `preserve_api_base = true`, and `api_key_env_var = "MISTRAL_API_KEY"`, with the hub access
     key in `~/.vibe/.env`. Add each model as `[[models]]` with `name = "vibe/<model>"` and the
     alias Vibe shows, such as `mistral-medium-3.5` for `vibe/mistral-vibe-cli-latest`. T3 Code's
     Mistral Vibe agent (ACP) reads the same files, so it follows.

```yaml
routing:
  force-model-prefix: true
api-keys:
  openai-compatibility:
    - name: mistral
      base-url: https://api.mistral.ai/v1
      keys: [{api-key: "<console key>"}]
      discover-models: true
    - name: mistral-vibe
      prefix: vibe
      reserved-for: opencode
      base-url: https://api.mistral.ai/v1
      keys: [{api-key: "<Vibe key>"}]
      discover-models: true
      models:
        # Optional: an entry overrides what Mistral reports for that model.
        - name: mistral-vibe-cli-latest
          thinking: {levels: [none, high], zero-allowed: true}
```

Mistral Vibe can still spend the Vibe budget directly if it signs in to Mistral outside the hub.

The hub reads both budgets. The Overview page lists API usage and Vibe Code as separate rows with
their own reset, and each one's spending when you open it. Two keys of one Mistral customer are recorded as one account, so
neither allowance is counted twice. See [quota history](quota-history.md).

## Other upstream providers

The hub also serves Antigravity, Kimi, xAI, Devin, Meta, Google API keys, Vertex and
OpenAI-compatible upstreams. Use the client configuration and model selection in
[providers](providers.md#point-clients-at-the-hub). For example, a Codex instance pointed at the
hub can select an exposed model from another upstream. Check the model's supported tools and
modalities before relying on it for a coding task.

## Add the hub as a usage provider

A Claude connection that uses `ANTHROPIC_AUTH_TOKEN` does not report subscription limits by
itself. To see the limits of the accounts behind the hub, add the hub:

1. Open **Settings → Providers → Usage providers → Add hub**.
2. Choose the environment that connects to the hub. Its machine must be on your tailnet.
3. Enter the hub URL, `https://<hub>.<tailnet>.ts.net:8317`, and the management secret (not the
   access key).

Remove the hub from the same section when you no longer need it. Adding a usage provider does not route requests. The management secret grants full
administrative access. Only provide it to an environment you trust to manage the hub.

## What appears under Limits

**Usage → Limits** pools the accounts per provider. You read one figure per window, such as the
5-hour and weekly windows, with a bar that has one segment per account. Claude's model-scoped
weekly limits, such as the Opus weekly limit, keep their own values. An account that is signed in
on an environment and also on the hub counts once.

T3 Code reads the hub's Codex, Claude, xAI (shown as Grok) and Antigravity accounts. Accounts for
other providers on the hub are not shown.

The hub web panel has its own quota views and plan-aware pool charts. Its Claude and Codex
charts let you weight accounts by plan. Configure those weights to match your subscriptions.
The [capability table](providers.md#capability-table) gives the panel's coverage, and
[quota history](quota-history.md) describes the recorder. T3 Code reads provider usage through
the management endpoints below. Current hubs store plan weights on the hub. Older hubs keep them in the browser.

## Reset credits

Codex accounts can hold banked reset credits. T3 Code shows the count in each account's details.
Select an account and choose **Use reset** to redeem one; the account's Codex limits are restored
right away.

The web panel's Overview page shows banked resets for every provider that has them (Codex, Claude,
Grok and Antigravity) and has its own **Use reset** action. See
[quota history](quota-history.md#banked-resets).

## New models

The hub lists a model as soon as an account can use it, before the community catalog has it:
Codex and Antigravity accounts are re-read every 15 and 30 minutes, Claude and xAI accounts every
hour, and OpenAI-compatible upstreams with `discover-models: true` every hour (see
[Mistral](#mistral-opencode-and-vibe)). `GET /v8/management/models/discovered` shows what the hub
found that the catalog or the upstream's `models:` list lacks, and why a model is not listed.

T3 Code reloads Codex and Claude model lists on its own, but not Antigravity's, and Grok keeps its
own cache. OpenCode and Mistral Vibe list hub models from their own config files. Run
`scripts/t3-model-sync.mjs` after each machine's 5-minute hub refresh job. It
compares the hub's Antigravity and xAI lists with the last run and asks T3 Code to reload only the
provider whose list changed. It reads the hub address and access key from the Codex hub provider
in `~/.codex-hub/config.toml` (or `~/.codex/config.toml`). It keeps its state and log next to
itself when installed on its own, or in `~/.local/state/t3-model-sync`
(Windows: `%LOCALAPPDATA%\T3ModelSync`) when run from a git checkout; `--state-dir` overrides both.

The script also edits the two config files. The first time it sees a config, it records the
models the hub lists and adds nothing, so your curated list stays as it is. Afterwards it adds
each model the hub newly lists, reloads the instance and waits until T3 Code lists it:

- **OpenCode.** For each enabled OpenCode instance, it reads `opencode.json` in the instance's
  `OPENCODE_CONFIG_DIR` and compares each provider pointing at the hub with the hub's
  [OpenCode catalog](#opencode), matching them by base URL. A provider's first sighting records
  its catalog and local models. New models get the same shape as the hand-written entries: name,
  limits, and one reasoning variant per effort, with `none` as `off`. A model the hub lists by
  its bare ID gets a readable name, so `mistral-5-flash` shows as Mistral 5 Flash. Mistral lists several IDs
  for one model (`zai-glm-5`, `zai-glm-latest` and `glm-5-latest` are all `zai-glm-5-3`), so an ID
  the hub names after another ID of the same provider is not added, and is hidden with
  `"disabled": true` if the file already lists it. If the hub stops listing a provider for 2 runs,
  for example because its upstream is disabled, all its models are hidden until it is back. To
  keep a hidden model, remove its `"disabled": true`; the script won't hide it again. The
  config's default models are never hidden. When `--opencode-config` is omitted, a separate
  default `~/.config/opencode/opencode.json` (`$XDG_CONFIG_HOME/opencode/opencode.json`) that
  points at the hub is also synced the same way, without reloading T3 Code.
- **Mistral Vibe.** If the instance `vibe` is enabled and `config.toml` in its `VIBE_HOME`
  (default `~/.vibe`) has a provider pointing at the hub, it compares the `vibe/` models from
  `/provider/mistral-vibe/v1/models` and appends a `[[models]]` block, aliased by the model ID,
  for each new one. A comment marks each block it adds. It adds nothing when a `[[models]]`
  entry already uses the name or alias.

For each enabled Cursor instance (T3 Code's Grok Build), with or without the hub relay, the
script also hides the models your plan doesn't include. Current plans have one weekly pool for Auto,
Grok and Composer, and every other model is paid from prepaid credit. The script reads the plan's
pools and models from T3 Code's cache and sets the hidden models in T3 Code's settings, including
models Cursor adds later. If your plan has an allowance for other models, it hides none and shows
the ones it hid. To keep a hidden model, show it again in T3 Code's provider settings; the script
won't hide it again.

Apart from hiding, it never changes or removes entries it did not add, and it does not add a model
again after you delete it. It removes its own entries after the hub has dropped them for 2 runs,
unless you edited them (or, in Vibe, added a `[models.<x>]` table after the block). To keep an
entry, edit it, or in Vibe remove the comment above the block. It copies each file once before its
first write, to `<file>.bak-t3-model-sync-<time>`, and writes it atomically, keeping the
indentation and key order. If T3 Code still does not list a change after 3 runs, the script logs
`refresh-abandoned` and stops reloading for it. `--dry-run` reports what it would change without
writing anything or reloading T3 Code.

## How T3 Code talks to the hub

T3 Code calls three endpoints under `/v0/management`, each with
`Authorization: Bearer <management secret>`:

| Endpoint | Purpose |
| --- | --- |
| `GET /v0/management/auth-files` | List the accounts on the hub. |
| `POST /v0/management/api-call` | Have the hub call a provider endpoint with an account's token. The token stays on the hub. |
| `POST /v0/management/reset-quota` | Clear an account's cooldown on the hub. |

These endpoints are a supported compatibility contract. `test/t3code_contract_test.go` pins their
request and response shapes, so a change that would break T3 Code fails the test suite.

T3 Code reaches them over Tailscale, so `management.allow-remote` must be `true`. The installer's
config sets it.
