import assert from "node:assert/strict";
import { after, test } from "node:test";
import { clampCaption, query } from "../src/curral.ts";
import { workerAvailable } from "../src/isolate.ts";
import { MAX_ROWS, runChart } from "../src/tool.ts";
import { type Captured, decodePng, fakeCurral, json, sales } from "./helpers.ts";

const TOKEN = "cur-agent-token-5f3c9a7e";
const servers: { close: () => Promise<void> }[] = [];
after(async () => {
  await Promise.all(servers.map((s) => s.close()));
});

async function server(query: (req: Captured, res: import("node:http").ServerResponse) => void, chartStatus = 204) {
  const s = await fakeCurral((req, res) => {
    if (req.url === "/v1/query") return query(req, res);
    if (req.url.startsWith("/agent/chart")) {
      if (chartStatus === 204) {
        res.writeHead(204);
        res.end();
      } else json(res, chartStatus, { error: `no chat for this session (token ${TOKEN})` });
      return;
    }
    json(res, 404, { error: "not found" });
  });
  servers.push(s);
  return s;
}

const params = {
  sql: "SELECT month, region, revenue FROM analytics.monthly_revenue WHERE region <> $1",
  params: ["Nowhere"],
  database: "lake",
  title: "Monthly revenue",
  caption: "South grows fastest",
  spec: { marks: [{ type: "line", x: "month", y: "revenue", stroke: "region" }] },
};

function env(url: string) {
  return { CURRAL_AGENT_URL: `${url}/`, CURRAL_AGENT_TOKEN: TOKEN };
}

function allText(r: { content: { text: string }[]; details: unknown }): string {
  return r.content.map((c) => c.text).join("\n") + JSON.stringify(r.details);
}

test("queries as the conversation and delivers the PNG", async () => {
  const s = await server((_req, res) => json(res, 200, sales()));
  const r = await runChart(structuredClone(params), { env: env(s.url) });
  assert.equal(r.isError, undefined, allText(r));
  assert.equal(s.requests.length, 2);
  const [q, c] = s.requests;
  // Query request shape.
  assert.equal(q.method, "POST");
  assert.equal(q.headers.authorization, `Bearer ${TOKEN}`);
  assert.equal(q.headers["content-type"], "application/json");
  assert.deepEqual(JSON.parse(q.body.toString()), {
    sql: params.sql, params: ["Nowhere"], database: "lake", format: "json", max_rows: MAX_ROWS,
  });
  // Delivery request shape.
  assert.equal(c.method, "POST");
  const url = new URL(c.url, s.url);
  assert.equal(url.pathname, "/agent/chart");
  assert.equal(url.searchParams.get("caption"), "South grows fastest");
  assert.equal(c.headers["content-type"], "image/png");
  assert.equal(c.headers.authorization, `Bearer ${TOKEN}`);
  const img = decodePng(c.body);
  assert.equal(img.width, 1920);
  assert.equal(img.height, 1200);
  // Result for the model: short, with rows, columns and a summary, no data dump.
  const text = r.content[0].text;
  assert.match(text, /Chart sent to the chat: "Monthly revenue"/);
  assert.match(text, /Rows used: 24\. Columns: month \(DATE\), region \(VARCHAR\), revenue \(DECIMAL\(12,2\)\), orders \(BIGINT\)/);
  assert.match(text, /Summary: revenue: min 1,000 at 2026-01-01, max 2,950 at 2026-06-01/);
  assert.match(text, /4 region values, top: West/);
  assert.ok(text.length < 800, `short result (${text.length} chars)`);
  assert.doesNotMatch(text, /Truncated/);
  assert.equal(workerAvailable(), true, "rendered in a worker thread");
});

test("caption defaults to the title and is cut to 1024 bytes", async () => {
  const s = await server((_req, res) => json(res, 200, sales()));
  const { caption: _drop, ...rest } = params;
  await runChart(structuredClone(rest), { env: env(s.url) });
  assert.equal(new URL(s.requests[1].url, s.url).searchParams.get("caption"), "Monthly revenue");
  const long = "é".repeat(2000);
  const cut = clampCaption(long);
  assert.ok(Buffer.byteLength(cut) <= 1024);
  assert.ok(cut.endsWith("…"));
});

test("row limit: asks for at most 5000 rows and reports the truncation", async () => {
  const s = await server((req, res) => {
    const body = JSON.parse(req.body.toString());
    const data: Record<string, unknown>[] = [];
    for (let i = 0; i < body.max_rows; i++) data.push({ id: i, amount: (i % 97) * 1.5 });
    json(res, 200, { columns: [{ name: "id", type: "BIGINT" }, { name: "amount", type: "DOUBLE" }], data, row_count: data.length, error: "row limit reached" },
      { "X-Curral-Max-Rows": String(body.max_rows) });
  });
  const r = await runChart({ sql: "SELECT id, amount FROM analytics.orders", title: "Amounts", spec: { marks: [{ type: "dot", x: "id", y: "amount" }] } }, { env: env(s.url) });
  assert.equal(r.isError, undefined, allText(r));
  assert.equal(JSON.parse(s.requests[0].body.toString()).max_rows, 5000);
  assert.match(r.content[0].text, /Rows used: 5000\./);
  assert.match(r.content[0].text, /Truncated: the result stopped at the row limit of 5000.*Aggregate in SQL/);
  assert.equal(r.details.truncated, true);
});

test("query stops an oversized chunked response before waiting for its end", async () => {
  let disconnected!: () => void;
  const closed = new Promise<void>((resolve) => { disconnected = resolve; });
  const s = await server((_req, res) => {
    res.once("close", disconnected);
    res.writeHead(200, { "Content-Type": "application/json" });
    const chunk = Buffer.alloc(1024 * 1024, " ");
    for (let i = 0; i < 33; i++) res.write(chunk);
    // Leave the stream open. The receiver should cancel as soon as it exceeds the limit.
  });
  await assert.rejects(query({ url: s.url, token: TOKEN }, { sql: "SELECT 1", maxRows: 1 }, AbortSignal.timeout(5000)),
    /query result exceeded 32 MiB/);
  await closed;
});

test("server errors are relayed without the token", async () => {
  const s = await server((_req, res) => json(res, 403, { error: `permission denied: table analytics.salaries (token ${TOKEN})` }));
  const r = await runChart(structuredClone(params), { env: env(s.url) });
  assert.equal(r.isError, true);
  assert.match(r.content[0].text, /^chart failed: curral refused the query \(HTTP 403\): permission denied: table analytics\.salaries/);
  assert.match(r.content[0].text, /policy does not allow/);
  assert.equal(s.requests.length, 1, "nothing delivered");
  assert.ok(!allText(r).includes(TOKEN), "token not in the result");
  assert.match(r.content[0].text, /\[redacted\]/);
});

test("invalid SQL (400) and timeouts (504) carry hints", async () => {
  const s400 = await server((_req, res) => json(res, 400, { error: "Parser Error: syntax error at or near \"FORM\"" }));
  const r400 = await runChart(structuredClone(params), { env: env(s400.url) });
  assert.match(r400.content[0].text, /HTTP 400\): Parser Error: syntax error at or near "FORM" \(the query is invalid/);
  const s504 = await server((_req, res) => json(res, 504, { error: "query timed out" }));
  const r504 = await runChart(structuredClone(params), { env: env(s504.url) });
  assert.match(r504.content[0].text, /HTTP 504\).*aggregate or filter more/);
});

test("a delivery failure is relayed without the token", async () => {
  const s = await server((_req, res) => json(res, 200, sales()), 409);
  const r = await runChart(structuredClone(params), { env: env(s.url) });
  assert.equal(r.isError, true);
  assert.match(r.content[0].text, /curral could not send the chart \(HTTP 409\): no chat for this session/);
  assert.ok(!allText(r).includes(TOKEN));
});

test("a missing column is reported with the available columns", async () => {
  const s = await server((_req, res) => json(res, 200, sales()));
  const r = await runChart({ ...structuredClone(params), spec: { marks: [{ type: "line", x: "month", y: "sales", stroke: "region" }] } }, { env: env(s.url) });
  assert.equal(r.isError, true);
  assert.match(r.content[0].text, /invalid spec or arguments: spec\.marks\[0\]\.y: no column "sales".*"revenue"/);
  assert.equal(s.requests.length, 1, "nothing delivered");
});

test("a hostile spec is refused before any query runs", async () => {
  const s = await server((_req, res) => json(res, 200, sales()));
  const r = await runChart({ ...structuredClone(params), spec: { marks: [{ type: "line", x: "month", y: "revenue", render: "fetch('http://x')" }] } }, { env: env(s.url) });
  assert.equal(r.isError, true);
  assert.match(r.content[0].text, /unknown key "render"/);
  assert.equal(s.requests.length, 0);
});

test("empty results and an unreachable server", async () => {
  const s = await server((_req, res) => json(res, 200, { columns: [{ name: "region", type: "VARCHAR" }], data: [], row_count: 0 }));
  const r = await runChart(structuredClone(params), { env: env(s.url) });
  assert.match(r.content[0].text, /returned no rows/);
  const down = await runChart(structuredClone(params), { env: { CURRAL_AGENT_URL: "http://127.0.0.1:1", CURRAL_AGENT_TOKEN: TOKEN } });
  assert.equal(down.isError, true);
  assert.match(down.content[0].text, /could not reach curral for the query/);
  assert.ok(!allText(down).includes(TOKEN));
});

test("unconfigured environment", async () => {
  const r = await runChart(structuredClone(params), { env: {} });
  assert.equal(r.isError, true);
  assert.match(r.content[0].text, /not configured/);
});

test("render timeout stops the worker", async () => {
  const s = await server((_req, res) => json(res, 200, sales()));
  const r = await runChart(structuredClone(params), { env: env(s.url), renderTimeoutMs: 1 });
  assert.equal(r.isError, true);
  assert.match(r.content[0].text, /rendering took longer than/);
  assert.equal(s.requests.length, 1, "nothing delivered");
});
