// Coercion of curral's JSON query result into values Plot can scale.
//
// curral's JSON format sends DECIMAL, HUGEINT and UUID as strings (no
// precision lost), DATE as "YYYY-MM-DD", TIMESTAMP as "YYYY-MM-DDThh:mm:ss[.f]"
// (no zone) and TIMESTAMPTZ as RFC 3339. The column type metadata decides
// how each column is read; without it the values are sniffed.

export type Kind = "number" | "date" | "string" | "boolean";

export interface Column {
  name: string;
  type: string;
  kind: Kind;
}

// Rows are keyed by column position ("c0", "c1", ...) rather than by name:
// Plot then never sees a name that could read as a constant color or as
// something else than a field, and only validated columns are reachable.
export type Row = Record<string, number | Date | string | boolean | null>;

export function fieldOf(index: number): string {
  return `c${index}`;
}

const NUMERIC = /^(TINYINT|SMALLINT|INTEGER|INT|BIGINT|HUGEINT|UTINYINT|USMALLINT|UINTEGER|UBIGINT|UHUGEINT|FLOAT|REAL|DOUBLE|DECIMAL|NUMERIC|VARINT|BIGNUM|INT1|INT2|INT4|INT8|FLOAT4|FLOAT8)\b/;
const DATE_ONLY = /^\d{4}-\d{2}-\d{2}$/;
const DATE_TIME = /^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}(:?\d{2})?)?$/;

export function kindOfType(type: string): Kind | undefined {
  const t = type.trim().toUpperCase();
  if (NUMERIC.test(t)) return "number";
  if (t === "DATE" || t.startsWith("TIMESTAMP") || t === "DATETIME") return "date";
  if (t === "BOOLEAN" || t === "BOOL") return "boolean";
  if (t === "") return undefined;
  return "string";
}

export function parseDate(v: string): Date | null {
  if (DATE_ONLY.test(v)) {
    const d = new Date(`${v}T00:00:00Z`);
    return Number.isNaN(d.getTime()) ? null : d;
  }
  if (!DATE_TIME.test(v)) return null;
  let s = v.replace(" ", "T");
  // JavaScript dates hold milliseconds; trim finer fractions.
  s = s.replace(/(\.\d{3})\d+/, "$1");
  // A TIMESTAMP without a zone is read as UTC, so the axis shows the stored
  // wall-clock time whatever the process time zone.
  if (!/(Z|[+-]\d{2}(:?\d{2})?)$/.test(s.slice(10))) s += "Z";
  const d = new Date(s);
  return Number.isNaN(d.getTime()) ? null : d;
}

function sniff(values: unknown[]): Kind {
  let seen = 0;
  let numbers = 0;
  let dates = 0;
  let bools = 0;
  for (const v of values) {
    if (v === null || v === undefined) continue;
    seen++;
    if (typeof v === "number") numbers++;
    else if (typeof v === "boolean") bools++;
    else if (typeof v === "string" && (DATE_ONLY.test(v) || DATE_TIME.test(v))) dates++;
    if (seen >= 200) break;
  }
  if (seen === 0) return "string";
  if (numbers === seen) return "number";
  if (dates === seen) return "date";
  if (bools === seen) return "boolean";
  return "string";
}

function coerce(v: unknown, kind: Kind): number | Date | string | boolean | null {
  if (v === null || v === undefined) return null;
  switch (kind) {
    case "number": {
      const n = typeof v === "number" ? v : typeof v === "string" ? Number(v) : NaN;
      return Number.isFinite(n) ? n : null;
    }
    case "date":
      return typeof v === "string" ? parseDate(v) : null;
    case "boolean":
      return typeof v === "boolean" ? v : null;
    default:
      if (typeof v === "string") return v;
      if (typeof v === "number" || typeof v === "boolean") return String(v);
      return JSON.stringify(v);
  }
}

export interface RawColumn {
  name: string;
  type?: string;
}

/** prepare turns the result's columns and row objects into typed rows. */
export function prepare(rawColumns: RawColumn[], rawRows: Record<string, unknown>[]): { columns: Column[]; rows: Row[] } {
  const columns: Column[] = rawColumns.map((c) => {
    const type = typeof c.type === "string" ? c.type : "";
    const kind = kindOfType(type) ?? sniff(rawRows.map((r) => r[c.name]));
    return { name: c.name, type, kind };
  });
  const rows: Row[] = rawRows.map((r) => {
    const row: Row = Object.create(null);
    columns.forEach((c, i) => {
      row[fieldOf(i)] = coerce(Object.hasOwn(r, c.name) ? r[c.name] : null, c.kind);
    });
    return row;
  });
  return { columns, rows };
}
