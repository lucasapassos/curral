// Turns a validated spec (spec.ts) into Observable Plot options. Only values
// that passed validation are read, and they are mapped one by one onto Plot
// options: nothing of the spec is spread or passed through.

import * as Plot from "@observablehq/plot";
import { type Column, type Row, fieldOf, parseDate } from "./data.ts";
import { type Channel, type ColorScale, type Mark, type PositionScale, type Spec, SpecError, checkColumns } from "./spec.ts";

export const MAX_SERIES = 24; // distinct series (z, categorical color) and facets per mark
export const MAX_BANDS = 200; // distinct categories on a band axis

// A restrained categorical palette (Plot's observable10); the first color
// draws single-series charts.
export const PALETTE = ["#4269d0", "#efb118", "#ff725c", "#6cc5b0", "#3ca951", "#ff8ab7", "#a463f2", "#97bbf5", "#9c6b4e", "#9498a0"];
export const INK = "#333333";

export interface Built {
  /** Plot.plot options without document, width and height. */
  options: Record<string, unknown>;
  /** The color channel's column, when a mark has a fill or stroke column. */
  colorColumn?: Column;
  /** Whether a legend should be drawn for the color scale. */
  legend: boolean;
  /** The label for the color legend. */
  colorLabel?: string;
}

const STROKED = new Set(["line", "lineY", "ruleX", "ruleY"]);

function columnIndex(columns: Column[], name: string): number {
  const i = columns.findIndex((c) => c.name === name);
  if (i < 0) throw new SpecError(`no column ${JSON.stringify(name)} in the query result`);
  return i;
}

function distinct(rows: Row[], field: string): number {
  const seen = new Set<unknown>();
  for (const r of rows) {
    const v = r[field];
    seen.add(v instanceof Date ? v.getTime() : v);
  }
  return seen.size;
}

function isCategoricalColor(spec: Spec, col: Column): boolean {
  const t = spec.color?.type;
  if (t === "categorical" || t === "ordinal") return true;
  if (t !== undefined) return false;
  return col.kind === "string" || col.kind === "boolean";
}

function checkLimits(spec: Spec, columns: Column[], rows: Row[]): void {
  spec.marks.forEach((m, i) => {
    const path = `spec.marks[${i}]`;
    const check = (ch: Channel, max: number, what: string, hint: string) => {
      const name = m[ch];
      if (name === undefined) return;
      const n = distinct(rows, fieldOf(columnIndex(columns, name)));
      if (n > max) {
        throw new SpecError(`${path}.${ch}: column ${JSON.stringify(name)} has ${n} distinct values; at most ${max} ${what}. ${hint}`);
      }
    };
    const seriesHint = "Aggregate in SQL: keep the top categories and group the rest as 'Other'.";
    check("z", MAX_SERIES, "series", seriesHint);
    check("fx", MAX_SERIES, "facets", seriesHint);
    check("fy", MAX_SERIES, "facets", seriesHint);
    for (const ch of ["fill", "stroke"] as const) {
      const name = m[ch];
      if (name !== undefined && isCategoricalColor(spec, columns[columnIndex(columns, name)])) {
        check(ch, MAX_SERIES, "colors", seriesHint);
      }
    }
    const bandHint = "Aggregate or filter in SQL (for example ORDER BY ... LIMIT 30).";
    if (m.type === "barY" || m.type === "cell") check("x", MAX_BANDS, "bars or cells along x", bandHint);
    if (m.type === "barX" || m.type === "cell") check("y", MAX_BANDS, "bars or cells along y", bandHint);
  });
}

function channelOptions(m: Mark, columns: Column[]): Record<string, unknown> {
  const o: Record<string, unknown> = {};
  for (const ch of ["x", "y", "x1", "x2", "y1", "y2", "fill", "stroke", "z", "fx", "fy", "r", "text"] as const) {
    const name = m[ch];
    if (name !== undefined) o[ch] = fieldOf(columnIndex(columns, name));
  }
  return o;
}

function markOptions(m: Mark, columns: Column[]): Record<string, unknown> {
  const o = channelOptions(m, columns);
  const constant = m.color;
  if (o.fill === undefined && o.stroke === undefined && m.type !== "text") {
    const color = constant ?? PALETTE[0];
    if (STROKED.has(m.type)) o.stroke = constant ?? (m.type === "ruleX" || m.type === "ruleY" ? INK : color);
    else o.fill = color;
  } else if (constant !== undefined) {
    o.fill = constant; // text with a constant color
  }
  if (m.type === "text" && o.fill === undefined) o.fill = INK;
  if (m.stack) {
    if (m.stack.offset !== undefined) o.offset = m.stack.offset;
    if (m.stack.order !== undefined) o.order = m.stack.order;
    if (m.stack.reverse !== undefined) o.reverse = m.stack.reverse;
  }
  if (m.sort) {
    const s: Record<string, unknown> = {};
    for (const k of ["x", "y", "fx", "fy", "color"] as const) if (m.sort[k] !== undefined) s[k] = m.sort[k];
    if (m.sort.reverse !== undefined) s.reverse = m.sort.reverse;
    if (m.sort.limit !== undefined) s.limit = m.sort.limit;
    o.sort = s;
  }
  if (m.opacity !== undefined) o.opacity = m.opacity;
  if (m.strokeWidth !== undefined) o.strokeWidth = m.strokeWidth;
  if (m.curve !== undefined) o.curve = m.curve;
  if (m.marker !== undefined) o.marker = m.marker ? "circle" : "none";
  if (m.radius !== undefined) o.r = m.radius;
  if (m.type === "dot" && o.r === undefined) o.r = 3.5;
  if (m.fontSize !== undefined) o.fontSize = m.fontSize;
  if (m.dx !== undefined) o.dx = m.dx;
  if (m.dy !== undefined) o.dy = m.dy;
  if (m.textAnchor !== undefined) o.textAnchor = m.textAnchor;
  if (m.type === "line" || m.type === "lineY") o.strokeWidth ??= 2;
  if (m.type === "dot" && o.fill !== undefined && o.stroke === undefined) o.stroke = "none";
  return o;
}

function applyTransform(m: Mark, o: Record<string, unknown>): Record<string, unknown> {
  const t = m.transform;
  if (!t) return o;
  switch (t.type) {
    case "groupX":
      return Plot.groupX({ y: t.reduce! }, o);
    case "groupY":
      return Plot.groupY({ x: t.reduce! }, o);
    case "binX":
      return Plot.binX({ y: t.reduce! }, t.thresholds !== undefined ? { ...o, thresholds: t.thresholds } : o);
    case "binY":
      return Plot.binY({ x: t.reduce! }, t.thresholds !== undefined ? { ...o, thresholds: t.thresholds } : o);
    case "normalizeY":
      return Plot.normalizeY(t.basis!, o);
  }
}

function buildMark(m: Mark, columns: Column[], rows: Row[]): unknown {
  if (m.values !== undefined) {
    const o: Record<string, unknown> = { stroke: m.color ?? INK };
    if (m.strokeWidth !== undefined) o.strokeWidth = m.strokeWidth;
    if (m.opacity !== undefined) o.opacity = m.opacity;
    return m.type === "ruleY" ? Plot.ruleY(m.values, o) : Plot.ruleX(m.values, o);
  }
  const o = applyTransform(m, markOptions(m, columns));
  switch (m.type) {
    case "barY": return Plot.barY(rows, o);
    case "barX": return Plot.barX(rows, o);
    case "line": return Plot.line(rows, o);
    case "lineY": return Plot.lineY(rows, o);
    case "areaY": return Plot.areaY(rows, o);
    case "dot": return Plot.dot(rows, o);
    case "rectY": return Plot.rectY(rows, o);
    case "rectX": return Plot.rectX(rows, o);
    case "cell": return Plot.cell(rows, o);
    case "ruleY": return Plot.ruleY(rows, o);
    case "ruleX": return Plot.ruleX(rows, o);
    case "text": return Plot.text(rows, o);
  }
}

// defaultLabel names an axis after the first mark that feeds it. Rows are
// keyed c0, c1, ..., so Plot cannot infer labels and every one is set here.
function defaultLabel(spec: Spec, axis: "x" | "y"): string | null {
  for (const m of spec.marks) {
    const t = m.transform;
    // groupX reduces y (and binX bins x then reduces y); groupY/binY the reverse.
    const reducesThis = t && t.reduce !== undefined && (axis === "y" ? t.type.endsWith("X") : t.type.endsWith("Y"));
    if (reducesThis) {
      const src = m[axis];
      if (t!.reduce === "count") return "count";
      return src ? (t!.reduce === "sum" ? src : `${t!.reduce} of ${src}`) : t!.reduce!;
    }
    const name = m[axis] ?? m[`${axis}1` as Channel] ?? m[`${axis}2` as Channel];
    if (name !== undefined) return name;
  }
  return null;
}

function domainValues(d: (number | string)[], col: Column | undefined, type: string | undefined, path: string): unknown[] {
  const temporal = type === "time" || type === "utc" || (type === undefined && col?.kind === "date");
  if (!temporal) return d;
  return d.map((v, i) => {
    const date = typeof v === "string" ? parseDate(v) : new Date(v);
    if (!date || Number.isNaN(date.getTime())) throw new SpecError(`${path}[${i}]: expected a date such as "2026-01-31"`);
    return date;
  });
}

function firstColumn(spec: Spec, columns: Column[], chs: Channel[]): Column | undefined {
  for (const m of spec.marks) {
    for (const ch of chs) {
      const name = m[ch];
      if (name !== undefined) return columns[columnIndex(columns, name)];
    }
  }
  return undefined;
}

function positionOptions(spec: Spec, axis: "x" | "y", s: PositionScale | undefined, columns: Column[]): Record<string, unknown> {
  const o: Record<string, unknown> = { label: s?.label ?? defaultLabel(spec, axis), labelArrow: "none" };
  if (!s) return o;
  if (s.type !== undefined) o.type = s.type;
  if (s.domain !== undefined) {
    const col = firstColumn(spec, columns, [axis, `${axis}1` as Channel, `${axis}2` as Channel]);
    o.domain = domainValues(s.domain, col, s.type, `spec.${axis}.domain`);
  }
  if (s.zero !== undefined) o.zero = s.zero;
  if (s.nice !== undefined) o.nice = s.nice;
  if (s.grid !== undefined) o.grid = s.grid;
  if (s.reverse !== undefined) o.reverse = s.reverse;
  if (s.tickFormat !== undefined) o.tickFormat = s.tickFormat;
  if (s.tickRotate !== undefined) o.tickRotate = s.tickRotate;
  if (s.ticks !== undefined) o.ticks = s.ticks;
  if (s.percent !== undefined) o.percent = s.percent;
  return o;
}

function colorOptions(spec: Spec, c: ColorScale | undefined, col: Column | undefined): Record<string, unknown> {
  const o: Record<string, unknown> = { legend: false };
  if (c?.type !== undefined) o.type = c.type;
  if (c?.scheme !== undefined) o.scheme = c.scheme;
  else if (col && !isCategoricalColor(spec, col)) o.scheme = c?.type === "diverging" ? "rdbu" : "blues";
  if (c?.domain !== undefined) o.domain = domainValues(c.domain, col, c.type, "spec.color.domain");
  if (c?.reverse !== undefined) o.reverse = c.reverse;
  if (c?.pivot !== undefined) o.pivot = c.pivot;
  if (c?.tickFormat !== undefined) o.tickFormat = c.tickFormat;
  return o;
}

export function build(spec: Spec, columns: Column[], rows: Row[]): Built {
  checkColumns(spec, columns.map((c) => c.name));
  checkLimits(spec, columns, rows);
  const colorColumn = firstColumn(spec, columns, ["fill", "stroke"]);
  const options: Record<string, unknown> = {
    marks: spec.marks.map((m) => buildMark(m, columns, rows)),
    x: positionOptions(spec, "x", spec.x, columns),
    y: positionOptions(spec, "y", spec.y, columns),
    color: colorOptions(spec, spec.color, colorColumn),
  };
  const fxCol = firstColumn(spec, columns, ["fx"]);
  const fyCol = firstColumn(spec, columns, ["fy"]);
  if (fxCol) options.fx = { label: spec.fx?.label ?? fxCol.name, ...(spec.fx?.tickFormat ? { tickFormat: spec.fx.tickFormat } : {}) };
  if (fyCol) options.fy = { label: spec.fy?.label ?? fyCol.name, ...(spec.fy?.tickFormat ? { tickFormat: spec.fy.tickFormat } : {}) };
  const margin = spec.margin;
  if (margin?.top !== undefined) options.marginTop = margin.top;
  if (margin?.right !== undefined) options.marginRight = margin.right;
  if (margin?.bottom !== undefined) options.marginBottom = margin.bottom;
  if (margin?.left !== undefined) options.marginLeft = margin.left;
  return {
    options,
    colorColumn,
    legend: colorColumn !== undefined && spec.color?.legend !== false,
    colorLabel: spec.color?.label ?? colorColumn?.name,
  };
}
