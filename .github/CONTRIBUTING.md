# Contributing

Follow the [code of conduct](CODE_OF_CONDUCT.md). Report [security problems privately](SECURITY.md).

## Ways to help

- Try the [sample dashboard](../README.md#try-the-panel-with-sample-data) on a small screen or
  with a keyboard. [Tell us where you got stuck](https://github.com/rune-gh/t3code-proxy/issues/new?template=feedback.yml).
- Add a synthetic quota fixture for a short window, a delayed reset, or a plan with missing data.
  Start in the [quota fixtures](../web/src/features/quota/__fixtures__) and [panel tests](../web/tests).
- Check the [T3 Code guide](../docs/t3code.md) against your operating system and client version.
  Include the exact label or step that changed.

## Before you start

- For a bug, use the [bug report form](https://github.com/rune-gh/t3code-proxy/issues/new?template=bug_report.yml).
  Include the output of `t3code-proxy doctor -json` and relevant log lines. Remove keys, tokens,
  and email addresses. Never attach a full log, configuration file, or credential file.
- For a feature or a larger change, open a [feature request](https://github.com/rune-gh/t3code-proxy/issues/new?template=feature_request.yml)
  first so we can agree on the approach.
- For small documentation fixes, open a pull request directly.

## Set up

Check the [tool versions and repository layout](../docs/development.md) and read the
[engineering rules](../AGENTS.md). Fork the repository on GitHub and replace `YOUR-USERNAME` below.

```sh
git clone https://github.com/YOUR-USERNAME/t3code-proxy.git
cd t3code-proxy
make verify
```

## Prepare a pull request

- Add tests for behavior changes. For request builders, verify that user payload rules run
  exactly once and last.
- Update the docs and `config.example.yaml` for user-visible changes. Add an entry under
  `Unreleased` in the [changelog](../CHANGELOG.md).
- Keep secrets, tokens, account files, and personal data out of code, tests, fixtures, and logs.
- Use small, focused commits with [Conventional Commits](https://www.conventionalcommits.org/)
  messages, such as `fix(routing): preserve session affinity`.
- Run `make verify` and include the results. The [CI workflow](workflows/ci.yml) also checks
  the scripts, command-line login, and Windows behavior.

## Licensing

By submitting a contribution, you agree to license it under the project's MIT license.
See the [license](../LICENSE) and [attributions](../NOTICE).
