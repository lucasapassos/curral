// The chart tool: query curral as the person, validate the spec against the
// result, render it, send the PNG to the chat, and tell the model briefly
// what was drawn (never the data itself).

import { MAX_SERIES } from "./build.ts";
import { type Conn, CurralError, deliver, query, redact } from "./curral.ts";
import { type Column, type Row, fieldOf, prepare } from "./data.ts";
import { RenderTimeout, renderIsolated } from "./isolate.ts";
import { type Spec, SpecError, checkColumns, parseSpec } from "./spec.ts";

export const MAX_ROWS = 5000;
export const RENDER_TIMEOUT_MS = 20_000;
export const QUERY_TIMEOUT_MS = 120_000;
export const DELIVERY_TIMEOUT_MS = 60_000;
const MAX_TITLE = 200;
const MAX_SQL = 100_000;
const MAX_PARAMS = 100;

export interface ChartParams {
  sql: string;
  params?: unknown[];
  database?: string;
  title: string;
  caption?: string;
  spec: unknown;
}

export interface ToolResult {
  content: { type: "text"; text: string }[];
  details: Record<string, unknown>;
  isError?: boolean;
}

export const DESCRIPTION = `Draw a chart from a SQL query and send it to the person's chat as an image.
The query runs as the person (same permissions, row filters and masks as curral_query); the rows go straight to the renderer and never come back to you. You get a one-line summary.

Use it when a picture answers better than a table: trends over time (line), comparisons across categories (barY, or barX for long names), distributions (rectY with binX), relationships (dot), two categorical dimensions (cell heatmap), small multiples (fx/fy facets).

Write SQL that returns exactly what to draw, already aggregated: one row per bar, point or cell, ideally under 500 rows (hard limit ${MAX_ROWS}; beyond it the chart is cut and you are told). Name columns clearly with AS: the names become axis and legend labels unless you set labels. Order time series by date. Keep at most ${MAX_SERIES} series, colors or facets: group the long tail as 'Other' in SQL.

spec is JSON data (never code) with these keys only:
- marks (required, 1-8): objects with "type" and channels. Types: barY, barX, line, lineY, areaY, dot, rectY, rectX, cell, ruleY, ruleX, text. Channels name result columns: x, y, x1, x2, y1, y2, fill, stroke, z (series), fx, fy (facets), r (dot size), text (text mark). Mark options: color ("#rrggbb" constant), values (numbers, ruleX/ruleY only, e.g. [0]), transform, stack, sort, opacity (0-1), strokeWidth, curve (linear, step, step-after, step-before, monotone-x, catmull-rom, natural, basis), marker (line dots, true/false), radius (dot), fontSize, dx, dy, textAnchor (text).
- transform: {"type": "groupX"|"groupY", "reduce": "sum"|"mean"|"count"|"min"|"max"|"median"} aggregates y per x (groupY: x per y); {"type": "binX"|"binY", "thresholds": 2-200, "reduce": ... (default count)} for histograms; {"type": "normalizeY", "basis": "first"|"last"|"min"|"max"|"mean"|"median"|"sum"|"extent"} to index series. Prefer aggregating in SQL.
- stack (stackY; barY, barX, areaY, rectY, rectX stack automatically when they have fill/z): {"offset": "normalize"|"center"|"wiggle", "order": "value"|"sum"|"appearance"|"inside-out", "reverse": bool}. offset normalize gives 100% stacks.
- sort: {"x": "-y"} orders bars by value (descending with "-"); also "reverse": bool, "limit": n (top n).
- x, y: {label, type (linear, log, sqrt, symlog, pow, time, utc, band, point), domain [..], zero, nice, grid, reverse, tickFormat (d3 format such as ",", "~s", ".1%", "$,.0f", or time format such as "%b %Y"), tickRotate (-90..90), ticks, percent}.
- fx, fy: {label, tickFormat}.
- color: {label, type (categorical, ordinal, linear, log, sqrt, symlog, diverging, quantize, quantile), scheme (observable10, tableau10, category10, set2, dark2, paired, pastel1, blues, greens, greys, oranges, purples, reds, viridis, magma, inferno, plasma, cividis, turbo, ylgnbu, ylorrd, bugn, rdpu, rdbu, rdylgn, rdylbu, piyg, brbg, puor, spectral), domain, legend (default true), reverse, pivot, tickFormat}.
- margin: {top, right, bottom, left} in pixels (rarely needed; margins adapt to labels).
Unknown keys, functions and expressions are rejected; dates and numbers are typed from the result's column types.

Examples:
1. Monthly trend per region: sql "SELECT date_trunc('month', ordered_at) AS month, region, sum(amount) AS revenue FROM analytics.orders GROUP BY ALL ORDER BY month", spec {"marks":[{"type":"line","x":"month","y":"revenue","stroke":"region"},{"type":"ruleY","values":[0]}],"y":{"grid":true,"tickFormat":"~s"}}
2. Top customers: sql "SELECT customer, sum(amount) AS revenue FROM analytics.orders GROUP BY 1 ORDER BY 2 DESC LIMIT 15", spec {"marks":[{"type":"barX","y":"customer","x":"revenue","sort":{"y":"-x"}}],"x":{"grid":true}}
3. Distribution: sql "SELECT amount FROM analytics.orders", spec {"marks":[{"type":"rectY","x":"amount","transform":{"type":"binX","thresholds":40}},{"type":"ruleY","values":[0]}]}

title is drawn in the image; caption (optional, one short sentence with the takeaway) is posted under it. After the chart is sent, answer briefly in text; do not repeat the data.`;

export const PARAMETERS = {
  type: "object",
  additionalProperties: false,
  required: ["sql", "title", "spec"],
  properties: {
    sql: { type: "string", description: "One SELECT returning exactly the rows and columns to draw, aggregated in SQL." },
    params: {
      type: "array",
      description: "Positional scalar parameters ($1, $2, ...).",
      items: { type: ["string", "number", "boolean", "null"] },
    },
    database: { type: "string", description: "Catalog for unqualified table names (default: the server's default)." },
    title: { type: "string", description: "Chart title drawn in the image (short, says what is shown)." },
    caption: { type: "string", description: "Optional one-sentence takeaway posted under the image." },
    spec: {
      type: "object",
      description: "Declarative Observable Plot spec (JSON data): marks, x, y, fx, fy, color, margin. See the tool description.",
      properties: {
        marks: { type: "array", items: { type: "object" } },
        x: { type: "object" },
        y: { type: "object" },
        fx: { type: "object" },
        fy: { type: "object" },
        color: { type: "object" },
        margin: { type: "object" },
      },
      required: ["marks"],
    },
  },
} as const;

/**
 * prepareArguments runs before Pi validates the arguments. Some models send
 * the nested spec as a JSON string; it is parsed as JSON (data only, never
 * evaluated) and then validated like any other spec.
 */
export function prepareArguments(args: unknown): unknown {
  if (args && typeof args === "object" && !Array.isArray(args)) {
    const a = args as Record<string, unknown>;
    if (typeof a.spec === "string" && a.spec.length <= 100_000) {
      try {
        return { ...a, spec: JSON.parse(a.spec) };
      } catch {
        return args;
      }
    }
  }
  return args;
}

function text(t: string, details: Record<string, unknown>, isError = false): ToolResult {
  return isError ? { content: [{ type: "text", text: t }], details, isError: true } : { content: [{ type: "text", text: t }], details };
}

function checkParams(p: ChartParams): void {
  if (typeof p.sql !== "string" || p.sql.trim() === "") throw new SpecError("sql: required");
  if (p.sql.length > MAX_SQL) throw new SpecError(`sql: at most ${MAX_SQL} characters`);
  if (typeof p.title !== "string" || p.title.trim() === "") throw new SpecError("title: required");
  if (p.title.length > MAX_TITLE) throw new SpecError(`title: at most ${MAX_TITLE} characters`);
  if (p.caption !== undefined && typeof p.caption !== "string") throw new SpecError("caption: expected a string");
  if (p.database !== undefined && typeof p.database !== "string") throw new SpecError("database: expected a string");
  if (p.params !== undefined) {
    if (!Array.isArray(p.params) || p.params.length > MAX_PARAMS) throw new SpecError(`params: expected an array of at most ${MAX_PARAMS} scalars`);
    p.params.forEach((v, i) => {
      const ok = v === null || typeof v === "string" || typeof v === "boolean" || (typeof v === "number" && Number.isFinite(v));
      if (!ok) throw new SpecError(`params[${i}]: expected a string, number, boolean or null`);
    });
  }
}

const fmt = new Intl.NumberFormat("en", { maximumFractionDigits: 2 });

function show(v: unknown): string {
  if (v instanceof Date) {
    const iso = v.toISOString();
    return iso.endsWith("T00:00:00.000Z") ? iso.slice(0, 10) : iso.slice(0, 19).replace("T", " ");
  }
  if (typeof v === "number") return fmt.format(v);
  const s = String(v);
  return s.length > 40 ? `${s.slice(0, 39)}…` : s;
}

/** summarize describes the drawn data in one or two short lines. */
export function summarize(spec: Spec, columns: Column[], rows: Row[]): string {
  const idx = (name: string | undefined) => (name === undefined ? -1 : columns.findIndex((c) => c.name === name));
  const main = spec.marks.find((m) => m.values === undefined) ?? spec.marks[0];
  const parts: string[] = [];
  // The value axis: y for vertical marks, x for barX/rectX and groupY/binY.
  const horizontal = main.type === "barX" || main.type === "rectX" || main.transform?.type === "groupY" || main.transform?.type === "binY";
  const valueName = horizontal ? main.x : main.y;
  const keyName = horizontal ? main.y : main.x;
  const vi = idx(valueName);
  const ki = idx(keyName);
  if (vi >= 0 && columns[vi].kind === "number") {
    let min: Row | undefined;
    let max: Row | undefined;
    let total = 0;
    const f = fieldOf(vi);
    for (const r of rows) {
      const v = r[f];
      if (typeof v !== "number") continue;
      total += v;
      if (!min || v < (min[f] as number)) min = r;
      if (!max || v > (max[f] as number)) max = r;
    }
    if (min && max) {
      const at = (r: Row) => (ki >= 0 ? ` at ${show(r[fieldOf(ki)])}` : "");
      parts.push(`${valueName}: min ${show(min[f])}${at(min)}, max ${show(max[f])}${at(max)}, total ${show(total)}`);
    }
  } else if (ki >= 0 && columns[ki].kind === "number") {
    const f = fieldOf(ki);
    const vals = rows.map((r) => r[f]).filter((v): v is number => typeof v === "number");
    if (vals.length) {
      const mean = vals.reduce((a, b) => a + b, 0) / vals.length;
      parts.push(`${keyName}: min ${show(Math.min(...vals))}, max ${show(Math.max(...vals))}, mean ${show(mean)}`);
    }
  }
  const catName = main.fill ?? main.stroke ?? main.z ?? main.fx ?? main.fy ?? (ki >= 0 && columns[ki].kind === "string" ? keyName : undefined);
  const ci = idx(catName);
  if (ci >= 0 && columns[ci].kind !== "number" && columns[ci].kind !== "date") {
    const f = fieldOf(ci);
    const weight = new Map<string, number>();
    for (const r of rows) {
      const k = show(r[f]);
      const w = vi >= 0 && typeof r[fieldOf(vi)] === "number" ? (r[fieldOf(vi)] as number) : 1;
      weight.set(k, (weight.get(k) ?? 0) + w);
    }
    const top = [...weight.entries()].sort((a, b) => b[1] - a[1]).slice(0, 5).map(([k, w]) => `${k} (${show(w)})`);
    parts.push(`${weight.size} ${catName} values, top: ${top.join(", ")}`);
  }
  return parts.join("; ");
}

export interface RunOptions {
  env?: Record<string, string | undefined>;
  signal?: AbortSignal;
  renderTimeoutMs?: number;
}

function withTimeout(signal: AbortSignal | undefined, ms: number): AbortSignal {
  const t = AbortSignal.timeout(ms);
  return signal ? AbortSignal.any([signal, t]) : t;
}

/** runChart is the tool's execute body; it never throws. */
export async function runChart(raw: ChartParams, opts: RunOptions = {}): Promise<ToolResult> {
  const env = opts.env ?? process.env;
  const url = (env.CURRAL_AGENT_URL ?? "").replace(/\/+$/, "");
  const token = env.CURRAL_AGENT_TOKEN ?? "";
  const fail = (msg: string, details: Record<string, unknown> = {}) => text(`chart failed: ${redact(msg, token)}`, { ...details, error: true }, true);
  if (!url || !token) return fail("the chart tool is not configured (CURRAL_AGENT_URL and CURRAL_AGENT_TOKEN are unset)");
  const conn: Conn = { url, token };
  try {
    checkParams(raw);
    const spec = parseSpec(raw.spec);
    const result = await query(conn, { sql: raw.sql, params: raw.params, database: raw.database, maxRows: MAX_ROWS }, withTimeout(opts.signal, QUERY_TIMEOUT_MS));
    if (result.rows.length === 0) return fail("the query returned no rows, so there is nothing to draw; check the filters");
    const { columns, rows } = prepare(result.columns, result.rows);
    checkColumns(spec, columns.map((c) => c.name));
    if (opts.signal?.aborted) return fail("cancelled");
    const rendered = await renderIsolated({ title: raw.title, spec, columns, rows }, opts.renderTimeoutMs ?? RENDER_TIMEOUT_MS);
    const caption = (raw.caption ?? "").trim() || raw.title.trim();
    await deliver(conn, rendered.png, caption, withTimeout(opts.signal, DELIVERY_TIMEOUT_MS));
    const lines = [
      `Chart sent to the chat: "${raw.title.trim()}".`,
      `Rows used: ${rows.length}. Columns: ${columns.map((c) => `${c.name} (${c.type || c.kind})`).join(", ")}.`,
    ];
    if (result.truncated) {
      const limit = result.limit ?? MAX_ROWS;
      lines.push(`Truncated: the result stopped at the row limit of ${limit}, so the chart shows only the first ${rows.length} rows. Aggregate in SQL (GROUP BY, date_trunc, binning) so the query returns fewer rows, and redraw.`);
    }
    const summary = summarize(spec, columns, rows);
    if (summary) lines.push(`Summary: ${summary}.`);
    return text(redact(lines.join("\n"), token), {
      rows: rows.length,
      truncated: result.truncated,
      columns: columns.map((c) => ({ name: c.name, type: c.type })),
      bytes: rendered.png.byteLength,
    });
  } catch (err) {
    if (err instanceof SpecError) return fail(`invalid spec or arguments: ${err.message}`);
    if (err instanceof CurralError) return fail(err.message, err.status ? { status: err.status } : {});
    if (err instanceof RenderTimeout) return fail(err.message);
    const msg = err instanceof Error ? err.message : String(err);
    return fail(`could not render the chart: ${msg}`);
  }
}
