# Chart extension for curral's built-in agent

A [Pi](https://pi.dev) extension that registers one tool, `chart`, for the
agent `curral serve --agent` runs (one `pi --mode rpc` process per
conversation). The model gives a SQL query and a declarative chart spec; the
extension runs the query on curral as the person in the conversation, renders
the chart to a PNG and has curral post it into the chat. The full result
set goes to the renderer, not to the model, but the tool result the model
receives does carry values derived from the rows: the row count, the
column names and types, and a summary computed over every drawn row: for
a numeric value column its minimum and maximum (each with the key value,
such as the date or category, of the row it came from) and its total, or
for a numeric key column its minimum, maximum and mean; and for a category
column the number of distinct values and the top five with their totals.
So individual values and aggregates of the data do reach the model (as they
would through `curral_query`, under the same policy, row filters and masks);
only the remaining rows do not.

```
model ── chart{sql, spec, title} ──▶ extension ── POST /v1/query ──────▶ curral (internal listener)
                                        │  validate spec, render        policy, row filters, masks, limits
                                        └─ POST /agent/chart (PNG) ──▶ curral ──▶ Slack / Telegram
```

## How it is loaded

curral starts Pi with `pi --mode rpc --no-builtin-tools -e <path>/index.ts`
(the agent config file's `chart_extension` key; in the `-agent` Docker image
the path is `/opt/curral/agent/extension/index.ts`). Pi loads TypeScript
directly (through jiti) and resolves the npm dependencies from this
directory's `node_modules`, so the directory must have been installed with
`npm ci --omit=dev`. `index.ts` imports nothing from Pi at runtime (only a
type), and the tool's parameter schema is plain JSON Schema.

The Pi process receives two environment variables from curral, read when the
tool runs:

| Variable | Meaning |
|---|---|
| `CURRAL_AGENT_URL` | base URL of curral's loopback agent listener, such as `http://127.0.0.1:41234` |
| `CURRAL_AGENT_TOKEN` | the conversation's bearer token |

Every request carries `Authorization: Bearer <token>`. The token is never
included in what the tool returns to the model (it is redacted even from
error bodies).

- **Data**: `POST {URL}/v1/query` with `{"sql", "params", "database",
  "format": "json", "max_rows": 5000}` (see `docs/api.md`). The server applies
  the person's policy, row filters, masks and limits. Error responses are
  relayed to the model with a hint (400 fix the SQL, 403 do not retry, 504
  aggregate more, ...). A result cut at the row limit (`"error": "row limit
  reached"`) is drawn, and the model is told that it was truncated and to
  aggregate in SQL.
- **Delivery**: `POST {URL}/agent/chart?caption=<at most 1024 bytes>`,
  `Content-Type: image/png`, body the PNG (at most 5 MiB), answered with 204.
  The caption is the tool's `caption`, or the title when none is given.

## The tool

Parameters: `sql` (string), `params` (optional positional scalars for `$1`,
`$2`, ...), `database` (optional), `title` (drawn in the image), `caption`
(optional short takeaway posted under the image) and `spec`.

The tool description (`src/tool.ts`, `DESCRIPTION`) is everything the model
knows about the tool: keep it in sync with the schema below.

### Spec reference

The spec is plain JSON. It is validated by `src/spec.ts` against a closed
schema before any Plot option is built (`src/build.ts`):

- unknown keys are rejected at every level, including `__proto__` and
  `constructor`; objects must be plain (no prototypes, no accessors);
- functions are rejected (they are not strings, numbers or plain objects);
- no string is evaluated or passed to anything that evaluates: enums are
  whitelisted, labels are drawn as escaped text, tick formats must match a
  d3-format or d3-time-format pattern (both are parsed by d3, not run);
- options are mapped one by one onto Plot; nothing is spread through;
- every channel must name a column of the query result (checked after the
  query). Rows are re-keyed `c0`, `c1`, ... so a column name can never be
  read by Plot as a constant color or anything other than a field.

| Key | Values |
|---|---|
| `marks` (required, 1-8) | objects with `type` and channels |
| `marks[].type` | `barY`, `barX`, `line`, `lineY`, `areaY`, `dot`, `rectY`, `rectX`, `cell`, `ruleY`, `ruleX`, `text` |
| channels (column names) | `x`, `y`, `x1`, `x2`, `y1`, `y2`, `fill`, `stroke`, `z` (series), `fx`, `fy` (facets), `r` (dot size), `text`; each mark takes only those that make sense for it |
| `color` | constant `"#rrggbb"` (not with a fill/stroke column) |
| `values` | numbers, `ruleX`/`ruleY` only (constant lines, such as `[0]`) |
| `transform` | `{"type": "groupX" \| "groupY", "reduce": R}`; `{"type": "binX" \| "binY", "thresholds": 2-200, "reduce": R}` (default `count`); `{"type": "normalizeY", "basis": "first" \| "last" \| "min" \| "max" \| "mean" \| "median" \| "sum" \| "extent"}`. R is `sum`, `mean`, `count`, `min`, `max` or `median` |
| `stack` | stackY options for `barY`, `barX`, `areaY`, `rectY`, `rectX` (which stack implicitly): `offset` (`normalize`, `center`, `wiggle`), `order` (`value`, `sum`, `appearance`, `inside-out`), `reverse` |
| `sort` | `{"x" \| "y" \| "fx" \| "fy" \| "color": "x" \| "y" \| "fill" \| "stroke" \| "r"` (optionally prefixed with `-` for descending)`, "reverse": bool, "limit": 1-200}` |
| other mark options | `opacity` (0-1), `strokeWidth`, `curve` (lines/areas), `marker` (lines), `radius` (dot), `fontSize`, `dx`, `dy`, `textAnchor` (text) |
| `x`, `y` | `label`, `type` (`linear`, `log`, `sqrt`, `symlog`, `pow`, `time`, `utc`, `band`, `point`), `domain`, `zero`, `nice`, `grid`, `reverse`, `tickFormat`, `tickRotate`, `ticks`, `percent` |
| `fx`, `fy` | `label`, `tickFormat` |
| `color` (top level) | `label`, `type` (`categorical`, `ordinal`, `linear`, `log`, `sqrt`, `symlog`, `diverging`, `quantize`, `quantile`), `scheme` (a fixed list of Plot schemes), `domain`, `legend` (default true), `reverse`, `pivot`, `tickFormat` |
| `margin` | `top`, `right`, `bottom`, `left` (0-300 px) |

Tooltips (`tip`) are never enabled: the output is a static image.

Example:

```json
{"marks": [{"type": "line", "x": "month", "y": "revenue", "stroke": "region"},
           {"type": "ruleY", "values": [0]}],
 "y": {"grid": true, "tickFormat": "~s"}}
```

### Limits

| Limit | Value |
|---|---|
| rows | 5000 (`max_rows`; a lower limit of the person's policy also applies) |
| series, colors, facets | 24 distinct values per channel (`z`, categorical `fill`/`stroke`, `fx`, `fy`) |
| bars or cells along a band axis | 200 |
| marks | 8 |
| PNG | 5 MiB (re-rendered at 1x if the 3x image is larger) |
| render | 20 s, in a worker thread that is terminated on timeout |
| query / delivery | 120 s / 60 s |

## Rendering

Plot draws into a [linkedom](https://github.com/WebReflection/linkedom)
document: Plot only needs `createElementNS`, attributes and serialization,
so no browser DOM is required, but the title, subtitle and legends Plot would
draw are HTML (a `<figure>` with `<h2>` and `<div>` swatches, and continuous
legends drawn on a `<canvas>`). None of that rasterizes, so the extension
never asks Plot for them: it draws the title and the color legend itself in
SVG (swatches for categorical colors, a sampled gradient for continuous
ones), measures the tick labels of a first Plot pass to size the left
margin, and nests Plot's bare `<svg>` below. Plot's `<style>` element is
dropped (resvg ignores its selectors) and the root font is set to the bundled
face.

[resvg](https://github.com/linebender/resvg) (the WASM build, no native
module) rasterizes the SVG with only the bundled fonts (`fonts/`, Noto Sans
Regular and Bold, SIL Open Font License 1.1, see `fonts/OFL.txt`), so text
renders identically everywhere; resvg-wasm cannot load system fonts or
external images. The output is 640x400 logical pixels (Plot's native layout
size, 10 px text) at 3x: a 1920x1200 PNG with a white background.

## Files

| File | Role |
|---|---|
| `index.ts` | Pi entry point: registers the tool |
| `src/tool.ts` | the tool: parameters, description, orchestration, summary |
| `src/spec.ts` | spec schema and validation |
| `src/build.ts` | validated spec to Plot options; series/facet limits |
| `src/data.ts` | typing of the JSON result (dates, numbers) |
| `src/render.ts` | Plot to SVG to PNG; title and legends |
| `src/isolate.ts`, `src/worker.ts` | rendering in a worker thread with a timeout |
| `src/curral.ts` | HTTP calls to curral; error wording; token redaction |
| `fonts/` | bundled font and its license |
| `test/` | `node:test` suites |

## Tests

```sh
npm ci
npm test
```

Node 22.19 or later runs the TypeScript sources directly (type stripping),
so there is no build step; the sources therefore use only erasable
TypeScript (no enums, namespaces or parameter properties) and import local
files with their `.ts` extension. The tests cover spec validation (unknown
keys, functions, prototype tricks, missing columns, limits), rendering of
bar, line, scatter, histogram, faceted and heatmap charts to PNGs of the
expected size with visible text, the row limit and truncation note, error
relaying, token redaction, the render timeout, and the exact shape of the
query and delivery requests against a local HTTP server. CI runs them in the
`chart-extension` job of `.github/workflows/ci.yml`.

## Dependencies

Every dependency is pinned to an exact version in `package.json`
(`npm install --save-exact`) and the whole tree is locked in
`package-lock.json`; install with `npm ci`, never `npm install`, and always
with `--ignore-scripts` in images. Runtime dependencies: `@observablehq/plot`
(and through it d3), `linkedom` and `@resvg/resvg-wasm`; no dev
dependencies. Pi's own packages are provided by Pi and must not be added.
To upgrade, change the exact version, run `npm install --save-exact
--ignore-scripts`, run the tests and look at the rendered images.

The Pi version used in the `-agent` image is pinned separately, in
`agent/pi/package.json` with its tree locked in `agent/pi/package-lock.json`
(see `agent/pi/README.md`). Dependabot opens weekly pull requests for both
directories. The extension runs only under a curral built with the chat
agent (`-tags agent`, as in the `-agent` image).
