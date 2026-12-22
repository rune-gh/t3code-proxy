import { afterEach, describe, expect, spyOn, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import en from '../src/i18n/locales/en.json';
import { createOAuthAttempts } from '../src/features/oauth/oauthAttempts';
import { isTransientPollError } from '../src/features/oauth/hooks/useOAuthFlows';
import { getPayloadRuleValidationError } from '../src/hooks/useVisualConfig';
import { sameRoutingMembers } from '../src/features/routing/logic';
import { apiClient } from '../src/services/api/client';
import { providersApi } from '../src/services/api/providers';
import { buildRoutingBoard } from '../src/services/api/routing';

const restores: Array<{ mockRestore: () => void }> = [];
afterEach(() => restores.splice(0).forEach((spy) => spy.mockRestore()));

describe('sign-in polling', () => {
  const scheduler = () => {
    const tasks: Array<() => void> = [];
    return {
      tasks,
      run: async () => {
        tasks.shift()?.();
        await Promise.resolve();
        await Promise.resolve();
      },
      attempts: createOAuthAttempts({
        setTimeout: (callback) => tasks.push(callback),
        clearTimeout: () => {},
      }),
    };
  };

  test('continues after a failed status read and counts only consecutive failures', async () => {
    const { attempts, run, tasks } = scheduler();
    const replies: Array<string | Error> = [new Error('a'), new Error('b'), 'wait', new Error('c')];
    const failures: number[] = [];
    const attempt = attempts.begin('anthropic');
    attempt.poll(
      async () => {
        const reply = replies.shift()!;
        if (reply instanceof Error) throw reply;
        return reply;
      },
      (result) => result === 'wait',
      (_error, count) => {
        failures.push(count);
        return true;
      },
      3000
    );
    for (let i = 0; i < 4; i += 1) await run();
    expect(failures).toEqual([1, 2, 1]);
    expect(tasks).toHaveLength(1);
    expect(attempt.isPolling()).toBe(true);
  });

  test('only outages are transient, not an answer from the hub', () => {
    expect(isTransientPollError(new Error('Network Error'))).toBe(true);
    expect(isTransientPollError({ status: 502 })).toBe(true);
    expect(isTransientPollError({ status: 404 })).toBe(false);
    expect(isTransientPollError({ status: 400 })).toBe(false);
  });
});

test('a routing draft is kept only for the same members at the same places', () => {
  const raw = (names: string[]) => ({
    'api-keys': { codex: names.map((name) => ({ name, keys: [{ 'api-key': `sk-${name}` }] })) },
  });
  const board = buildRoutingBoard(raw(['a', 'b']), [{ name: 'x.json', priority: 0 }]);
  const saved = buildRoutingBoard(raw(['a', 'b']), [{ name: 'x.json', priority: 10 }]);
  expect(sameRoutingMembers(board, saved)).toBe(true);
  expect(sameRoutingMembers(board, buildRoutingBoard(raw(['b', 'a']), []))).toBe(false);
});

test('a Vertex model without the optional alias is still saved', async () => {
  let body: unknown;
  restores.push(
    spyOn(apiClient, 'get').mockImplementation((async () => ({})) as typeof apiClient.get),
    spyOn(apiClient, 'put').mockImplementation((async (_url: string, data: unknown) => {
      body = data;
    }) as typeof apiClient.put)
  );
  await providersApi.createVertexConfig({ apiKey: 'vx', models: [{ name: 'gemini-x-pro' }] });
  expect(body).toEqual([
    { name: 'vertex-1', keys: [{ 'api-key': 'vx', models: [{ name: 'gemini-x-pro' }] }] },
  ]);
});

test('picking up a routing card does not move it: drop zones overlay the gaps', () => {
  const scss = readFileSync('src/features/routing/RoutingPage.module.scss', 'utf8');
  const rule = (name: string) => scss.match(new RegExp(`\\n\\.${name} \\{([^}]*)\\}`))?.[1] ?? '';
  expect(rule('gapOpen')).not.toContain('height');
  expect(rule('gapDrop')).toContain('position: absolute');
});

test('every literal translation key exists', async () => {
  const has = (key: string) => {
    const at = (path: string) =>
      path
        .split('.')
        .reduce<unknown>((node, part) => (node as Record<string, unknown>)?.[part], en);
    return [key, `${key}_one`, `${key}_other`].some((name) => at(name) !== undefined);
  };
  const missing: string[] = [];
  for await (const file of new Bun.Glob('src/**/*.{ts,tsx}').scan('.')) {
    const source = readFileSync(file, 'utf8');
    for (const [, , key] of source.matchAll(/\bt\(\s*(['"])([\w-]+(?:\.[\w-]+)+)\1/g)) {
      if (!has(key)) missing.push(`${file}: ${key}`);
    }
  }
  expect(missing).toEqual([]);
});

test('a payload rule that saving would drop is reported, a blank one is not', () => {
  const param = { id: 'p', path: 'reasoning', valueType: 'string' as const, value: 'high' };
  const model = { id: 'm', name: 'gpt-*' };
  const check = getPayloadRuleValidationError;
  expect(check({ id: 'r', models: [], params: [] })).toBeUndefined();
  expect(check({ id: 'r', models: [model], params: [param] })).toBeUndefined();
  expect(check({ id: 'r', models: [], params: [param] })).toBe('payload_model_required');
  expect(check({ id: 'r', models: [], params: ['store'] })).toBe('payload_model_required');
  expect(check({ id: 'r', models: [model], params: [{ ...param, path: ' ' }] })).toBe(
    'payload_path_required'
  );
});
