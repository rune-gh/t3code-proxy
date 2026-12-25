/**
 * Pool chart: one line per window (Weekly, Gemini Models, ...),
 * each in its own colour, recorded solid and projected dashed, with reset-jump
 * annotations, a Now rule, "Empty" markers, optional per-account lines and a
 * hover crosshair that reads every line at once.
 *
 * Plain SVG in pixel space (width measured with ResizeObserver) so text and
 * strokes never distort.
 */

import {
  memo,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type PointerEvent,
} from 'react';
import { useTranslation } from 'react-i18next';
import { dayStarts, type PoolView, type SeriesPoint } from '../poolModel';
import { formatDayTick, formatWeekdayTime, POOL_UNITS, type PoolUnits } from '../poolFormat';
import styles from './PoolChart.module.scss';

export interface PoolChartSeries {
  key: string;
  label: string;
  /** CSS colour for this line (the first series uses the provider colour). */
  color: string;
  view: PoolView;
}

export interface PoolChartProps {
  series: readonly PoolChartSeries[];
  showAccounts: boolean;
  spanStart: number;
  spanEnd: number;
  now: number;
  locale: string;
  /** Value formatting: pool percent (the heaviest plan in the pool is 100%). */
  units?: PoolUnits;
}

const HEIGHT = 300;
const COMPACT_HEIGHT = 220;
const COMPACT_WIDTH = 560;
const MARGIN = { top: 34, right: 12, bottom: 26, left: 44 };
const DEFAULT_WIDTH = 960;
const LABEL_MIN_GAP_X = 40;
/** The Now chip sits this far above the plot. */
const NOW_CHIP_OFFSET = 18;

const linePath = (
  points: readonly SeriesPoint[],
  x: (t: number) => number,
  y: (v: number) => number
) =>
  points.length === 0
    ? ''
    : points
        .map((p, i) => `${i === 0 ? 'M' : 'L'}${x(p.t).toFixed(1)} ${y(p.value).toFixed(1)}`)
        .join('');

const areaPath = (
  points: readonly SeriesPoint[],
  x: (t: number) => number,
  y: (v: number) => number,
  baseline: number
) => {
  if (points.length < 2) return '';
  const first = x(points[0].t).toFixed(1);
  const last = x(points[points.length - 1].t).toFixed(1);
  return `${linePath(points, x, y)}L${last} ${baseline}L${first} ${baseline}Z`;
};

/** Value at `t`: last point at or before (recorded) or linear interpolation (projected). */
function valueAt(points: readonly SeriesPoint[], t: number, interpolate: boolean): number | null {
  if (points.length === 0 || t < points[0].t || t > points[points.length - 1].t) return null;
  let lo = 0;
  let hi = points.length - 1;
  while (lo < hi) {
    const mid = (lo + hi + 1) >> 1;
    if (points[mid].t <= t) lo = mid;
    else hi = mid - 1;
  }
  const a = points[lo];
  const b = points[lo + 1];
  if (!interpolate || !b || b.t === a.t) return a.value;
  return a.value + ((b.value - a.value) * (t - a.t)) / (b.t - a.t);
}

const seriesStyle = (color: string) => ({ '--series-color': color }) as CSSProperties;

interface PoolLinesProps {
  series: readonly PoolChartSeries[];
  showAccounts: boolean;
  spanStart: number;
  span: number;
  yMax: number;
  plotLeft: number;
  plotRight: number;
  plotTop: number;
  plotBottom: number;
}

/** Areas and lines. Apart from the chart, so that hovering does not write every path again. */
const PoolLines = memo(function PoolLines({
  series,
  showAccounts,
  spanStart,
  span,
  yMax,
  plotLeft,
  plotRight,
  plotTop,
  plotBottom,
}: PoolLinesProps) {
  const x = (time: number) => plotLeft + ((time - spanStart) / span) * (plotRight - plotLeft);
  const y = (value: number) =>
    plotBottom - (Math.min(Math.max(value, 0), yMax) / yMax) * (plotBottom - plotTop);
  return (
    <>
      {series.length === 1 &&
        series.map((line) => {
          const projectedArea = areaPath(line.view.projected, x, y, plotBottom);
          const recordedArea = areaPath(line.view.recorded, x, y, plotBottom);
          return (
            <g key={line.key} style={seriesStyle(line.color)}>
              {projectedArea && <path className={styles.areaProjected} d={projectedArea} />}
              {recordedArea && <path className={styles.areaRecorded} d={recordedArea} />}
            </g>
          );
        })}

      {showAccounts &&
        series.map((line) => (
          <g key={line.key} style={seriesStyle(line.color)}>
            {line.view.accounts.map((account) => (
              <g key={account.authIndex}>
                <path className={styles.accountLine} d={linePath(account.recorded, x, y)} />
                <path
                  className={`${styles.accountLine} ${styles.dashed}`}
                  d={linePath(account.projected, x, y)}
                />
              </g>
            ))}
          </g>
        ))}

      {/* Later series first so the provider's own line draws on top. */}
      {[...series].reverse().map((line) => {
        const projectedLine = linePath(line.view.projected, x, y);
        const recordedLine = linePath(line.view.recorded, x, y);
        return (
          <g key={line.key} style={seriesStyle(line.color)}>
            {projectedLine && (
              <path className={`${styles.line} ${styles.dashed}`} d={projectedLine} />
            )}
            {recordedLine && <path className={styles.line} d={recordedLine} />}
          </g>
        );
      })}
    </>
  );
});

export function PoolChart({
  series,
  showAccounts,
  spanStart,
  spanEnd,
  now,
  locale,
  units = POOL_UNITS,
}: PoolChartProps) {
  const { t } = useTranslation();
  const wrapRef = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(DEFAULT_WIDTH);
  const [hoverX, setHoverX] = useState<number | null>(null);
  const clipId = `${useId().replace(/:/g, '')}-clip`;

  // Before paint: the height follows the width (compact under COMPACT_WIDTH), so a
  // first frame at the default width would paint 80px too tall on phones and jump.
  useLayoutEffect(() => {
    const node = wrapRef.current;
    if (!node) return;
    const measure = () => setWidth(Math.max(280, Math.round(node.clientWidth)));
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(node);
    return () => observer.disconnect();
  }, []);

  const height = width < COMPACT_WIDTH ? COMPACT_HEIGHT : HEIGHT;
  const compact = width < COMPACT_WIDTH;
  const plotLeft = MARGIN.left;
  const plotRight = width - MARGIN.right;
  const plotTop = MARGIN.top;
  const plotBottom = height - MARGIN.bottom;
  const span = Math.max(1, spanEnd - spanStart);
  // One line keeps its filled area; several lines would muddy each other.
  const single = series.length === 1;

  const yMax = useMemo(() => {
    const max = Math.max(0, ...series.map((line) => line.view.max));
    return max > 0 ? max : 100;
  }, [series]);

  const x = (time: number) => plotLeft + ((time - spanStart) / span) * (plotRight - plotLeft);
  const y = (value: number) =>
    plotBottom - (Math.min(Math.max(value, 0), yMax) / yMax) * (plotBottom - plotTop);

  const days = useMemo(() => dayStarts(spanStart, spanEnd), [spanStart, spanEnd]);
  const dayLabels = useMemo(() => {
    const bounds = [spanStart, ...days.filter((d) => d > spanStart), spanEnd];
    const labels: { t: number; label: string }[] = [];
    for (let i = 0; i < bounds.length - 1; i += 1) {
      const from = bounds[i];
      const to = bounds[i + 1];
      // Only label (nearly) whole days so partial edges don't crowd the axis.
      if (to - from < 0.6 * 86_400_000) continue;
      const mid = from + (to - from) / 2;
      labels.push({ t: mid, label: formatDayTick(mid, locale) });
    }
    // Keep roughly 56px per label so narrow charts do not collide.
    const room = Math.max(1, Math.floor((width - MARGIN.left - MARGIN.right) / 56));
    const step = Math.max(1, Math.ceil(labels.length / room));
    return labels.filter((_, index) => index % step === 0);
  }, [days, locale, spanEnd, spanStart, width]);

  const nowVisible = now >= spanStart && now <= spanEnd;
  const nowX = plotLeft + ((now - spanStart) / span) * (plotRight - plotLeft);

  // Jump annotations over every line, greedily thinned so labels never overlap
  // each other or the Now chip.
  const jumpLabels = useMemo(() => {
    if (compact) return [];
    const out: { x: number; y: number; label: string; color: string }[] = [];
    const nowChip = nowVisible ? { x: nowX, y: plotTop - NOW_CHIP_OFFSET } : null;
    series
      .flatMap((line) => line.view.jumps.map((jump) => ({ jump, color: line.color })))
      .sort((a, b) => a.jump.t - b.jump.t)
      .forEach(({ jump, color }) => {
        const jx = plotLeft + ((jump.t - spanStart) / span) * (plotRight - plotLeft);
        const jy =
          plotBottom - (Math.min(Math.max(jump.value, 0), yMax) / yMax) * (plotBottom - plotTop);
        const labelY = Math.max(plotTop - 6, jy - 9);
        const clash = [...out, ...(nowChip ? [nowChip] : [])].some(
          (other) => Math.abs(other.x - jx) < LABEL_MIN_GAP_X && Math.abs(other.y - labelY) < 16
        );
        if (clash || jx < plotLeft || jx > plotRight) return;
        out.push({ x: jx, y: labelY, label: units.signed(jump.amount), color });
      });
    return out;
  }, [
    compact,
    nowVisible,
    nowX,
    plotBottom,
    plotLeft,
    plotRight,
    plotTop,
    series,
    span,
    spanStart,
    units,
    yMax,
  ]);

  // "Empty" markers: a ring per line where its pool runs dry.
  const empties = series
    .map((line) => ({ line, at: line.view.poolEmptyAt }))
    .filter((item): item is { line: PoolChartSeries; at: number } => item.at !== null);

  // Hover lookup: every line's value at the hovered time.
  const hover = useMemo(() => {
    if (hoverX === null) return null;
    const time = spanStart + ((hoverX - plotLeft) / (plotRight - plotLeft)) * span;
    const projected = time > now;
    const values = series.map((line) => ({
      line,
      value: projected
        ? valueAt(line.view.projected, time, true)
        : valueAt(line.view.recorded, time, false),
    }));
    return { time, projected, values };
  }, [hoverX, now, plotLeft, plotRight, series, span, spanStart]);

  const onPointerMove = (event: PointerEvent<SVGSVGElement>) => {
    const rect = event.currentTarget.getBoundingClientRect();
    const px = event.clientX - rect.left;
    setHoverX(px < plotLeft || px > plotRight ? null : px);
  };

  const yTicks = [0, yMax / 2, yMax];

  const summary = series
    .map((line) =>
      t('quota_pool.chart_summary_series', {
        defaultValue: '{{label}}: {{current}} of {{max}} left',
        label: line.label,
        current: units.value(line.view.current),
        max: units.value(line.view.max),
      })
    )
    .join('; ');

  const hoverValues = hover?.values.filter((item) => item.value !== null) ?? [];
  const tooltipFlip = hoverX !== null && hoverX > width / 2;

  return (
    <div className={styles.wrap} ref={wrapRef}>
      <svg
        className={styles.svg}
        width={width}
        height={height}
        viewBox={`0 0 ${width} ${height}`}
        role="img"
        aria-label={summary}
        onPointerMove={onPointerMove}
        onPointerLeave={() => setHoverX(null)}
      >
        <defs>
          <clipPath id={clipId}>
            <rect
              x={plotLeft}
              y={plotTop - 2}
              width={Math.max(0, plotRight - plotLeft)}
              height={plotBottom - plotTop + 4}
            />
          </clipPath>
        </defs>

        {/* Day columns */}
        {days.map((day) => (
          <line
            key={day}
            className={styles.dayRule}
            x1={x(day)}
            x2={x(day)}
            y1={plotTop}
            y2={plotBottom}
          />
        ))}

        {/* Horizontal gridlines + y labels */}
        {yTicks.map((tick) => (
          <g key={tick}>
            <line
              className={styles.gridRule}
              x1={plotLeft}
              x2={plotRight}
              y1={y(tick)}
              y2={y(tick)}
            />
            <text
              className={styles.axisLabel}
              x={plotLeft - 8}
              y={y(tick)}
              textAnchor="end"
              dy="0.32em"
            >
              {units.value(tick)}
            </text>
          </g>
        ))}

        {dayLabels.map((label) => (
          <text
            key={label.t}
            className={styles.axisLabel}
            x={x(label.t)}
            y={plotBottom + 18}
            textAnchor="middle"
          >
            {label.label}
          </text>
        ))}

        <g clipPath={`url(#${clipId})`}>
          <PoolLines
            series={series}
            showAccounts={showAccounts}
            spanStart={spanStart}
            span={span}
            yMax={yMax}
            plotLeft={plotLeft}
            plotRight={plotRight}
            plotTop={plotTop}
            plotBottom={plotBottom}
          />
        </g>

        {jumpLabels.map((label) => (
          <text
            key={`${label.x}-${label.y}`}
            className={single ? styles.jumpLabel : `${styles.jumpLabel} ${styles.jumpLabelSeries}`}
            style={single ? undefined : seriesStyle(label.color)}
            x={label.x}
            y={label.y}
            textAnchor="middle"
          >
            {label.label}
          </text>
        ))}

        {nowVisible && (
          <g>
            <line
              className={styles.nowRule}
              x1={nowX}
              x2={nowX}
              y1={plotTop - NOW_CHIP_OFFSET + 8}
              y2={plotBottom}
            />
            <rect
              className={styles.nowChip}
              x={nowX - 18}
              y={plotTop - NOW_CHIP_OFFSET - 9}
              width={36}
              height={17}
              rx={8.5}
            />
            <text
              className={styles.nowLabel}
              x={nowX}
              y={plotTop - NOW_CHIP_OFFSET}
              textAnchor="middle"
              dy="0.35em"
            >
              {t('quota_pool.now', { defaultValue: 'Now' })}
            </text>
            {series
              .filter((line) => line.view.recorded.length > 0)
              .map((line) => (
                <circle
                  key={line.key}
                  className={styles.nowDot}
                  style={seriesStyle(line.color)}
                  cx={nowX}
                  cy={y(line.view.current)}
                  r={4}
                />
              ))}
          </g>
        )}

        {empties.map(({ line, at }) => (
          <g key={line.key} style={seriesStyle(line.color)}>
            {/* Several lines: the table above names each empty time; captions would cover the lines. */}
            {single && (
              <text
                className={styles.emptyLabel}
                x={Math.min(Math.max(x(at), plotLeft + 60), plotRight - 60)}
                y={plotBottom - 14}
                textAnchor="middle"
              >
                {t('quota_pool.empty_at', {
                  defaultValue: 'Empty {{time}}',
                  time: formatWeekdayTime(at, locale),
                })}
              </text>
            )}
            <circle
              className={
                single ? styles.emptyRing : `${styles.emptyRing} ${styles.emptyRingSeries}`
              }
              cx={x(at)}
              cy={plotBottom}
              r={5.5}
            />
          </g>
        ))}

        {hover && hoverX !== null && (
          <g pointerEvents="none">
            <line
              className={styles.hoverRule}
              x1={hoverX}
              x2={hoverX}
              y1={plotTop}
              y2={plotBottom}
            />
            {hoverValues.map(({ line, value }) => (
              <circle
                key={line.key}
                className={styles.hoverDot}
                style={seriesStyle(line.color)}
                cx={hoverX}
                cy={y(value as number)}
                r={4}
              />
            ))}
          </g>
        )}
      </svg>

      {hover && hoverX !== null && hoverValues.length > 0 && (
        <div
          className={styles.tooltip}
          style={
            tooltipFlip
              ? { right: width - hoverX + 12, top: plotTop - 30 }
              : { left: hoverX + 12, top: plotTop - 30 }
          }
          role="status"
        >
          <div>
            {formatWeekdayTime(hover.time, locale)}
            {' · '}
            {hover.projected
              ? t('quota_pool.projected_lower', { defaultValue: 'projected' })
              : t('quota_pool.recorded_lower', { defaultValue: 'recorded' })}
          </div>
          {hoverValues.map(({ line, value }) => (
            <div key={line.key} className={styles.tooltipRow}>
              {!single && (
                <span
                  className={styles.tooltipSwatch}
                  style={seriesStyle(line.color)}
                  aria-hidden="true"
                />
              )}
              {single
                ? t('quota_pool.tooltip_left', {
                    defaultValue: '{{value}} left',
                    value: units.value(value as number),
                  })
                : t('quota_pool.tooltip_series_left', {
                    defaultValue: '{{label}}: {{value}} left',
                    label: line.label,
                    value: units.value(value as number),
                  })}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}
