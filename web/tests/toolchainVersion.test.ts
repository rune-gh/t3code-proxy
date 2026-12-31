import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { parse } from 'yaml';
import { packageManager } from '../package.json';

const readRepoFile = (path: string) =>
  readFileSync(new URL(`../../${path}`, import.meta.url), 'utf8');

describe('Bun toolchain version', () => {
  test('pins an exact Bun release for local and Docker builds', () => {
    expect(packageManager).toMatch(/^bun@\d+\.\d+\.\d+$/);
    const version = packageManager.slice('bun@'.length);
    expect(readRepoFile('Dockerfile')).toContain(`oven/bun:${version} AS web`);
  });

  test.each([
    ['ci.yml', 'web'],
    ['release.yml', 'archives'],
  ])('%s reads the Bun version from the panel manifest', (file, job) => {
    const workflow: unknown = parse(readRepoFile(`.github/workflows/${file}`));
    expect(workflow).toHaveProperty(
      `jobs.${job}.steps`,
      expect.arrayContaining([
        expect.objectContaining({
          uses: expect.stringMatching(/^oven-sh\/setup-bun@/),
          with: { 'bun-version-file': 'web/package.json' },
        }),
      ])
    );
  });
});
