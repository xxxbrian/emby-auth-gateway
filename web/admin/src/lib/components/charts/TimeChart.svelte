<script lang="ts" module>
  export interface ChartSeries {
    key: string;
    label: string;
    values: (number | null)[];
    /** CSS custom property holding the color, e.g. "--series-1". */
    color: string;
    kind?: 'area' | 'line' | 'dashed';
  }
</script>

<script lang="ts">
  // Time-series chart on uPlot. One y-axis per chart (never dual axes), 2px
  // lines, a crosshair tooltip listing every series, gaps where no history
  // was recorded, restart markers, and drag-to-zoom that updates the shared
  // time range.
  import uPlot from 'uplot';
  import { onDestroy, untrack } from 'svelte';
  import { theme } from '../../ui.svelte';
  import { i18n, intlLocale, t } from '../../i18n/index.svelte';

  let {
    t: times,
    series,
    format,
    label,
    height = 180,
    yMax,
    stepSeconds = 60,
    markers = [],
    syncKey = 'history',
    onzoom,
    loading = false,
    integer = false,
  }: {
    t: number[];
    series: ChartSeries[];
    format: (v: number) => string;
    label: string;
    height?: number;
    yMax?: number;
    stepSeconds?: number;
    markers?: { t: number; label: string }[];
    syncKey?: string;
    onzoom?: (from: Date, to: Date) => void;
    loading?: boolean;
    /** Counts: whole-number ticks only. */
    integer?: boolean;
  } = $props();

  let host: HTMLDivElement;
  let tooltip: HTMLDivElement;
  let plot: uPlot | null = null;
  let width = $state(0);

  let empty = $derived(series.every((s) => s.values.every((v) => v == null)));

  function cssVar(name: string): string {
    return getComputedStyle(document.documentElement).getPropertyValue(name).trim() || '#888';
  }

  function alpha(hex: string, a: number): string {
    const m = /^#?([\da-f]{2})([\da-f]{2})([\da-f]{2})$/i.exec(hex);
    if (!m) return hex;
    return `rgba(${parseInt(m[1], 16)}, ${parseInt(m[2], 16)}, ${parseInt(m[3], 16)}, ${a})`;
  }

  function timeLabel(sec: number, span: number): string {
    const d = new Date(sec * 1000);
    const opts: Intl.DateTimeFormatOptions = span > 2 * 86400 ? { month: 'numeric', day: 'numeric' } : { hour: '2-digit', minute: '2-digit', hour12: false };
    if (span > 2 * 86400 && span <= 14 * 86400 && d.getHours() !== 0) Object.assign(opts, { hour: '2-digit', hour12: false });
    return new Intl.DateTimeFormat(intlLocale(), opts).format(d);
  }

  function tooltipTime(sec: number): string {
    const f = new Intl.DateTimeFormat(intlLocale(), { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false });
    if (stepSeconds <= 60) return f.format(new Date(sec * 1000));
    const end = new Intl.DateTimeFormat(intlLocale(), { hour: '2-digit', minute: '2-digit', hour12: false }).format(new Date((sec + stepSeconds) * 1000));
    return `${f.format(new Date(sec * 1000))} – ${end}`;
  }

  function renderTooltip(u: uPlot) {
    const idx = u.cursor.idx;
    if (idx == null || u.cursor.left == null || u.cursor.left < 0) {
      tooltip.style.display = 'none';
      return;
    }
    const x = u.data[0][idx] as number;
    tooltip.replaceChildren();
    const head = document.createElement('div');
    head.className = 'mb-1.5 font-mono text-[10px] text-ink-3';
    head.textContent = tooltipTime(x);
    tooltip.appendChild(head);
    series.forEach((s, i) => {
      const v = u.data[i + 1][idx];
      const row = document.createElement('div');
      row.className = 'flex items-center gap-2 text-xs leading-5';
      const key = document.createElement('span');
      key.className = 'inline-block h-0.5 w-3';
      key.style.background = cssVar(s.color);
      const val = document.createElement('span');
      val.className = 'mono-num text-ink';
      val.textContent = v == null ? t('chart.no_data') : format(v as number);
      const name = document.createElement('span');
      name.className = 'text-ink-2';
      name.textContent = s.label;
      row.append(key, val, name);
      tooltip.appendChild(row);
    });
    tooltip.style.display = 'block';
    const plotLeft = u.over.offsetLeft;
    const tw = tooltip.offsetWidth;
    const left = plotLeft + u.cursor.left + 14;
    tooltip.style.left = `${left + tw > host.clientWidth ? plotLeft + u.cursor.left - tw - 14 : left}px`;
    tooltip.style.top = `${Math.max(0, (u.cursor.top ?? 0) - 10)}px`;
  }

  // The plot is built once per structure (series definitions, theme, locale,
  // height) and then updated in place: new data goes through setData and
  // width changes through setSize. Everything the hooks read (times, markers,
  // format, yMax, ...) is read lazily so in-place updates stay current.
  function build() {
    plot?.destroy();
    plot = null;
    if (!host) return;
    const grid = cssVar('--grid');
    const ink3 = cssVar('--ink-3');
    const spanNow = () => (times.length ? times[times.length - 1] - times[0] + stepSeconds : 3600);
    const opts: uPlot.Options = {
      width,
      height,
      padding: [8, 8, 0, 0],
      legend: { show: false },
      cursor: {
        sync: { key: syncKey },
        drag: { x: !!onzoom, y: false, setScale: false },
        points: { size: 6, width: 1.5, fill: cssVar('--surface') },
      },
      scales: {
        x: { time: true },
        y: { range: (_u, _min, max) => [0, Math.max(yMax ?? 0, integer ? Math.max(2, Math.ceil(max * 1.15)) : max > 0 ? max * 1.12 : 1)] },
      },
      axes: [
        {
          stroke: ink3,
          grid: { show: false },
          ticks: { show: false },
          font: '10px ui-monospace, SFMono-Regular, Menlo, monospace',
          size: 28,
          space: 64,
          values: (_u, splits) => splits.map((s) => timeLabel(s, spanNow())),
        },
        {
          stroke: ink3,
          grid: { stroke: grid, width: 1 },
          ticks: { show: false },
          font: '10px ui-monospace, SFMono-Regular, Menlo, monospace',
          size: 56,
          space: 36,
          incrs: integer ? [1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000] : undefined,
          values: (_u, splits) => splits.map((s) => format(s)),
        },
      ],
      series: [
        {},
        ...series.map((s) => {
          const color = cssVar(s.color);
          return {
            label: s.label,
            stroke: color,
            width: 1.5,
            dash: s.kind === 'dashed' ? [4, 4] : undefined,
            spanGaps: false,
            points: { show: false },
            fill:
              s.kind === 'area' || !s.kind
                ? (u: uPlot) => {
                    const g = u.ctx.createLinearGradient(0, u.bbox.top, 0, u.bbox.top + u.bbox.height);
                    g.addColorStop(0, alpha(color, 0.12));
                    g.addColorStop(1, alpha(color, 0));
                    return g;
                  }
                : undefined,
          } satisfies uPlot.Series;
        }),
      ],
      hooks: {
        setCursor: [(u) => renderTooltip(u)],
        setSelect: [
          (u) => {
            if (u.select.width > 8 && onzoom) {
              const a = u.posToVal(u.select.left, 'x');
              const b = u.posToVal(u.select.left + u.select.width, 'x');
              onzoom(new Date(a * 1000), new Date(b * 1000));
            }
            u.setSelect({ left: 0, top: 0, width: 0, height: 0 }, false);
          },
        ],
        draw: [
          (u) => {
            if (!markers.length) return;
            const ctx = u.ctx;
            const dpr = devicePixelRatio;
            ctx.save();
            ctx.strokeStyle = cssVar('--ink-3');
            ctx.fillStyle = cssVar('--ink-3');
            ctx.setLineDash([3, 3]);
            ctx.lineWidth = 1;
            ctx.font = `${10 * dpr}px ui-monospace, Menlo, monospace`;
            // Markers arrive in time order. Keep two label rows and always
            // draw the line, even if neither row has room for another label.
            const nextFree = [u.bbox.left, u.bbox.left];
            for (const m of markers) {
              const x = Math.round(u.valToPos(m.t, 'x', true));
              if (x <= u.bbox.left + 2 || x > u.bbox.left + u.bbox.width) continue;
              ctx.beginPath();
              ctx.moveTo(x, u.bbox.top);
              ctx.lineTo(x, u.bbox.top + u.bbox.height);
              ctx.stroke();
              const width = ctx.measureText(m.label).width;
              const left = Math.min(x + 4 * dpr, u.bbox.left + u.bbox.width - width);
              const row = nextFree.findIndex((edge) => left >= edge);
              if (row < 0) continue;
              nextFree[row] = left + width + 4 * dpr;
              ctx.fillText(m.label, left, u.bbox.top + (10 + row * 14) * dpr);
            }
            ctx.restore();
          },
        ],
      },
    };
    const data: uPlot.AlignedData = [times, ...series.map((s) => s.values)];
    plot = new uPlot(opts, data, host);
  }

  let structure = $derived(series.map((s) => `${s.key}|${s.color}|${s.kind ?? ''}|${s.label}`).join(';'));
  let ready = $derived(width >= 50);

  $effect(() => {
    void structure;
    void height;
    void integer;
    void theme.resolved;
    void i18n.locale;
    if (!ready) {
      untrack(() => {
        plot?.destroy();
        plot = null;
      });
      return;
    }
    untrack(build);
  });

  $effect(() => {
    const data: uPlot.AlignedData = [times, ...series.map((s) => s.values)];
    void format;
    void yMax;
    void stepSeconds;
    void markers;
    untrack(() => plot?.setData(data));
  });

  $effect(() => {
    const w = width;
    untrack(() => {
      if (plot && w >= 50) plot.setSize({ width: w, height });
    });
  });

  onDestroy(() => plot?.destroy());

  function pointerLeave() {
    if (tooltip) tooltip.style.display = 'none';
  }
</script>

<figure class="relative m-0 min-w-0" aria-label={label}>
  <div
    bind:this={host}
    bind:clientWidth={width}
    class="relative w-full transition-opacity {loading ? 'opacity-50' : ''}"
    style="height: {height}px"
    onpointerleave={pointerLeave}
    role="img"
    aria-label={label}
  >
    <div bind:this={tooltip} class="pointer-events-none absolute z-10 hidden min-w-36 border border-line-strong bg-surface px-2.5 py-2"></div>
    {#if empty && !loading}
      <div class="absolute inset-0 flex items-center justify-center text-xs text-ink-3">{t('chart.empty')}</div>
    {/if}
  </div>
</figure>
