// The chart spec: plain JSON data that describes an Observable Plot chart.
//
// The spec is written by the model, and the model's input can carry text from
// query results (prompt injection), so every spec is treated as hostile. It
// is validated here against a closed schema: unknown keys are rejected, every
// value has a type, a range or a whitelist, column references must name a
// column of the query result, and nothing in it is ever evaluated or passed
// to Plot as is. build.ts turns a validated spec into Plot options.

export class SpecError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "SpecError";
  }
}

export const MARK_TYPES = [
  "barY", "barX", "line", "lineY", "areaY", "dot", "rectY", "rectX", "cell", "ruleY", "ruleX", "text",
] as const;
export type MarkType = (typeof MARK_TYPES)[number];

export const CHANNELS = ["x", "y", "x1", "x2", "y1", "y2", "fill", "stroke", "z", "fx", "fy", "r", "text"] as const;
export type Channel = (typeof CHANNELS)[number];

export const REDUCERS = ["sum", "mean", "count", "min", "max", "median"] as const;
export type Reducer = (typeof REDUCERS)[number];

export const NORMALIZE_BASES = ["first", "last", "min", "max", "mean", "median", "sum", "extent"] as const;
export const STACK_OFFSETS = ["normalize", "center", "wiggle"] as const;
export const STACK_ORDERS = ["value", "sum", "appearance", "inside-out"] as const;
export const CURVES = ["linear", "step", "step-after", "step-before", "monotone-x", "catmull-rom", "natural", "basis"] as const;
export const TEXT_ANCHORS = ["start", "middle", "end"] as const;
export const POSITION_TYPES = ["linear", "log", "sqrt", "symlog", "pow", "time", "utc", "band", "point"] as const;
export const COLOR_TYPES = ["categorical", "ordinal", "linear", "log", "sqrt", "symlog", "diverging", "quantize", "quantile"] as const;
export const SORT_KEYS = ["x", "y", "fx", "fy", "color"] as const;
export const SORT_VALUES = ["x", "y", "fill", "stroke", "r", "-x", "-y", "-fill", "-stroke", "-r"] as const;
export const COLOR_SCHEMES = [
  // categorical
  "observable10", "tableau10", "category10", "set2", "dark2", "paired", "pastel1",
  // sequential
  "blues", "greens", "greys", "oranges", "purples", "reds", "viridis", "magma", "inferno", "plasma", "cividis",
  "turbo", "ylgnbu", "ylorrd", "bugn", "rdpu",
  // diverging
  "rdbu", "rdylgn", "rdylbu", "piyg", "brbg", "puor", "spectral",
] as const;

// Which channels each mark accepts. Every mark also accepts fill/stroke as
// appropriate, fx/fy facets and z (series).
const MARK_CHANNELS: Record<MarkType, readonly Channel[]> = {
  barY: ["x", "y", "y1", "y2", "fill", "stroke", "fx", "fy", "z"],
  barX: ["y", "x", "x1", "x2", "fill", "stroke", "fx", "fy", "z"],
  line: ["x", "y", "stroke", "z", "fx", "fy"],
  lineY: ["x", "y", "stroke", "z", "fx", "fy"],
  areaY: ["x", "y", "y1", "y2", "fill", "stroke", "z", "fx", "fy"],
  dot: ["x", "y", "fill", "stroke", "r", "z", "fx", "fy"],
  rectY: ["x", "y", "x1", "x2", "y1", "y2", "fill", "stroke", "z", "fx", "fy"],
  rectX: ["x", "y", "x1", "x2", "y1", "y2", "fill", "stroke", "z", "fx", "fy"],
  cell: ["x", "y", "fill", "stroke", "fx", "fy"],
  ruleY: ["y", "x1", "x2", "stroke", "fx", "fy"],
  ruleX: ["x", "y1", "y2", "stroke", "fx", "fy"],
  text: ["x", "y", "text", "fill", "fx", "fy", "z"],
};

const STACKABLE: readonly MarkType[] = ["barY", "barX", "areaY", "rectY", "rectX"];
const TRANSFORMS_BY_MARK: Record<string, readonly MarkType[]> = {
  groupX: ["barY", "line", "lineY", "areaY", "dot"],
  groupY: ["barX", "dot"],
  binX: ["rectY", "lineY", "areaY", "dot"],
  binY: ["rectX", "dot"],
  normalizeY: ["line", "lineY", "areaY", "dot"],
};

const MAX_MARKS = 8;
const MAX_LABEL = 120;
const MAX_DOMAIN = 50;
const MAX_RULE_VALUES = 20;
const HEX_COLOR = /^#[0-9a-fA-F]{6}$/;
// d3-format specifiers ("," ".2f" "~s" "$,.0f" ".0%") and d3-time-format
// strings ("%Y-%m" "%b %Y" "%d/%m"). Both are parsed by d3 as data, never
// evaluated; the patterns just keep them short and plain.
const NUMBER_FORMAT = /^(?:[^{}<>`\\]?[<>=^])?[-+( ]?[$#]?0?\d{0,2},?(?:\.\d{1,2})?~?[eEfgGrsdoxXbcpn%]?$/;
const TIME_FORMAT = /^(?=.*%[aAbBcdeHIjLmMpqQsSuUVwWxXyYZ%])[%a-zA-Z0-9 :/.,\-']{1,32}$/;

export type Scalar = string | number | boolean | null;

export interface Transform {
  type: "groupX" | "groupY" | "binX" | "binY" | "normalizeY";
  reduce?: Reducer;
  thresholds?: number;
  basis?: (typeof NORMALIZE_BASES)[number];
}

export interface Stack {
  offset?: (typeof STACK_OFFSETS)[number];
  order?: (typeof STACK_ORDERS)[number];
  reverse?: boolean;
}

export interface Sort {
  x?: string;
  y?: string;
  fx?: string;
  fy?: string;
  color?: string;
  reverse?: boolean;
  limit?: number;
}

export interface Mark {
  type: MarkType;
  x?: string; y?: string; x1?: string; x2?: string; y1?: string; y2?: string;
  fill?: string; stroke?: string; z?: string; fx?: string; fy?: string; r?: string; text?: string;
  color?: string;
  values?: number[];
  transform?: Transform;
  stack?: Stack;
  sort?: Sort;
  opacity?: number;
  strokeWidth?: number;
  curve?: (typeof CURVES)[number];
  marker?: boolean;
  radius?: number;
  fontSize?: number;
  dx?: number;
  dy?: number;
  textAnchor?: (typeof TEXT_ANCHORS)[number];
}

export interface PositionScale {
  label?: string;
  type?: (typeof POSITION_TYPES)[number];
  domain?: (number | string)[];
  zero?: boolean;
  nice?: boolean;
  grid?: boolean;
  reverse?: boolean;
  tickFormat?: string;
  tickRotate?: number;
  ticks?: number;
  percent?: boolean;
}

export interface FacetScale {
  label?: string;
  tickFormat?: string;
}

export interface ColorScale {
  label?: string;
  type?: (typeof COLOR_TYPES)[number];
  scheme?: (typeof COLOR_SCHEMES)[number];
  domain?: (number | string)[];
  legend?: boolean;
  reverse?: boolean;
  pivot?: number;
  tickFormat?: string;
}

export interface Margin {
  top?: number; right?: number; bottom?: number; left?: number;
}

export interface Spec {
  marks: Mark[];
  x?: PositionScale;
  y?: PositionScale;
  fx?: FacetScale;
  fy?: FacetScale;
  color?: ColorScale;
  margin?: Margin;
}

// ---- primitives ----

function isPlainObject(v: unknown): v is Record<string, unknown> {
  if (typeof v !== "object" || v === null || Array.isArray(v)) return false;
  const proto = Object.getPrototypeOf(v);
  return proto === Object.prototype || proto === null;
}

function describe(v: unknown): string {
  if (v === null) return "null";
  if (Array.isArray(v)) return "array";
  return typeof v;
}

function object(v: unknown, path: string, allowed: readonly string[]): Record<string, unknown> {
  if (!isPlainObject(v)) throw new SpecError(`${path}: expected an object, got ${describe(v)}`);
  for (const key of Reflect.ownKeys(v)) {
    if (typeof key !== "string" || !allowed.includes(key)) {
      throw new SpecError(`${path}: unknown key ${JSON.stringify(String(key))} (allowed: ${allowed.join(", ")})`);
    }
    const desc = Object.getOwnPropertyDescriptor(v, key);
    if (!desc || "get" in desc || "set" in desc) throw new SpecError(`${path}.${key}: accessors are not allowed`);
  }
  return v;
}

function oneOf<T extends string>(v: unknown, path: string, values: readonly T[]): T {
  if (typeof v !== "string" || !(values as readonly string[]).includes(v)) {
    throw new SpecError(`${path}: expected one of ${values.join(", ")}, got ${JSON.stringify(v)}`);
  }
  return v as T;
}

function bool(v: unknown, path: string): boolean {
  if (typeof v !== "boolean") throw new SpecError(`${path}: expected true or false, got ${describe(v)}`);
  return v;
}

function num(v: unknown, path: string, min: number, max: number, integer = false): number {
  if (typeof v !== "number" || !Number.isFinite(v)) throw new SpecError(`${path}: expected a number, got ${describe(v)}`);
  if (integer && !Number.isInteger(v)) throw new SpecError(`${path}: expected an integer`);
  if (v < min || v > max) throw new SpecError(`${path}: must be between ${min} and ${max}`);
  return v;
}

// text is shown in the image as text content (escaped), never interpreted.
function text(v: unknown, path: string, max = MAX_LABEL): string {
  if (typeof v !== "string") throw new SpecError(`${path}: expected a string, got ${describe(v)}`);
  if (v.length > max) throw new SpecError(`${path}: at most ${max} characters`);
  // Control characters have no place in a label.
  if (/[\u0000-\u001f\u007f]/.test(v)) throw new SpecError(`${path}: control characters are not allowed`);
  return v;
}

function format(v: unknown, path: string): string {
  const s = text(v, path, 32);
  if (!NUMBER_FORMAT.test(s) && !TIME_FORMAT.test(s)) {
    throw new SpecError(
      `${path}: not a d3 number format (such as ",", ".1f", "~s", "$,.0f", ".0%") or time format (such as "%Y-%m", "%b %Y")`,
    );
  }
  return s;
}

function columnRef(v: unknown, path: string): string {
  if (typeof v !== "string" || v.length === 0 || v.length > 256) {
    throw new SpecError(`${path}: expected a column name of the query result, got ${describe(v)}`);
  }
  return v;
}

function domain(v: unknown, path: string): (number | string)[] {
  if (!Array.isArray(v) || v.length === 0 || v.length > MAX_DOMAIN) {
    throw new SpecError(`${path}: expected an array of 1 to ${MAX_DOMAIN} numbers or strings`);
  }
  return v.map((d, i) => {
    if (typeof d === "number") return num(d, `${path}[${i}]`, -Number.MAX_VALUE, Number.MAX_VALUE);
    return text(d, `${path}[${i}]`);
  });
}

// ---- structure ----

const MARK_KEYS = [
  "type", ...CHANNELS, "color", "values", "transform", "stack", "sort",
  "opacity", "strokeWidth", "curve", "marker", "radius", "fontSize", "dx", "dy", "textAnchor",
] as const;

function parseTransform(v: unknown, path: string, mark: MarkType): Transform {
  const o = object(v, path, ["type", "reduce", "thresholds", "basis"]);
  const type = oneOf(o.type, `${path}.type`, ["groupX", "groupY", "binX", "binY", "normalizeY"] as const);
  if (!TRANSFORMS_BY_MARK[type].includes(mark)) {
    throw new SpecError(`${path}.type: ${type} does not apply to ${mark} (use it with ${TRANSFORMS_BY_MARK[type].join(", ")})`);
  }
  const t: Transform = { type };
  if (type === "normalizeY") {
    if (o.reduce !== undefined || o.thresholds !== undefined) throw new SpecError(`${path}: normalizeY takes only basis`);
    t.basis = o.basis === undefined ? "first" : oneOf(o.basis, `${path}.basis`, NORMALIZE_BASES);
    return t;
  }
  if (o.basis !== undefined) throw new SpecError(`${path}.basis: only for normalizeY`);
  if (type.startsWith("group")) {
    if (o.thresholds !== undefined) throw new SpecError(`${path}.thresholds: only for binX and binY`);
    t.reduce = oneOf(o.reduce, `${path}.reduce`, REDUCERS);
  } else {
    t.reduce = o.reduce === undefined ? "count" : oneOf(o.reduce, `${path}.reduce`, REDUCERS);
    if (o.thresholds !== undefined) t.thresholds = num(o.thresholds, `${path}.thresholds`, 2, 200, true);
  }
  return t;
}

function parseMark(v: unknown, path: string): Mark {
  const o = object(v, path, MARK_KEYS);
  const type = oneOf(o.type, `${path}.type`, MARK_TYPES);
  const m: Mark = { type };
  const allowed = MARK_CHANNELS[type];
  for (const ch of CHANNELS) {
    if (o[ch] === undefined) continue;
    if (!allowed.includes(ch)) throw new SpecError(`${path}.${ch}: ${type} has no ${ch} channel (it takes ${allowed.join(", ")})`);
    m[ch] = columnRef(o[ch], `${path}.${ch}`);
  }
  if (o.color !== undefined) {
    if (typeof o.color !== "string" || !HEX_COLOR.test(o.color)) throw new SpecError(`${path}.color: expected a hex color such as "#4269d0"`);
    if (m.fill !== undefined || m.stroke !== undefined) throw new SpecError(`${path}.color: a constant color cannot be combined with a fill or stroke column`);
    m.color = o.color;
  }
  if (o.values !== undefined) {
    if (type !== "ruleX" && type !== "ruleY") throw new SpecError(`${path}.values: only for ruleX and ruleY`);
    const pos = type === "ruleY" ? "y" : "x";
    if (m[pos] !== undefined) throw new SpecError(`${path}: give either values or a ${pos} column, not both`);
    if (!Array.isArray(o.values) || o.values.length === 0 || o.values.length > MAX_RULE_VALUES) {
      throw new SpecError(`${path}.values: expected an array of 1 to ${MAX_RULE_VALUES} numbers`);
    }
    m.values = o.values.map((d, i) => num(d, `${path}.values[${i}]`, -Number.MAX_VALUE, Number.MAX_VALUE));
    for (const ch of CHANNELS) {
      if (m[ch] !== undefined) throw new SpecError(`${path}.${ch}: a rule with values draws constant lines and takes no columns`);
    }
  }
  if (o.transform !== undefined) m.transform = parseTransform(o.transform, `${path}.transform`, type);
  if (o.stack !== undefined) {
    if (!STACKABLE.includes(type)) throw new SpecError(`${path}.stack: only for ${STACKABLE.join(", ")}`);
    const s = object(o.stack, `${path}.stack`, ["offset", "order", "reverse"]);
    m.stack = {};
    if (s.offset !== undefined) m.stack.offset = oneOf(s.offset, `${path}.stack.offset`, STACK_OFFSETS);
    if (s.order !== undefined) m.stack.order = oneOf(s.order, `${path}.stack.order`, STACK_ORDERS);
    if (s.reverse !== undefined) m.stack.reverse = bool(s.reverse, `${path}.stack.reverse`);
  }
  if (o.sort !== undefined) {
    const s = object(o.sort, `${path}.sort`, [...SORT_KEYS, "reverse", "limit"]);
    m.sort = {};
    for (const k of SORT_KEYS) {
      if (s[k] !== undefined) m.sort[k] = oneOf(s[k], `${path}.sort.${k}`, SORT_VALUES);
    }
    if (!SORT_KEYS.some((k) => m.sort![k] !== undefined)) throw new SpecError(`${path}.sort: name the scale to sort, such as {"x": "-y"}`);
    if (s.reverse !== undefined) m.sort.reverse = bool(s.reverse, `${path}.sort.reverse`);
    if (s.limit !== undefined) m.sort.limit = num(s.limit, `${path}.sort.limit`, 1, 200, true);
  }
  if (o.opacity !== undefined) m.opacity = num(o.opacity, `${path}.opacity`, 0, 1);
  if (o.strokeWidth !== undefined) m.strokeWidth = num(o.strokeWidth, `${path}.strokeWidth`, 0.25, 10);
  if (o.curve !== undefined) {
    if (!["line", "lineY", "areaY"].includes(type)) throw new SpecError(`${path}.curve: only for line, lineY and areaY`);
    m.curve = oneOf(o.curve, `${path}.curve`, CURVES);
  }
  if (o.marker !== undefined) {
    if (type !== "line" && type !== "lineY") throw new SpecError(`${path}.marker: only for line and lineY`);
    m.marker = bool(o.marker, `${path}.marker`);
  }
  if (o.radius !== undefined) {
    if (type !== "dot") throw new SpecError(`${path}.radius: only for dot`);
    m.radius = num(o.radius, `${path}.radius`, 0.5, 30);
  }
  for (const k of ["fontSize", "dx", "dy", "textAnchor"] as const) {
    if (o[k] !== undefined && type !== "text") throw new SpecError(`${path}.${k}: only for text`);
  }
  if (o.fontSize !== undefined) m.fontSize = num(o.fontSize, `${path}.fontSize`, 6, 32);
  if (o.dx !== undefined) m.dx = num(o.dx, `${path}.dx`, -50, 50);
  if (o.dy !== undefined) m.dy = num(o.dy, `${path}.dy`, -50, 50);
  if (o.textAnchor !== undefined) m.textAnchor = oneOf(o.textAnchor, `${path}.textAnchor`, TEXT_ANCHORS);
  checkRequiredChannels(m, path);
  return m;
}

function checkRequiredChannels(m: Mark, path: string): void {
  const need = (ch: Channel, why = "") => {
    if (m[ch] === undefined) throw new SpecError(`${path}: ${m.type} needs a ${ch} column${why}`);
  };
  const t = m.transform?.type;
  const reduce = m.transform?.reduce;
  switch (m.type) {
    case "ruleX":
      if (m.values === undefined) need("x", " or values");
      return;
    case "ruleY":
      if (m.values === undefined) need("y", " or values");
      return;
    case "text":
      need("text");
      need("x");
      need("y");
      return;
    case "cell":
      need("x");
      need("y");
      return;
  }
  if (t === "binX" || t === "groupX") {
    need("x");
    if (reduce !== "count") need("y", ` (to ${reduce})`);
    else if (m.y !== undefined) throw new SpecError(`${path}.y: reduce "count" counts rows and takes no y column`);
    return;
  }
  if (t === "binY" || t === "groupY") {
    need("y");
    if (reduce !== "count") need("x", ` (to ${reduce})`);
    else if (m.x !== undefined) throw new SpecError(`${path}.x: reduce "count" counts rows and takes no x column`);
    return;
  }
  if (m.type === "barY") {
    if (m.y === undefined && (m.y1 === undefined || m.y2 === undefined)) need("y");
  } else if (m.type === "barX") {
    if (m.x === undefined && (m.x1 === undefined || m.x2 === undefined)) need("x");
  } else if (m.type === "rectY" || m.type === "rectX") {
    const hasX = m.x !== undefined || (m.x1 !== undefined && m.x2 !== undefined);
    const hasY = m.y !== undefined || (m.y1 !== undefined && m.y2 !== undefined);
    if (!hasX || !hasY) {
      throw new SpecError(`${path}: ${m.type} needs x (or x1 and x2) and y (or y1 and y2) columns; for a histogram use transform {"type": "${m.type === "rectY" ? "binX" : "binY"}"}`);
    }
  } else if (m.type === "areaY") {
    need("x");
    if (m.y === undefined && m.y2 === undefined) need("y");
  } else {
    need("x");
    need("y");
  }
}

function parsePosition(v: unknown, path: string): PositionScale {
  const o = object(v, path, ["label", "type", "domain", "zero", "nice", "grid", "reverse", "tickFormat", "tickRotate", "ticks", "percent"]);
  const s: PositionScale = {};
  if (o.label !== undefined) s.label = text(o.label, `${path}.label`);
  if (o.type !== undefined) s.type = oneOf(o.type, `${path}.type`, POSITION_TYPES);
  if (o.domain !== undefined) s.domain = domain(o.domain, `${path}.domain`);
  for (const k of ["zero", "nice", "grid", "reverse", "percent"] as const) {
    if (o[k] !== undefined) s[k] = bool(o[k], `${path}.${k}`);
  }
  if (o.tickFormat !== undefined) s.tickFormat = format(o.tickFormat, `${path}.tickFormat`);
  if (o.tickRotate !== undefined) s.tickRotate = num(o.tickRotate, `${path}.tickRotate`, -90, 90);
  if (o.ticks !== undefined) s.ticks = num(o.ticks, `${path}.ticks`, 0, 30, true);
  return s;
}

function parseFacet(v: unknown, path: string): FacetScale {
  const o = object(v, path, ["label", "tickFormat"]);
  const s: FacetScale = {};
  if (o.label !== undefined) s.label = text(o.label, `${path}.label`);
  if (o.tickFormat !== undefined) s.tickFormat = format(o.tickFormat, `${path}.tickFormat`);
  return s;
}

function parseColor(v: unknown, path: string): ColorScale {
  const o = object(v, path, ["label", "type", "scheme", "domain", "legend", "reverse", "pivot", "tickFormat"]);
  const s: ColorScale = {};
  if (o.label !== undefined) s.label = text(o.label, `${path}.label`);
  if (o.type !== undefined) s.type = oneOf(o.type, `${path}.type`, COLOR_TYPES);
  if (o.scheme !== undefined) s.scheme = oneOf(o.scheme, `${path}.scheme`, COLOR_SCHEMES);
  if (o.domain !== undefined) s.domain = domain(o.domain, `${path}.domain`);
  if (o.legend !== undefined) s.legend = bool(o.legend, `${path}.legend`);
  if (o.reverse !== undefined) s.reverse = bool(o.reverse, `${path}.reverse`);
  if (o.pivot !== undefined) s.pivot = num(o.pivot, `${path}.pivot`, -Number.MAX_VALUE, Number.MAX_VALUE);
  if (o.tickFormat !== undefined) s.tickFormat = format(o.tickFormat, `${path}.tickFormat`);
  return s;
}

/**
 * parseSpec checks the shape of a spec without looking at data. It returns a
 * fresh copy built only from validated values, so nothing of the input object
 * (prototypes, extra properties) reaches Plot.
 */
export function parseSpec(v: unknown): Spec {
  const o = object(v, "spec", ["marks", "x", "y", "fx", "fy", "color", "margin"]);
  if (!Array.isArray(o.marks) || o.marks.length === 0 || o.marks.length > MAX_MARKS) {
    throw new SpecError(`spec.marks: expected an array of 1 to ${MAX_MARKS} marks`);
  }
  const spec: Spec = { marks: o.marks.map((m, i) => parseMark(m, `spec.marks[${i}]`)) };
  if (o.x !== undefined) spec.x = parsePosition(o.x, "spec.x");
  if (o.y !== undefined) spec.y = parsePosition(o.y, "spec.y");
  if (o.fx !== undefined) spec.fx = parseFacet(o.fx, "spec.fx");
  if (o.fy !== undefined) spec.fy = parseFacet(o.fy, "spec.fy");
  if (o.color !== undefined) spec.color = parseColor(o.color, "spec.color");
  if (o.margin !== undefined) {
    const m = object(o.margin, "spec.margin", ["top", "right", "bottom", "left"]);
    spec.margin = {};
    for (const k of ["top", "right", "bottom", "left"] as const) {
      if (m[k] !== undefined) spec.margin[k] = num(m[k], `spec.margin.${k}`, 0, 300);
    }
  }
  return spec;
}

/** checkColumns verifies that every column a spec names is in the result. */
export function checkColumns(spec: Spec, columns: readonly string[]): void {
  const known = new Set(columns);
  spec.marks.forEach((m, i) => {
    for (const ch of CHANNELS) {
      const col = m[ch];
      if (col !== undefined && !known.has(col)) {
        throw new SpecError(
          `spec.marks[${i}].${ch}: no column ${JSON.stringify(col)} in the query result (columns: ${columns.map((c) => JSON.stringify(c)).join(", ")})`,
        );
      }
    }
  });
}
