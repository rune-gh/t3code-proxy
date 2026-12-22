import { expect, test } from 'bun:test';
import { moveAccount } from '@/features/quota/accountOrder';

test('move up or down by stable identity without mutating rows or losing other accounts', () => {
  const rows = ['a', 'b', 'c'].map((authIndex) => ({ authIndex }));
  expect(moveAccount(rows, 'c', 'a')).toEqual(['c', 'a', 'b']);
  expect(moveAccount(rows, 'a', 'c')).toEqual(['b', 'c', 'a']);
  expect(moveAccount(rows, 'b', 'b')).toBeNull();
  expect(moveAccount(rows, 'missing', 'b')).toBeNull();
  expect(moveAccount(rows, 'b', 'missing')).toBeNull();
  expect(rows.map((r) => r.authIndex)).toEqual(['a', 'b', 'c']);
});
