# Setup guide

At the end of this guide you have one always-on machine at home running t3code-proxy, reachable
from your other machines over Tailscale, with your chosen provider accounts and keys. Claude
Code and Codex on those machines send requests through it. The examples start with Claude and
Codex. [Providers](providers.md) covers every supported subscription login, API-key provider,
AI Studio/Vertex and OpenAI-compatible upstream.

The panel offers plan-aware pooled limits for supported providers. Check the
[capability table](providers.md#capability-table) for current coverage and [routing](routing.md)
for account selection.

If a coding agent is doing the setup for you, point it at the [guide for agents](agents.md).
Use [environments](environments.md) to run T3 Code on other machines and [box setup](box-setup.md)
for the ordered SSH checklist.

## Before you start: risks and rules

Check [provider terms and data handling](provider-terms.md) before connecting an account.
Use an API key intended for this integration. Only connect a subscription if the provider
explicitly permits the setup, including account routing and quota polling. Keep the hub private.

## 1. Pick the hub machine

The hub must:

- stay on all the time. If it sleeps, every client pointed at it stops working;
- run on a machine you control, with private access from your other devices.
  A home network or VPN does not change provider permissions.
- run Linux, macOS or Windows. An old desktop or a small home server is enough; the hub does no
  inference.

Why one machine: OAuth logins need regular refreshes, and one machine refreshing them avoids
several laptops fighting over the same grant. It also keeps your traffic coming from one home
address.

Install [Tailscale](https://tailscale.com/download) on the hub and on every machine that should
use it, all signed in to the same tailnet.

## 2. Install

### Linux and macOS

```sh
curl -fsSL https://raw.githubusercontent.com/rune-gh/t3code-proxy/main/scripts/install.sh | sh
```

The installer downloads the release archive for your CPU, verifies it against `checksums.txt`,
and installs to `~/.local/share/t3code-proxy` with a `t3code-proxy` link in `~/.local/bin`. On a
first install it writes `config.yaml` from `config.hub.example.yaml` with a freshly generated
client API key and management secret. It never overwrites an existing `config.yaml`, so you can
re-run it to upgrade. It then installs and starts the service (see step 4).

Options, from `sh install.sh --help`:

| Option | Effect |
| --- | --- |
| `--version <x>` | Install a specific release, for example `0.2.0`. Default: the latest. |
| `--dir <dir>` | Install directory. Default: `~/.local/share/t3code-proxy`. |
| `--bin-dir <dir>` | Where the command is linked. Default: `~/.local/bin`. |
| `--archive <file>` | Install from a local release archive. |
| `--no-service` | Do not install or restart the systemd or launchd service. |
| `--dry-run` | Print what would happen without changing anything. |
| `--uninstall` | Remove the binary and service; keep config, logs and accounts. |

To pass options through the pipe, use `sh -s --`:

```sh
curl -fsSL https://raw.githubusercontent.com/rune-gh/t3code-proxy/main/scripts/install.sh | sh -s -- --version 0.2.0
```

### Windows

In PowerShell:

```powershell
irm https://raw.githubusercontent.com/rune-gh/t3code-proxy/main/scripts/install.ps1 | iex
```

This installs to `%LOCALAPPDATA%\t3code-proxy`, adds that directory to your user `PATH`, writes
`config.yaml` the same way as on Linux (with `logging-to-file: true`, because a Scheduled Task has
no console), and registers a Scheduled Task named `t3code-proxy`. Run it from an elevated
PowerShell if you also want the task to start at boot, not only at logon. Download the script
first to pass options: `.\install.ps1 -Version 0.2.0`, `-Dir`, `-Archive`, `-NoService`,
`-DryRun`, `-Uninstall`.

### Docker

The image is `ghcr.io/rune-gh/t3code-proxy`. The repository's `docker-compose.yml` keeps every
mutable file in `./data` and publishes the API and the two OAuth callback ports on the host's
loopback only:

```sh
mkdir -p data
cp config.hub.example.yaml data/config.yaml
```

Edit `data/config.yaml`: replace both placeholder values and set `server.host` to `""`. Inside the
container the server must listen on all interfaces; the compose port mapping still binds it to
`127.0.0.1` on the host. The container runs as uid 10001; set `T3CODE_PROXY_UID` and
`T3CODE_PROXY_GID` to your own `id -u` and `id -g` so it can write to `./data`. Then:

```sh
docker compose up -d
```

`restart: unless-stopped` in the compose file keeps it running. Account files go to
`data/.t3code-proxy` because the container's home directory is `/data`.

To choose between the published image and a local build, run
`sh scripts/docker-build.sh` or `.\scripts\docker-build.ps1` from the repository root.

For a node managed by CLIProxyAPIHome, set `HOME_JWT` in a private `.env` file.
See the [environment template](../.env.example) for how to request one.
The [cluster configuration](../docker-compose.cluster.yml) publishes port 8317 on all host
interfaces. Restrict access to trusted hosts before starting the node.

```sh
docker compose -f docker-compose.cluster.yml up -d
```

### From source

You need Go 1.26 and, for the web panel, Bun. See [development](development.md).

```sh
make web
make build
```

This produces `bin/t3code-proxy` with the panel embedded. For a first run, copy
`config.hub.example.yaml` to a private `config.yaml`. Restrict access to your user.
Replace both placeholders with different random secrets and save them before starting the hub.

```sh
./bin/t3code-proxy -config ./config.yaml
```

## 3. Review the config

The installer's `config.yaml` is a copy of [`config.hub.example.yaml`](../config.hub.example.yaml).
The parts that matter:

```yaml
server:
  host: "127.0.0.1"          # loopback only; Tailscale is the front door
  port: 8317
  trusted-proxies: ["127.0.0.1", "::1"]
management:
  allow-remote: true         # lets you open the panel over Tailscale
  secret-key: "<management secret>"
access:
  api-keys:
    - "<access key>"         # what Claude Code and Codex send
routing:
  strategy: "soonest-reset-first"
  session-affinity: true
  session-affinity-ttl: "1h"
quota-history:
  enabled: true
```

[Configuration](configuration.md) explains each key.

### Save the management secret

The management secret is the password for the web panel and the management API. The hub replaces
a plaintext `management.secret-key` with its bcrypt hash when it loads the config. The installers
start the service immediately, so on a fresh install the value is probably already a hash (it
starts with `$2`). If so, set a new one:

1. Generate a secret and store it in your password manager:

   ```sh
   openssl rand -base64 40 | tr -d '\n=' | tr '+/' '-_'
   ```

2. Put it in `config.yaml` as `management.secret-key: "<management secret>"`.
3. Restart the hub (see the next step). The hub hashes it again; you keep the plaintext.

The access key under `access.api-keys` stays in plaintext. Treat `config.yaml` as a secret file.

## 4. Run it always-on

The installers set up a service that restarts the hub when it exits.

### Linux

The hub runs as a systemd user unit, `~/.config/systemd/user/t3code-proxy.service`. The installer
enables it and turns on linger so it runs without anyone logged in.

```sh
systemctl --user status t3code-proxy
systemctl --user restart t3code-proxy
journalctl --user -u t3code-proxy -f
```

If the installer could not enable linger, run `sudo loginctl enable-linger "$USER"`. Stop the
machine from suspending:

```sh
sudo systemctl mask sleep.target suspend.target hibernate.target hybrid-sleep.target
```

### macOS

The hub runs as the launchd agent `com.t3code-proxy.hub`, loaded from
`~/Library/LaunchAgents/com.t3code-proxy.hub.plist`. It starts at login, so set the Mac to log in
automatically after a restart. Logs go to `~/.local/share/t3code-proxy/logs/launchd.log`.

```sh
launchctl kickstart -k "gui/$(id -u)/com.t3code-proxy.hub"
```

Disable system sleep (check the result with `pmset -g | grep sleep`):

```sh
sudo pmset -a sleep 0
```

### Windows

The Scheduled Task `t3code-proxy` starts the hub at logon (and at boot when installed from an
elevated shell) and restarts it on failure. Logs are in `%LOCALAPPDATA%\t3code-proxy\logs`.

```powershell
$hub = "$env:LOCALAPPDATA\t3code-proxy"
& "$hub\t3code-proxy.exe" -stop -config "$hub\config.yaml"
Start-ScheduledTask -TaskName t3code-proxy
```

`-stop` lets the hub save a login it is renewing and returns once the hub has exited. Use
`Stop-ScheduledTask` only when that fails: it kills the hub, and such a login may need a new
sign-in.

Set the machine never to sleep on AC power:

```powershell
powercfg /change standby-timeout-ac 0
```

## 5. Connect a provider

Open **Providers** in the panel at `http://127.0.0.1:8317/management.html`. Add a provider API
key that permits proxy use. You can also edit the same config file the service uses. For example,
to connect an Anthropic API account, add the following top-level section and replace the placeholder.

```yaml
api-keys:
  claude:
    - name: personal
      keys:
        - api-key: "<Anthropic Console API key>"
```

The provider bills API usage separately from a consumer subscription. Keep the provider key on
the hub. Clients use a separate key from `access.api-keys`. See [API-key providers](providers.md#api-key-providers-and-custom-upstreams)
for other upstreams, including local servers.

For [permitted subscription logins](providers.md#subscription-logins), check the terms for
each account first. The hub stores these accounts as JSON files in `~/.t3code-proxy` or
the existing `~/.cli-proxy-api` directory unless you set `oauth.auth-dir`. Keep those files private.

## 6. Publish the hub with Tailscale

On the hub:

```sh
tailscale serve --bg --https=8317 http://127.0.0.1:8317
```

The hub is now at `https://<hub>.<tailnet>.ts.net:8317`, reachable only from your tailnet. Check
with `tailscale serve status`. Do not use `tailscale funnel`, which publishes to the internet.

## 7. Point your clients at the hub

Back up each file before you edit it.

### Claude Code

In `~/.claude/settings.json`:

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "https://<hub>.<tailnet>.ts.net:8317",
    "ANTHROPIC_AUTH_TOKEN": "<access key>"
  }
}
```

### Codex

In `~/.codex/config.toml`:

```toml
model_provider = "t3code-proxy"

[model_providers.t3code-proxy]
name = "t3code-proxy"
base_url = "https://<hub>.<tailnet>.ts.net:8317/v1"
wire_api = "responses"
requires_openai_auth = false
supports_websockets = true
experimental_bearer_token = "<access key>"
```

`supports_websockets = true` lets Codex use the WebSocket transport through the hub, which is
noticeably faster than plain HTTP streaming. The Codex account needs no setting: see
[Codex over WebSockets](providers.md#codex-over-websockets).

### Keep your normal setup: a second config directory

To leave your existing Claude Code and Codex setup alone, put the settings above in a separate
directory and start the clients with it:

```sh
CLAUDE_CONFIG_DIR=~/.claude-hub claude
CODEX_HOME=~/.codex-hub codex
```

Here `~/.claude-hub/settings.json` and `~/.codex-hub/config.toml` hold the hub settings.

For T3 Code, see [T3 Code](t3code.md). Configure these files on the machine running the
[environment](environments.md), including when it is a remote home or cloud box. On Windows
and WSL 2, configure the two users' homes separately.

## 8. Verify

On the hub:

```sh
t3code-proxy doctor -config ~/.local/share/t3code-proxy/config.yaml
```

`doctor` prints one line per check (network, sleep, Tailscale, `tailscale serve`, port, config,
accounts, service, linger) with a fix for anything that is not right. It exits with status 1 when
a check fails. Its flags are `-config <path>`, `-auth-dir <path>`, `-port <n>`, `-json` and
`-offline` (skips the public network lookup).

From another machine on the tailnet:

```sh
curl -s "https://<hub>.<tailnet>.ts.net:8317/v1/models" -H "Authorization: Bearer <access key>" | head -c 300
```

You should see the start of a JSON model list. Then open
`https://<hub>.<tailnet>.ts.net:8317/management.html`, log in with the management secret, and
check that every account you signed in is listed. Finally, send one prompt from Claude Code and
one from Codex.

If something fails, see [troubleshooting](troubleshooting.md).
