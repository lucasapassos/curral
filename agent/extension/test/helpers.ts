// Test helpers: a minimal PNG decoder (8-bit RGBA, as resvg writes) and a
// fake curral server.

import http from "node:http";
import type { AddressInfo } from "node:net";
import { inflateSync } from "node:zlib";

export interface Image {
  width: number;
  height: number;
  pixels: Uint8Array; // RGBA
}

const SIGNATURE = [137, 80, 78, 71, 13, 10, 26, 10];

export function decodePng(buf: Uint8Array): Image {
  const b = Buffer.from(buf);
  SIGNATURE.forEach((v, i) => {
    if (b[i] !== v) throw new Error("not a PNG");
  });
  let off = 8;
  let width = 0;
  let height = 0;
  const idat: Buffer[] = [];
  while (off < b.length) {
    const len = b.readUInt32BE(off);
    const type = b.toString("latin1", off + 4, off + 8);
    const data = b.subarray(off + 8, off + 8 + len);
    if (type === "IHDR") {
      width = data.readUInt32BE(0);
      height = data.readUInt32BE(4);
      if (data[8] !== 8 || data[9] !== 6) throw new Error(`unsupported PNG (depth ${data[8]}, color type ${data[9]})`);
    } else if (type === "IDAT") idat.push(data);
    else if (type === "IEND") break;
    off += 12 + len;
  }
  const raw = inflateSync(Buffer.concat(idat));
  const bpp = 4;
  const stride = width * bpp;
  const pixels = new Uint8Array(width * height * bpp);
  for (let y = 0; y < height; y++) {
    const filter = raw[y * (stride + 1)];
    const src = raw.subarray(y * (stride + 1) + 1, (y + 1) * (stride + 1));
    const row = pixels.subarray(y * stride, (y + 1) * stride);
    const prev = y > 0 ? pixels.subarray((y - 1) * stride, y * stride) : new Uint8Array(stride);
    for (let x = 0; x < stride; x++) {
      const a = x >= bpp ? row[x - bpp] : 0;
      const up = prev[x];
      const c = x >= bpp ? prev[x - bpp] : 0;
      let v = src[x];
      switch (filter) {
        case 1: v += a; break;
        case 2: v += up; break;
        case 3: v += (a + up) >> 1; break;
        case 4: {
          const p = a + up - c;
          const pa = Math.abs(p - a), pb = Math.abs(p - up), pc = Math.abs(p - c);
          v += pa <= pb && pa <= pc ? a : pb <= pc ? up : c;
          break;
        }
      }
      row[x] = v & 0xff;
    }
  }
  return { width, height, pixels };
}

/** inkRatio is the share of pixels in the box darker than light grey. */
export function inkRatio(img: Image, x0: number, y0: number, x1: number, y1: number): number {
  let dark = 0;
  let total = 0;
  for (let y = Math.max(0, y0); y < Math.min(img.height, y1); y++) {
    for (let x = Math.max(0, x0); x < Math.min(img.width, x1); x++) {
      const i = (y * img.width + x) * 4;
      const lum = 0.299 * img.pixels[i] + 0.587 * img.pixels[i + 1] + 0.114 * img.pixels[i + 2];
      if (lum < 160) dark++;
      total++;
    }
  }
  return total ? dark / total : 0;
}

export interface Captured {
  method: string;
  url: string;
  headers: http.IncomingHttpHeaders;
  body: Buffer;
}

export type Handler = (req: Captured, res: http.ServerResponse) => void;

export async function fakeCurral(handler: Handler): Promise<{ url: string; requests: Captured[]; close: () => Promise<void> }> {
  const requests: Captured[] = [];
  const server = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const cap = { method: req.method ?? "", url: req.url ?? "", headers: req.headers, body: Buffer.concat(chunks) };
      requests.push(cap);
      handler(cap, res);
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const { port } = server.address() as AddressInfo;
  return {
    url: `http://127.0.0.1:${port}`,
    requests,
    close: () => new Promise<void>((resolve) => {
      server.closeAllConnections();
      server.close(() => resolve());
    }),
  };
}

export function json(res: http.ServerResponse, status: number, body: unknown, headers: Record<string, string> = {}): void {
  res.writeHead(status, { "Content-Type": "application/json", ...headers });
  res.end(JSON.stringify(body));
}

/** sales returns a small result in curral's JSON format. */
export function sales(): { columns: { name: string; type: string }[]; data: Record<string, unknown>[]; row_count: number } {
  const months = ["2026-01-01", "2026-02-01", "2026-03-01", "2026-04-01", "2026-05-01", "2026-06-01"];
  const regions = ["North", "South", "East", "West"];
  const data: Record<string, unknown>[] = [];
  months.forEach((month, i) => regions.forEach((region, j) => {
    data.push({ month, region, revenue: (1000 + i * 150 + j * 400).toFixed(2), orders: 10 + i + j });
  }));
  return {
    columns: [
      { name: "month", type: "DATE" },
      { name: "region", type: "VARCHAR" },
      { name: "revenue", type: "DECIMAL(12,2)" },
      { name: "orders", type: "BIGINT" },
    ],
    data,
    row_count: data.length,
  };
}
