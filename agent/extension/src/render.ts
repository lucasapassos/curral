// Rendering: Plot draws the chart into a minimal DOM (linkedom), the title
// and the color legend are drawn here in SVG (Plot emits those as HTML,
// which no rasterizer of plain SVG draws), and resvg (WASM, no native
// module) turns the SVG into a PNG with the bundled font, so the image looks
// the same on every machine.

import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import * as Plot from "@observablehq/plot";
import { Resvg, initWasm } from "@resvg/resvg-wasm";
import { parseHTML } from "linkedom";
import { INK, build } from "./build.ts";
import type { Column, Row } from "./data.ts";
import type { Spec } from "./spec.ts";

/** Logical size of the chart; the PNG is ZOOM times larger. */
// Plot lays text out for its native 10px font at its default 640px width;
// keeping those and zooming 3x gives a sharp 1920x1200 image with coherent
// margins.
export const WIDTH = 640;
export const HEIGHT = 400;
export const ZOOM = 3;
export const FONT_FAMILY = "Noto Sans";

const PAD = 12;
const TITLE_SIZE = 16;
const TITLE_BAND = 34;
const FONT_SIZE = 10;
const LEGEND_ROW = 16;
const LEGEND_MAX_ROWS = 3;

const here = dirname(fileURLToPath(import.meta.url));
const fontDir = join(here, "..", "fonts");

let fonts: Uint8Array[] | undefined;
let wasmReady: Promise<void> | undefined;

function loadFonts(): Uint8Array[] {
  fonts ??= ["NotoSans-Regular.ttf", "NotoSans-Bold.ttf"].map((f) => new Uint8Array(readFileSync(join(fontDir, f))));
  return fonts;
}

function ensureWasm(): Promise<void> {
  wasmReady ??= (async () => {
    const require = createRequire(import.meta.url);
    const wasm = readFileSync(require.resolve("@resvg/resvg-wasm/index_bg.wasm"));
    await initWasm(wasm);
  })();
  return wasmReady;
}

export function escapeXml(s: string): string {
  return s.replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/g, "").replace(/[&<>"']/g, (c) => {
    switch (c) {
      case "&": return "&amp;";
      case "<": return "&lt;";
      case ">": return "&gt;";
      case '"': return "&quot;";
      default: return "&#39;";
    }
  });
}

// Rough text width for layout (Noto Sans averages ~0.55em per character).
function textWidth(s: string, size: number): number {
  return [...s].length * size * 0.56;
}

function truncate(s: string, maxWidth: number, size: number): string {
  const chars = [...s.replace(/\s+/g, " ").trim()];
  const max = Math.max(1, Math.floor(maxWidth / (size * 0.56)));
  return chars.length <= max ? chars.join("") : `${chars.slice(0, max - 1).join("")}…`;
}

const compact = new Intl.NumberFormat("en", { notation: "compact", maximumFractionDigits: 2 });

function formatValue(v: unknown): string {
  if (v instanceof Date) {
    const iso = v.toISOString();
    return iso.endsWith("T00:00:00.000Z") ? iso.slice(0, 10) : iso.slice(0, 16).replace("T", " ");
  }
  if (typeof v === "number") return Math.abs(v) >= 10000 ? compact.format(v) : String(Math.round(v * 100) / 100);
  if (v === null || v === undefined) return "(none)";
  return String(v);
}

interface ColorScaleInfo {
  type: string;
  domain: unknown[];
  range?: unknown[];
  apply: (v: unknown) => string;
}

interface Legend {
  svg: string;
  height: number;
  /** Plain text of every label, for tests and the tool summary. */
  labels: string[];
}

// Swatches for categorical colors, wrapped onto at most three rows.
function swatchLegend(scale: ColorScaleInfo, label: string | undefined, width: number): Legend {
  const items: string[] = [];
  const labels: string[] = [];
  let x = PAD;
  let row = 0;
  if (label) {
    const t = truncate(label, 200, FONT_SIZE);
    items.push(`<text x="${x}" y="${row * LEGEND_ROW + 11}" font-weight="700" font-size="${FONT_SIZE}" fill="${INK}">${escapeXml(t)}</text>`);
    labels.push(t);
    x += textWidth(t, FONT_SIZE) + 14;
  }
  let shown = 0;
  for (const value of scale.domain) {
    const text = truncate(formatValue(value), 180, FONT_SIZE);
    const w = 10 + 5 + textWidth(text, FONT_SIZE) + 16;
    if (x + w > width - PAD && x > PAD) {
      row++;
      x = PAD;
      if (row >= LEGEND_MAX_ROWS) break;
    }
    const color = escapeXml(String(scale.apply(value)));
    items.push(
      `<rect x="${x}" y="${row * LEGEND_ROW + 2}" width="10" height="10" rx="2" fill="${color}"/>` +
      `<text x="${x + 15}" y="${row * LEGEND_ROW + 11}" font-size="${FONT_SIZE}" fill="${INK}">${escapeXml(text)}</text>`,
    );
    labels.push(text);
    x += w;
    shown++;
  }
  if (shown < scale.domain.length) {
    const more = `+${scale.domain.length - shown} more`;
    const r = Math.min(row, LEGEND_MAX_ROWS - 1);
    items.push(`<text x="${width - PAD}" y="${r * LEGEND_ROW + 11}" text-anchor="end" font-size="${FONT_SIZE}" fill="${INK}">${more}</text>`);
    labels.push(more);
  }
  return { svg: items.join(""), height: (Math.min(row, LEGEND_MAX_ROWS - 1) + 1) * LEGEND_ROW + 6, labels };
}

// A gradient ramp for continuous colors, sampled through the scale itself.
function rampLegend(scale: ColorScaleInfo, label: string | undefined): Legend {
  const labels: string[] = [];
  const items: string[] = [];
  let x = PAD;
  if (label) {
    const t = truncate(label, 200, FONT_SIZE);
    items.push(`<text x="${x}" y="11" font-weight="700" font-size="${FONT_SIZE}" fill="${INK}">${escapeXml(t)}</text>`);
    labels.push(t);
    x += textWidth(t, FONT_SIZE) + 14;
  }
  const dom = scale.domain.map((d) => (d instanceof Date ? d.getTime() : Number(d)));
  const lo = dom[0];
  const hi = dom[dom.length - 1];
  const isDate = scale.domain[0] instanceof Date;
  const stops: string[] = [];
  const n = 24;
  for (let i = 0; i <= n; i++) {
    const t = i / n;
    let v: number;
    if (scale.type === "log" && lo > 0 && hi > 0) v = Math.exp(Math.log(lo) + t * (Math.log(hi) - Math.log(lo)));
    else v = lo + t * (hi - lo);
    const color = scale.apply(isDate ? new Date(v) : v);
    stops.push(`<stop offset="${(t * 100).toFixed(1)}%" stop-color="${escapeXml(String(color))}"/>`);
  }
  const rampW = 160;
  const loText = formatValue(isDate ? new Date(lo) : lo);
  const hiText = formatValue(isDate ? new Date(hi) : hi);
  items.push(`<defs><linearGradient id="ramp">${stops.join("")}</linearGradient></defs>`);
  items.push(`<text x="${x}" y="11" font-size="${FONT_SIZE}" fill="${INK}">${escapeXml(loText)}</text>`);
  x += textWidth(loText, FONT_SIZE) + 6;
  items.push(`<rect x="${x}" y="2" width="${rampW}" height="10" rx="2" fill="url(#ramp)"/>`);
  x += rampW + 6;
  items.push(`<text x="${x}" y="11" font-size="${FONT_SIZE}" fill="${INK}">${escapeXml(hiText)}</text>`);
  labels.push(loText, hiText);
  return { svg: items.join(""), height: LEGEND_ROW + 6, labels };
}

function legendFor(scale: ColorScaleInfo | undefined, label: string | undefined, width: number): Legend | undefined {
  if (!scale) return undefined;
  if (scale.type === "ordinal" || scale.type === "categorical") return swatchLegend(scale, label, width);
  if (scale.type === "quantize" || scale.type === "quantile" || scale.type === "threshold") {
    // Discrete bins of a continuous variable: label each color by its range.
    const t = scale.domain;
    const range = (scale.range ?? []) as string[];
    const bins = range.map((color, i) => {
      const lo = i === 0 ? undefined : t[i - 1];
      const hi = i < t.length ? t[i] : undefined;
      const name = lo === undefined ? `< ${formatValue(hi)}` : hi === undefined ? `≥ ${formatValue(lo)}` : `${formatValue(lo)}–${formatValue(hi)}`;
      return { name, color };
    });
    const colors = new Map(bins.map((b) => [b.name, b.color]));
    return swatchLegend({ type: "ordinal", domain: bins.map((b) => b.name), apply: (v) => colors.get(String(v)) ?? INK }, label, width);
  }
  return rampLegend(scale, label);
}

export interface ChartInput {
  title: string;
  spec: Spec;
  columns: Column[];
  rows: Row[];
}

export interface SvgResult {
  svg: string;
  width: number;
  height: number;
  /** Text drawn outside Plot (title, legend), for tests and summaries. */
  labels: string[];
}

function plotSvg(options: Record<string, unknown>, width: number, height: number): { el: any; scale: ColorScaleInfo | undefined } {
  const { document } = parseHTML("<!DOCTYPE html><html><body></body></html>");
  const el: any = Plot.plot({ ...options, document, width, height } as any);
  if (String(el.tagName).toLowerCase() !== "svg") throw new Error("unexpected Plot output (expected a bare SVG)");
  let scale: ColorScaleInfo | undefined;
  try {
    scale = el.scale("color") as ColorScaleInfo | undefined;
  } catch {
    scale = undefined;
  }
  return { el, scale };
}

function widestLabel(svg: any, aria: string): number {
  let widest = 0;
  for (const g of svg.querySelectorAll(`g[aria-label="${aria}"]`)) {
    for (const t of g.querySelectorAll("text")) widest = Math.max(widest, textWidth(String(t.textContent ?? ""), FONT_SIZE));
  }
  return widest;
}

/** renderSvg lays out the title, the legend and the Plot chart. */
export function renderSvg(input: ChartInput): SvgResult {
  const built = build(input.spec, input.columns, input.rows);
  const width = WIDTH;
  const height = HEIGHT;
  const title = truncate(input.title, width - 2 * PAD, TITLE_SIZE);
  let top = TITLE_BAND;
  // First pass: learn the color scale (for the legend) and the tick labels
  // (for margins). Plot's default margins assume short labels, so long ones
  // ("1,250,000", category names) would be cut at the edge.
  const first = plotSvg(built.options, width, height - top - 8);
  const legend = built.legend ? legendFor(first.scale, built.colorLabel, width) : undefined;
  if (legend) top += legend.height;
  const options = { ...built.options };
  if (options.marginLeft === undefined) {
    const need = widestLabel(first.el, "y-axis tick label") + 9 + 6;
    if (need > 40) options.marginLeft = Math.min(Math.ceil(need), 260);
  }
  if (options.marginRight === undefined) {
    const need = widestLabel(first.el, "fy-axis tick label") + 9 + 6;
    if (need > 40) options.marginRight = Math.min(Math.ceil(need), 260);
  }
  const plotH = height - top - 8;
  const { el } = plotSvg(options, width, plotH);
  // Plot's <style> uses selectors plain SVG renderers ignore; drop it, and
  // set the font on the root so every label uses the bundled face.
  for (const s of el.querySelectorAll("style")) s.remove();
  el.setAttribute("font-family", FONT_FAMILY);
  el.setAttribute("font-size", String(FONT_SIZE));
  el.setAttribute("fill", INK);
  el.removeAttribute("class");
  const plotMarkup: string = el.outerHTML;
  const svg =
    `<svg xmlns="http://www.w3.org/2000/svg" width="${width}" height="${height}" viewBox="0 0 ${width} ${height}" ` +
    `font-family="${FONT_FAMILY}" color="${INK}">` +
    `<rect width="${width}" height="${height}" fill="#ffffff"/>` +
    `<text x="${PAD}" y="${PAD + TITLE_SIZE}" font-size="${TITLE_SIZE}" font-weight="700" fill="#111111">${escapeXml(title)}</text>` +
    (legend ? `<g transform="translate(0,${TITLE_BAND})">${legend.svg}</g>` : "") +
    `<g transform="translate(0,${top})">${plotMarkup}</g>` +
    `</svg>`;
  return { svg, width, height, labels: [title, ...(legend?.labels ?? [])] };
}

/** rasterize renders an SVG to PNG bytes with the bundled font. */
export async function rasterize(svg: string, zoom = ZOOM): Promise<Uint8Array> {
  await ensureWasm();
  const resvg = new Resvg(svg, {
    fitTo: { mode: "zoom", value: zoom },
    background: "#ffffff",
    font: {
      fontBuffers: loadFonts(),
      defaultFontFamily: FONT_FAMILY,
      sansSerifFamily: FONT_FAMILY,
      defaultFontSize: FONT_SIZE,
    },
  });
  try {
    const img = resvg.render();
    try {
      return img.asPng();
    } finally {
      img.free();
    }
  } finally {
    resvg.free();
  }
}

export const MAX_PNG_BYTES = 5 * 1024 * 1024;

/** renderChart renders input to a PNG under MAX_PNG_BYTES. */
export async function renderChart(input: ChartInput): Promise<SvgResult & { png: Uint8Array; zoom: number }> {
  const out = renderSvg(input);
  for (const zoom of [ZOOM, 1]) {
    const png = await rasterize(out.svg, zoom);
    if (png.byteLength <= MAX_PNG_BYTES) return { ...out, png, zoom };
  }
  throw new Error("the rendered chart is larger than 5 MiB; draw fewer marks (aggregate in SQL)");
}
