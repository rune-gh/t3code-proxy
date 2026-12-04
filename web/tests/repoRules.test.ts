/**
 * Repository rules for the panel, enforced instead of written down as prose.
 * Each failure message states the rule and the fix. Ratchet baselines live in
 * tests/fixtures/repoRulesBaseline.json; regenerate with
 *   UPDATE_REPO_RULES=1 bun test tests/repoRules.test.ts
 * only when a count went down or a reviewer accepted a new exception.
 */
import { describe, expect, test } from 'bun:test';
import { existsSync, readdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

const SRC = 'src';
const BASELINE = 'tests/fixtures/repoRulesBaseline.json';

const sourceFiles = (exts: string[]): string[] =>
  (readdirSync(SRC, { recursive: true }) as string[])
    .map((p) => join(SRC, p).split('\\').join('/'))
    .filter((p) => exts.some((ext) => p.endsWith(ext)));

const read = (p: string) => readFileSync(p, 'utf8');
const isFixture = (p: string) => p.includes('/__fixtures__/');
const stripComments = (s: string) => s.replace(/\/\*[\s\S]*?\*\//g, '').replace(/^\s*\/\/.*$/gm, '');

describe('Management API boundary', () => {
  test('the panel only talks to /v8/management', () => {
    const offenders = sourceFiles(['.ts', '.tsx'])
      .filter((p) => !p.endsWith('services/api/legacyBackendProbe.ts'))
      .filter((p) => /['"`][^'"`]*\/v0\/management/.test(stripComments(read(p))));
    expect(
      offenders,
      'Use the v8 Management API under /v8/management; do not add v0 fallbacks. The only ' +
        'sanctioned v0 touchpoint is services/api/legacyBackendProbe.ts (outdated-backend detection).'
    ).toEqual([]);
  });

  test('axios is only used inside the API layer', () => {
    const offenders = sourceFiles(['.ts', '.tsx'])
      .filter((p) => !p.startsWith('src/services/api/') && !isFixture(p))
      .filter((p) => /from\s+['"]axios['"]/.test(read(p)));
    expect(
      offenders,
      'Send Management API requests through apiClient (src/services/api/client.ts) via a ' +
        'domain module; it owns the prefix, bearer auth, error normalization and connection events.'
    ).toEqual(baseline().axiosOutsideApi);
  });
});

describe('Toolchain', () => {
  test('Bun is the only package manager', () => {
    for (const lock of ['package-lock.json', 'yarn.lock', 'pnpm-lock.yaml', '../package-lock.json']) {
      expect(existsSync(lock), `${lock}: use Bun (bun.lock) only`).toBe(false);
    }
  });

  test('English is the only locale file', () => {
    expect(readdirSync('src/i18n/locales')).toEqual(['en.json']);
  });
});

// ---- design ratchets --------------------------------------------------------------

type Counts = Record<string, number>;
type Baseline = { axiosOutsideApi: string[]; design: Record<string, Counts> };

const DESIGN_RULES: Record<string, { pattern: RegExp; skip?: (p: string) => boolean; fix: string }> =
  {
    hardCodedColor: {
      pattern: /#[0-9a-fA-F]{3,8}\b(?![-\w])/g,
      skip: (p) => p.endsWith('styles/themes.scss'),
      fix: 'Use a theme token from src/styles/themes.scss instead of a hard-coded colour.',
    },
    legacyToken: {
      pattern:
        /var\(--(bg-(primary|secondary|tertiary|hover)|text-(primary|secondary|tertiary|quaternary)|border-(color|primary|hover)|primary-color|success-color|floating-surface|glass-[\w-]+|ease-out-strong|dur-press|dur-hover|amber-[\w-]+|shadow)\)/g,
      fix: 'Legacy alias: use the current tokens at the top of src/styles/themes.scss (--card, --foreground, --border, --duration, ...).',
    },
    bannedEffect: {
      pattern: /backdrop-filter|(linear|radial|conic)-gradient\(|text-transform:\s*uppercase|letter-spacing:\s*[1-9.]/g,
      fix: 'No gradients, glass/backdrop-filter, uppercase or letter-spaced labels.',
    },
    // The most frequent finding in the agent-text ablation: copy written straight into JSX.
    untranslatedText: {
      pattern: />\s*[A-Za-z][A-Za-z ,.!?'-]{2,}\s*<\/|\b(aria-label|ariaLabel|title)="[A-Za-z][^"]*"/g,
      fix: 'Put user-facing text, including aria-label and title, in src/i18n/locales/en.json and render it with t().',
    },
  };

const designCounts = (): Record<string, Counts> => {
  const out: Record<string, Counts> = {};
  for (const [rule, { pattern, skip }] of Object.entries(DESIGN_RULES)) {
    const counts: Counts = {};
    for (const p of sourceFiles(['.scss', '.css', '.tsx'])) {
      if (skip?.(p)) continue;
      const n = stripComments(read(p)).match(pattern)?.length ?? 0;
      if (n > 0) counts[p] = n;
    }
    out[rule] = counts;
  }
  return out;
};

let cached: Baseline | undefined;
function baseline(): Baseline {
  if (cached) return cached;
  if (process.env.UPDATE_REPO_RULES) {
    const axiosOutsideApi = sourceFiles(['.ts', '.tsx'])
      .filter((p) => !p.startsWith('src/services/api/') && !isFixture(p))
      .filter((p) => /from\s+['"]axios['"]/.test(read(p)));
    cached = { axiosOutsideApi, design: designCounts() };
    writeFileSync(BASELINE, JSON.stringify(cached, null, 2) + '\n');
    return cached;
  }
  cached = JSON.parse(read(BASELINE)) as Baseline;
  return cached;
}

describe('Design ratchets', () => {
  const current = designCounts();
  for (const [rule, { fix }] of Object.entries(DESIGN_RULES)) {
    test(`${rule} does not grow`, () => {
      const base = baseline().design[rule] ?? {};
      const grew = Object.entries(current[rule])
        .filter(([p, n]) => n > (base[p] ?? 0))
        .map(([p, n]) => `${p}: ${n} (baseline ${base[p] ?? 0})`);
      expect(grew, fix).toEqual([]);
      const shrank = Object.entries(base)
        .filter(([p, n]) => (current[rule][p] ?? 0) < n)
        .map(([p]) => p);
      expect(shrank, 'Count went down: run UPDATE_REPO_RULES=1 bun test tests/repoRules.test.ts').toEqual(
        []
      );
    });
  }
});
