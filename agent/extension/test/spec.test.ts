import assert from "node:assert/strict";
import { test } from "node:test";
import { build } from "../src/build.ts";
import { prepare } from "../src/data.ts";
import { SpecError, checkColumns, parseSpec } from "../src/spec.ts";
import { sales } from "./helpers.ts";

const bar = () => ({ marks: [{ type: "barY", x: "region", y: "revenue" }] });

function rejects(spec: unknown, pattern: RegExp): void {
  assert.throws(() => parseSpec(spec), (err: unknown) => {
    assert.ok(err instanceof SpecError, `expected SpecError, got ${err}`);
    assert.match((err as Error).message, pattern);
    return true;
  });
}

test("accepts a plain bar spec and returns a fresh copy", () => {
  const input = bar();
  const spec = parseSpec(input);
  assert.deepEqual(spec, input);
  assert.notEqual(spec, input);
  assert.notEqual(spec.marks[0], input.marks[0]);
});

test("rejects unknown keys at every level", () => {
  rejects({ ...bar(), title: "x" }, /spec: unknown key "title"/);
  rejects({ marks: [{ type: "barY", x: "region", y: "revenue", tip: true }] }, /spec\.marks\[0\]: unknown key "tip"/);
  rejects({ ...bar(), x: { label: "a", render: "x" } }, /spec\.x: unknown key "render"/);
  rejects({ ...bar(), color: { scheme: "blues", interpolate: "x" } }, /spec\.color: unknown key "interpolate"/);
  rejects({ marks: [{ type: "barY", x: "region", y: "revenue", transform: { type: "groupX", reduce: "sum", y: "x" } }] }, /transform: unknown key "y"/);
  rejects({ marks: [{ type: "barY", x: "region", y: "revenue", sort: { x: "-y", value: "d => d" } }] }, /sort: unknown key "value"/);
});

test("rejects prototype tricks parsed from JSON", () => {
  rejects(JSON.parse('{"marks":[{"type":"barY","x":"a","y":"b"}],"__proto__":{"polluted":1}}'), /unknown key "__proto__"/);
  rejects(JSON.parse('{"marks":[{"type":"barY","x":"a","y":"b","constructor":{"prototype":{}}}]}'), /unknown key "constructor"/);
  assert.equal(({} as Record<string, unknown>).polluted, undefined);
});

test("rejects functions and function-like values", () => {
  rejects({ marks: [{ type: "barY", x: () => 1, y: "revenue" }] }, /x: expected a column name/);
  rejects({ marks: [{ type: "barY", x: "region", y: "revenue", transform: { type: "groupX", reduce: () => 0 } }] }, /reduce: expected one of/);
  rejects({ marks: [{ type: "barY", x: "region", y: "revenue", transform: { type: "groupX", reduce: "d => d.revenue" } }] }, /reduce: expected one of/);
  rejects({ ...bar(), y: { tickFormat: "${process.exit()}" } }, /tickFormat: not a d3 number format/);
  rejects({ ...bar(), y: { tickFormat: "(x) => x" } }, /tickFormat: not a d3 number format/);
  rejects({ marks: [{ type: "barY", x: "region", y: "revenue", color: "url(javascript:alert(1))" }] }, /color: expected a hex color/);
  rejects({ marks: [{ type: "line", x: "month", y: "revenue", curve: "function(){}" }] }, /curve: expected one of/);
  rejects({ ...bar(), color: { scheme: "custom" } }, /scheme: expected one of/);
  rejects(Object.assign(Object.create({ evil: true }), bar()), /expected an object/);
  const withGetter = bar() as Record<string, unknown>;
  Object.defineProperty(withGetter, "x", { get: () => ({}), enumerable: true });
  rejects(withGetter, /accessors are not allowed/);
  rejects(new Map([["marks", []]]), /expected an object/);
});

test("rejects channels a mark does not take and invalid values", () => {
  rejects({ marks: [{ type: "line", x: "month", y: "revenue", fill: "region" }] }, /line has no fill channel/);
  rejects({ marks: [{ type: "dot", x: "a", y: "b", radius: 500 }] }, /radius: must be between/);
  rejects({ marks: [] }, /1 to 8 marks/);
  rejects({ marks: [{ type: "pie", x: "a" }] }, /type: expected one of/);
  rejects({ marks: [{ type: "barY", x: "region" }] }, /barY needs a y column/);
  rejects({ marks: [{ type: "rectY", x: "amount" }] }, /binX/);
  rejects({ marks: [{ type: "rectY", x: "amount", y: "n", transform: { type: "binX" } }] }, /reduce "count" counts rows and takes no y column/);
  rejects({ marks: [{ type: "line", x: "a", y: "b", stack: { offset: "normalize" } }] }, /stack: only for/);
  rejects({ marks: [{ type: "ruleY", values: [0], y: "a" }] }, /either values or a y column/);
  rejects({ marks: [{ type: "barY", x: "a", y: "b" }], y: { label: "a\u0000b" } }, /control characters/);
  rejects({ marks: [{ type: "barY", x: "a", y: "b" }], margin: { left: 1e6 } }, /between 0 and 300/);
});

test("accepts the documented transforms and options", () => {
  parseSpec({ marks: [{ type: "rectY", x: "amount", transform: { type: "binX", thresholds: 40 } }, { type: "ruleY", values: [0] }] });
  parseSpec({ marks: [{ type: "barY", x: "month", y: "revenue", fill: "region", transform: { type: "groupX", reduce: "sum" }, stack: { offset: "normalize" } }], y: { percent: true, tickFormat: ".0%" } });
  parseSpec({ marks: [{ type: "line", x: "month", y: "revenue", stroke: "region", transform: { type: "normalizeY", basis: "first" } }], x: { tickFormat: "%b %Y" } });
  parseSpec({ marks: [{ type: "barX", y: "customer", x: "revenue", sort: { y: "-x", limit: 10 } }], x: { tickFormat: "$,.0f" } });
  parseSpec({ marks: [{ type: "cell", x: "month", y: "region", fill: "revenue" }], color: { type: "linear", scheme: "ylgnbu", legend: true } });
  parseSpec({ marks: [{ type: "text", x: "a", y: "b", text: "c", dy: -6, fontSize: 9 }] });
});

test("column names must exist in the query result", () => {
  const spec = parseSpec({ marks: [{ type: "line", x: "month", y: "revenu", stroke: "region" }] });
  assert.throws(() => checkColumns(spec, ["month", "region", "revenue"]), /marks\[0\]\.y: no column "revenu" in the query result \(columns: "month", "region", "revenue"\)/);
  checkColumns(parseSpec(bar()), ["region", "revenue"]);
});

test("series and facet limits", () => {
  const data: Record<string, unknown>[] = [];
  for (let i = 0; i < 30; i++) data.push({ day: i, customer: `customer ${i}`, value: i });
  const { columns, rows } = prepare([{ name: "day", type: "INTEGER" }, { name: "customer", type: "VARCHAR" }, { name: "value", type: "DOUBLE" }], data);
  assert.throws(() => build(parseSpec({ marks: [{ type: "line", x: "day", y: "value", stroke: "customer" }] }), columns, rows), /30 distinct values; at most 24 colors/);
  assert.throws(() => build(parseSpec({ marks: [{ type: "dot", x: "day", y: "value", fx: "customer" }] }), columns, rows), /at most 24 facets/);
  // A numeric color is a continuous scale, not series.
  build(parseSpec({ marks: [{ type: "dot", x: "day", y: "value", fill: "value" }] }), columns, rows);
});

test("data coercion follows the column types", () => {
  const s = sales();
  const { columns, rows } = prepare(s.columns, s.data);
  assert.deepEqual(columns.map((c) => c.kind), ["date", "string", "number", "number"]);
  assert.ok(rows[0].c0 instanceof Date);
  assert.equal((rows[0].c0 as Date).toISOString(), "2026-01-01T00:00:00.000Z");
  assert.equal(rows[0].c2, 1000);
  const t = prepare([{ name: "ts", type: "TIMESTAMP" }, { name: "tz", type: "TIMESTAMP WITH TIME ZONE" }, { name: "h", type: "HUGEINT" }],
    [{ ts: "2026-03-04T05:06:07.123456", tz: "2026-03-04T05:06:07-03:00", h: "170141183460469231731687303715884105727" }]);
  assert.equal((t.rows[0].c0 as Date).toISOString(), "2026-03-04T05:06:07.123Z");
  assert.equal((t.rows[0].c1 as Date).toISOString(), "2026-03-04T08:06:07.000Z");
  assert.equal(typeof t.rows[0].c2, "number");
  const sniffed = prepare([{ name: "d" }, { name: "n" }], [{ d: "2026-01-01", n: 3 }]);
  assert.deepEqual(sniffed.columns.map((c) => c.kind), ["date", "number"]);
});
