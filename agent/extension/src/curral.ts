// HTTP calls to curral's internal agent listener: the data comes from
// POST /v1/query (the person's policy, row filters, masks and limits apply
// on the server) and the image goes to POST /agent/chart. Every error is
// phrased for the model and never carries the token.

import type { RawColumn } from "./data.ts";

export class CurralError extends Error {
  status?: number;
  constructor(message: string, status?: number) {
    super(message);
    this.name = "CurralError";
    this.status = status;
  }
}

export interface Conn {
  url: string; // base URL, no trailing slash
  token: string;
}

export interface QueryRequest {
  sql: string;
  params?: unknown[];
  database?: string;
  maxRows: number;
}

export interface QueryResult {
  columns: RawColumn[];
  rows: Record<string, unknown>[];
  /** The server stopped at the row limit (ours or a lower one of the policy). */
  truncated: boolean;
  /** The row limit the server applied, when it said so. */
  limit?: number;
}

const MAX_ERROR_TEXT = 500;
const MAX_ERROR_BYTES = 64 * 1024;
const MAX_QUERY_BYTES = 32 * 1024 * 1024;
export const MAX_CAPTION_BYTES = 1024;

/** redact removes the token from text that may reach the model. */
export function redact(text: string, token: string | undefined): string {
  if (!token) return text;
  return text.split(token).join("[redacted]");
}

function cut(s: string, max = MAX_ERROR_TEXT): string {
  const one = s.replace(/\s+/g, " ").trim();
  return one.length > max ? `${one.slice(0, max)}…` : one;
}

function reason(err: unknown): string {
  if (err instanceof Error) {
    const cause = (err as { cause?: { code?: string; message?: string } }).cause;
    if (cause?.code) return cause.code;
    if (cause?.message) return cause.message;
    return err.message;
  }
  return String(err);
}

async function errorText(res: Response): Promise<string> {
  const body = await readText(res, MAX_ERROR_BYTES, "the error response was too large").catch(() => "");
  try {
    const j = JSON.parse(body);
    if (j && typeof j.error === "string") return j.error;
  } catch {
    // not JSON
  }
  return body || res.statusText;
}

async function readText(res: Response, maxBytes: number, limitMessage: string): Promise<string> {
  if (!res.body) return "";
  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let size = 0;
  let text = "";
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return text + decoder.decode();
      size += value.byteLength;
      if (size > maxBytes) {
        void reader.cancel().catch(() => {});
        throw new CurralError(limitMessage);
      }
      text += decoder.decode(value, { stream: true });
    }
  } finally {
    reader.releaseLock();
  }
}

function statusHint(status: number): string {
  switch (status) {
    case 400: return "the query is invalid; fix the SQL";
    case 401: return "the conversation's credentials were refused; the session may have ended";
    case 403: return "the person's policy does not allow this query; do not retry it unchanged";
    case 413: return "the request is too large";
    case 429:
    case 503: return "curral is busy; try again shortly";
    case 504: return "the query timed out; aggregate or filter more in SQL";
    default: return "";
  }
}

async function post(conn: Conn, path: string, init: RequestInit, signal: AbortSignal | undefined, what: string): Promise<Response> {
  try {
    return await fetch(`${conn.url}${path}`, {
      ...init,
      method: "POST",
      headers: { ...(init.headers as Record<string, string>), Authorization: `Bearer ${conn.token}` },
      signal,
      redirect: "error",
    });
  } catch (err) {
    if (signal?.aborted) throw new CurralError(`${what} was cancelled or timed out`);
    throw new CurralError(`could not reach curral for ${what} (${cut(reason(err), 120)})`);
  }
}

/** query runs a statement as the person and returns the JSON result. */
export async function query(conn: Conn, req: QueryRequest, signal?: AbortSignal): Promise<QueryResult> {
  const body: Record<string, unknown> = { sql: req.sql, format: "json", max_rows: req.maxRows };
  if (req.params && req.params.length > 0) body.params = req.params;
  if (req.database) body.database = req.database;
  const res = await post(conn, "/v1/query", {
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify(body),
  }, signal, "the query");
  if (!res.ok) {
    const msg = cut(redact(await errorText(res), conn.token));
    const hint = statusHint(res.status);
    throw new CurralError(`curral refused the query (HTTP ${res.status}): ${msg}${hint ? ` (${hint})` : ""}`, res.status);
  }
  let text: string;
  try {
    text = await readText(res, MAX_QUERY_BYTES, "the query result exceeded 32 MiB; return fewer columns or aggregate in SQL");
  } catch (err) {
    if (err instanceof CurralError) throw err;
    // curral aborts the response when a query fails after the first rows.
    throw new CurralError(`the query failed while streaming its result (${cut(reason(err), 120)}); try again or simplify the SQL`);
  }
  let j: any;
  try {
    j = JSON.parse(text);
  } catch {
    throw new CurralError("the query result was incomplete or not JSON; try again or simplify the SQL");
  }
  if (!j || !Array.isArray(j.columns) || !Array.isArray(j.data)) {
    throw new CurralError("the query returned no result set (charts need a SELECT that returns rows)");
  }
  const limitHeader = Number(res.headers.get("X-Curral-Max-Rows"));
  const limit = Number.isFinite(limitHeader) && limitHeader > 0 ? limitHeader : undefined;
  let truncated = false;
  if (typeof j.error === "string" && j.error !== "") {
    if (/row limit/i.test(j.error)) truncated = true;
    else throw new CurralError(`the query failed: ${cut(redact(j.error, conn.token))}`);
  }
  const columns: RawColumn[] = j.columns
    .filter((c: unknown) => c && typeof (c as RawColumn).name === "string")
    .map((c: RawColumn) => ({ name: c.name, type: typeof c.type === "string" ? c.type : undefined }));
  const rows = (j.data as unknown[]).filter((r): r is Record<string, unknown> => !!r && typeof r === "object" && !Array.isArray(r));
  return { columns, rows, truncated, limit };
}

/** clampCaption cuts text to at most max UTF-8 bytes, on a character boundary. */
export function clampCaption(text: string, max = MAX_CAPTION_BYTES): string {
  const enc = new TextEncoder();
  if (enc.encode(text).byteLength <= max) return text;
  let out = "";
  let bytes = 0;
  for (const ch of text) {
    const n = enc.encode(ch).byteLength;
    if (bytes + n + 3 > max) break; // room for "…"
    out += ch;
    bytes += n;
  }
  return `${out}…`;
}

/** deliver posts the PNG to the person's chat through curral. */
export async function deliver(conn: Conn, png: Uint8Array, caption: string, signal?: AbortSignal): Promise<void> {
  const q = new URLSearchParams({ caption: clampCaption(caption) });
  const res = await post(conn, `/agent/chart?${q.toString()}`, {
    headers: { "Content-Type": "image/png" },
    body: png,
  }, signal, "sending the chart");
  if (res.status !== 204 && !res.ok) {
    const msg = cut(redact(await errorText(res), conn.token));
    throw new CurralError(`curral could not send the chart (HTTP ${res.status}): ${msg}`, res.status);
  }
  await res.body?.cancel().catch(() => {});
}
