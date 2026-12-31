import { afterEach, beforeEach, describe, expect, setSystemTime, test } from 'bun:test';
import { MINUTE_CLOCK, hubNow, syncHubClock } from '@/utils/time/sharedClock';

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DEVICE = Date.UTC(2026, 11, 28, 12);

describe('the panel follows the hub clock', () => {
  beforeEach(() => setSystemTime(DEVICE));
  afterEach(() => {
    setSystemTime();
    syncHubClock(DEVICE, DEVICE, DEVICE);
    MINUTE_CLOCK.refresh();
  });

  for (const skew of [-3 * HOUR, 3 * HOUR]) {
    test(`corrects a device clock that is ${skew / HOUR} h away and tells the page`, () => {
      let ticks = 0;
      const stop = MINUTE_CLOCK.subscribe(() => (ticks += 1));
      expect(syncHubClock(DEVICE + skew, DEVICE, DEVICE)).toBe(true);
      expect(hubNow()).toBe(DEVICE + skew);
      expect(MINUTE_CLOCK.getSnapshot()).toBe(DEVICE + skew);
      expect(ticks).toBe(1);

      // The next poll sees the same skew, a little jitter included, and changes nothing.
      expect(syncHubClock(DEVICE + skew + 900, DEVICE, DEVICE + 500)).toBe(false);
      expect(ticks).toBe(1);

      // The device clock was set right.
      expect(syncHubClock(DEVICE, DEVICE, DEVICE)).toBe(true);
      expect(hubNow()).toBe(DEVICE);
      stop();
    });
  }

  test('a slow answer and ordinary drift are not skew', () => {
    expect(syncHubClock(DEVICE + 1000, DEVICE, DEVICE + 10 * MINUTE)).toBe(false);
    expect(syncHubClock(DEVICE + 30_000, DEVICE, DEVICE)).toBe(false);
    expect(hubNow()).toBe(DEVICE);
  });
});
