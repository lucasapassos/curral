import assert from "node:assert/strict";
import { test } from "node:test";
import extension from "../index.ts";

test("registers exactly one tool, chart, with a JSON schema", () => {
  const tools: any[] = [];
  const pi = { registerTool: (t: any) => tools.push(t) };
  extension(pi as any);
  assert.equal(tools.length, 1);
  const [t] = tools;
  assert.equal(t.name, "chart");
  assert.equal(typeof t.execute, "function");
  assert.deepEqual(t.parameters.required, ["sql", "title", "spec"]);
  assert.deepEqual(Object.keys(t.parameters.properties), ["sql", "params", "database", "title", "caption", "spec"]);
  assert.match(t.description, /Examples:/);
  // The schema and description must survive JSON (sent to the model provider).
  assert.deepEqual(JSON.parse(JSON.stringify(t.parameters)), t.parameters);
});

test("a spec sent as a JSON string is parsed as data", () => {
  const tools: any[] = [];
  extension({ registerTool: (t: any) => tools.push(t) } as any);
  const [t] = tools;
  assert.deepEqual(t.prepareArguments({ sql: "SELECT 1", spec: '{"marks":[]}' }).spec, { marks: [] });
  assert.equal(t.prepareArguments({ spec: "not json" }).spec, "not json");
  assert.deepEqual(t.prepareArguments({ spec: { marks: [] } }), { spec: { marks: [] } });
});
