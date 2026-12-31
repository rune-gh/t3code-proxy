<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/brand/banner-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="assets/brand/banner-light.svg">
    <img alt="t3code-proxy" src="assets/brand/banner-light.svg" width="374">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/rune-gh/t3code-proxy/actions/workflows/ci.yml"><img alt="CI on main" src="https://github.com/rune-gh/t3code-proxy/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="https://github.com/rune-gh/t3code-proxy/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/rune-gh/t3code-proxy"></a>
  <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/badge/license-MIT-blue.svg"></a>
</p>

<p align="center">
  <a href="#try-the-panel-with-sample-data">Try&nbsp;the&nbsp;demo</a>&nbsp;·
  <a href="#install-the-hub">Install</a>&nbsp;·
  <a href="docs/README.md">Docs</a>&nbsp;·
  <a href="#contributing">Contribute</a>
</p>

**t3code-proxy** is a self-hosted proxy for [T3&nbsp;Code](#connect-t3-code), Claude Code, and Codex.
It picks an account for each conversation and estimates whether your quota will last until
the next reset.

![Overview of sample Claude and Codex accounts. Solid lines show recorded quota. Dashed lines show forecasts, including scheduled resets.](docs/assets/overview.png)

The five sample Claude accounts have **344% of 425%** left, about 81% of their combined
weekly quota. The chart counts each account on the largest plan as 100% and
[weights smaller plans](docs/routing.md#plan-capacity) proportionally.

## How it works

Run the hub on one machine and connect multiple accounts from the same provider.
Your provider credentials stay on the hub. Clients use the hub URL and a separate access key.

- [Soonest-reset-first routing](docs/routing.md#soonest-reset-first) favors the account
  with the next reset. If two eligible accounts reset on Tuesday and Friday, a new
  conversation on Monday goes to Tuesday's account.
- [Session affinity](docs/routing.md#session-affinity) keeps follow-up messages on that
  account while it remains eligible. With the installer settings, the hub remembers the
  choice for an hour after each message.
- [Quota forecasts](docs/quota-history.md#how-to-read-a-forecast) use recent readings and
  up to seven days of history. In **Overview → Charts**, solid lines show recorded quota
  and dashed lines show forecasts. Open **Resets** to see when each account refills.

[Check provider support](docs/providers.md#capability-table) for quota tracking, routing,
and OpenAI-compatible endpoints.

## Try the panel with sample data

The local demo needs Git and [Bun](https://bun.sh/). You can explore the panel without
running a hub or connecting any accounts.

```sh
git clone https://github.com/rune-gh/t3code-proxy.git
cd t3code-proxy/web
bun install --frozen-lockfile
bun run dev --host 127.0.0.1 --port 5173 --strictPort
```

Open the [sample dashboard](http://127.0.0.1:5173/?fixture=quota-history#/quota) and select
**Charts**. Under **Chart options**, set **Future usage** to **2× now**.
The dashed line shows how long the quota would last at twice the current pace.

Press Tab to focus a chart and use the arrow keys to inspect readings.
[Try the demo without history](http://127.0.0.1:5173/?fixture=quota-history&history=off#/quota).

## Install the hub

> [!IMPORTANT]
> Keep the hub private. Check the [provider rules](docs/provider-terms.md) before connecting
> an account. Prefer official API keys. Providers can suspend accounts for unauthorized use.
> Never share accounts, resell access, or switch accounts to bypass usage limits.

[Download a release](https://github.com/rune-gh/t3code-proxy/releases/latest) for Linux,
macOS, or [Windows](docs/setup.md#windows) on x64 or ARM64. The binary includes the web panel.
You can also [use Docker](docs/setup.md#docker) or [build from source](docs/setup.md#from-source).

### First run on Linux or macOS

Download and review the installer. Run it with `--no-service` so you can save the management
secret before the hub starts.

```sh
curl -fsSL -o install.sh \
  https://raw.githubusercontent.com/rune-gh/t3code-proxy/main/scripts/install.sh
less install.sh
sh install.sh --no-service
```

1. Open `~/.local/share/t3code-proxy/config.yaml`. Save the value of `management.secret-key`
   in your password manager. The hub replaces it with a hash on first start.
2. Start the hub in the foreground.

   ```sh
   ~/.local/bin/t3code-proxy -config ~/.local/share/t3code-proxy/config.yaml
   ```

3. Check that [the health endpoint](http://127.0.0.1:8317/healthz) returns `{"status":"ok"}`.
   Sign in to the [local panel](http://127.0.0.1:8317/management.html) with the management secret.
4. [Add a provider key](docs/setup.md#5-connect-a-provider) under **Providers**.
   Copy the client settings from **Connect**. Use a key from `access.api-keys` for client requests.

The installer enables [quota history](docs/quota-history.md#turn-it-on) and
[soonest-reset-first routing](docs/routing.md#soonest-reset-first). If you omit both settings
in a custom config, the hub leaves history off and uses round-robin routing.

## Connect T3 Code

Configure the machine where T3 Code runs your thread. If the hub is on another machine,
use a [private network such as Tailscale](docs/setup.md#6-publish-the-hub-with-tailscale).

- **Route requests.** Follow the [T3 Code guide](docs/t3code.md) for your client. For
  [Codex](docs/t3code.md#codex), choose **Use existing CLI** so T3 Code reads your hub settings.
- **Show quota.** [Add the hub as a usage provider](docs/t3code.md#add-the-hub-as-a-usage-provider)
  to see supported accounts under **Usage → Limits**. This setting leaves routing unchanged.
  Only give the management secret to environments you trust with full administrative access.

## Documentation

| Task | Guides |
| :--- | :--- |
| Run the hub | [Background services](docs/setup.md#4-run-it-always-on) · [Configuration](docs/configuration.md) · [Troubleshooting](docs/troubleshooting.md) |
| Manage accounts | [Providers](docs/providers.md) · [Routing](docs/routing.md) · [Quota history](docs/quota-history.md) |
| Extend the hub | [Management API](docs/management-api-v8.md) · [Go SDK](docs/sdk/usage.md) · [Plugin examples](examples/plugin/README.md) |

[All documentation](docs/README.md) · [Changelog](CHANGELOG.md)

## Contributing

[Give feedback](https://github.com/rune-gh/t3code-proxy/issues/new?template=feedback.yml) ·
[Report a bug](https://github.com/rune-gh/t3code-proxy/issues/new?template=bug_report.yml) ·
[Suggest a feature](https://github.com/rune-gh/t3code-proxy/issues/new?template=feature_request.yml)

Try the [sample dashboard](#try-the-panel-with-sample-data) on a phone, check the
[T3 Code instructions](docs/t3code.md) on your operating system, or add a test for a
delayed reset using the [sample accounts](web/src/features/quota/__fixtures__).

Small documentation fixes can go straight to a pull request. For code changes, follow
the [development guide](docs/development.md) and run `make verify` before you submit.

Keep credentials and private logs out of public issues. [Report vulnerabilities privately](.github/SECURITY.md).

[Contributing guide](.github/CONTRIBUTING.md) · [Code of conduct](.github/CODE_OF_CONDUCT.md)

## Contributors

<p>
  <a href="https://github.com/rune-gh"><img src="https://avatars.githubusercontent.com/u/157205701?s=96&amp;v=4" width="36" height="36" align="middle" alt=""> <strong>@rune-gh</strong></a>
  maintains t3code-proxy. <a href="https://github.com/rune-gh/t3code-proxy/graphs/contributors">View all contributors</a>
</p>

This project builds on [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)
and [CLI Proxy API Management Center](https://github.com/router-for-me/Cli-Proxy-API-Management-Center).
Theo Browne's [multi-machine setup](https://x.com/theo/status/2114670780403560717) and
[quota charts](https://x.com/theo/status/2135171251631165842/photo/1) inspired the workflow.
T3, Theo Browne, and the model providers have no affiliation with this project.

[MIT license](LICENSE) · [Attribution and data sources](NOTICE)
