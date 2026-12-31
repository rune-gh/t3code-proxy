# Provider terms and data handling

A provider can support a client while restricting how a third-party proxy handles its credentials.
Check the agreement for your plan, region, and organization before connecting an account.
A successful sign-in does not establish permission.

## Choose a credential

- **Anthropic** says developers may not collect, store, or intermediate Claude.ai credentials
  or session tokens. Use an [Anthropic Console API key](setup.md#5-connect-a-provider) or a supported
  cloud provider. Running Claude Code downstream does not remove this restriction.
  See [Claude Code authentication and credential use](https://code.claude.com/docs/en/legal-and-compliance)
  and the [Consumer Terms](https://www.anthropic.com/legal/consumer-terms).
- **OpenAI** prohibits sharing account credentials, making an account available to others,
  and circumventing rate limits or restrictions. A Codex sign-in option does not establish
  that a third-party proxy or multi-account routing is permitted. Check the
  [Terms of Use](https://openai.com/policies/terms-of-use/), your applicable business agreement,
  and [Codex authentication guidance](https://developers.openai.com/codex/auth/).
- **Other providers** set their own rules for automated access, storage, polling, and routing.
  If you cannot confirm permission, use the provider's official client directly, an authorized
  API endpoint, or the [sample panel](../README.md#try-the-panel-with-sample-data).

Keep accounts private. Never resell access, serve other people's traffic with personal
subscriptions, or use account switching to evade a limit, hold, or suspension. Providers can
suspend accounts for unauthorized use. Pooled capacity is an estimate. Each provider
continues to enforce its own limits and billing.

## What the hub can see

The hub handles prompts, tool results, code, and responses. Requests go to the upstream
you configure. The hub stores provider credentials locally by default. Quota history can
include account identifiers and timestamps. The [notice](../NOTICE) lists external catalog sources.

Keep the panel private. A management secret grants administrative access, including when
you add the hub as a T3 Code usage provider. Use a different access key for client requests.
Review [log retention](configuration.md#logs-and-usage-statistics) and the
[security policy](../.github/SECURITY.md) before connecting another device.

This is project guidance. Your agreement with the provider controls what you can do.
