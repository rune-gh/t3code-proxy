import { describe, expect, test } from 'bun:test';
import { createLatestRequestGate } from '../src/hooks/useLatestRequest';

describe('latest request gate', () => {
  test('only the most recent request stays current', () => {
    const begin = createLatestRequestGate(() => 1);
    const first = begin();
    const second = begin();
    expect(first()).toBe(false);
    expect(second()).toBe(true);
  });

  test('a connection change makes the in-flight request stale', () => {
    let revision = 1;
    const begin = createLatestRequestGate(() => revision);
    const request = begin();
    revision = 2;
    expect(request()).toBe(false);
  });

  test('separate gates do not interfere', () => {
    const a = createLatestRequestGate(() => 1);
    const b = createLatestRequestGate(() => 1);
    const fromA = a();
    b();
    expect(fromA()).toBe(true);
  });
});
