import assert from "node:assert/strict";
import { test } from "node:test";
import { prepare } from "../src/data.ts";
import { HEIGHT, WIDTH, ZOOM, renderChart } from "../src/render.ts";
import { parseSpec } from "../src/spec.ts";
import { decodePng, inkRatio, sales } from "./helpers.ts";

async function render(title: string, spec: unknown, result = sales()) {
  const { columns, rows } = prepare(result.columns, result.data);
  const out = await renderChart({ title, spec: parseSpec(spec), columns, rows });
  const img = decodePng(out.png);
  return { out, img };
}

function assertImage(img: ReturnType<typeof decodePng>) {
  assert.equal(img.width, WIDTH * ZOOM);
  assert.equal(img.height, HEIGHT * ZOOM);
  // White background in the corner, visible ink in the title band (the
  // title is text: blank here would mean the font did not load).
  assert.equal(inkRatio(img, img.width - 10, img.height - 10, img.width, img.height), 0);
  assert.ok(inkRatio(img, 30, 30, 600, 75) > 0.03, "title text is visible");
  // Something is drawn in the plot area.
  assert.ok(inkRatio(img, 150, 200, img.width - 60, img.height - 120) > 0.001, "marks are visible");
}

function texts(svg: string): string[] {
  return [...svg.matchAll(/<text[^>]*>([^<]*)<\/text>/g)].map((m) => m[1]);
}

test("bar chart renders with title, axis labels and ticks", async () => {
  const { out, img } = await render("Revenue by region", {
    marks: [{ type: "barY", x: "region", y: "revenue", transform: { type: "groupX", reduce: "sum" }, sort: { x: "-y" } }],
    y: { grid: true, label: "Revenue (USD)" },
  });
  assertImage(img);
  const t = texts(out.svg);
  for (const label of ["Revenue by region", "Revenue (USD)", "region", "North", "South", "East", "West"]) {
    assert.ok(t.includes(label), `SVG has the text ${label}`);
  }
  assert.doesNotMatch(out.svg, /foreignObject|<div|<style/);
});

test("line chart with a color legend drawn in SVG", async () => {
  const { out, img } = await render("Monthly revenue", {
    marks: [{ type: "line", x: "month", y: "revenue", stroke: "region", marker: true }, { type: "ruleY", values: [0] }],
    x: { tickFormat: "%b" },
  });
  assertImage(img);
  const t = texts(out.svg);
  for (const label of ["Monthly revenue", "region", "North", "West", "Jan", "month", "revenue"]) assert.ok(t.includes(label), `SVG has ${label}`);
  assert.deepEqual(out.labels.slice(0, 2), ["Monthly revenue", "region"]);
  // The legend row (below the title) has ink.
  assert.ok(inkRatio(img, 30, 105, 900, 145) > 0.02, "legend is visible");
});

test("scatter plot", async () => {
  const { out, img } = await render("Orders against revenue", {
    marks: [{ type: "dot", x: "orders", y: "revenue", fill: "region", opacity: 0.8 }],
    x: { label: "Orders" },
  });
  assertImage(img);
  assert.ok(texts(out.svg).includes("Orders"));
});

test("histogram via binX", async () => {
  const data: Record<string, unknown>[] = [];
  for (let i = 0; i < 2000; i++) data.push({ amount: ((i * 7919) % 1000) / 3 });
  const { out, img } = await render("Order amounts", { marks: [{ type: "rectY", x: "amount", transform: { type: "binX", thresholds: 30 } }, { type: "ruleY", values: [0] }] },
    { columns: [{ name: "amount", type: "DOUBLE" }], data, row_count: data.length });
  assertImage(img);
  const t = texts(out.svg);
  assert.ok(t.includes("count") && t.includes("amount"));
});

test("faceted chart labels every facet", async () => {
  const { out, img } = await render("Revenue per region", {
    marks: [{ type: "barY", x: "month", y: "revenue", fx: "region" }],
    x: { tickFormat: "%m" },
  });
  assertImage(img);
  const t = texts(out.svg);
  for (const r of ["North", "South", "East", "West"]) assert.ok(t.includes(r), `facet ${r}`);
});

test("heatmap with a continuous legend", async () => {
  const { out, img } = await render("Revenue heatmap", {
    marks: [{ type: "cell", x: "month", y: "region", fill: "revenue" }],
    x: { type: "band", tickFormat: "%b" },
    color: { scheme: "ylgnbu" },
  });
  assertImage(img);
  assert.match(out.svg, /<linearGradient id="ramp">/);
  assert.ok(out.labels.includes("revenue"));
});

test("title and data labels are escaped", async () => {
  const s = sales();
  s.data[0].region = "<script>&\"'";
  const { out } = await render("A < B & \"C\"", { marks: [{ type: "barY", x: "region", y: "revenue" }] }, s);
  assert.match(out.svg, /A &lt; B &amp; &quot;C&quot;/);
  assert.doesNotMatch(out.svg, /<script>/);
});
